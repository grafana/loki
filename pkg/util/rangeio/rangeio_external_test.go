package rangeio_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

func FuzzReadRanges(f *testing.F) {
	corpusEntries := []struct {
		seed           int64
		maxParallelism int
		dataSize       int
		numRanges      int
		coalesceSize   int
		maxRange       int
		minRange       int
	}{
		{seed: 123456, maxParallelism: 16, dataSize: 100_000_000, numRanges: 25, coalesceSize: 1_000_000, maxRange: 10_000_000, minRange: 1_000_000},
		{seed: 234567, maxParallelism: 8, dataSize: 50_000_000, numRanges: 10, coalesceSize: 250_000, maxRange: 5_000_000, minRange: 500_000},
		{seed: 345678, maxParallelism: 4, dataSize: 25_000_000, numRanges: 5, coalesceSize: 125_000, maxRange: 2_500_000, minRange: 250_000},
		{seed: 901234, maxParallelism: 2, dataSize: 10_000_000, numRanges: 2, coalesceSize: 50_000, maxRange: 1_000_000, minRange: 100_000},
		{seed: 567890, maxParallelism: 1, dataSize: 1_000_000, numRanges: 1, coalesceSize: 25_000, maxRange: 100_000, minRange: 1_000},
	}
	for _, ent := range corpusEntries {
		f.Add(ent.seed, ent.maxParallelism, ent.dataSize, ent.numRanges, ent.coalesceSize, ent.maxRange, ent.minRange)
	}

	f.Fuzz(func(t *testing.T, seed int64, maxParallelism int, dataSize int, numRanges int, coalesceSize int, maxRange int, minRange int) {
		switch {
		case dataSize <= 0, numRanges <= 0, maxRange <= 0, minRange <= 0, maxParallelism <= 0:
			t.Skip("invalid input")
		case coalesceSize < 0:
			// Unlike the above, coalesce can be zero to indicate to not
			// coalesce ranges regardless of the gap size.
			t.Skip("coalesce size must be non-negative")
		case minRange > maxRange:
			t.Skip("invalid range")
		case numRanges > math.MaxInt32:
			t.Skip("skipping too many ranges")
		case dataSize > (1 << 30):
			t.Skip("skipping data sizes larger than 1GiB")
		case maxParallelism > runtime.NumCPU():
			t.Skip("skipping instances with too many goroutines")
		}

		rnd := rand.New(rand.NewSource(seed))

		testData := make([]byte, dataSize)
		rnd.Read(testData)

		ranges := make([]rangeio.Range, numRanges)
		for i := range ranges {
			// Pick a range to read anywhere within dataSize. The length will
			// always be trimmed up to the end of dataRange from the start of
			// the offset.
			startOffset := rnd.Intn(dataSize + 1)
			endOffset := startOffset + rnd.Intn(dataSize-startOffset+1)

			ranges[i] = rangeio.Range{
				Offset: int64(startOffset),
				Data:   make([]byte, endOffset-startOffset),
			}
		}

		pool, err := rangeio.NewBufferPool(rangeio.DefaultBufferPoolSize)
		require.NoError(t, err)
		cfg := rangeio.Config{
			MaxParallelism: maxParallelism,
			CoalesceSize:   coalesceSize,
			MinRangeSize:   minRange,
			MaxRangeSize:   maxRange,
			BufferPool:     pool,
		}
		ctx := rangeio.WithConfig(t.Context(), &cfg)
		err = rangeio.ReadRanges(ctx, byteRangeReader(testData), ranges)
		require.NoError(t, err)

		// Test that all of our ranges are correctly filled.
		for _, r := range ranges {
			expect := testData[r.Offset:min(len(testData), int(r.Offset+r.Len()))]
			assert.Equal(t, r.Data, expect, "range was not filled correctly")
		}
	})
}

