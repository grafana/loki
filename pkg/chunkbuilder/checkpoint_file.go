package chunkbuilder

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/prometheus/prometheus/tsdb/fileutil"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"

	"github.com/grafana/loki/pkg/push"
)

// checkpointVersion is the version of the checkpoint file format that a
// chunk-builder writes. Version 2 writes the cut blocks of each chunk apart,
// so it can reference those that the block store holds; a start still reads
// version 1, whose chunks hold their blocks. A start ignores a checkpoint of
// another version, which costs a replay from the low watermark, never data.
const (
	checkpointVersion       = 2
	checkpointVersionBlocks = 2
	checkpointVersionFirst  = 1
)

// checkpointMagic starts every checkpoint file.
var checkpointMagic = [4]byte{'L', 'C', 'B', 'K'}

const (
	checkpointFilePrefix = "checkpoint-"
	checkpointTmpSuffix  = ".tmp"
	// maxCheckpointRecordBytes bounds the record a reader allocates for, so a
	// corrupt length never allocates more. A chunk record holds one chunk, far
	// below it.
	maxCheckpointRecordBytes = 1 << 30
)

// The kinds of checkpoint records. A checkpoint is a header, then each stream
// followed by its chunks and its pending refs, then the retired positions and
// the carried skips, then a trailer.
const (
	checkpointHeaderKind byte = iota + 1
	checkpointStreamKind
	checkpointChunkKind
	checkpointPendingKind
	checkpointRetiredKind
	checkpointSkipKind
	checkpointTrailerKind
)

// errCorruptCheckpoint means a checkpoint file is truncated, fails a checksum,
// or does not follow the format. A start ignores it.
var errCorruptCheckpoint = errors.New("the checkpoint is corrupt")

// checkpointSettings are the settings that shape chunks. A checkpoint taken
// with other settings would build other chunks than the ones that its streams
// would have built, so a start ignores it.
type checkpointSettings struct {
	blockSize   int
	targetSize  int
	maxChunkAge time.Duration
	codec       string
	// schema is a hash of the schema periods: their starts and schemas decide
	// the chunk format and the index tables of every chunk.
	schema uint64
}

// newCheckpointSettings returns the settings of cfg and schemaCfg that shape
// chunks.
func newCheckpointSettings(cfg Config, schemaCfg config.SchemaConfig) checkpointSettings {
	h := xxhash.New()
	for _, p := range schemaCfg.Configs {
		_, _ = fmt.Fprintf(h, "%d|%s|%s|%s|%d;", p.From.Unix(), p.Schema, p.ObjectType, p.IndexTables.PathPrefix, int64(p.IndexTables.Period))
	}
	return checkpointSettings{
		blockSize:   cfg.BlockSize,
		targetSize:  cfg.TargetChunkSize,
		maxChunkAge: cfg.MaxChunkAge,
		codec:       cfg.ChunkEncoding,
		schema:      h.Sum64(),
	}
}

// A checkpointHeader names the partition and the run of a checkpoint, and the
// offset it covers.
type checkpointHeader struct {
	topic     string
	topicID   [16]byte
	partition int32
	run       string
	// next is C, the next offset to consume when the checkpoint started: the
	// builder applied every record before it.
	next     int64
	created  time.Time
	settings checkpointSettings
}

// A checkpointStream is a stream as a checkpoint holds it: what decides what
// its next entry does, its chunks in memory and its pending refs.
type checkpointStream struct {
	tenant string
	labels string
	// fp is the stream's fingerprint after the mapper.
	fp uint64
	// next is the position after the last entry of the stream, and durable
	// its durable position when the checkpoint read it.
	next    position
	durable position
	last    lastEntry
	chunks  []checkpointChunk
	pending []pendingRef
}

// A checkpointChunk is a chunk in memory, open or finalized, with its data in
// the form of chunkenc.MemChunk's checkpoint.
type checkpointChunk struct {
	period                                   int64
	format                                   byte
	from, through, newestRecord, startRecord time.Time
	start                                    position
	closed                                   bool
	reason                                   string
	// data is the chunk's checkpoint form, without its cut blocks from
	// version 2, which blocks holds in order, and head the head's.
	data, head []byte
	blocks     []checkpointBlock
}

