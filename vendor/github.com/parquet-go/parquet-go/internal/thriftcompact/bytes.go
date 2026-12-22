package thriftcompact

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"

	"github.com/parquet-go/parquet-go/encoding/thrift"
)

// BytesReader decodes compact protocol primitives from a byte slice.
// I is the index of the next byte to read.
type BytesReader struct {
	B []byte
	I int
}

// ReadByte reads the next raw byte. It returns io.EOF at the end of the buffer.
func (s *BytesReader) ReadByte() (byte, error) {
	if s.I >= len(s.B) {
		return 0, io.EOF
	}
	b := s.B[s.I]
	s.I++
	return b, nil
}

func (s *BytesReader) readUvarint(typ string, max uint64) (uint64, error) {
	u, n := binary.Uvarint(s.B[s.I:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, fmt.Errorf("%s varint overflow", typ)
	}
	s.I += n
	if u > max {
		return 0, fmt.Errorf("%s varint out of range: %d > %d", typ, u, max)
	}
	return u, nil
}

func (s *BytesReader) readVarint(typ string, min, max int64) (int64, error) {
	v, n := binary.Varint(s.B[s.I:])
	if n == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if n < 0 {
		return 0, fmt.Errorf("%s varint overflow", typ)
	}
	s.I += n
	if v < min || v > max {
		return 0, fmt.Errorf("%s varint out of range: %d not in [%d;%d]", typ, v, min, max)
	}
	return v, nil
}

// ReadInt16 reads a zigzag-encoded int16. A value outside the int16 range
// returns an error.
func (s *BytesReader) ReadInt16() (int16, error) {
	v, err := s.readVarint("int16", math.MinInt16, math.MaxInt16)
	return int16(v), err
}

// ReadInt32 reads a zigzag-encoded int32. A value outside the int32 range
// returns an error.
func (s *BytesReader) ReadInt32() (int32, error) {
	v, err := s.readVarint("int32", math.MinInt32, math.MaxInt32)
	return int32(v), err
}

// ReadInt64 reads a zigzag-encoded int64. A value outside the int64 range
// returns an error.
func (s *BytesReader) ReadInt64() (int64, error) {
	v, err := s.readVarint("int64", math.MinInt64, math.MaxInt64)
	return v, err
}

// ReadLength reads an unsigned varint used as a byte length or a container
// size. A value above math.MaxInt32 returns an error. A length larger than
// the unread buffer returns io.ErrUnexpectedEOF so the caller cannot slice
// past it.
func (s *BytesReader) ReadLength() (int, error) {
	u, err := s.readUvarint("length", math.MaxInt32)
	if err != nil {
		return 0, err
	}
	// A length prefix counts bytes. Fail before the caller slices past the
	// buffer. Container sizes also pass through here; every compact-protocol
	// element is at least one byte, so a count larger than the remainder
	// cannot be satisfied either.
	if int(u) > len(s.B)-s.I {
		return 0, io.ErrUnexpectedEOF
	}
	return int(u), nil
}

// Discard advances the cursor by n bytes. When fewer than n bytes remain, the
// cursor moves to the end of the buffer and Discard returns io.ErrUnexpectedEOF.
func (s *BytesReader) Discard(n int) error {
	if n > len(s.B)-s.I {
		s.I = len(s.B)
		return io.ErrUnexpectedEOF
	}
	s.I += n
	return nil
}

// ReadField reads the next struct field header, resolving delta field ids
// against lastID, and returns the absolute id and the wire type. At the end of
// a struct it returns typ == thrift.STOP. When allowEOF is true, an io.EOF on
// the first byte is returned as is (an empty input); otherwise EOF becomes
// io.ErrUnexpectedEOF.
func (s *BytesReader) ReadField(lastID int16, allowEOF bool) (id int16, typ thrift.Type, err error) {
	b, err := s.ReadByte()
	if err != nil {
		if err == io.EOF && !allowEOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, 0, err
	}
	if b == 0 {
		return 0, thrift.STOP, nil
	}
	typ = thrift.Type(b & 0x0f)
	if delta := b >> 4; delta != 0 {
		return lastID + int16(delta), typ, nil
	}
	id, err = s.ReadInt16()
	if err != nil {
		return 0, 0, unexpectedEOF(err)
	}
	return id, typ, nil
}

// ReadListHeader reads a list or set header.
func (s *BytesReader) ReadListHeader() (size int, elem thrift.Type, err error) {
	b, err := s.ReadByte()
	if err != nil {
		return 0, 0, unexpectedEOF(err)
	}
	size = int(b >> 4)
	elem = thrift.Type(b & 0x0f)
	if size == 0x0f {
		size, err = s.ReadLength()
		if err != nil {
			return 0, 0, unexpectedEOF(err)
		}
	}
	return size, elem, nil
}

// ReadMapHeader reads a map header. An empty map has no key/value type byte.
func (s *BytesReader) ReadMapHeader() (size int, key, value thrift.Type, err error) {
	size, err = s.ReadLength()
	if err != nil || size == 0 {
		return 0, 0, 0, err
	}
	b, err := s.ReadByte()
	if err != nil {
		return 0, 0, 0, unexpectedEOF(err)
	}
	return size, thrift.Type(b >> 4), thrift.Type(b & 0x0f), nil
}

// Skip consumes one struct field value of the given wire type. Boolean field
// values are coalesced into the field header and consume nothing. depth is the
// nesting level of the value (1 for fields of a top-level struct).
func (s *BytesReader) Skip(typ thrift.Type, depth int) error {
	switch typ {
	case thrift.TRUE, thrift.FALSE:
		return nil
	case thrift.I8:
		_, err := s.ReadByte()
		return unexpectedEOF(err)
	case thrift.I16:
		_, err := s.ReadInt16()
		return err
	case thrift.I32:
		_, err := s.ReadInt32()
		return err
	case thrift.I64:
		_, err := s.ReadInt64()
		return err
	case thrift.DOUBLE:
		return s.Discard(8)
	case thrift.BINARY:
		n, err := s.ReadLength()
		if err != nil {
			return err
		}
		return s.Discard(n)
	case thrift.LIST, thrift.SET:
		return s.skipList(depth)
	case thrift.MAP:
		return s.skipMap(depth)
	case thrift.STRUCT:
		return s.SkipStruct(depth)
	case thrift.UUID:
		return s.Discard(16)
	default:
		return fmt.Errorf("skipping unsupported thrift type %d", typ)
	}
}

func (s *BytesReader) skipItem(typ thrift.Type, depth int) error {
	if IsBool(typ) {
		// Bool elements inside containers occupy one byte.
		_, err := s.ReadByte()
		return unexpectedEOF(err)
	}
	return s.Skip(typ, depth)
}

func (s *BytesReader) skipList(depth int) error {
	if depth >= MaxSkipDepth {
		return ErrNestingTooDeep
	}
	size, elem, err := s.ReadListHeader()
	if err != nil {
		return err
	}
	for range size {
		if err := s.skipItem(elem, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (s *BytesReader) skipMap(depth int) error {
	if depth >= MaxSkipDepth {
		return ErrNestingTooDeep
	}
	size, key, value, err := s.ReadMapHeader()
	if err != nil {
		return err
	}
	for range size {
		if err := s.skipItem(key, depth+1); err != nil {
			return err
		}
		if err := s.skipItem(value, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// SkipStruct consumes the rest of a struct whose field header has been read,
// up to and including its STOP.
func (s *BytesReader) SkipStruct(depth int) error {
	if depth >= MaxSkipDepth {
		return ErrNestingTooDeep
	}
	var lastID int16
	for {
		id, typ, err := s.ReadField(lastID, false)
		if err != nil {
			return err
		}
		if typ == thrift.STOP {
			return nil
		}
		lastID = id
		if err := s.Skip(typ, depth+1); err != nil {
			return err
		}
	}
}
