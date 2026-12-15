package rangeio

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

const unlimited = math.MaxInt

func TestBufferPool_Get(t *testing.T) {
	t.Run("returns nil when the size is not positive", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}

		require.Nil(t, p.Get(0))
		require.Nil(t, p.Get(-1))
	})

	t.Run("returns a buffer of the requested length and capacity when the size is at least the minimum", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}

		buf := p.Get(100 << 10)

		require.Len(t, buf, 100<<10)
		require.Equal(t, 100<<10, cap(buf))
	})

	t.Run("returns a buffer with the minimum capacity when the size is below the minimum", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}

		buf := p.Get(10)

		require.Len(t, buf, 10)
		require.Equal(t, MinBufferSize, cap(buf))
	})

	t.Run("reuses an idle buffer of the same size", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(1 << 20)
		p.Put(buf)

		got := p.Get(1 << 20)

		require.True(t, sameBuffer(buf, got))
		require.Len(t, got, 1<<20)
		require.Zero(t, p.idleBytes)
		require.Empty(t, p.free)
	})

	t.Run("reuses an idle buffer that is larger than the call and at most twice its size", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(1 << 20)
		p.Put(buf)

		got := p.Get(600 << 10)

		require.True(t, sameBuffer(buf, got))
		require.Len(t, got, 600<<10)
		require.Equal(t, 1<<20, cap(got))
	})

	t.Run("reuses an idle buffer that is exactly twice the size of the call", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(1 << 20)
		p.Put(buf)

		got := p.Get(512 << 10)

		require.True(t, sameBuffer(buf, got))
	})

	t.Run("does not reuse an idle buffer that is one byte above twice the size of the call", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(1<<20 + 1)
		p.Put(buf)

		got := p.Get(512 << 10)

		require.False(t, sameBuffer(buf, got))
	})

	t.Run("does not reuse an idle buffer that is more than twice the size of the call", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(1 << 20)
		p.Put(buf)

		got := p.Get(256 << 10)

		require.False(t, sameBuffer(buf, got))
		require.Equal(t, 256<<10, cap(got))
		require.Equal(t, int64(1<<20), p.idleBytes)
	})

	t.Run("does not reuse an idle buffer that is smaller than the call", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(1 << 20)
		p.Put(buf)

		got := p.Get(2 << 20)

		require.False(t, sameBuffer(buf, got))
		require.Equal(t, int64(1<<20), p.idleBytes)
	})

	t.Run("takes the smallest idle buffer that fits", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		small, middle, large := p.Get(128<<10), p.Get(160<<10), p.Get(192<<10)
		p.Put(large)
		p.Put(small)
		p.Put(middle)

		got := p.Get(100 << 10)

		require.True(t, sameBuffer(small, got))
	})

	t.Run("reuses an idle buffer of the minimum capacity for a call under the minimum", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(10)
		p.Put(buf)

		got := p.Get(MinBufferSize - 1)

		require.True(t, sameBuffer(buf, got))
	})

	t.Run("does not reuse a large idle buffer for a call far below the minimum size", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(1 << 20)
		p.Put(buf)

		got := p.Get(10)

		require.False(t, sameBuffer(buf, got))
		require.Equal(t, MinBufferSize, cap(got))
	})

	t.Run("reuses an idle buffer of the minimum capacity when the call is for 10 bytes", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(10)
		p.Put(buf)

		got := p.Get(10)

		require.True(t, sameBuffer(buf, got))
	})

	t.Run("does not reuse an idle buffer one byte above the minimum capacity when the call is for 10 bytes", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(MinBufferSize + 1)
		p.Put(buf)

		got := p.Get(10)

		require.False(t, sameBuffer(buf, got))
	})

	t.Run("reuses an idle buffer of the largest pooled size", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(maxPooledBufferSize)
		p.Put(buf)

		got := p.Get(maxPooledBufferSize)

		require.True(t, sameBuffer(buf, got))
	})

	t.Run("takes the largest idle buffer when it is the only one that fits", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		small, large := p.Get(128<<10), p.Get(200<<10)
		p.Put(small)
		p.Put(large)

		got := p.Get(150 << 10)

		require.True(t, sameBuffer(large, got))
		require.Len(t, p.free, 1)
		require.True(t, sameBuffer(small, p.free[0].buf))
	})

	t.Run("hands out idle buffers of the same capacity one at a time", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		first, second := p.Get(1<<20), p.Get(1<<20)
		p.Put(first)
		p.Put(second)

		gotFirst, gotSecond := p.Get(1<<20), p.Get(1<<20)

		require.False(t, sameBuffer(gotFirst, gotSecond))
		require.True(t, sameBuffer(first, gotFirst) || sameBuffer(first, gotSecond))
		require.True(t, sameBuffer(second, gotFirst) || sameBuffer(second, gotSecond))
		require.Zero(t, p.idleBytes)
		require.Empty(t, p.free)
	})

	t.Run("keeps the other idle buffers when a call takes one from the middle", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		small, middle, large := p.Get(128<<10), p.Get(256<<10), p.Get(512<<10)
		p.Put(small)
		p.Put(middle)
		p.Put(large)

		gotMiddle := p.Get(256 << 10)
		gotSmall := p.Get(128 << 10)
		gotLarge := p.Get(512 << 10)

		require.True(t, sameBuffer(middle, gotMiddle))
		require.True(t, sameBuffer(small, gotSmall))
		require.True(t, sameBuffer(large, gotLarge))
		require.Zero(t, p.idleBytes)
		require.Empty(t, p.free)
	})

	t.Run("hands out an idle buffer to one call only", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(1 << 20)
		p.Put(buf)

		first, second := p.Get(1<<20), p.Get(1<<20)

		require.True(t, sameBuffer(buf, first))
		require.False(t, sameBuffer(first, second))
	})

	t.Run("does not give the same buffer to concurrent callers and keeps the idle capacity within the limit", func(t *testing.T) {
		const (
			workers    = 8
			iterations = 300
			limit      = 1 << 20
		)
		var (
			p        = &BufferPool{maxIdleBytes: limit}
			wg       sync.WaitGroup
			failures [workers]error
		)
		for worker := range workers {
			wg.Go(func() {
				rnd := rand.New(rand.NewSource(int64(worker)))
				for range iterations {
					size := 1 + rnd.Intn(256<<10)
					buf := p.Get(size)

					id := byte(worker + 1)
					for j := range buf {
						buf[j] = id
					}
					runtime.Gosched()
					if len(buf) != size || slices.ContainsFunc(buf, func(b byte) bool { return b != id }) {
						failures[worker] = fmt.Errorf("worker %d: buffer of %d bytes was changed by another caller", worker, size)
						return
					}

					p.Put(buf)
				}
			})
		}
		wg.Wait()

		require.NoError(t, errors.Join(failures[:]...))

		var total int64
		for _, idle := range p.free {
			total += int64(cap(idle.buf))
		}
		require.Equal(t, total, p.idleBytes)
		require.True(t, slices.IsSortedFunc(p.free, func(a, b idleBuffer) int { return cmp.Compare(cap(a.buf), cap(b.buf)) }))
		require.LessOrEqual(t, p.idleBytes, int64(limit))
	})

	t.Run("returns a buffer of exactly the requested size when the pool is the zero value", func(t *testing.T) {
		var p BufferPool

		buf := p.Get(10)

		require.Len(t, buf, 10)
		require.Equal(t, 10, cap(buf))
	})
}

