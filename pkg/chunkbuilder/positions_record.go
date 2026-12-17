package chunkbuilder

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
	"time"

	"github.com/golang/snappy"
)

// positionsRecordVersion is the version of the positions record format. A
// start ignores a record of another version, which costs duplicates, never
// data, since the commit is W - 1. Version 2 adds the consumer group; a start
// still reads version 1, whose records hold none.
const (
	positionsRecordVersion      = 2
	positionsRecordVersionGroup = 2
	positionsRecordVersionFirst = 1
)

// positionsRecordMagic starts every positions record.
var positionsRecordMagic = [4]byte{'L', 'C', 'B', 'P'}

// A positionsRecord is what a walk found, as the positions topic holds it: the
// low watermark W of the partition and the durable position of every stream
// whose position is after the start of the record at W. A start at W that
// skips each stream's entries before its position builds again every entry
// that is not durable.
type positionsRecord struct {
	// topic, topicID and partition name the partition, so a start never uses
	// a record of another topic, or of a topic that was recreated.
	topic     string
	topicID   [16]byte
	partition int32
	// run is the run of the chunk-builder that wrote the record, and group
	// its consumer group, so a start never uses the record of a deployment
	// that builds into another store, or "" for a record of version 1.
	run   string
	group string
	// low is W, and next N, the next offset to consume. lowTime is the time of
	// the record at W, or zero if every entry before next is durable.
	low     int64
	next    int64
	lowTime time.Time
	created time.Time
	// positions holds the durable positions, by stream key.
	positions map[uint64]position
}

// A positionEntry is a stream's durable position, with its key.
type positionEntry struct {
	key uint64
	pos position
}

// encode returns r as at most maxBytes, before compression, and the number of
// positions it dropped to fit. It drops the positions nearest W first: their
// streams build again from W instead, which costs the fewest duplicates. The
// format is a magic, the version, the header, the positions sorted by offset
// with their offsets as deltas, and a CRC32 of all of it, compressed with
// snappy.
func (r *positionsRecord) encode(maxBytes int) ([]byte, int, error) {
	return r.encodeVersion(maxBytes, positionsRecordVersion)
}

// encodeVersion is encode in format version, which tests use to write older
// versions.
func (r *positionsRecord) encodeVersion(maxBytes int, version uint64) ([]byte, int, error) {
	entries := make([]positionEntry, 0, len(r.positions))
	for key, p := range r.positions {
		if p.offset < r.low {
			// A walk keeps only positions after W, and a delta is never
			// negative.
			continue
		}
		entries = append(entries, positionEntry{key: key, pos: p})
	}
	slices.SortFunc(entries, func(a, b positionEntry) int {
		switch {
		case a.pos.before(b.pos):
			return -1
		case b.pos.before(a.pos):
			return 1
		case a.key < b.key:
			return -1
		case a.key > b.key:
			return 1
		}
		return 0
	})

	header := r.encodeHeader(version)
	// An entry takes at most this many bytes: two varints and the key.
	const maxEntryBytes = 2*binary.MaxVarintLen64 + 8
	dropped := 0
	if room := maxBytes - len(header) - binary.MaxVarintLen64 - crc32.Size; room < 0 {
		return nil, 0, fmt.Errorf("the positions record header takes %d bytes, more than the max of %d", len(header), maxBytes)
	} else if len(entries)*maxEntryBytes > room {
		// Encode them to know their sizes, then drop from the front.
		sizes := entrySizes(entries, r.low)
		total := 0
		for _, n := range sizes {
			total += n
		}
		// Dropping the first entries changes the delta of the next one by at
		// most a varint.
		for dropped < len(entries) && total+binary.MaxVarintLen64 > room {
			total -= sizes[dropped]
			dropped++
		}
		entries = entries[dropped:]
	}

	buf := append(header, binary.AppendUvarint(nil, uint64(len(entries)))...)
	prev := r.low
	for _, e := range entries {
		buf = binary.AppendUvarint(buf, uint64(e.pos.offset-prev))
		buf = binary.AppendUvarint(buf, uint64(e.pos.index))
		buf = binary.LittleEndian.AppendUint64(buf, e.key)
		prev = e.pos.offset
	}
	buf = binary.LittleEndian.AppendUint32(buf, crc32.ChecksumIEEE(buf))
	return snappy.Encode(nil, buf), dropped, nil
}

// entrySizes returns the encoded size of each entry, after low.
func entrySizes(entries []positionEntry, low int64) []int {
	sizes := make([]int, len(entries))
	var scratch [binary.MaxVarintLen64]byte
	prev := low
	for i, e := range entries {
		sizes[i] = binary.PutUvarint(scratch[:], uint64(e.pos.offset-prev)) + binary.PutUvarint(scratch[:], uint64(e.pos.index)) + 8
		prev = e.pos.offset
	}
	return sizes
}

