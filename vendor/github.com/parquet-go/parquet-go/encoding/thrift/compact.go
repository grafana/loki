package thrift

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"

	"github.com/parquet-go/bitpack/unsafecast"
)

// CompactProtocol is a Protocol implementation for the compact thrift protocol.
//
// https://github.com/apache/thrift/blob/master/doc/specs/thrift-compact-protocol.md#integer-encoding
type CompactProtocol struct{}

func (p *CompactProtocol) NewReaderFromBytes(b []byte) BytesReader {
	return &compactBytesReader{protocol: p, data: b}
}

func (p *CompactProtocol) NewReader(r io.Reader) Reader {
	return &compactReader{protocol: p, binary: binaryReader{r: r}}
}

func (p *CompactProtocol) NewWriter(w io.Writer) Writer {
	return &compactWriter{protocol: p, binary: binaryWriter{w: w}}
}

func (p *CompactProtocol) Features() Features {
	return UseDeltaEncoding | CoalesceBoolFields
}

type compactReader struct {
	protocol *CompactProtocol
	binary   binaryReader
}

func (r *compactReader) Protocol() Protocol {
	return r.protocol
}

func (r *compactReader) Reader() io.Reader {
	return r.binary.Reader()
}

func (r *compactReader) BytesRead() int {
	return r.binary.BytesRead()
}

// Discard skips up to n bytes and includes them in BytesRead.
func (r *compactReader) Discard(n int) (int, error) {
	return r.binary.Discard(n)
}

func (r *compactReader) ReadBool() (bool, error) {
	return r.binary.ReadBool()
}

func (r *compactReader) ReadInt8() (int8, error) {
	return r.binary.ReadInt8()
}

func (r *compactReader) ReadInt16() (int16, error) {
	v, err := r.readVarint("int16", math.MinInt16, math.MaxInt16)
	return int16(v), err
}

func (r *compactReader) ReadInt32() (int32, error) {
	v, err := r.readVarint("int32", math.MinInt32, math.MaxInt32)
	return int32(v), err
}

func (r *compactReader) ReadInt64() (int64, error) {
	u, err := r.readVarintBits()
	// Undo the compact protocol's zigzag encoding.
	return int64(u>>1) ^ -int64(u&1), err
}

func (r *compactReader) ReadFloat64() (float64, error) {
	b, err := r.binary.read(8)
	if err != nil {
		return 0, err
	}
	return math.Float64frombits(binary.LittleEndian.Uint64(b)), nil
}

func (r *compactReader) ReadBytes() ([]byte, error) {
	n, err := r.ReadLength()
	if err != nil {
		return nil, err
	}
	return r.binary.readLengthBytes(n)
}

func (r *compactReader) ReadString() (string, error) {
	b, err := r.ReadBytes()
	return unsafecast.String(b), err
}

func (r *compactReader) ReadLength() (int, error) {
	n, err := r.readUvarint("length", math.MaxInt32)
	return int(n), err
}

func (r *compactReader) ReadMessage() (Message, error) {
	m := Message{}

	b0, err := r.ReadByte()
	if err != nil {
		return m, err
	}
	if b0 != 0x82 {
		return m, fmt.Errorf("invalid protocol id found when reading thrift message: %#x", b0)
	}

	b1, err := r.ReadByte()
	if err != nil {
		return m, dontExpectEOF(err)
	}

	seqID, err := r.readUvarint("seq id", math.MaxInt32)
	if err != nil {
		return m, dontExpectEOF(err)
	}

	m.Type = MessageType(b1) & 0x7
	m.SeqID = int32(seqID)
	m.Name, err = r.ReadString()
	return m, dontExpectEOF(err)
}

func (r *compactReader) ReadField() (Field, error) {
	f := Field{}

	b, err := r.ReadByte()
	if err != nil {
		return f, err
	}

	if Type(b) == STOP {
		return f, nil
	}

	if (b >> 4) != 0 {
		f = Field{ID: int16(b >> 4), Type: Type(b & 0xF), Delta: true}
	} else {
		i, err := r.ReadInt16()
		if err != nil {
			return f, dontExpectEOF(err)
		}
		f = Field{ID: i, Type: Type(b)}
	}

	return f, nil
}

func (r *compactReader) ReadList() (List, error) {
	b, err := r.ReadByte()
	if err != nil {
		return List{}, err
	}
	if (b >> 4) != 0xF {
		return List{Size: int32(b >> 4), Type: Type(b & 0xF)}, nil
	}
	n, err := r.readUvarint("list size", math.MaxInt32)
	if err != nil {
		return List{}, dontExpectEOF(err)
	}
	return List{Size: int32(n), Type: Type(b & 0xF)}, nil
}

