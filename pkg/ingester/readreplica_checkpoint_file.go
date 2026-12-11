package ingester

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"time"

	"github.com/prometheus/prometheus/tsdb/encoding"
	"github.com/prometheus/prometheus/tsdb/fileutil"
)

// A read replica's checkpoint holds what its chunk files don't: the chunks in
// memory, and where each stream resumes. Its layout is:
//
//	magic (4 bytes) | version (1 byte) | records
//
// where each record is its length (uvarint), its kind (1 byte) and fields,
// and its CRC32. The records are one header, then each stream followed by
// its chunks, then one trailer, whose counts tell a whole checkpoint from a
// truncated one. A chunk has a record of its own, so no record grows with
// the number of chunks of a stream.
const (
	checkpointFileMagic   uint32 = 0x52524b31 // "RRK1"
	checkpointFileVersion byte   = 1

	checkpointRecordHeader  byte = 1
	checkpointRecordStream  byte = 2
	checkpointRecordChunk   byte = 3
	checkpointRecordTrailer byte = 4

	// maxCheckpointRecordSize bounds the record a reader accepts, so that a
	// corrupt length can't make it allocate without limit. The largest
	// records hold a chunk.
	maxCheckpointRecordSize = 1 << 30
)

// errCorruptCheckpoint is returned for a checkpoint that doesn't follow the
// format, whose checksums don't match, or that is truncated.
var errCorruptCheckpoint = errors.New("corrupt checkpoint")

// checkpointHeader starts a checkpoint.
type checkpointHeader struct {
	partition int32
	// nextOffset is the first offset of the partition whose record the
	// replica may not have applied when the checkpoint started. It applied
	// every record before it.
	nextOffset int64
	createdAt  time.Time
}

// checkpointStream is a stream of a checkpoint.
type checkpointStream struct {
	tenant, labels, policy string
	// next is the position after the last entry the stream applied when it
	// was checkpointed, see stream.next.
	next      position
	highestTs time.Time
	// chunks is the number of chunk records that follow the stream's record.
	chunks int
}

// checkpointChunk is a chunk in memory of a checkpointed stream.
type checkpointChunk struct {
	// data and head are the chunk as MemChunk.SerializeForCheckpointTo
	// writes it.
	data, head []byte

	start, end  position
	closed      bool
	cutAt       time.Time
	ingestedAt  time.Time
	lastUpdated time.Time
}

type checkpointTrailer struct {
	streams, chunks int
}

func putTime(e *encoding.Encbuf, t time.Time) {
	if t.IsZero() {
		e.PutVarint64(0)
		return
	}
	e.PutVarint64(t.UnixNano())
}

