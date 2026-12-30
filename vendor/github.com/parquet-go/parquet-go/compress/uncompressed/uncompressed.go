// Package uncompressed provides implementations of the compression codec
// interfaces as pass-through without applying any compression nor
// decompression.
package uncompressed

import (
	"fmt"

	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/format"
	"github.com/parquet-go/parquet-go/internal/decodelimit"
)

func init() {
	decodelimit.Register((*Codec)(nil), func(codec compress.Codec, dst, src []byte, maxDecodedSize int) ([]byte, error) {
		return codec.(*Codec).decodeLimit(dst, src, maxDecodedSize)
	})
}

type Codec struct {
}

func (c *Codec) String() string {
	return "UNCOMPRESSED"
}

func (c *Codec) CompressionCodec() format.CompressionCodec {
	return format.Uncompressed
}

func (c *Codec) Encode(dst, src []byte) ([]byte, error) {
	return append(dst[:0], src...), nil
}

func (c *Codec) Decode(dst, src []byte) ([]byte, error) {
	return append(dst[:0], src...), nil
}

func (c *Codec) decodeLimit(dst, src []byte, maxDecodedSize int) ([]byte, error) {
	if maxDecodedSize < 0 {
		return c.Decode(dst, src)
	}
	if len(src) > maxDecodedSize {
		return nil, fmt.Errorf("uncompressed size %d exceeds limit of %d bytes", len(src), maxDecodedSize)
	}
	return append(dst[:0], src...), nil
}