func TestReadRanges(t *testing.T) {
	// Generate a random slice of 100 MiB
	rnd := rand.New(rand.NewSource(0))
	testData := make([]byte, 100*(1<<20))
	_, err := rnd.Read(testData)
	require.NoError(t, err)

	type testRange struct{ Off, Len int }

	tt := []struct {
		name   string
		ranges []testRange
	}{
		{
			name:   "full range",
			ranges: []testRange{{Off: 0, Len: len(testData)}},
		},
		{
			name:   "partial range (from start)",
			ranges: []testRange{{Off: 0, Len: len(testData) / 2}},
		},
		{
			name:   "partial range (from middle)",
			ranges: []testRange{{Off: len(testData) / 2, Len: len(testData) / 2}},
		},
		{
			name: "non-overlapping adjacent ranges",
			ranges: []testRange{
				{Off: 100, Len: 50}, // [100, 150)
				{Off: 150, Len: 50}, // [150, 200)
				{Off: 200, Len: 50}, // [200, 250)
			},
		},
		{
			name: "non-overlapping non-adjacent ranges",
			ranges: []testRange{
				{Off: 100, Len: 50},   // [100, 150)
				{Off: 1000, Len: 200}, // [1000, 1200)
				{Off: 5000, Len: 100}, // [5000, 5100)
			},
		},
		{
			name: "overlapping ranges",
			ranges: []testRange{
				{Off: 100, Len: 100}, // [100, 200)
				{Off: 150, Len: 100}, // [150, 250)
				{Off: 200, Len: 100}, // [200, 300)
			},
		},
		{
			name: "range overlaps multiple ranges",
			ranges: []testRange{
				{Off: 100, Len: 350}, // [100, 450)
				{Off: 150, Len: 100}, // [150, 250)
				{Off: 200, Len: 100}, // [200, 300)
			},
		},
		{
			name: "unsorted ranges",
			ranges: []testRange{
				{Off: 1000, Len: 100}, // [1000, 1100)
				{Off: 100, Len: 50},   // [100, 150)
				{Off: 500, Len: 75},   // [500, 575)
			},
		},
		{
			name: "duplicate ranges",
			ranges: []testRange{
				{Off: 500, Len: 100}, // [500, 600)
				{Off: 500, Len: 100}, // [500, 600)
			},
		},
		{
			name: "empty range",
			ranges: []testRange{
				{Off: 100, Len: 0},  // no data
				{Off: 200, Len: 50}, // [200, 250)
			},
		},
	}

	for _, tc := range tt {
		ranges := make([]rangeio.Range, len(tc.ranges))
		for i := range tc.ranges {
			ranges[i] = rangeio.Range{
				Offset: int64(tc.ranges[i].Off),
				Data:   make([]byte, tc.ranges[i].Len),
			}
		}

		t.Run(tc.name, func(t *testing.T) {
			err := rangeio.ReadRanges(t.Context(), byteRangeReader(testData), ranges)
			require.NoError(t, err)

			// Validate our ranges were read correctly.
			for _, r := range ranges {
				expect := testData[r.Offset:min(len(testData), int(r.Offset+r.Len()))]
				assert.Equal(t, expect, r.Data, "range was not filled correctly")
			}
		})
	}

	t.Run("fills the ranges of every call in a series of calls", func(t *testing.T) {
		pool, err := rangeio.NewBufferPool(rangeio.DefaultBufferPoolSize)
		require.NoError(t, err)
		tests := []struct {
			name string
			pool *rangeio.BufferPool
		}{
			{name: "fills the ranges when the config has a pool", pool: pool},
			{name: "fills the ranges when the config has no pool", pool: nil},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				cfg := rangeio.DefaultConfig()
				cfg.BufferPool = tc.pool
				ctx := rangeio.WithConfig(t.Context(), &cfg)
				rnd := rand.New(rand.NewSource(1))
				lengths := []int{10, 5_000, 100_000, 3 << 20, 12 << 20}

				for call := range 30 {
					ranges := make([]rangeio.Range, 1+rnd.Intn(8))
					for i := range ranges {
						length := lengths[rnd.Intn(len(lengths))]
						ranges[i] = rangeio.Range{
							Offset: int64(rnd.Intn(len(testData) - length)),
							Data:   make([]byte, length),
						}
					}

					require.NoError(t, rangeio.ReadRanges(ctx, byteRangeReader(testData), ranges), "call %d", call)

					for _, r := range ranges {
						require.Equal(t, testData[r.Offset:r.Offset+r.Len()], r.Data, "call %d: range was not filled correctly", call)
					}
				}
			})
		}
	})

	t.Run("fills the ranges of every call when concurrent calls share pooled buffers", func(t *testing.T) {
		const (
			workers = 8
			calls   = 50
		)
		pool, err := rangeio.NewBufferPool(rangeio.DefaultBufferPoolSize)
		require.NoError(t, err)
		cfg := rangeio.DefaultConfig()
		cfg.BufferPool = pool
		ctx := rangeio.WithConfig(t.Context(), &cfg)
		lengths := []int{10, 5_000, 100_000, 3 << 20}
		var (
			wg       sync.WaitGroup
			failures [workers]error
		)
		for worker := range workers {
			wg.Go(func() {
				rnd := rand.New(rand.NewSource(int64(worker)))
				for call := range calls {
					length := lengths[rnd.Intn(len(lengths))]
					offset := rnd.Intn(len(testData) - length - 2000)
					ranges := []rangeio.Range{
						{Offset: int64(offset), Data: make([]byte, length)},
						{Offset: int64(offset + length + 10), Data: make([]byte, 1000)},
					}

					if err := rangeio.ReadRanges(ctx, byteRangeReader(testData), ranges); err != nil {
						failures[worker] = fmt.Errorf("worker %d, call %d: %w", worker, call, err)
						return
					}
					for _, r := range ranges {
						if !bytes.Equal(testData[r.Offset:r.Offset+r.Len()], r.Data) {
							failures[worker] = fmt.Errorf("worker %d, call %d: range at offset %d was not filled correctly", worker, call, r.Offset)
							return
						}
					}
				}
			})
		}
		wg.Wait()

		require.NoError(t, errors.Join(failures[:]...))
	})

	t.Run("returns no error when a read of all the bytes returns an error", func(t *testing.T) {
		tests := []struct {
			name string
			err  error
		}{
			{name: "the reader returns io.EOF", err: io.EOF},
			{name: "the reader returns another error", err: errors.New("close failed")},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				reader := readerFunc(func(_ context.Context, r rangeio.Range) (int, error) { return len(r.Data), tc.err })
				ranges := []rangeio.Range{{Offset: 100, Data: make([]byte, 20)}}

				require.NoError(t, rangeio.ReadRanges(t.Context(), reader, ranges))
			})
		}
	})

	t.Run("returns an unexpected EOF error when a read ends before the end of its range", func(t *testing.T) {
		tests := []struct {
			name string
			n    int
			err  error
		}{
			{name: "the reader reads no byte and returns io.EOF", n: 0, err: io.EOF},
			{name: "the reader reads all bytes but one and returns io.EOF", n: 19, err: io.EOF},
			{name: "the reader reads some bytes and returns io.ErrUnexpectedEOF", n: 10, err: io.ErrUnexpectedEOF},
			{name: "the reader reads some bytes and returns an error that wraps io.EOF", n: 10, err: fmt.Errorf("get range: %w", io.EOF)},
			{name: "the reader reads some bytes and returns no error", n: 10, err: nil},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				reader := readerFunc(func(context.Context, rangeio.Range) (int, error) { return tc.n, tc.err })
				ranges := []rangeio.Range{{Offset: 100, Data: make([]byte, 20)}}

				err := rangeio.ReadRanges(t.Context(), reader, ranges)

				require.EqualError(t, err, fmt.Sprintf("read %d of 20 bytes at offset 100: unexpected EOF", tc.n))
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			})
		}
	})

	t.Run("cancels the reads in flight when a range ends after the end of the input", func(t *testing.T) {
		// The timeout makes the test fail, instead of hang, when ReadRanges does not cancel the second read.
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		ctx = rangeio.WithConfig(ctx, &rangeio.Config{MaxParallelism: 2, MaxRangeSize: 1 << 20, MinRangeSize: 1 << 20})

		// The first read waits for the second read to start, so the second read is in flight when the
		// first read fails.
		var (
			started   = make(chan struct{})
			stoppedBy error
		)
		reader := readerFunc(func(ctx context.Context, r rangeio.Range) (int, error) {
			if r.Offset == 0 {
				<-started
				return 0, io.EOF
			}
			close(started)
			<-ctx.Done()
			stoppedBy = ctx.Err()
			return 0, stoppedBy
		})
		ranges := []rangeio.Range{
			{Offset: 0, Data: make([]byte, 10)},
			{Offset: 100, Data: make([]byte, 10)},
		}

		err := rangeio.ReadRanges(ctx, reader, ranges)

		require.EqualError(t, err, "read 0 of 10 bytes at offset 0: unexpected EOF")
		require.ErrorIs(t, stoppedBy, context.Canceled)
	})

	t.Run("returns the error of the reader when it is not an EOF", func(t *testing.T) {
		storageErr := errors.New("storage failed")
		reader := readerFunc(func(context.Context, rangeio.Range) (int, error) { return 0, storageErr })
		ranges := []rangeio.Range{{Offset: 100, Data: make([]byte, 20)}}

		err := rangeio.ReadRanges(t.Context(), reader, ranges)

		require.EqualError(t, err, "storage failed")
		require.ErrorIs(t, err, storageErr)
	})

	poolTests := []struct {
		name         string
		ranges       []rangeio.Range
		maxIdleBytes int
		expectedIdle int
	}{
		{
			name:         "keeps the buffer in the pool when it fits in the limit",
			ranges:       []rangeio.Range{{Offset: 0, Data: make([]byte, 600<<10)}},
			maxIdleBytes: 1 << 20,
			expectedIdle: 600 << 10,
		},
		{
			name:         "drops the buffer when it does not fit in the limit",
			ranges:       []rangeio.Range{{Offset: 0, Data: make([]byte, 600<<10)}},
			maxIdleBytes: 512 << 10,
		},
		{
			name:         "keeps one buffer for each range when the ranges are far apart",
			ranges:       []rangeio.Range{{Offset: 0, Data: make([]byte, 600<<10)}, {Offset: 4 << 20, Data: make([]byte, 600<<10)}},
			maxIdleBytes: 4 << 20,
			expectedIdle: 1200 << 10,
		},
		{
			name:         "keeps every buffer of a range that it splits",
			ranges:       []rangeio.Range{{Offset: 0, Data: make([]byte, 3<<20)}},
			maxIdleBytes: 8 << 20,
			expectedIdle: 3 << 20,
		},
	}
	for _, tc := range poolTests {
		t.Run(tc.name, func(t *testing.T) {
			pool, err := rangeio.NewBufferPool(tc.maxIdleBytes)
			require.NoError(t, err)
			cfg := rangeio.DefaultConfig()
			cfg.BufferPool = pool

			require.NoError(t, rangeio.ReadRanges(rangeio.WithConfig(t.Context(), &cfg), byteRangeReader(make([]byte, 8<<20)), tc.ranges))

			require.Equal(t, tc.expectedIdle, pool.IdleBytes())
		})
	}

	t.Run("reuses the idle buffer of a call in a call with another config that holds the same pool", func(t *testing.T) {
		pool, err := rangeio.NewBufferPool(rangeio.DefaultBufferPoolSize)
		require.NoError(t, err)
		first, second := rangeio.DefaultConfig(), rangeio.DefaultConfig()
		first.BufferPool, second.BufferPool = pool, pool
		reader := byteRangeReader(make([]byte, 8<<20))

		require.NoError(t, rangeio.ReadRanges(rangeio.WithConfig(t.Context(), &first), reader, []rangeio.Range{{Offset: 0, Data: make([]byte, 600<<10)}}))
		require.NoError(t, rangeio.ReadRanges(rangeio.WithConfig(t.Context(), &second), reader, []rangeio.Range{{Offset: 0, Data: make([]byte, 600<<10)}}))

		require.Equal(t, 600<<10, pool.IdleBytes())
	})

	t.Run("returns the buffers to the pool when a read fails", func(t *testing.T) {
		pool, err := rangeio.NewBufferPool(rangeio.DefaultBufferPoolSize)
		require.NoError(t, err)
		cfg := rangeio.DefaultConfig()
		cfg.BufferPool = pool
		reader := readerFunc(func(context.Context, rangeio.Range) (int, error) { return 0, errors.New("storage failed") })

		err = rangeio.ReadRanges(rangeio.WithConfig(t.Context(), &cfg), reader, []rangeio.Range{{Offset: 0, Data: make([]byte, 600<<10)}})

		require.EqualError(t, err, "storage failed")
		require.Equal(t, 600<<10, pool.IdleBytes())
	})
}

