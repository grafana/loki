package decodelimit

import (
	"fmt"
	"reflect"

	"github.com/parquet-go/parquet-go/compress"
)

type limitFunc func(codec compress.Codec, dst, src []byte, maxDecodedSize int) ([]byte, error)

// Registered by codec package init functions before any Decode call.
var limiters = map[reflect.Type]limitFunc{}

// Register records the bounded decoder for sample's concrete type. Wrappers
// that embed a built-in codec have a different type, so they keep using Decode.
func Register(sample any, fn limitFunc) {
	limiters[reflect.TypeOf(sample)] = fn
}

// Decode decompresses src without producing more than maxDecodedSize bytes.
// Registered codecs stop before a large allocation. Any other codec, including
// a wrapper that embeds a built-in codec and overrides Decode, goes through
// Codec.Decode and is then rejected if the result exceeds the limit.
func Decode(codec compress.Codec, dst, src []byte, maxDecodedSize int) ([]byte, error) {
	if maxDecodedSize < 0 {
		return codec.Decode(dst, src)
	}
	var (
		decoded []byte
		err     error
	)
	if fn, ok := limiters[reflect.TypeOf(codec)]; ok {
		decoded, err = fn(codec, dst, src, maxDecodedSize)
	} else {
		decoded, err = codec.Decode(dst, src)
	}
	if err != nil {
		return decoded, err
	}
	if len(decoded) > maxDecodedSize {
		return nil, fmt.Errorf("decompressed size %d exceeds limit of %d bytes", len(decoded), maxDecodedSize)
	}
	return decoded, nil
}