func (r *compactReader) ReadSet() (Set, error) {
	l, err := r.ReadList()
	return Set(l), err
}

func (r *compactReader) ReadMap() (Map, error) {
	n, err := r.readUvarint("map size", math.MaxInt32)
	if err != nil {
		return Map{}, err
	}
	if n == 0 { // empty map
		return Map{}, nil
	}
	b, err := r.ReadByte()
	if err != nil {
		return Map{}, dontExpectEOF(err)
	}
	return Map{Size: int32(n), Key: Type(b >> 4), Value: Type(b & 0xF)}, nil
}

func (r *compactReader) ReadByte() (byte, error) {
	return r.binary.ReadByte()
}

func (r *compactReader) readVarintBits() (uint64, error) {
	// Read the first byte directly so single-byte values avoid an indirect call
	// on concrete readers.
	var br io.ByteReader
	var b byte
	var err error
	switch src := r.Reader().(type) {
	case *bytes.Reader:
		br = src
		b, err = src.ReadByte()
	case *bytes.Buffer:
		br = src
		b, err = src.ReadByte()
	case *bufio.Reader:
		br = src
		b, err = src.ReadByte()
	case io.ByteReader:
		br = src
		b, err = src.ReadByte()
	default:
		plain := (*plainByteReader)(&r.binary)
		br = plain
		b, err = plain.ReadByte()
	}
	if err != nil {
		return 0, err
	}
	if b < 0x80 {
		r.binary.n++
		return uint64(b), nil
	}
	u := uint64(b & 0x7f)
	for shift := uint(7); ; shift += 7 {
		b, err = br.ReadByte()
		if err != nil {
			r.binary.n += int(shift / 7)
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return u, err
		}
		if shift == 63 && b > 1 {
			r.binary.n += int(shift/7) + 1
			return overflowVarint(u, b)
		}
		if b < 0x80 {
			r.binary.n += int(shift/7) + 1
			return u | uint64(b)<<shift, nil
		}
		u |= uint64(b&0x7f) << shift
	}
}

// plainByteReader reads one byte without counting it; the varint loop
// accounts for all bytes together.
type plainByteReader binaryReader

func (r *plainByteReader) ReadByte() (byte, error) {
	_, err := io.ReadFull(r.r, r.b[:1])
	return r.b[0], err
}

// Rebuild the ten consumed bytes only on overflow, so encoding/binary
// returns the same partial value and error as a direct read.
func overflowVarint(u uint64, last byte) (uint64, error) {
	var data [binary.MaxVarintLen64]byte
	binary.PutUvarint(data[:], u|1<<63)
	data[len(data)-1] = last
	return binary.ReadUvarint(bytes.NewReader(data[:]))
}

func (r *compactReader) readUvarint(typ string, max uint64) (uint64, error) {
	u, err := r.readVarintBits()
	if err == nil {
		if u > max {
			err = fmt.Errorf("%s varint out of range: %d > %d", typ, u, max)
		}
	}
	return u, err
}

func (r *compactReader) readVarint(typ string, min, max int64) (int64, error) {
	v, err := r.ReadInt64()
	if err == nil {
		if v < min || v > max {
			err = fmt.Errorf("%s varint out of range: %d not in [%d;%d]", typ, v, min, max)
		}
	}
	return v, err
}

type compactWriter struct {
	protocol *CompactProtocol
	binary   binaryWriter
	varint   [binary.MaxVarintLen64]byte
}

func (w *compactWriter) Protocol() Protocol {
	return w.protocol
}

func (w *compactWriter) Writer() io.Writer {
	return w.binary.Writer()
}

func (w *compactWriter) WriteBool(v bool) error {
	return w.binary.WriteBool(v)
}

func (w *compactWriter) WriteInt8(v int8) error {
	return w.binary.WriteInt8(v)
}

func (w *compactWriter) WriteInt16(v int16) error {
	return w.writeVarint(int64(v))
}

func (w *compactWriter) WriteInt32(v int32) error {
	return w.writeVarint(int64(v))
}

func (w *compactWriter) WriteInt64(v int64) error {
	return w.writeVarint(v)
}

func (w *compactWriter) WriteFloat64(v float64) error {
	binary.LittleEndian.PutUint64(w.binary.b[:8], math.Float64bits(v))
	return w.binary.write(w.binary.b[:8])
}