func TestWithFallbackConfig(t *testing.T) {
	newConfig := func(t *testing.T) (*rangeio.Config, *rangeio.BufferPool) {
		pool, err := rangeio.NewBufferPool(rangeio.DefaultBufferPoolSize)
		require.NoError(t, err)
		cfg := rangeio.DefaultConfig()
		cfg.BufferPool = pool
		return &cfg, pool
	}
	read := func(t *testing.T, ctx context.Context) {
		require.NoError(t, rangeio.ReadRanges(ctx, byteRangeReader(make([]byte, 100)), []rangeio.Range{{Offset: 0, Data: make([]byte, 100)}}))
	}

	t.Run("reads with the fallback config when the context holds no config", func(t *testing.T) {
		fallbackCfg, fallbackPool := newConfig(t)

		read(t, rangeio.WithFallbackConfig(t.Context(), fallbackCfg))

		require.Positive(t, fallbackPool.IdleBytes())
	})

	t.Run("reads with the config of the context when the context holds one", func(t *testing.T) {
		fallbackCfg, fallbackPool := newConfig(t)
		ctxCfg, ctxPool := newConfig(t)

		read(t, rangeio.WithFallbackConfig(rangeio.WithConfig(t.Context(), ctxCfg), fallbackCfg))

		require.Positive(t, ctxPool.IdleBytes())
		require.Zero(t, fallbackPool.IdleBytes())
	})
}

