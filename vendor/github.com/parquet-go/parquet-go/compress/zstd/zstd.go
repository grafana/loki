// Package zstd implements the ZSTD parquet compression codec.
package zstd

import (
	"errors"
	"fmt"

	"github.com/klauspost/compress/zstd"
	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/format"
	"github.com/parquet-go/parquet-go/internal/decodelimit"
	"github.com/parquet-go/parquet-go/internal/memory"
)

func init() {
	decodelimit.Register((*Codec)(nil), func(codec compress.Codec, dst, src []byte, maxDecodedSize int) ([]byte, error) {
		return codec.(*Codec).decodeLimit(dst, src, maxDecodedSize)
	})
}

type Level = zstd.EncoderLevel

const (
	// SpeedFastest will choose the fastest reasonable compression.
	// This is roughly equivalent to the fastest Zstandard mode.
	SpeedFastest = zstd.SpeedFastest

	// SpeedDefault is the default "pretty fast" compression option.
	// This is roughly equivalent to the default Zstandard mode (level 3).
	SpeedDefault = zstd.SpeedDefault

	// SpeedBetterCompression will yield better compression than the default.
	// Currently it is about zstd level 7-8 with ~ 2x-3x the default CPU usage.
	// By using this, notice that CPU usage may go up in the future.
	SpeedBetterCompression = zstd.SpeedBetterCompression

	// SpeedBestCompression will choose the best available compression option.
	// This will offer the best compression no matter the CPU cost.
	SpeedBestCompression = zstd.SpeedBestCompression
)

const (
	DefaultLevel = SpeedDefault

	DefaultConcurrency = 1
)

type Codec struct {
	Level Level

	// Concurrency is retained for compatibility. Valid values use one internal
	// worker per pooled encoder or decoder.
	//
	// Deprecated: Encode and Decode each run on one goroutine. Calls may run
	// concurrently regardless of this value.
	Concurrency uint

	// Each pooled encoder or decoder handles only one call at a time.
	encoders        memory.Pool[zstd.Encoder]
	decoders        memory.Pool[zstd.Decoder]
	limitedDecoders memory.Pool[zstd.Decoder]
}

func (c *Codec) String() string {
	return "ZSTD"
}

func (c *Codec) CompressionCodec() format.CompressionCodec {
	return format.Zstd
}

func (c *Codec) Encode(dst, src []byte) ([]byte, error) {
	e := c.encoders.Get(
		func() *zstd.Encoder {
			e, err := zstd.NewWriter(nil,
				zstd.WithEncoderConcurrency(c.concurrency()),
				zstd.WithEncoderLevel(c.level()),
				zstd.WithZeroFrames(true),
				zstd.WithEncoderCRC(false),
				zstd.WithAllLitEntropyCompression(true),
			)
			if err != nil {
				panic(err)
			}
			return e
		},
		func(e *zstd.Encoder) {},
	)
	defer c.encoders.Put(e)
	return e.EncodeAll(src, dst[:0]), nil
}

func (c *Codec) Decode(dst, src []byte) ([]byte, error) {
	d := c.decoders.Get(
		func() *zstd.Decoder {
			d, err := zstd.NewReader(nil,
				zstd.WithDecoderConcurrency(c.concurrency()),
			)
			if err != nil {
				panic(err)
			}
			return d
		},
		func(d *zstd.Decoder) {},
	)
	defer c.decoders.Put(d)
	return d.DecodeAll(src, dst[:0])
}

func (c *Codec) decodeLimit(dst, src []byte, maxDecodedSize int) ([]byte, error) {
	if maxDecodedSize < 0 {
		return c.Decode(dst, src)
	}

	var header zstd.Header
	if err := header.Decode(src); err == nil && header.HasFCS && header.FrameContentSize > uint64(maxDecodedSize) {
		return nil, fmt.Errorf("zstd frame content size %d exceeds limit of %d bytes", header.FrameContentSize, maxDecodedSize)
	}

	d := c.limitedDecoders.Get(
		func() *zstd.Decoder {
			d, err := zstd.NewReader(nil,
				zstd.WithDecoderConcurrency(c.concurrency()),
				zstd.WithDecodeAllCapLimit(true),
			)
			if err != nil {
				panic(err)
			}
			return d
		},
		func(d *zstd.Decoder) {},
	)
	defer c.limitedDecoders.Put(d)

	dst = dst[:0]
	if cap(dst) > maxDecodedSize {
		dst = dst[:0:maxDecodedSize]
	}
	if cap(dst) < maxDecodedSize {
		dst = make([]byte, 0, maxDecodedSize)
	}

	out, err := d.DecodeAll(src, dst)
	if err != nil {
		if errors.Is(err, zstd.ErrDecoderSizeExceeded) {
			return nil, fmt.Errorf("decompressed size exceeds limit of %d bytes: %w", maxDecodedSize, err)
		}
		return out, err
	}
	if len(out) > maxDecodedSize {
		return nil, fmt.Errorf("decompressed size %d exceeds limit of %d bytes", len(out), maxDecodedSize)
	}
	return out, nil
}

func (c *Codec) level() Level {
	if c.Level != 0 {
		return c.Level
	}
	return DefaultLevel
}

func (c *Codec) concurrency() int {
	if c.Concurrency != 0 {
		// Preserve constructor validation when the uint-to-int conversion overflows.
		return min(int(c.Concurrency), 1)
	}
	return DefaultConcurrency
}