func (w *compactWriter) WriteBytes(v []byte) error {
	if err := w.WriteLength(len(v)); err != nil {
		return err
	}
	return w.binary.write(v)
}

func (w *compactWriter) WriteString(v string) error {
	if err := w.WriteLength(len(v)); err != nil {
		return err
	}
	return w.binary.writeString(v)
}

func (w *compactWriter) WriteLength(n int) error {
	if n < 0 {
		return fmt.Errorf("negative length cannot be encoded in thrift: %d", n)
	}
	if n > math.MaxInt32 {
		return fmt.Errorf("length is too large to be encoded in thrift: %d", n)
	}
	return w.writeUvarint(uint64(n))
}

func (w *compactWriter) WriteMessage(m Message) error {
	if err := w.binary.writeByte(0x82); err != nil {
		return err
	}
	if err := w.binary.writeByte(byte(m.Type)); err != nil {
		return err
	}
	if err := w.writeUvarint(uint64(m.SeqID)); err != nil {
		return err
	}
	return w.WriteString(m.Name)
}

func (w *compactWriter) WriteField(f Field) error {
	if f.Type == STOP {
		return w.binary.writeByte(0)
	}
	if f.Delta && f.ID > 0 && f.ID <= 15 {
		return w.binary.writeByte(byte(f.ID<<4) | byte(f.Type))
	}
	w.varint[0] = byte(f.Type)
	n := binary.PutVarint(w.varint[1:], int64(f.ID))
	return w.binary.write(w.varint[:n+1])
}

func (w *compactWriter) WriteList(l List) error {
	if l.Size <= 14 {
		return w.binary.writeByte(byte(l.Size<<4) | byte(l.Type))
	}
	if err := w.binary.writeByte(0xF0 | byte(l.Type)); err != nil {
		return err
	}
	return w.writeUvarint(uint64(l.Size))
}

func (w *compactWriter) WriteSet(s Set) error {
	return w.WriteList(List(s))
}

func (w *compactWriter) WriteMap(m Map) error {
	if err := w.writeUvarint(uint64(m.Size)); err != nil || m.Size == 0 {
		return err
	}
	return w.binary.writeByte((byte(m.Key) << 4) | byte(m.Value))
}

func (w *compactWriter) writeUvarint(v uint64) error {
	n := binary.PutUvarint(w.varint[:], v)
	return w.binary.write(w.varint[:n])
}

func (w *compactWriter) writeVarint(v int64) error {
	n := binary.PutVarint(w.varint[:], v)
	return w.binary.write(w.varint[:n])
}

// compactBytesReader is a zero-allocation reader that reads directly from a byte slice.
// Strings and byte slices returned by this reader point into the original buffer,
// so the buffer must outlive any usage of the decoded values.
type compactBytesReader struct {
	protocol *CompactProtocol
	data     []byte
	offset   int
}

func (r *compactBytesReader) ResetBytes(b []byte) {
	r.data = b
	r.offset = 0
}

func (r *compactBytesReader) Protocol() Protocol {
	return r.protocol
}

func (r *compactBytesReader) Reader() io.Reader {
	return bytes.NewReader(r.data[r.offset:])
}

// Discard advances the reader past the next n bytes, reporting how many
// bytes were discarded. Unlike reading through Reader(), it moves the
// reader's own offset, which skip operations rely on.
func (r *compactBytesReader) Discard(n int) (int, error) {
	if remain := len(r.data) - r.offset; remain < n {
		r.offset = len(r.data)
		return remain, io.ErrUnexpectedEOF
	}
	r.offset += n
	return n, nil
}

func (r *compactBytesReader) ReadBool() (bool, error) {
	b, err := r.ReadByte()
	// Thrift protocol treats both 0 and 2 as false.
	return b != 0 && b != 2, err
}

func (r *compactBytesReader) ReadInt8() (int8, error) {
	b, err := r.ReadByte()
	return int8(b), err
}

func (r *compactBytesReader) ReadInt16() (int16, error) {
	v, err := r.readVarint("int16", math.MinInt16, math.MaxInt16)
	return int16(v), err
}

func (r *compactBytesReader) ReadInt32() (int32, error) {
	v, err := r.readVarint("int32", math.MinInt32, math.MaxInt32)
	return int32(v), err
}

func (r *compactBytesReader) ReadInt64() (int64, error) {
	return r.readVarint("int64", math.MinInt64, math.MaxInt64)
}