// A checkpointBlock is a cut block of a checkpoint's chunk: the ref of the
// block store's copy, or its bytes if it is on the heap, and its metadata.
type checkpointBlock struct {
	ref              chunkenc.BlockRef
	n                int
	data             []byte
	numEntries       int
	minT, maxT       int64
	uncompressedSize int
}

// A checkpointTrailer counts the records of a checkpoint, so a reader can
// tell that it read all of them.
type checkpointTrailer struct {
	streams, chunks, pending, retired, skips int
}

func checkpointName(seq uint64) string {
	return fmt.Sprintf("%s%020d", checkpointFilePrefix, seq)
}

// A checkpointWriter writes a checkpoint file. Nothing is visible under the
// checkpoint's name until finish renames it from its temporary file.
type checkpointWriter struct {
	path, tmp string
	f         *os.File
	w         *bufio.Writer
	size      int64
	trailer   checkpointTrailer
	stats     checkpointStats
	buf       []byte
	// version is the format version that the writer writes.
	version uint64
	// form, head, blocks and ends are the buffers of the chunk records,
	// which it reuses: the chunk's form and head, its blocks, and where each
	// part of the record's fields ends in buf (see chunk).
	form, head bytes.Buffer
	blocks     []checkpointBlock
	ends       []int
}

// checkpointStats split what a checkpoint's chunks hold: the bytes of their
// data, which are mostly compressed blocks, and of their heads, which are raw
// entries, and the number of head entries.
type checkpointStats struct {
	dataBytes, headBytes, headEntries int64
}

// add counts c.
func (s *checkpointStats) add(c *checkpointChunk) {
	s.dataBytes += int64(len(c.data))
	for _, b := range c.blocks {
		s.dataBytes += int64(b.n)
	}
	s.headBytes += int64(len(c.head))
	// The checkpoint form of a head is its format byte, then its number of
	// entries.
	if len(c.head) > 1 {
		if n, k := binary.Uvarint(c.head[1:]); k > 0 {
			s.headEntries += int64(n)
		}
	}
}

// createCheckpoint creates the temporary file of checkpoint seq in dir, and
// writes h.
func createCheckpoint(dir string, seq uint64, h checkpointHeader) (*checkpointWriter, error) {
	return createCheckpointVersion(dir, seq, h, checkpointVersion)
}

// createCheckpointVersion is createCheckpoint in format version, which tests
// use to write older versions.
func createCheckpointVersion(dir string, seq uint64, h checkpointHeader, version uint64) (*checkpointWriter, error) {
	path := filepath.Join(dir, checkpointName(seq))
	tmp := path + checkpointTmpSuffix
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, err
	}
	w := &checkpointWriter{path: path, tmp: tmp, f: f, w: bufio.NewWriterSize(f, 1<<20), version: version}
	head := append([]byte(nil), checkpointMagic[:]...)
	head = binary.AppendUvarint(head, version)
	if err := w.write(head); err != nil {
		w.abort()
		return nil, err
	}
	if err := w.record(encodeCheckpointHeader(w.buf[:0], h)); err != nil {
		w.abort()
		return nil, err
	}
	return w, nil
}

func (w *checkpointWriter) write(b []byte) error {
	n, err := w.w.Write(b)
	w.size += int64(n)
	return err
}

// record writes one record: its length, the record, and its CRC32.
func (w *checkpointWriter) record(rec []byte) error {
	w.buf = rec[:0]
	var lenBuf [binary.MaxVarintLen64]byte
	if err := w.write(lenBuf[:binary.PutUvarint(lenBuf[:], uint64(len(rec)))]); err != nil {
		return err
	}
	if err := w.write(rec); err != nil {
		return err
	}
	var sum [crc32.Size]byte
	binary.LittleEndian.PutUint32(sum[:], crc32.ChecksumIEEE(rec))
	return w.write(sum[:])
}

// stream writes the record of s, whose chunks and pending refs the caller
// writes next, as many as it says, with chunk and pending.
func (w *checkpointWriter) stream(s *checkpointStream, chunks, pending int) error {
	w.trailer.streams++
	return w.record(encodeCheckpointStream(w.buf[:0], s, chunks, pending))
}

