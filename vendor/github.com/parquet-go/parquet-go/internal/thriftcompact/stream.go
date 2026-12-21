// Package thriftcompact provides low-level, allocation-free helpers for
// hand-written Thrift Compact Protocol encoders and decoders.
//
// Unlike encoding/thrift, which decodes arbitrary values through reflection,
// this package exposes the protocol primitives (varints, field headers with
// delta ids, container headers, skipping) as small concrete methods on a
// []byte cursor or a *bufio.Reader, so a hand-written decoder for a known
// struct can be built from tested pieces.
package thriftcompact

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/parquet-go/parquet-go/encoding/thrift"
)

// MaxSkipDepth bounds the nesting of structs, lists and maps that Skip will
// descend into, so malicious inputs cannot exhaust the stack.
const MaxSkipDepth = 64

// ErrNestingTooDeep is returned by Skip when the input nests deeper than
// MaxSkipDepth.
var ErrNestingTooDeep = errors.New("thrift nesting depth exceeded")

// StreamReader decodes compact protocol primitives from a *bufio.Reader.
// The reader has no cursor of its own, so values copy cheaply and still share
// one underlying reader. That keeps a stack-allocated StreamReader from
// escaping when a method is too large to inline.
type StreamReader struct {
	R *bufio.Reader
}

func unexpectedEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// ReadByte reads the next raw byte.
func (s StreamReader) ReadByte() (byte, error) { return s.R.ReadByte() }

func (s StreamReader) readUvarint(typ string, max uint64) (uint64, error) {
	u, err := binary.ReadUvarint(s.R)
	if err != nil {
		return 0, unexpectedEOF(err)
	}
	if u > max {
		return 0, fmt.Errorf("%s varint out of range: %d > %d", typ, u, max)
	}
	return u, nil
}

func (s StreamReader) readVarint(typ string, min, max int64) (int64, error) {
	v, err := binary.ReadVarint(s.R)
	if err != nil {
		return 0, unexpectedEOF(err)
	}
	if v < min || v > max {
		return 0, fmt.Errorf("%s varint out of range: %d not in [%d;%d]", typ, v, min, max)
	}
	return v, nil
}

// ReadInt16 reads a zigzag-encoded int16. A value outside the int16 range
// returns an error.
func (s StreamReader) ReadInt16() (int16, error) {
	v, err := s.readVarint("int16", math.MinInt16, math.MaxInt16)
	return int16(v), err
}

// ReadInt32 reads a zigzag-encoded int32. A value outside the int32 range
// returns an error.
func (s StreamReader) ReadInt32() (int32, error) {
	v, err := s.readVarint("int32", math.MinInt32, math.MaxInt32)
	return int32(v), err
}

// ReadInt64 reads a zigzag-encoded int64.
func (s StreamReader) ReadInt64() (int64, error) {
	v, err := binary.ReadVarint(s.R)
	return v, unexpectedEOF(err)
}

// ReadLength reads an unsigned varint used as a byte length or a container
// size. A value above math.MaxInt32 returns an error.
func (s StreamReader) ReadLength() (int, error) {
	u, err := s.readUvarint("length", math.MaxInt32)
	return int(u), err
}

// Discard skips the next n bytes. n of 0 returns nil. A short underlying
// reader returns io.ErrUnexpectedEOF.
func (s StreamReader) Discard(n int) error {
	if n == 0 {
		return nil
	}
	_, err := s.R.Discard(n)
	return unexpectedEOF(err)
}

// ReadField reads the next struct field header, resolving delta field ids
// against lastID, and returns the absolute id and the wire type. At the end of
// a struct it returns typ == thrift.STOP. When allowEOF is true, an io.EOF on
// the first byte is returned as is (an empty input); otherwise EOF becomes
// io.ErrUnexpectedEOF.
func (s StreamReader) ReadField(lastID int16, allowEOF bool) (id int16, typ thrift.Type, err error) {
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
func (s StreamReader) ReadListHeader() (size int, elem thrift.Type, err error) {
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
func (s StreamReader) ReadMapHeader() (size int, key, value thrift.Type, err error) {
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

// IsBool reports whether a field wire type encodes a boolean value.
func IsBool(typ thrift.Type) bool {
	return typ == thrift.TRUE || typ == thrift.FALSE
}

// Skip consumes one struct field value of the given wire type. Boolean field
// values are coalesced into the field header and consume nothing. depth is the
// nesting level of the value (1 for fields of a top-level struct).
func (s StreamReader) Skip(typ thrift.Type, depth int) error {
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

func (s StreamReader) skipItem(typ thrift.Type, depth int) error {
	if IsBool(typ) {
		// Bool elements inside containers occupy one byte.
		_, err := s.ReadByte()
		return unexpectedEOF(err)
	}
	return s.Skip(typ, depth)
}

func (s StreamReader) skipList(depth int) error {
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

func (s StreamReader) skipMap(depth int) error {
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
func (s StreamReader) SkipStruct(depth int) error {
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
