// Package snappy implements the SNAPPY parquet compression codec.
package snappy

import (
	"fmt"

	"github.com/klauspost/compress/snappy"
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

// The snappy.Reader and snappy.Writer implement snappy encoding/decoding with
// a framing protocol, but snappy requires the implementation to use the raw
// snappy block encoding. This is why we need to use snappy.Encode/snappy.Decode
// and have to ship custom implementations of the compressed reader and writer.

func (c *Codec) String() string {
	return "SNAPPY"
}

func (c *Codec) CompressionCodec() format.CompressionCodec {
	return format.Snappy
}

func (c *Codec) Encode(dst, src []byte) ([]byte, error) {
	return snappy.Encode(dst, src), nil
}

func (c *Codec) Decode(dst, src []byte) ([]byte, error) {
	return snappy.Decode(dst, src)
}

func (c *Codec) decodeLimit(dst, src []byte, maxDecodedSize int) ([]byte, error) {
	if maxDecodedSize < 0 {
		return c.Decode(dst, src)
	}
	n, err := snappy.DecodedLen(src)
	if err != nil {
		return nil, err
	}
	if n > maxDecodedSize {
		return nil, fmt.Errorf("snappy decoded length %d exceeds limit of %d bytes", n, maxDecodedSize)
	}
	return snappy.Decode(dst, src)
}