// pending writes the pending ref p of the stream written last.
func (w *checkpointWriter) pending(p *pendingRef) error {
	w.trailer.pending++
	return w.record(encodeCheckpointPending(w.buf[:0], p))
}

// chunk writes c, a chunk of the stream written last. From version 2, it
// writes the record in parts, so its form, its head and its blocks go to the
// file from where they are, without being copied into one record first: the
// blocks may be in the block store's mappings. The record is the same as
// encodeCheckpointChunk's.
func (w *checkpointWriter) chunk(c *checkpointChunk) error {
	w.trailer.chunks++
	w.stats.add(c)
	if w.version < checkpointVersionBlocks {
		return w.record(encodeCheckpointChunk(w.buf[:0], c, w.version))
	}
	// The fields between the parts that are written from where they are:
	// before the form, before the head, then before each block.
	buf := appendCheckpointChunkFields(w.buf[:0], c)
	buf = binary.AppendUvarint(buf, uint64(len(c.data)))
	ends := append(w.ends[:0], len(buf))
	buf = binary.AppendUvarint(buf, uint64(len(c.head)))
	ends = append(ends, len(buf))
	buf = binary.AppendUvarint(buf, uint64(len(c.blocks)))
	size := len(c.data) + len(c.head)
	for i := range c.blocks {
		if i > 0 {
			ends = append(ends, len(buf))
		}
		buf = appendCheckpointBlockFields(buf, &c.blocks[i])
		if c.blocks[i].ref == 0 {
			size += len(c.blocks[i].data)
		}
	}
	ends = append(ends, len(buf))
	w.buf, w.ends = buf, ends
	size += len(buf)

	var lenBuf [binary.MaxVarintLen64]byte
	if err := w.write(lenBuf[:binary.PutUvarint(lenBuf[:], uint64(size))]); err != nil {
		return err
	}
	var sum uint32
	part := func(b []byte) error {
		sum = crc32.Update(sum, crc32.IEEETable, b)
		return w.write(b)
	}
	from := 0
	for i, end := range ends {
		if err := part(buf[from:end]); err != nil {
			return err
		}
		from = end
		var after []byte
		switch {
		case i == 0:
			after = c.data
		case i == 1:
			after = c.head
		case i-2 < len(c.blocks) && c.blocks[i-2].ref == 0:
			after = c.blocks[i-2].data
		}
		if err := part(after); err != nil {
			return err
		}
	}
	var crc [crc32.Size]byte
	binary.LittleEndian.PutUint32(crc[:], sum)
	return w.write(crc[:])
}

// retired writes the retired position p of the stream with key.
func (w *checkpointWriter) retired(key uint64, p position) error {
	w.trailer.retired++
	return w.record(encodeCheckpointPosition(w.buf[:0], checkpointRetiredKind, key, p))
}

// skip writes the carried skip p of the stream with key.
func (w *checkpointWriter) skip(key uint64, p position) error {
	w.trailer.skips++
	return w.record(encodeCheckpointPosition(w.buf[:0], checkpointSkipKind, key, p))
}

// finish writes the trailer, syncs the file, and renames it to its name. It
// returns the size of the checkpoint.
func (w *checkpointWriter) finish() (int64, error) {
	if err := w.record(encodeCheckpointTrailer(w.buf[:0], w.trailer)); err != nil {
		w.abort()
		return 0, err
	}
	if err := w.w.Flush(); err != nil {
		w.abort()
		return 0, err
	}
	if err := w.f.Sync(); err != nil {
		w.abort()
		return 0, err
	}
	if err := w.f.Close(); err != nil {
		_ = os.Remove(w.tmp)
		return 0, err
	}
	// Rename syncs the directory too, so the name survives a crash.
	if err := fileutil.Rename(w.tmp, w.path); err != nil {
		_ = os.Remove(w.tmp)
		return 0, err
	}
	return w.size, nil
}

// abort drops the temporary file.
func (w *checkpointWriter) abort() {
	_ = w.f.Close()
	_ = os.Remove(w.tmp)
}

