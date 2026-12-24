// Package rangeio provides basic interfaces and utilities for reading ranges of
// data.
package rangeio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

var tracer = otel.Tracer("pkg/util/rangeio")

// Range represents a range of data to be read.
type Range struct {
	// Data to read into; exactly len(Data) bytes will be read, or an error will
	// be returned. The content of Data is undefined after an error.
	Data []byte

	// Offset to start reading from.
	Offset int64
}

// Len returns the length of the range.
func (r Range) Len() int64 { return int64(len(r.Data)) }

// Reader is the interface that wraps the basic ReadRange method. Reader is
// similar to [io.ReaderAt], but allows providing a [context.Context] for
// canceling the operation.
type Reader interface {
	// ReadRange reads len(r.Data) bytes into r.Data starting at r.Offset in the
	// underlying input source.
	//
	// It returns the number of bytes read (0 <= n <= len(r.Data)) and any error
	// encountered.
	//
	// When ReadRange returns n < len(r.Data), it returns a non-nil error
	// explaining why more bytes were not returned. When reading beyond the end
	// of the input source, the error must match [io.EOF] or
	// [io.ErrUnexpectedEOF] with [errors.Is].
	//
	// ReadRange may use all of r.Data as scratch space during the call, even if
	// less than len(r.Data) bytes are read. If some data is available but not
	// len(r.Data) bytes, ReadRange blocks until either all the data is
	// available or an error occurs.
	//
	// Implementations are recommended but not required to immediately respond
	// to the cancellation of ctx; for example, cancellation may not occur
	// immediately when using disk-based I/O.
	//
	// If the len(r.Data) bytes returned by ReadRange are at the end of the
	// input source, ReadRange may return either err == [io.EOF] or err == nil.
	//
	// If ReadRange is reading from an input source with a seek offset,
	// ReadRange should not affect nor be affected by the underlying seek
	// offset.
	//
	// It is safe to call ReadRange concurrently from multiple goroutines.
	//
	// Implementations must not retain r.Data after the call returns.
	ReadRange(ctx context.Context, r Range) (int, error)
}

// Config configures the behavior of [RangesReader.ReadRanges]. MinRangeSize and
// MaxRangeSize must be above 0.
type Config struct {
	// MaxParallelism is the maximum number of goroutines that may be used to
	// read ranges in parallel. If MaxParallelism <= 0, [runtime.NumCPU] is
	// used.
	//
	// Ranges are split into smaller ranges (no smaller than MinRangeSize) to
	// get as close as possible to MaxParallelism.
	//
	// If MaxParallelism is 1, ReadRanges will read each range sequentially.
	MaxParallelism int

	// CoalesceSize determines the maximum size (in bytes) of a gap between each
	// pair of ranges that causes them to be coalesced into a single range.
	CoalesceSize int

	// MaxRangeSize determines the maximum size (in bytes) of a range. Ranges
	// won't be coalesced if they exceed this size, and existing ranges will be
	// split if they exceed this size (down to MinRangeSize).
	MaxRangeSize int

	// MinRangeSize determines the minimum size (in bytes) of a range. When a
	// range is split, it won't be split into units smaller than MinRangeSize.
	MinRangeSize int

	// BufferPool supplies the buffers that ReadRanges reads into, and takes
	// them back when the call ends. When BufferPool is nil, ReadRanges
	// allocates every buffer.
	//
	// Copies of a Config share the BufferPool. The pool keeps its idle buffers
	// until it becomes unreachable.
	BufferPool *BufferPool
}

func (cfg *Config) IsZero() bool {
	var zero Config
	return cfg == nil || *cfg == zero
}

// effectiveParallelism returns the effective parallelism limit.
func (cfg *Config) effectiveParallelism() int {
	if cfg.MaxParallelism <= 0 {
		return runtime.NumCPU()
	}
	return cfg.MaxParallelism
}

// DefaultConfig returns the default values for [Config]. The returned Config has
// no BufferPool.
func DefaultConfig() Config {
	return Config{
		// ReadRanges splits ranges until it has MaxParallelism of them, so the parallelism must grow with
		// MaxRangeSize. A lower parallelism leaves large requests, and large requests raise the tail
		// latency. Too much parallelism, across many parallel ReadRanges calls, can saturate the network.
		MaxParallelism: 16,

		// Coalesce ranges no further than 128 KiB apart. A larger gap reads more bytes than the caller
		// asks for, and gives no lower latency.
		CoalesceSize: 128 << 10, // 128 KiB

		// Constrain ranges to be no longer than 32 MiB. Large ranges make fewer requests per call, which
		// offsets the extra requests that a small CoalesceSize makes.
		MaxRangeSize: 32 << 20, // 32 MiB

		// Constrain split ranges to be no smaller than 1 MiB.
		MinRangeSize: 1 << 20, // 1 MiB
	}
}