func TestBufferPool_Put(t *testing.T) {
	t.Run("does not keep a buffer above the largest pooled size", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}

		buf := p.Get(maxPooledBufferSize + 1)
		p.Put(buf)

		require.Len(t, buf, maxPooledBufferSize+1)
		require.Zero(t, p.idleBytes)
		require.Empty(t, p.free)
	})

	t.Run("keeps the idle buffers sorted by capacity when calls put and take them in any order", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		sizes := []int{300 << 10, 100 << 10, 500 << 10, 100 << 10, 200 << 10, MinBufferSize, 400 << 10}
		bufs := make([][]byte, len(sizes))
		for i, size := range sizes {
			bufs[i] = p.Get(size)
		}

		for _, buf := range bufs {
			p.Put(buf)
		}
		p.Get(200 << 10)
		p.Get(MinBufferSize)

		got := make([]int, len(p.free))
		for i, idle := range p.free {
			got[i] = cap(idle.buf)
		}
		require.Equal(t, []int{100 << 10, 100 << 10, 300 << 10, 400 << 10, 500 << 10}, got)
	})

	t.Run("keeps a buffer of the largest pooled size", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}
		buf := p.Get(maxPooledBufferSize)

		p.Put(buf)

		require.Equal(t, int64(maxPooledBufferSize), p.idleBytes)
		require.Len(t, p.free, 1)
	})

	t.Run("drops the idle buffer that is idle longest when a buffer would raise the idle capacity above the limit", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: 1 << 20}
		first, second := p.Get(768<<10), p.Get(512<<10)

		p.Put(first)
		p.Put(second)

		require.Equal(t, int64(512<<10), p.idleBytes)
		require.Len(t, p.free, 1)
		require.True(t, sameBuffer(second, p.free[0].buf))
	})

	t.Run("drops as many idle buffers as the returning buffer needs, oldest first", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: 1 << 20}
		a, b, c, d := p.Get(256<<10), p.Get(256<<10), p.Get(256<<10), p.Get(256<<10)
		large := p.Get(600 << 10)
		p.Put(a)
		p.Put(b)
		p.Put(c)
		p.Put(d)

		p.Put(large)

		require.Equal(t, int64(856<<10), p.idleBytes)
		require.Len(t, p.free, 2)
		require.True(t, sameBuffer(d, p.free[0].buf))
		require.True(t, sameBuffer(large, p.free[1].buf))
	})

	t.Run("keeps no buffer and does not loop when the idle capacity counter stays above the limit after every eviction", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: 1 << 20}
		p.Put(make([]byte, 128<<10))
		p.Put(make([]byte, 128<<10))
		p.idleBytes += 8 << 20

		p.Put(make([]byte, 128<<10))

		require.Empty(t, p.free)
	})

	t.Run("drops the oldest buffer when the pool holds exactly as many idle buffers as the sample size", func(t *testing.T) {
		for range 100 {
			p := &BufferPool{maxIdleBytes: 1000 << 10}
			bufs := make([][]byte, evictionSamples)
			for i := range bufs {
				bufs[i] = p.Get(200 << 10)
			}
			for _, buf := range bufs {
				p.Put(buf)
			}

			p.Put(make([]byte, 200<<10))

			require.Len(t, p.free, evictionSamples)
			for _, idle := range p.free {
				require.False(t, sameBuffer(bufs[0], idle.buf))
			}
		}
	})

	t.Run("drops every old large buffer after enough puts of small buffers when the pool holds more idle buffers than the sample size", func(t *testing.T) {
		const limit = 8 << 20
		p := &BufferPool{maxIdleBytes: limit}
		for range 8 {
			p.Put(make([]byte, 1<<20))
		}

		for range 2000 {
			p.Put(make([]byte, 100<<10))
		}

		require.LessOrEqual(t, p.idleBytes, int64(limit))
		for _, idle := range p.free {
			require.Equal(t, 100<<10, cap(idle.buf))
		}
	})

	t.Run("counts the time a buffer went idle as its age when a call takes it and puts it back", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: 1 << 20}
		first, second := p.Get(512<<10), p.Get(256<<10)
		p.Put(first)
		p.Put(second)
		p.Put(p.Get(512 << 10))

		p.Put(make([]byte, 400<<10))

		require.Equal(t, int64(912<<10), p.idleBytes)
		require.Len(t, p.free, 2)
		require.True(t, sameBuffer(first, p.free[1].buf))
	})

	t.Run("serves calls for small buffers after the pool held only large buffers", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: 1 << 20}
		p.Put(p.Get(1 << 20))
		small := p.Get(100 << 10)
		require.Equal(t, int64(1<<20), p.idleBytes)

		p.Put(small)
		got := p.Get(100 << 10)

		require.True(t, sameBuffer(small, got))
		require.Zero(t, p.idleBytes)
	})

	t.Run("drops a buffer that is larger than the limit and keeps the idle buffers", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: 1 << 20}
		idle := p.Get(512 << 10)
		p.Put(idle)

		p.Put(make([]byte, 2<<20))

		require.Equal(t, int64(512<<10), p.idleBytes)
		require.Len(t, p.free, 1)
		require.True(t, sameBuffer(idle, p.free[0].buf))
	})

	t.Run("keeps a buffer that raises the idle capacity to exactly the limit", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: 1 << 20}
		first, second := p.Get(512<<10), p.Get(512<<10)

		p.Put(first)
		p.Put(second)

		require.Equal(t, int64(1<<20), p.idleBytes)
		require.Len(t, p.free, 2)
	})

	t.Run("keeps no buffer with a capacity below the minimum", func(t *testing.T) {
		p := &BufferPool{maxIdleBytes: unlimited}

		p.Put(nil)
		p.Put([]byte{})
		p.Put(make([]byte, 10))
		p.Put(make([]byte, 0, MinBufferSize-1))

		require.Zero(t, p.idleBytes)
		require.Empty(t, p.free)
	})

	t.Run("keeps no buffer when the pool is the zero value", func(t *testing.T) {
		var p BufferPool

		p.Put(make([]byte, 100<<10))

		require.Zero(t, p.IdleBytes())
	})

	t.Run("prefers to drop old buffers when the pool holds more idle buffers than the sample size", func(t *testing.T) {
		const (
			idleBuffers    = 400
			oldBuffers     = 200
			puts           = 300
			survivorsLimit = 55
		)
		p := &BufferPool{maxIdleBytes: idleBuffers * MinBufferSize}
		old := make(map[*byte]struct{}, oldBuffers)
		for i := range idleBuffers {
			buf := make([]byte, MinBufferSize)
			if i < oldBuffers {
				old[&buf[0]] = struct{}{}
			}
			p.Put(buf)
		}

		for range puts {
			p.Put(make([]byte, MinBufferSize))
		}

		var survivors int
		for _, entry := range p.free {
			if _, ok := old[&entry.buf[:1][0]]; ok {
				survivors++
			}
		}
		require.Len(t, p.free, idleBuffers)
		require.Less(t, survivors, survivorsLimit)
	})
}