func encodeCheckpointHeader(buf []byte, h checkpointHeader) []byte {
	buf = append(buf, checkpointHeaderKind)
	buf = appendString(buf, h.topic)
	buf = append(buf, h.topicID[:]...)
	buf = binary.AppendVarint(buf, int64(h.partition))
	buf = appendString(buf, h.run)
	buf = binary.AppendVarint(buf, h.next)
	buf = binary.AppendVarint(buf, unixNanos(h.created))
	buf = binary.AppendVarint(buf, int64(h.settings.blockSize))
	buf = binary.AppendVarint(buf, int64(h.settings.targetSize))
	buf = binary.AppendVarint(buf, int64(h.settings.maxChunkAge))
	buf = appendString(buf, h.settings.codec)
	return binary.LittleEndian.AppendUint64(buf, h.settings.schema)
}

func appendPosition(buf []byte, p position) []byte {
	buf = binary.AppendVarint(buf, p.offset)
	return binary.AppendVarint(buf, int64(p.index))
}

func encodeCheckpointStream(buf []byte, s *checkpointStream, chunks, pending int) []byte {
	buf = append(buf, checkpointStreamKind)
	buf = appendString(buf, s.tenant)
	buf = appendString(buf, s.labels)
	buf = binary.LittleEndian.AppendUint64(buf, s.fp)
	buf = appendPosition(buf, s.next)
	buf = appendPosition(buf, s.durable)
	buf = binary.AppendVarint(buf, unixNanos(s.last.ts))
	buf = appendString(buf, s.last.line)
	buf = binary.AppendUvarint(buf, uint64(len(s.last.metadata)))
	for _, l := range s.last.metadata {
		buf = appendString(buf, l.Name)
		buf = appendString(buf, l.Value)
	}
	buf = binary.AppendUvarint(buf, uint64(chunks))
	return binary.AppendUvarint(buf, uint64(pending))
}

// encodeCheckpointChunk returns the record of c in format version, which
// checkpointWriter.chunk writes in parts from version 2.
func encodeCheckpointChunk(buf []byte, c *checkpointChunk, version uint64) []byte {
	buf = appendCheckpointChunkFields(buf, c)
	buf = binary.AppendUvarint(buf, uint64(len(c.data)))
	buf = append(buf, c.data...)
	buf = binary.AppendUvarint(buf, uint64(len(c.head)))
	buf = append(buf, c.head...)
	if version < checkpointVersionBlocks {
		return buf
	}
	buf = binary.AppendUvarint(buf, uint64(len(c.blocks)))
	for i := range c.blocks {
		buf = appendCheckpointBlockFields(buf, &c.blocks[i])
		if c.blocks[i].ref == 0 {
			buf = append(buf, c.blocks[i].data...)
		}
	}
	return buf
}

// appendCheckpointChunkFields appends the fields of a chunk record before its
// form.
func appendCheckpointChunkFields(buf []byte, c *checkpointChunk) []byte {
	buf = append(buf, checkpointChunkKind)
	buf = binary.AppendVarint(buf, c.period)
	buf = append(buf, c.format)
	buf = binary.AppendVarint(buf, unixNanos(c.from))
	buf = binary.AppendVarint(buf, unixNanos(c.through))
	buf = binary.AppendVarint(buf, unixNanos(c.newestRecord))
	buf = binary.AppendVarint(buf, unixNanos(c.startRecord))
	buf = appendPosition(buf, c.start)
	closed := byte(0)
	if c.closed {
		closed = 1
	}
	buf = append(buf, closed)
	return appendString(buf, c.reason)
}

// appendCheckpointBlockFields appends the fields of a block of a chunk record
// before its bytes.
func appendCheckpointBlockFields(buf []byte, b *checkpointBlock) []byte {
	buf = binary.AppendUvarint(buf, uint64(b.ref))
	buf = binary.AppendUvarint(buf, uint64(b.n))
	buf = binary.AppendUvarint(buf, uint64(b.numEntries))
	buf = binary.AppendVarint(buf, b.minT)
	buf = binary.AppendVarint(buf, b.maxT)
	return binary.AppendUvarint(buf, uint64(b.uncompressedSize))
}

