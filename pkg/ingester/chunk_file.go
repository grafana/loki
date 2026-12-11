package ingester

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/prometheus/prometheus/tsdb/encoding"
	"github.com/prometheus/prometheus/tsdb/fileutil"
)

// A chunk file holds one closed chunk in a local directory. Its layout is:
//
//	magic (4 bytes) | version (1 byte) | header length (uvarint) | header | header CRC32 (4 bytes)
//	| chunk data | chunk data CRC32 (4 bytes)
//
// The header holds what's needed to serve and evict the chunk, and to rebuild
// its stream and the stream's position after a restart, so it can be read
// without the chunk data. The chunk data is the MemChunk's bytes. Files are
// written under a temporary name, synced, and renamed, so a file with the
// final name is complete.
const (
	chunkFileMagic   uint32 = 0x52524331 // "RRC1"
	chunkFileVersion byte   = 1

	chunkFileSuffix    = ".chunk"
	chunkFileTmpSuffix = chunkFileSuffix + ".tmp"

	// maxChunkFileHeaderSize bounds the header a reader accepts, so that a
	// corrupt length can't make it allocate without limit.
	maxChunkFileHeaderSize = 1 << 20
)

var (
	chunkFileCastagnoli = crc32.MakeTable(crc32.Castagnoli)

	// errCorruptChunkFile is returned for a chunk file that doesn't follow
	// the format, or whose checksums don't match.
	errCorruptChunkFile = errors.New("corrupt chunk file")
)

// chunkFileHeader is the metadata at the start of a chunk file.
type chunkFileHeader struct {
	tenant string
	labels string
	// policy is the ingestion policy of the chunk's stream.
	policy string

	from, through    time.Time
	entries          int
	uncompressedSize int

	// cutAt is when the chunk was cut, which its eviction counts from.
	cutAt time.Time
	// start and end are the chunk's positions, see chunkDesc.start.
	start, end position

	// dataSize is the length of the chunk data.
	dataSize int
}

func (h *chunkFileHeader) encode(e *encoding.Encbuf) {
	e.PutUvarintStr(h.tenant)
	e.PutUvarintStr(h.labels)
	e.PutUvarintStr(h.policy)
	e.PutVarint64(h.from.UnixNano())
	e.PutVarint64(h.through.UnixNano())
	e.PutUvarint(h.entries)
	e.PutUvarint(h.uncompressedSize)
	e.PutVarint64(h.cutAt.UnixNano())
	e.PutVarint64(h.start.offset)
	e.PutUvarint(h.start.index)
	e.PutVarint64(h.end.offset)
	e.PutUvarint(h.end.index)
	e.PutUvarint(h.dataSize)
}

func decodeChunkFileHeader(b []byte) (chunkFileHeader, error) {
	d := encoding.Decbuf{B: b}
	h := chunkFileHeader{
		tenant:           d.UvarintStr(),
		labels:           d.UvarintStr(),
		policy:           d.UvarintStr(),
		from:             time.Unix(0, d.Varint64()),
		through:          time.Unix(0, d.Varint64()),
		entries:          d.Uvarint(),
		uncompressedSize: d.Uvarint(),
		cutAt:            time.Unix(0, d.Varint64()),
		start:            position{offset: d.Varint64(), index: d.Uvarint()},
		end:              position{offset: d.Varint64(), index: d.Uvarint()},
		dataSize:         d.Uvarint(),
	}
	if err := d.Err(); err != nil {
		return chunkFileHeader{}, fmt.Errorf("%w: decoding the header: %w", errCorruptChunkFile, err)
	}
	if d.Len() != 0 {
		return chunkFileHeader{}, fmt.Errorf("%w: %d bytes after the header", errCorruptChunkFile, d.Len())
	}
	return h, nil
}

// encodeChunkFilePrefix returns what comes before the chunk data in the file
// of a chunk with header h.
func encodeChunkFilePrefix(h chunkFileHeader) []byte {
	var hdr encoding.Encbuf
	h.encode(&hdr)

	var e encoding.Encbuf
	e.PutBE32(chunkFileMagic)
	e.PutByte(chunkFileVersion)
	e.PutUvarint(hdr.Len())
	e.PutBytes(hdr.Get())
	e.PutBE32(crc32.Checksum(hdr.Get(), chunkFileCastagnoli))
	return e.Get()
}