// NewDefaultConfig returns the result of [DefaultConfig] and a nil error. It has
// the type of a function that builds a config for one unit of work, and the
// config has no [BufferPool].
func NewDefaultConfig() (Config, error) { return DefaultConfig(), nil }

// DefaultConfigWithBufferPool returns the result of [DefaultConfig] with a new
// [BufferPool]. The limit of the pool is maxIdleBytes.
//
// Two calls never share a pool. The copies of the returned config share its
// pool. The pool keeps its idle buffers until the config and its copies become
// unreachable.
//
// DefaultConfigWithBufferPool returns an error when maxIdleBytes is below
// [MinBufferSize]. This includes 0.
func DefaultConfigWithBufferPool(maxIdleBytes uint64) (Config, error) {
	cfg := DefaultConfig()

	// Clamp the limit to the largest int. A larger value would wrap to a negative
	// or a smaller limit when converted.
	pool, err := NewBufferPool(int(min(maxIdleBytes, math.MaxInt)))
	if err != nil {
		return Config{}, fmt.Errorf("creating the range buffer pool: %w", err)
	}
	cfg.BufferPool = pool
	return cfg, nil
}

// RangesReader reads sets of ranges with the settings of a [Config]. The
// BufferPool of the config belongs to the RangesReader, so every call of
// ReadRanges on it uses the same pool.
//
// A RangesReader is safe for concurrent use. A caller must use the result of
// [NewRangesReader] or [DefaultRangesReader]. A nil *RangesReader is not valid.
type RangesReader struct {
	cfg Config
}

// NewRangesReader returns a RangesReader that reads with cfg.
func NewRangesReader(cfg Config) *RangesReader {
	return &RangesReader{cfg: cfg}
}

// DefaultRangesReader returns a RangesReader that reads with the result of
// [DefaultConfig]. It has no [BufferPool], so it allocates every buffer.
func DefaultRangesReader() *RangesReader {
	return NewRangesReader(DefaultConfig())
}

// Config returns the config of rr. The copy shares the [BufferPool] of rr.
func (rr *RangesReader) Config() Config { return rr.cfg }

// ReadRanges reads the set of ranges from the provided Reader, populating Data
// for each element in ranges.
//
// ReadRanges makes a copy of ranges and optimizes them for performance:
// coalescing ranges that are close together and splitting ranges that are too
// large. The optimized set of ranges are read in parallel. The [Config] of rr
// controls these optimizations.
//
// ReadRanges returns an error if a call to r.ReadRange reads fewer bytes than
// requested. It ignores the error of a call that reads all the requested
// bytes. The Data of the ranges is undefined after an error.
//
// A short read that ends at the end of the input source, or that reports no
// error, makes ReadRanges return an error that wraps [io.ErrUnexpectedEOF].
// ReadRanges never returns [io.EOF]. A caller that reads until [io.EOF] would
// take a truncated input for a clean end.
func (rr *RangesReader) ReadRanges(ctx context.Context, r Reader, ranges []Range) error {
	// We store our own start time so we can calculate read throughput at the
	// end.
	startTime := time.Now()
	ctx, span := tracer.Start(ctx, "ReadRanges")
	defer span.End()

	cfg := &rr.cfg

	optimized, releaseBuffers := optimizeRanges(cfg, ranges)
	defer releaseBuffers()

	span.AddEvent("optimized ranges")

	// Once we optimized the ranges we can set up the rest of our attributes.
	span.SetAttributes(readRangesAttributes(cfg, ranges, optimized)...)
	defer injectThroughputAttribute(span, startTime, optimized)

	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(cfg.effectiveParallelism())

	for _, targetRange := range optimized {
		// Ignore ranges that happened to be empty.
		if len(targetRange.Data) == 0 {
			continue
		}

		g.Go(func() error {
			tr := tracedReader{inner: r}
			n, err := tr.ReadRange(ctx, targetRange)

			// A read of all the bytes succeeds, whatever its error. A reader can
			// report the end of the input, or a Close error, on the read that
			// ends there.
			if n >= len(targetRange.Data) {
				return nil
			}

			// A short read is an error. Report the end of the input as
			// io.ErrUnexpectedEOF, so that the caller never takes it for the end
			// of its data.
			//
			// A reader that returns a short read with a nil error breaks the
			// Reader contract. Without this error, the range keeps stale bytes
			// from the buffer pool.
			//
			// The offset and sizes in the message are those of the optimized
			// range. They can differ from the ranges of the caller.
			if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("read %d of %d bytes at offset %d: %w", n, len(targetRange.Data), targetRange.Offset, io.ErrUnexpectedEOF)
			}
			return err
		})
	}

	if err := g.Wait(); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	span.AddEvent("finished reading ranges")

	// Now that we read the ranges, we can copy the data back into the original
	// slice.
	for _, r := range ranges {
		// Ignore ranges that happened to be empty.
		if len(r.Data) == 0 {
			continue
		}

		// Our range may have been split across smaller ranges, so we need to
		// gradually copy the data back into the original slice by finding each
		// subslice in optimized.
		offset := r.Offset
		output := r.Data

		for len(output) > 0 {
			// Find the first slice that ends after the offset we're looking
			// for.
			i := sort.Search(len(optimized), func(i int) bool {
				endByte := optimized[i].Offset + int64(len(optimized[i].Data))
				return endByte > offset
			})
			if i == len(optimized) {
				// This can't ever happen; our ranges are always inside the
				// optimized slice.
				return errors.New("requested offset missing from coalesced ranges")
			}

			copied := copy(output, optimized[i].Data[offset-optimized[i].Offset:])

			// Move our offset and output forward by the amount of copied data.
			offset += int64(copied)
			output = output[copied:]
		}
	}

	span.AddEvent("copied data to inputs")
	span.SetStatus(codes.Ok, "")
	return nil
}