func encodeCheckpointPending(buf []byte, p *pendingRef) []byte {
	buf = append(buf, checkpointPendingKind)
	buf = appendPosition(buf, p.start)
	buf = binary.AppendVarint(buf, unixNanos(p.startRecord))
	buf = binary.LittleEndian.AppendUint32(buf, p.meta.Checksum)
	buf = binary.AppendVarint(buf, p.meta.MinTime)
	buf = binary.AppendVarint(buf, p.meta.MaxTime)
	buf = binary.AppendVarint(buf, p.meta.IngestedAt)
	buf = binary.AppendUvarint(buf, uint64(p.meta.KB))
	return binary.AppendUvarint(buf, uint64(p.meta.Entries))
}

func encodeCheckpointPosition(buf []byte, kind byte, key uint64, p position) []byte {
	buf = append(buf, kind)
	buf = binary.LittleEndian.AppendUint64(buf, key)
	return appendPosition(buf, p)
}

func encodeCheckpointTrailer(buf []byte, t checkpointTrailer) []byte {
	buf = append(buf, checkpointTrailerKind)
	for _, n := range []int{t.streams, t.chunks, t.pending, t.retired, t.skips} {
		buf = binary.AppendUvarint(buf, uint64(n))
	}
	return buf
}

// A checkpointVisitor receives what a checkpoint holds, in its order. Nil
// funcs skip their records, so a visitor with none only checks the file. An
// error from header or stream ends the read with that error.
type checkpointVisitor struct {
	header  func(checkpointHeader) error
	stream  func(checkpointStream) error
	retired func(key uint64, p position)
	skip    func(key uint64, p position)
}

// readCheckpoint reads the checkpoint at path and passes its records to v. It
// fails with errCorruptCheckpoint on a file that is truncated, fails a
// checksum or does not follow the format, after v may have seen some of it,
// so a caller acts on what v saw only once the read succeeded.
func readCheckpoint(path string, v checkpointVisitor) (checkpointHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return checkpointHeader{}, err
	}
	defer f.Close()
	r := &checkpointReader{r: bufio.NewReaderSize(f, 1<<20)}

	var magic [4]byte
	if _, err := io.ReadFull(r.r, magic[:]); err != nil || magic != checkpointMagic {
		return checkpointHeader{}, fmt.Errorf("%w: no magic", errCorruptCheckpoint)
	}
	version, err := binary.ReadUvarint(r.r)
	switch {
	case err != nil:
		return checkpointHeader{}, fmt.Errorf("%w: no version", errCorruptCheckpoint)
	case version < checkpointVersionFirst || version > checkpointVersion:
		return checkpointHeader{}, fmt.Errorf("%w: version %d", errCorruptCheckpoint, version)
	}
	r.version = version

	d, kind, err := r.next()
	if err != nil {
		return checkpointHeader{}, err
	}
	if kind != checkpointHeaderKind {
		return checkpointHeader{}, fmt.Errorf("%w: starts with a record of kind %d", errCorruptCheckpoint, kind)
	}
	h := decodeCheckpointHeader(d)
	if d.err != nil || len(d.buf) != 0 {
		return checkpointHeader{}, fmt.Errorf("%w: a bad header", errCorruptCheckpoint)
	}
	if v.header != nil {
		if err := v.header(h); err != nil {
			return checkpointHeader{}, err
		}
	}

	var got checkpointTrailer
	for {
		d, kind, err := r.next()
		if err != nil {
			return checkpointHeader{}, err
		}
		switch kind {
		case checkpointStreamKind:
			s, chunks, pending := decodeCheckpointStream(d)
			if d.err != nil || len(d.buf) != 0 {
				return checkpointHeader{}, fmt.Errorf("%w: a bad stream", errCorruptCheckpoint)
			}
			if err := r.streamRecords(&s, chunks, pending); err != nil {
				return checkpointHeader{}, err
			}
			got.streams++
			got.chunks += len(s.chunks)
			got.pending += len(s.pending)
			if v.stream != nil {
				if err := v.stream(s); err != nil {
					return checkpointHeader{}, err
				}
			}
		case checkpointRetiredKind, checkpointSkipKind:
			key := binary.LittleEndian.Uint64(d.bytes(8))
			p := d.position()
			if d.err != nil || len(d.buf) != 0 {
				return checkpointHeader{}, fmt.Errorf("%w: a bad position", errCorruptCheckpoint)
			}
			if kind == checkpointRetiredKind {
				got.retired++
				if v.retired != nil {
					v.retired(key, p)
				}
			} else {
				got.skips++
				if v.skip != nil {
					v.skip(key, p)
				}
			}
		case checkpointTrailerKind:
			var want checkpointTrailer
			for _, n := range []*int{&want.streams, &want.chunks, &want.pending, &want.retired, &want.skips} {
				*n = int(d.uvarint())
			}
			if d.err != nil || len(d.buf) != 0 {
				return checkpointHeader{}, fmt.Errorf("%w: a bad trailer", errCorruptCheckpoint)
			}
			if want != got {
				return checkpointHeader{}, fmt.Errorf("%w: the trailer counts %+v, the file holds %+v", errCorruptCheckpoint, want, got)
			}
			if _, err := r.r.ReadByte(); !errors.Is(err, io.EOF) {
				return checkpointHeader{}, fmt.Errorf("%w: bytes after the trailer", errCorruptCheckpoint)
			}
			return h, nil
		default:
			return checkpointHeader{}, fmt.Errorf("%w: a record of kind %d out of place", errCorruptCheckpoint, kind)
		}
	}
}