func TestDefaultConfigWithBufferPool(t *testing.T) {
	t.Run("returns the default config with a buffer pool of the given limit", func(t *testing.T) {
		got, err := rangeio.DefaultConfigWithBufferPool(16 << 20)

		require.NoError(t, err)
		require.Equal(t, 16<<20, got.BufferPool.MaxIdleBytes())
		got.BufferPool = nil
		require.Equal(t, rangeio.DefaultConfig(), got)
	})

	t.Run("returns a buffer pool when the limit is the minimum buffer size", func(t *testing.T) {
		got, err := rangeio.DefaultConfigWithBufferPool(rangeio.MinBufferSize)

		require.NoError(t, err)
		require.Equal(t, rangeio.MinBufferSize, got.BufferPool.MaxIdleBytes())
	})

	t.Run("returns an error when the limit is zero", func(t *testing.T) {
		_, err := rangeio.DefaultConfigWithBufferPool(0)

		require.EqualError(t, err, "creating the range buffer pool: the maximum idle size of a buffer pool is 0 bytes, below the minimum of 65536 bytes")
	})

	t.Run("returns an error when the limit is below the minimum buffer size", func(t *testing.T) {
		_, err := rangeio.DefaultConfigWithBufferPool(rangeio.MinBufferSize - 1)

		require.EqualError(t, err, "creating the range buffer pool: the maximum idle size of a buffer pool is 65535 bytes, below the minimum of 65536 bytes")
	})

	t.Run("clamps a limit above the largest int to the largest int", func(t *testing.T) {
		got, err := rangeio.DefaultConfigWithBufferPool(math.MaxUint64)

		require.NoError(t, err)
		require.Equal(t, math.MaxInt, got.BufferPool.MaxIdleBytes())
	})

	t.Run("returns a new buffer pool on every call", func(t *testing.T) {
		first, err := rangeio.DefaultConfigWithBufferPool(rangeio.DefaultBufferPoolSize)
		require.NoError(t, err)
		second, err := rangeio.DefaultConfigWithBufferPool(rangeio.DefaultBufferPoolSize)
		require.NoError(t, err)

		require.NotSame(t, first.BufferPool, second.BufferPool)
	})
}

type readerFunc func(ctx context.Context, r rangeio.Range) (int, error)

func (f readerFunc) ReadRange(ctx context.Context, r rangeio.Range) (int, error) { return f(ctx, r) }

type byteRangeReader []byte

var _ rangeio.Reader = (byteRangeReader)(nil)

func (b byteRangeReader) ReadRange(_ context.Context, r rangeio.Range) (int, error) {
	if r.Offset >= int64(len(b)) {
		return 0, io.EOF
	}

	availBytes := len(b) - int(r.Offset)
	adjustedLength := min(availBytes, len(r.Data))

	n := copy(r.Data, b[r.Offset:int(r.Offset)+adjustedLength])
	if n != adjustedLength {
		return n, fmt.Errorf("unexpected short read")
	} else if n < len(r.Data) {
		return n, io.EOF
	}

	return n, nil
}