func TestNewBufferPool(t *testing.T) {
	t.Run("returns an empty pool with the requested maximum idle size when it is the minimum buffer size", func(t *testing.T) {
		p, err := NewBufferPool(MinBufferSize)

		require.NoError(t, err)
		require.Equal(t, MinBufferSize, p.MaxIdleBytes())
		require.Zero(t, p.IdleBytes())
	})

	t.Run("returns an empty pool with the requested maximum idle size when it is the largest int", func(t *testing.T) {
		p, err := NewBufferPool(math.MaxInt)

		require.NoError(t, err)
		require.Equal(t, math.MaxInt, p.MaxIdleBytes())
	})

	tests := []struct {
		name         string
		maxIdleBytes int
	}{
		{name: "returns an error when the maximum idle size is one byte below the minimum buffer size", maxIdleBytes: MinBufferSize - 1},
		{name: "returns an error when the maximum idle size is zero", maxIdleBytes: 0},
		{name: "returns an error when the maximum idle size is negative", maxIdleBytes: -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewBufferPool(tc.maxIdleBytes)

			require.EqualError(t, err, fmt.Sprintf("the maximum idle size of a buffer pool is %d bytes, below the minimum of 65536 bytes", tc.maxIdleBytes))
			require.Nil(t, p)
		})
	}
}

func TestBufferPool_IdleBytes(t *testing.T) {
	t.Run("returns the total capacity of the idle buffers", func(t *testing.T) {
		p, err := NewBufferPool(unlimited)
		require.NoError(t, err)
		first, second := p.Get(100<<10), p.Get(200<<10)

		p.Put(first)
		p.Put(second)

		require.Equal(t, 300<<10, p.IdleBytes())
	})

	t.Run("excludes the buffers that callers hold", func(t *testing.T) {
		p, err := NewBufferPool(unlimited)
		require.NoError(t, err)
		p.Put(p.Get(100 << 10))

		_ = p.Get(100 << 10)

		require.Zero(t, p.IdleBytes())
	})
}

// sameBuffer reports whether a and b start at the same address. Both must have a
// capacity of at least one byte.
func sameBuffer(a, b []byte) bool {
	return &a[:1][0] == &b[:1][0]
}