func getTime(d *encoding.Decbuf) time.Time {
	n := d.Varint64()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func putPosition(e *encoding.Encbuf, p position) {
	e.PutVarint64(p.offset)
	e.PutUvarint(p.index)
}

func getPosition(d *encoding.Decbuf) position {
	return position{offset: d.Varint64(), index: d.Uvarint()}
}

func (h *checkpointHeader) encode(e *encoding.Encbuf) {
	e.PutByte(checkpointRecordHeader)
	e.PutVarint64(int64(h.partition))
	e.PutVarint64(h.nextOffset)
	putTime(e, h.createdAt)
}

func (s *checkpointStream) encode(e *encoding.Encbuf) {
	e.PutByte(checkpointRecordStream)
	e.PutUvarintStr(s.tenant)
	e.PutUvarintStr(s.labels)
	e.PutUvarintStr(s.policy)
	putPosition(e, s.next)
	putTime(e, s.highestTs)
	e.PutUvarint(s.chunks)
}

func (c *checkpointChunk) encode(e *encoding.Encbuf) {
	e.PutByte(checkpointRecordChunk)
	putPosition(e, c.start)
	putPosition(e, c.end)
	var closed byte
	if c.closed {
		closed = 1
	}
	e.PutByte(closed)
	putTime(e, c.cutAt)
	putTime(e, c.ingestedAt)
	putTime(e, c.lastUpdated)
	e.PutUvarintBytes(c.data)
	e.PutUvarintBytes(c.head)
}

func (t *checkpointTrailer) encode(e *encoding.Encbuf) {
	e.PutByte(checkpointRecordTrailer)
	e.PutUvarint(t.streams)
	e.PutUvarint(t.chunks)
}

// A checkpointWriter writes a checkpoint under a temporary name, and renames
// it once it's whole and synced.
type checkpointWriter struct {
	path, tmp string
	f         *os.File
	w         *bufio.Writer
	size      int64
	crc       [4]byte
}

func createCheckpoint(path string) (*checkpointWriter, error) {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	w := &checkpointWriter{path: path, tmp: tmp, f: f, w: bufio.NewWriterSize(f, 1<<20)}
	var pre [5]byte
	binary.BigEndian.PutUint32(pre[:], checkpointFileMagic)
	pre[4] = checkpointFileVersion
	if err := w.write(pre[:]); err != nil {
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

// writeRecord writes the encoded record rec.
func (w *checkpointWriter) writeRecord(rec []byte) error {
	var l [binary.MaxVarintLen64]byte
	if err := w.write(l[:binary.PutUvarint(l[:], uint64(len(rec)))]); err != nil {
		return err
	}
	if err := w.write(rec); err != nil {
		return err
	}
	binary.BigEndian.PutUint32(w.crc[:], crc32.Checksum(rec, chunkFileCastagnoli))
	return w.write(w.crc[:])
}

// finish syncs the checkpoint and gives it its name.
func (w *checkpointWriter) finish() error {
	if err := w.w.Flush(); err != nil {
		w.abort()
		return err
	}
	if err := w.f.Sync(); err != nil {
		w.abort()
		return err
	}
	if err := w.f.Close(); err != nil {
		_ = os.Remove(w.tmp)
		return err
	}
	if err := fileutil.Rename(w.tmp, w.path); err != nil {
		_ = os.Remove(w.tmp)
		return err
	}
	return nil
}

func (w *checkpointWriter) abort() {
	_ = w.f.Close()
	_ = os.Remove(w.tmp)
}

// A checkpointReader reads the records of a checkpoint.
type checkpointReader struct {
	f *os.File
	r *bufio.Reader
	// reuse makes records share a buffer, which only a reader that drops
	// each record before the next one can afford.
	reuse bool
	buf   []byte
}

func openCheckpoint(path string, reuse bool) (*checkpointReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r := &checkpointReader{f: f, r: bufio.NewReaderSize(f, 1<<20), reuse: reuse}
	var pre [5]byte
	if _, err := io.ReadFull(r.r, pre[:]); err != nil {
		_ = f.Close()
		return nil, corruptCheckpointOnEOF(err)
	}
	if m := binary.BigEndian.Uint32(pre[:]); m != checkpointFileMagic {
		_ = f.Close()
		return nil, fmt.Errorf("%w: the magic number %x", errCorruptCheckpoint, m)
	}
	if v := pre[4]; v != checkpointFileVersion {
		_ = f.Close()
		return nil, fmt.Errorf("%w: the unknown version %d", errCorruptCheckpoint, v)
	}
	return r, nil
}

func (r *checkpointReader) close() error {
	return r.f.Close()
}

// next returns the kind of the next record and a decoder of its fields.
func (r *checkpointReader) next() (byte, encoding.Decbuf, error) {
	n, err := binary.ReadUvarint(r.r)
	if err != nil {
		return 0, encoding.Decbuf{}, corruptCheckpointOnEOF(err)
	}
	if n == 0 || n > maxCheckpointRecordSize {
		return 0, encoding.Decbuf{}, fmt.Errorf("%w: a record of %d bytes", errCorruptCheckpoint, n)
	}
	size := int(n) + 4
	buf := r.buf
	if !r.reuse || cap(buf) < size {
		buf = make([]byte, size)
	}
	buf = buf[:size]
	if r.reuse {
		r.buf = buf
	}
	if _, err := io.ReadFull(r.r, buf); err != nil {
		return 0, encoding.Decbuf{}, corruptCheckpointOnEOF(err)
	}
	rec := buf[:n]
	if crc32.Checksum(rec, chunkFileCastagnoli) != binary.BigEndian.Uint32(buf[n:]) {
		return 0, encoding.Decbuf{}, fmt.Errorf("%w: a record's checksum doesn't match", errCorruptCheckpoint)
	}
	return rec[0], encoding.Decbuf{B: rec[1:]}, nil
}

func decodeCheckpointHeader(d *encoding.Decbuf) (checkpointHeader, error) {
	h := checkpointHeader{
		partition:  int32(d.Varint64()),
		nextOffset: d.Varint64(),
		createdAt:  getTime(d),
	}
	return h, checkDecoded(d, "header")
}

func decodeCheckpointStream(d *encoding.Decbuf) (checkpointStream, error) {
	s := checkpointStream{
		tenant:    d.UvarintStr(),
		labels:    d.UvarintStr(),
		policy:    d.UvarintStr(),
		next:      getPosition(d),
		highestTs: getTime(d),
		chunks:    d.Uvarint(),
	}
	return s, checkDecoded(d, "stream")
}

// decodeCheckpointChunk decodes a chunk record. The chunk's data and head
// share the record's buffer.
func decodeCheckpointChunk(d *encoding.Decbuf) (checkpointChunk, error) {
	c := checkpointChunk{
		start:       getPosition(d),
		end:         getPosition(d),
		closed:      d.Byte() == 1,
		cutAt:       getTime(d),
		ingestedAt:  getTime(d),
		lastUpdated: getTime(d),
		data:        d.UvarintBytes(),
		head:        d.UvarintBytes(),
	}
	return c, checkDecoded(d, "chunk")
}

func decodeCheckpointTrailer(d *encoding.Decbuf) (checkpointTrailer, error) {
	t := checkpointTrailer{streams: d.Uvarint(), chunks: d.Uvarint()}
	return t, checkDecoded(d, "trailer")
}

func checkDecoded(d *encoding.Decbuf, what string) error {
	if err := d.Err(); err != nil {
		return fmt.Errorf("%w: decoding a %s record: %w", errCorruptCheckpoint, what, err)
	}
	if d.Len() != 0 {
		return fmt.Errorf("%w: %d bytes after a %s record", errCorruptCheckpoint, d.Len(), what)
	}
	return nil
}

// readCheckpoint reads the checkpoint at path, and calls fn for each stream
// with its chunks, unless fn is nil. It returns the checkpoint's header once
// it has read the whole checkpoint, and errCorruptCheckpoint if the
// checkpoint isn't whole and valid, in which case fn may have been called
// for some streams. The chunks fn gets own their data.
func readCheckpoint(path string, fn func(checkpointStream, []checkpointChunk) error) (checkpointHeader, error) {
	r, err := openCheckpoint(path, fn == nil)
	if err != nil {
		return checkpointHeader{}, err
	}
	defer r.close()

	kind, d, err := r.next()
	if err != nil {
		return checkpointHeader{}, err
	}
	if kind != checkpointRecordHeader {
		return checkpointHeader{}, fmt.Errorf("%w: it starts with a record of kind %d", errCorruptCheckpoint, kind)
	}
	h, err := decodeCheckpointHeader(&d)
	if err != nil {
		return checkpointHeader{}, err
	}

	var streams, chunks int
	var chks []checkpointChunk
	for {
		kind, d, err := r.next()
		if err != nil {
			return checkpointHeader{}, err
		}
		switch kind {
		case checkpointRecordStream:
			s, err := decodeCheckpointStream(&d)
			if err != nil {
				return checkpointHeader{}, err
			}
			chks = chks[:0]
			for range s.chunks {
				kind, d, err := r.next()
				if err != nil {
					return checkpointHeader{}, err
				}
				if kind != checkpointRecordChunk {
					return checkpointHeader{}, fmt.Errorf("%w: a stream with %d chunks is followed by a record of kind %d", errCorruptCheckpoint, s.chunks, kind)
				}
				c, err := decodeCheckpointChunk(&d)
				if err != nil {
					return checkpointHeader{}, err
				}
				chks = append(chks, c)
			}
			streams++
			chunks += len(chks)
			if fn != nil {
				if err := fn(s, chks); err != nil {
					return checkpointHeader{}, err
				}
			}
		case checkpointRecordTrailer:
			t, err := decodeCheckpointTrailer(&d)
			if err != nil {
				return checkpointHeader{}, err
			}
			if t.streams != streams || t.chunks != chunks {
				return checkpointHeader{}, fmt.Errorf("%w: it holds %d streams and %d chunks, its trailer says %d and %d", errCorruptCheckpoint, streams, chunks, t.streams, t.chunks)
			}
			if _, err := r.r.ReadByte(); !errors.Is(err, io.EOF) {
				return checkpointHeader{}, fmt.Errorf("%w: data after the trailer", errCorruptCheckpoint)
			}
			return h, nil
		default:
			return checkpointHeader{}, fmt.Errorf("%w: a record of kind %d", errCorruptCheckpoint, kind)
		}
	}
}

// corruptCheckpointOnEOF returns errCorruptCheckpoint for a checkpoint that
// ends early, and err otherwise.
func corruptCheckpointOnEOF(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", errCorruptCheckpoint, err)
	}
	return err
}

// A checkpointStreamEncoder encodes the records of a stream while the stream
// is locked, so that they can be written once it isn't.
type checkpointStreamEncoder struct {
	e          encoding.Encbuf
	ends       []int
	data, head bytes.Buffer
}

func (c *checkpointStreamEncoder) reset() {
	c.e.Reset()
	c.ends = c.ends[:0]
}

func (c *checkpointStreamEncoder) endRecord() {
	c.ends = append(c.ends, c.e.Len())
}

// writeTo writes the encoded records to w.
func (c *checkpointStreamEncoder) writeTo(w *checkpointWriter) error {
	b := c.e.Get()
	start := 0
	for _, end := range c.ends {
		if err := w.writeRecord(b[start:end]); err != nil {
			return err
		}
		start = end
	}
	return nil
}