func (r *compactBytesReader) ReadFloat64() (float64, error) {
	if r.offset+8 > len(r.data) {
		return 0, io.ErrUnexpectedEOF
	}
	v := math.Float64frombits(binary.LittleEndian.Uint64(r.data[r.offset:]))
	r.offset += 8
	return v, nil
}

func (r *compactBytesReader) ReadBytes() ([]byte, error) {
	n, err := r.ReadLength()
	if err != nil {
		return nil, err
	}
	b, next, err := takeBytes(r.data, r.offset, n)
	if err != nil {
		return nil, err
	}
	r.offset = next
	return b, nil
}

func (r *compactBytesReader) ReadString() (string, error) {
	n, err := r.ReadLength()
	if err != nil {
		return "", err
	}
	b, next, err := takeBytes(r.data, r.offset, n)
	if err != nil {
		return "", err
	}
	r.offset = next
	return unsafecast.String(b), nil
}

func (r *compactBytesReader) ReadLength() (int, error) {
	n, err := r.readUvarint("length", math.MaxInt32)
	if err != nil {
		return 0, err
	}
	length := int(n)
	if length > bytesRemain(r.offset, len(r.data)) {
		return 0, io.ErrUnexpectedEOF
	}
	return length, nil
}

func (r *compactBytesReader) ReadMessage() (Message, error) {
	m := Message{}

	b0, err := r.ReadByte()
	if err != nil {
		return m, err
	}
	if b0 != 0x82 {
		return m, fmt.Errorf("invalid protocol id found when reading thrift message: %#x", b0)
	}

	b1, err := r.ReadByte()
	if err != nil {
		return m, dontExpectEOF(err)
	}

	seqID, err := r.readUvarint("seq id", math.MaxInt32)
	if err != nil {
		return m, dontExpectEOF(err)
	}

	m.Type = MessageType(b1) & 0x7
	m.SeqID = int32(seqID)
	m.Name, err = r.ReadString()
	return m, dontExpectEOF(err)
}

func (r *compactBytesReader) ReadField() (Field, error) {
	f := Field{}

	b, err := r.ReadByte()
	if err != nil {
		return f, err
	}

	if Type(b) == STOP {
		return f, nil
	}

	if (b >> 4) != 0 {
		f = Field{ID: int16(b >> 4), Type: Type(b & 0xF), Delta: true}
	} else {
		i, err := r.ReadInt16()
		if err != nil {
			return f, dontExpectEOF(err)
		}
		f = Field{ID: i, Type: Type(b)}
	}

	return f, nil
}

func (r *compactBytesReader) ReadList() (List, error) {
	b, err := r.ReadByte()
	if err != nil {
		return List{}, err
	}
	if (b >> 4) != 0xF {
		return List{Size: int32(b >> 4), Type: Type(b & 0xF)}, nil
	}
	n, err := r.readUvarint("list size", math.MaxInt32)
	if err != nil {
		return List{}, dontExpectEOF(err)
	}
	return List{Size: int32(n), Type: Type(b & 0xF)}, nil
}

func (r *compactBytesReader) ReadSet() (Set, error) {
	l, err := r.ReadList()
	return Set(l), err
}

func (r *compactBytesReader) ReadMap() (Map, error) {
	n, err := r.readUvarint("map size", math.MaxInt32)
	if err != nil {
		return Map{}, err
	}
	if n == 0 { // empty map
		return Map{}, nil
	}
	b, err := r.ReadByte()
	if err != nil {
		return Map{}, dontExpectEOF(err)
	}
	return Map{Size: int32(n), Key: Type(b >> 4), Value: Type(b & 0xF)}, nil
}

func (r *compactBytesReader) ReadByte() (byte, error) {
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	b := r.data[r.offset]
	r.offset++
	return b, nil
}

func (r *compactBytesReader) BytesRead() int {
	return r.offset
}

func (r *compactBytesReader) readUvarint(typ string, max uint64) (uint64, error) {
	u, n := binary.Uvarint(r.data[r.offset:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, fmt.Errorf("%s varint overflow", typ)
	}
	r.offset += n
	if u > max {
		return 0, fmt.Errorf("%s varint out of range: %d > %d", typ, u, max)
	}
	return u, nil
}

func (r *compactBytesReader) readVarint(typ string, min, max int64) (int64, error) {
	v, n := binary.Varint(r.data[r.offset:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, fmt.Errorf("%s varint overflow", typ)
	}
	r.offset += n
	if v < min || v > max {
		return 0, fmt.Errorf("%s varint out of range: %d not in [%d;%d]", typ, v, min, max)
	}
	return v, nil
}
