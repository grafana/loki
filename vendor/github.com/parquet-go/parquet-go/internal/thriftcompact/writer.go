package thriftcompact

import (
	"encoding/binary"

	"github.com/parquet-go/parquet-go/encoding/thrift"
)

// AppendFieldHeader appends a compact protocol struct field header for field
// id, given the previously written field id lastID (0 at the start of a
// struct). Boolean fields pass thrift.TRUE or thrift.FALSE as typ, since the
// compact protocol coalesces their value into the header.
func AppendFieldHeader(dst []byte, lastID, id int16, typ thrift.Type) []byte {
	if delta := int(id) - int(lastID); delta > 0 && delta <= 15 {
		return append(dst, byte(delta<<4)|byte(typ))
	}
	dst = append(dst, byte(typ))
	return binary.AppendVarint(dst, int64(id))
}

// AppendStop appends the end-of-struct marker.
func AppendStop(dst []byte) []byte {
	return append(dst, byte(thrift.STOP))
}

// AppendInt32Field appends a field header followed by a zigzag-encoded int32.
func AppendInt32Field(dst []byte, lastID, id int16, v int32) []byte {
	dst = AppendFieldHeader(dst, lastID, id, thrift.I32)
	return binary.AppendVarint(dst, int64(v))
}

// AppendInt64Field appends a field header followed by a zigzag-encoded int64.
func AppendInt64Field(dst []byte, lastID, id int16, v int64) []byte {
	dst = AppendFieldHeader(dst, lastID, id, thrift.I64)
	return binary.AppendVarint(dst, v)
}

// AppendBoolField appends a boolean struct field.
func AppendBoolField(dst []byte, lastID, id int16, v bool) []byte {
	if v {
		return AppendFieldHeader(dst, lastID, id, thrift.TRUE)
	}
	return AppendFieldHeader(dst, lastID, id, thrift.FALSE)
}

// AppendBinaryField appends a field header followed by a length-prefixed byte slice.
func AppendBinaryField(dst []byte, lastID, id int16, v []byte) []byte {
	dst = AppendFieldHeader(dst, lastID, id, thrift.BINARY)
	dst = binary.AppendUvarint(dst, uint64(len(v)))
	return append(dst, v...)
}

// AppendListHeader appends a list or set header.
func AppendListHeader(dst []byte, size int, elem thrift.Type) []byte {
	if size <= 14 {
		return append(dst, byte(size<<4)|byte(elem))
	}
	dst = append(dst, 0xf0|byte(elem))
	return binary.AppendUvarint(dst, uint64(size))
}

// AppendMapHeader appends a map header. Empty maps carry no key/value type byte.
func AppendMapHeader(dst []byte, size int, key, value thrift.Type) []byte {
	dst = binary.AppendUvarint(dst, uint64(size))
	if size == 0 {
		return dst
	}
	return append(dst, byte(key)<<4|byte(value))
}