// A checkpointReader reads the records of a checkpoint file.
type checkpointReader struct {
	r *bufio.Reader
	// version is the format version of the file.
	version uint64
}

// next reads the next record and checks its CRC32. It returns a decoder of
// the record after its kind.
func (r *checkpointReader) next() (*decoder, byte, error) {
	n, err := binary.ReadUvarint(r.r)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: truncated: %w", errCorruptCheckpoint, err)
	}
	if n == 0 || n > maxCheckpointRecordBytes {
		return nil, 0, fmt.Errorf("%w: a record of %d bytes", errCorruptCheckpoint, n)
	}
	rec := make([]byte, n+crc32.Size)
	if _, err := io.ReadFull(r.r, rec); err != nil {
		return nil, 0, fmt.Errorf("%w: truncated: %w", errCorruptCheckpoint, err)
	}
	body, sum := rec[:n], binary.LittleEndian.Uint32(rec[n:])
	if crc32.ChecksumIEEE(body) != sum {
		return nil, 0, fmt.Errorf("%w: a record fails its checksum", errCorruptCheckpoint)
	}
	return &decoder{buf: body[1:]}, body[0], nil
}

// streamRecords reads the chunks and pending refs that follow a stream.
func (r *checkpointReader) streamRecords(s *checkpointStream, chunks, pending uint64) error {
	for range chunks {
		d, kind, err := r.next()
		if err != nil {
			return err
		}
		if kind != checkpointChunkKind {
			return fmt.Errorf("%w: a stream misses its chunks", errCorruptCheckpoint)
		}
		c := decodeCheckpointChunk(d, r.version)
		if d.err != nil || len(d.buf) != 0 {
			return fmt.Errorf("%w: a bad chunk", errCorruptCheckpoint)
		}
		s.chunks = append(s.chunks, c)
	}
	for range pending {
		d, kind, err := r.next()
		if err != nil {
			return err
		}
		if kind != checkpointPendingKind {
			return fmt.Errorf("%w: a stream misses its pending refs", errCorruptCheckpoint)
		}
		p := decodeCheckpointPending(d)
		if d.err != nil || len(d.buf) != 0 {
			return fmt.Errorf("%w: a bad pending ref", errCorruptCheckpoint)
		}
		s.pending = append(s.pending, p)
	}
	return nil
}

func decodeCheckpointHeader(d *decoder) checkpointHeader {
	var h checkpointHeader
	h.topic = d.string()
	copy(h.topicID[:], d.bytes(len(h.topicID)))
	h.partition = int32(d.varint())
	h.run = d.string()
	h.next = d.varint()
	h.created = fromUnixNanos(d.varint())
	h.settings.blockSize = int(d.varint())
	h.settings.targetSize = int(d.varint())
	h.settings.maxChunkAge = time.Duration(d.varint())
	h.settings.codec = d.string()
	h.settings.schema = binary.LittleEndian.Uint64(d.bytes(8))
	return h
}

func (d *decoder) position() position {
	offset := d.varint()
	return position{offset: offset, index: int(d.varint())}
}