// optimizeRanges optimizes the set of ranges based on cfg. The returned slice
// of ranges is sorted.
//
// If cfg is nil, the result of [DefaultConfig] is used.
//
// When cfg.BufferPool is not nil, the data of the returned ranges comes from
// the pool. This data may hold stale bytes.
//
// The returned function gives these buffers back to the pool. The caller must
// not use the data after it calls the function. Calls after the first do
// nothing.
func optimizeRanges(cfg *Config, in []Range) ([]Range, func()) {
	if cfg == nil {
		defaultCfg := DefaultConfig()
		cfg = &defaultCfg
	}

	// chunk is a [Range] but without the allocated data slice.
	type chunk struct {
		Offset int64
		Length int
	}

	sorted := make([]chunk, len(in))
	for i := range in {
		sorted[i].Offset = in[i].Offset
		sorted[i].Length = len(in[i].Data)
	}
	slices.SortFunc(sorted, func(a, b chunk) int { return cmp.Compare(a.Offset, b.Offset) })

	var coalescedChunks []chunk

	for i := 0; i < len(sorted); {
		coalescedOffset := sorted[i].Offset
		coalescedEnd := coalescedOffset + int64(sorted[i].Length)

		// Look at ranges after i to see if we can coalesce them.
		peekIndex := i + 1
		for peekIndex < len(sorted) {
			peekOffset := sorted[peekIndex].Offset
			peekEnd := sorted[peekIndex].Offset + int64(sorted[peekIndex].Length)

			if coalescedEnd > peekOffset {
				// Coalesce overlapping ranges, regardless of the size. They can
				// be split in the follow up logic after this loop.
				goto Coalesce
			}

			if peekOffset-coalescedEnd > int64(cfg.CoalesceSize) {
				// Gap between the current coalesced range and the peek range is
				// too big; stop.
				break
			} else if peekEnd-coalescedOffset > int64(cfg.MaxRangeSize) {
				// Coalescing the peeked range would cause the range to exceed
				// the max size; stop.
				break
			}

		Coalesce:
			coalescedEnd = max(coalescedEnd, peekEnd)

			peekIndex++
		}

		// Our coalesced range is now [coalescedOffset, coalescedEnd). This
		// may exceed our max range size in two cases:
		//
		//   1. We merged overlapping ranges
		//   2. We received a range which was already larger than the max range
		//      size.
		//
		// Ranges which are too big should be split into halves, unless those
		// halves would be smaller than our minimum size; it's preferable to
		// have something too big than too small.
		targetLength := coalescedEnd - coalescedOffset
		if targetLength > int64(cfg.MaxRangeSize) && targetLength >= int64(cfg.MinRangeSize*2) {
			targetLength = max(targetLength/2, int64(cfg.MinRangeSize))
		}

		// NOTE(rfratto): This loop will only run once if targetLength was left
		// unchanged.
		for off := coalescedOffset; off < coalescedEnd; off += targetLength {
			splitEndOffset := min(off+targetLength, coalescedEnd)
			splitLength := int(splitEndOffset - off)

			coalescedChunks = append(coalescedChunks, chunk{
				Length: splitLength,
				Offset: off,
			})
		}

		// The next iteration should start where the previous loop stopped.
		i = peekIndex
	}

	// Final pass: after the ranges have been coalesced, we may have ended up
	// with fewer ranges than the amount of parallelism. In this case, it's
	// better to have smaller ranges that spread out the work, so we'll split
	// ranges until we have enough.
	//
	// This is a no-op if we already have enough ranges.
	for i := 0; i < len(coalescedChunks) && len(coalescedChunks) < cfg.effectiveParallelism(); {
		// Ignore ranges which are too small or where splitting would cause them
		// to become too small.
		if coalescedChunks[i].Length < (cfg.MinRangeSize * 2) {
			i++
			continue
		}

		orig := coalescedChunks[i]

		targetLength := max(orig.Length/2, cfg.MinRangeSize)

		// Split the range in-order so we don't have to re-sort at the end.
		coalescedChunks = slices.Replace(coalescedChunks, i, i+1, chunk{
			Offset: orig.Offset,
			Length: targetLength,
		}, chunk{
			Offset: orig.Offset + int64(targetLength),
			Length: orig.Length - targetLength,
		})

		i += 2 // Skip over the range we just inserted.
	}

	// Convert our chunks into target ranges.
	out := make([]Range, len(coalescedChunks))
	pool := cfg.BufferPool
	for i := range coalescedChunks {
		size := coalescedChunks[i].Length

		var data []byte
		if pool != nil {
			data = pool.Get(size)
		} else {
			data = make([]byte, size)
		}
		out[i] = Range{Data: data, Offset: coalescedChunks[i].Offset}
	}
	if pool == nil {
		return out, func() {}
	}

	// Make the release function idempotent. A second run would put each
	// buffer in the pool twice, and two Get calls would then share a buffer.
	return out, sync.OnceFunc(func() {
		for _, r := range out {
			pool.Put(r.Data)
		}
	})
}