func (r *positionsRecord) encodeHeader(version uint64) []byte {
	buf := append([]byte(nil), positionsRecordMagic[:]...)
	buf = binary.AppendUvarint(buf, version)
	buf = appendString(buf, r.topic)
	buf = append(buf, r.topicID[:]...)
	buf = binary.AppendVarint(buf, int64(r.partition))
	buf = appendString(buf, r.run)
	if version >= positionsRecordVersionGroup {
		buf = appendString(buf, r.group)
	}
	buf = binary.AppendVarint(buf, r.low)
	buf = binary.AppendVarint(buf, r.next)
	buf = binary.AppendVarint(buf, unixNanos(r.lowTime))
	buf = binary.AppendVarint(buf, unixNanos(r.created))
	return buf
}

func appendString(buf []byte, s string) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(s)))
	return append(buf, s...)
}

// unixNanos returns t in nanoseconds since the epoch, or 0 for the zero time.
func unixNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// fromUnixNanos inverts unixNanos.
func fromUnixNanos(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

// errPositionsRecordVersion means a positions record has another version.
var errPositionsRecordVersion = errors.New("the positions record has an unknown version")

// decodePositionsRecord decodes a record that encode wrote. It fails on a
// record that is corrupt or of another version, which a start then ignores.
func decodePositionsRecord(data []byte) (*positionsRecord, error) {
	buf, err := snappy.Decode(nil, data)
	if err != nil {
		return nil, fmt.Errorf("failed to decompress the positions record: %w", err)
	}
	if len(buf) < len(positionsRecordMagic)+crc32.Size || [4]byte(buf[:4]) != positionsRecordMagic {
		return nil, errors.New("the positions record has no magic")
	}
	body, sum := buf[:len(buf)-crc32.Size], binary.LittleEndian.Uint32(buf[len(buf)-crc32.Size:])
	if crc32.ChecksumIEEE(body) != sum {
		return nil, errors.New("the positions record fails its checksum")
	}
	d := decoder{buf: body[len(positionsRecordMagic):]}
	version := d.uvarint()
	if d.err == nil && (version < positionsRecordVersionFirst || version > positionsRecordVersion) {
		return nil, fmt.Errorf("%w: %d", errPositionsRecordVersion, version)
	}
	r := &positionsRecord{}
	r.topic = d.string()
	copy(r.topicID[:], d.bytes(len(r.topicID)))
	r.partition = int32(d.varint())
	r.run = d.string()
	if version >= positionsRecordVersionGroup {
		r.group = d.string()
	}
	r.low = d.varint()
	r.next = d.varint()
	r.lowTime = fromUnixNanos(d.varint())
	r.created = fromUnixNanos(d.varint())
	n := d.uvarint()
	if d.err == nil && n > uint64(len(d.buf)) {
		return nil, fmt.Errorf("the positions record holds %d positions in %d bytes", n, len(d.buf))
	}
	r.positions = make(map[uint64]position, n)
	prev := r.low
	for i := uint64(0); i < n && d.err == nil; i++ {
		offset := prev + int64(d.uvarint())
		index := int(d.uvarint())
		key := binary.LittleEndian.Uint64(d.bytes(8))
		// Keys are unique when encoded, so keep the lower as a walk does.
		addPosition(r.positions, key, position{offset: offset, index: index})
		prev = offset
	}
	if d.err != nil {
		return nil, fmt.Errorf("the positions record is truncated: %w", d.err)
	}
	if len(d.buf) != 0 {
		return nil, fmt.Errorf("the positions record has %d bytes after its positions", len(d.buf))
	}
	return r, nil
}

// A decoder reads the fields of a positions record. Its first error sticks,
// and then every read returns zero.
type decoder struct {
	buf []byte
	err error
}

var errTruncated = errors.New("unexpected end of the record")

func (d *decoder) uvarint() uint64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Uvarint(d.buf)
	if n <= 0 {
		d.err = errTruncated
		return 0
	}
	d.buf = d.buf[n:]
	return v
}

func (d *decoder) varint() int64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Varint(d.buf)
	if n <= 0 {
		d.err = errTruncated
		return 0
	}
	d.buf = d.buf[n:]
	return v
}

func (d *decoder) bytes(n int) []byte {
	if d.err != nil || n > len(d.buf) {
		d.err = errTruncated
		return make([]byte, n)
	}
	b := d.buf[:n]
	d.buf = d.buf[n:]
	return b
}

func (d *decoder) string() string {
	n := d.uvarint()
	if d.err == nil && n > uint64(len(d.buf)) {
		d.err = errTruncated
		return ""
	}
	return string(d.bytes(int(n)))
}
