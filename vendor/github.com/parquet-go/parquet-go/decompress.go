package parquet

import (
	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/internal/decodelimit"
)

// decodeCodecLimit decompresses src without producing more than maxDecodedSize
// bytes. Built-in codecs stop before a large allocation. Any other codec,
// including a wrapper that embeds a built-in codec and overrides Decode, goes
// through Codec.Decode and is then rejected if the result exceeds the limit.
func decodeCodecLimit(codec compress.Codec, dst, src []byte, maxDecodedSize int) ([]byte, error) {
	return decodelimit.Decode(codec, dst, src, maxDecodedSize)
}