func rangesSize(ranges []Range) uint64 {
	var total uint64
	for _, r := range ranges {
		total += uint64(r.Len())
	}
	return total
}

// readRangesAttributes retrieves attributes about [RangesReader.ReadRanges] to be injected in spans.
func readRangesAttributes(cfg *Config, ranges, optimizedRanges []Range) []attribute.KeyValue {
	origSize := rangesSize(ranges)
	optimizedSize := rangesSize(optimizedRanges)

	return []attribute.KeyValue{
		attribute.Int("config.max_paralleism", cfg.MaxParallelism),
		attribute.Stringer("config.coalesce_size", bytesStringer(uint64(cfg.CoalesceSize))),
		attribute.Stringer("config.max_range_size", bytesStringer(uint64(cfg.MaxRangeSize))),
		attribute.Stringer("config.min_range_size", bytesStringer(uint64(cfg.MinRangeSize))),
		attribute.Int("config.effective_parlalelism", cfg.effectiveParallelism()),

		attribute.Int("input.ranges.count", len(ranges)),
		attribute.Stringer("input.ranges.size", bytesStringer(origSize)),

		attribute.Int("optimized.ranges.count", len(optimizedRanges)),
		attribute.Stringer("optimized.ranges.size", bytesStringer(optimizedSize)),
	}
}

func injectThroughputAttribute(span trace.Span, startTime time.Time, optimizedRanges []Range) {
	size := rangesSize(optimizedRanges)

	bytesPerSec := float64(size) / time.Since(startTime).Seconds()
	span.SetAttributes(attribute.Stringer("optimized.ranges.throughput", bytesStringer(uint64(bytesPerSec))))
}

type bytesStringer uint64

func (s bytesStringer) String() string {
	return humanize.Bytes(uint64(s))
}

// tracedReader injects span events after reading a range.
type tracedReader struct {
	inner Reader
}

func (tr tracedReader) ReadRange(ctx context.Context, r Range) (int, error) {
	start := time.Now()
	span := trace.SpanFromContext(ctx)

	n, err := tr.inner.ReadRange(ctx, r)

	if span.IsRecording() {
		bytesPerSec := float64(r.Len()) / time.Since(start).Seconds()

		span.AddEvent("read optimized range", trace.WithAttributes(
			attribute.Int64("offset", r.Offset),
			attribute.Int64("len", r.Len()),
			attribute.Int("read.size", n),
			attribute.Stringer("read.duration", time.Since(start)),
			attribute.Stringer("read.throughput", bytesStringer(uint64(bytesPerSec))),
		))
	}

	return n, err
}