// writeChunkFile writes the chunk data with header h in a new file in dir,
// and returns its path and size. It syncs the file and the directory before
// it returns, so the file survives a crash.
func writeChunkFile(dir string, h chunkFileHeader, data []byte) (path string, size int64, err error) {
	h.dataSize = len(data)
	path = filepath.Join(dir, ulid.Make().String()+chunkFileSuffix)
	tmp := path + ".tmp"

	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", 0, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()

	var crc [4]byte
	binary.BigEndian.PutUint32(crc[:], crc32.Checksum(data, chunkFileCastagnoli))
	for _, b := range [][]byte{encodeChunkFilePrefix(h), data, crc[:]} {
		n, err := f.Write(b)
		size += int64(n)
		if err != nil {
			return "", 0, err
		}
	}
	if err = f.Sync(); err != nil {
		return "", 0, err
	}
	if err = f.Close(); err != nil {
		return "", 0, err
	}
	if err = fileutil.Rename(tmp, path); err != nil {
		return "", 0, err
	}
	return path, size, nil
}

// readChunkFileHeader reads the header of the chunk file at path, without
// its chunk data.
func readChunkFileHeader(path string) (chunkFileHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return chunkFileHeader{}, err
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 4096)
	var pre [5]byte
	if _, err := io.ReadFull(r, pre[:]); err != nil {
		return chunkFileHeader{}, corruptOnEOF(err)
	}
	if err := checkChunkFilePreamble(pre[:]); err != nil {
		return chunkFileHeader{}, err
	}
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return chunkFileHeader{}, corruptOnEOF(err)
	}
	if n > maxChunkFileHeaderSize {
		return chunkFileHeader{}, fmt.Errorf("%w: a header of %d bytes", errCorruptChunkFile, n)
	}
	b := make([]byte, n+4)
	if _, err := io.ReadFull(r, b); err != nil {
		return chunkFileHeader{}, corruptOnEOF(err)
	}
	return checkAndDecodeChunkFileHeader(b[:n], b[n:])
}

// readChunkFile reads the chunk file at path, and returns its header and its
// chunk data.
func readChunkFile(path string) (chunkFileHeader, []byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return chunkFileHeader{}, nil, err
	}
	if len(b) < 5 {
		return chunkFileHeader{}, nil, fmt.Errorf("%w: a file of %d bytes", errCorruptChunkFile, len(b))
	}
	if err := checkChunkFilePreamble(b[:5]); err != nil {
		return chunkFileHeader{}, nil, err
	}
	b = b[5:]
	n, read := binary.Uvarint(b)
	if read <= 0 || n > uint64(len(b)-read) || len(b)-read-int(n) < 4 {
		return chunkFileHeader{}, nil, fmt.Errorf("%w: a truncated header", errCorruptChunkFile)
	}
	b = b[read:]
	h, err := checkAndDecodeChunkFileHeader(b[:n], b[n:n+4])
	if err != nil {
		return chunkFileHeader{}, nil, err
	}
	b = b[n+4:]
	if len(b) != h.dataSize+4 {
		return chunkFileHeader{}, nil, fmt.Errorf("%w: %d bytes of chunk data and checksum, want %d", errCorruptChunkFile, len(b), h.dataSize+4)
	}
	data := b[:h.dataSize]
	if crc32.Checksum(data, chunkFileCastagnoli) != binary.BigEndian.Uint32(b[h.dataSize:]) {
		return chunkFileHeader{}, nil, fmt.Errorf("%w: the chunk data's checksum doesn't match", errCorruptChunkFile)
	}
	return h, data, nil
}

func checkChunkFilePreamble(b []byte) error {
	if m := binary.BigEndian.Uint32(b); m != chunkFileMagic {
		return fmt.Errorf("%w: the magic number %x", errCorruptChunkFile, m)
	}
	if v := b[4]; v != chunkFileVersion {
		return fmt.Errorf("%w: the unknown version %d", errCorruptChunkFile, v)
	}
	return nil
}

func checkAndDecodeChunkFileHeader(hdr, crc []byte) (chunkFileHeader, error) {
	if crc32.Checksum(hdr, chunkFileCastagnoli) != binary.BigEndian.Uint32(crc) {
		return chunkFileHeader{}, fmt.Errorf("%w: the header's checksum doesn't match", errCorruptChunkFile)
	}
	return decodeChunkFileHeader(hdr)
}

// corruptOnEOF returns errCorruptChunkFile for a file that ends early, and
// err otherwise.
func corruptOnEOF(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", errCorruptChunkFile, err)
	}
	return err
}