func decodeCheckpointStream(d *decoder) (s checkpointStream, chunks, pending uint64) {
	s.tenant = d.string()
	s.labels = d.string()
	s.fp = binary.LittleEndian.Uint64(d.bytes(8))
	s.next = d.position()
	s.durable = d.position()
	s.last.ts = fromUnixNanos(d.varint())
	s.last.line = d.string()
	n := d.uvarint()
	if d.err == nil && n > uint64(len(d.buf)) {
		d.err = errTruncated
		return s, 0, 0
	}
	for range n {
		name := d.string()
		s.last.metadata = append(s.last.metadata, push.LabelAdapter{Name: name, Value: d.string()})
	}
	chunks, pending = d.uvarint(), d.uvarint()
	if d.err == nil && (chunks > maxCheckpointRecordBytes || pending > maxCheckpointRecordBytes) {
		d.err = errTruncated
	}
	return s, chunks, pending
}

func decodeCheckpointChunk(d *decoder, version uint64) checkpointChunk {
	var c checkpointChunk
	c.period = d.varint()
	c.format = d.bytes(1)[0]
	c.from = fromUnixNanos(d.varint())
	c.through = fromUnixNanos(d.varint())
	c.newestRecord = fromUnixNanos(d.varint())
	c.startRecord = fromUnixNanos(d.varint())
	c.start = d.position()
	c.closed = d.bytes(1)[0] == 1
	c.reason = d.string()
	c.data = d.blob()
	c.head = d.blob()
	if version < checkpointVersionBlocks {
		return c
	}
	n := d.uvarint()
	if n > uint64(len(d.buf)) {
		d.err = errTruncated
		return c
	}
	if n > 0 {
		c.blocks = make([]checkpointBlock, 0, n)
	}
	for range n {
		var b checkpointBlock
		b.ref = chunkenc.BlockRef(d.uvarint())
		size := d.uvarint()
		b.numEntries = int(d.uvarint())
		b.minT = d.varint()
		b.maxT = d.varint()
		b.uncompressedSize = int(d.uvarint())
		if d.err != nil || size > math.MaxInt32 || (b.ref == 0 && size > uint64(len(d.buf))) {
			d.err = errTruncated
			return c
		}
		b.n = int(size)
		if b.ref == 0 {
			b.data = d.bytes(b.n)
		}
		c.blocks = append(c.blocks, b)
	}
	return c
}

// blob reads a length and that many bytes, or nil for none.
func (d *decoder) blob() []byte {
	n := d.uvarint()
	if n == 0 {
		return nil
	}
	return d.bytes(int(min(n, uint64(len(d.buf)+1))))
}

func decodeCheckpointPending(d *decoder) pendingRef {
	var p pendingRef
	p.start = d.position()
	p.startRecord = fromUnixNanos(d.varint())
	p.meta = index.ChunkMeta{Checksum: binary.LittleEndian.Uint32(d.bytes(4))}
	p.meta.MinTime = d.varint()
	p.meta.MaxTime = d.varint()
	p.meta.IngestedAt = d.varint()
	p.meta.KB = uint32(d.uvarint())
	p.meta.Entries = uint32(d.uvarint())
	return p
}

// checkpointFiles returns the sequence numbers of the checkpoints in dir,
// newest first. It removes the temporary files of checkpoints that a crash
// left unfinished.
func checkpointFiles(dir string) ([]uint64, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var seqs []uint64
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, checkpointFilePrefix) {
			continue
		}
		if strings.HasSuffix(name, checkpointTmpSuffix) {
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		seq, err := strconv.ParseUint(strings.TrimPrefix(name, checkpointFilePrefix), 10, 64)
		if err != nil {
			continue
		}
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	slices.Reverse(seqs)
	return seqs, nil
}

// removeCheckpoints removes the checkpoints in dir but the newest keep, and
// the checkpoint also, unless it is 0.
func removeCheckpoints(dir string, keep int, also uint64) error {
	seqs, err := checkpointFiles(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, seq := range seqs[min(keep, len(seqs)):] {
		if seq == also {
			continue
		}
		if err := os.Remove(filepath.Join(dir, checkpointName(seq))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
