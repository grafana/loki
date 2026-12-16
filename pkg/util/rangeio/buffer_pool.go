package rangeio

import (
	"cmp"
	"fmt"
	"math/rand/v2" //#nosec G404 -- Eviction sampling is not security-sensitive. -- nosemgrep: math-random-used
	"slices"
	"sync"
)

const (
	// DefaultBufferPoolSize is the default limit of a [BufferPool]: 64 MiB. A
	// higher limit saves allocations and raises the memory that idle buffers
	// hold.
	DefaultBufferPoolSize = 64 << 20

	// maxPooledBufferSize is the largest buffer that goes back to the pool. A
	// larger buffer is used once and then dropped.
	//
	// Without this maximum, one large buffer could take most of the idle
	// capacity. Returning it could also drop many small buffers.
	maxPooledBufferSize = 8 << 20 // 8 MiB

	// MinBufferSize is the smallest capacity that a pool keeps.
	//
	// When Get allocates a buffer for fewer than MinBufferSize bytes, the buffer
	// has this capacity. A later call for any smaller size can then reuse it. A
	// pool with a limit of 0 allocates the exact size.
	//
	// This bounds the number of idle buffers by the limit of the pool divided
	// by MinBufferSize. That number bounds the cost of Get and Put.
	//
	// [NewBufferPool] rejects a limit below MinBufferSize.
	MinBufferSize = 64 << 10 // 64 KiB

	// maxBufferSlackFactor limits how much larger an idle buffer can be than the
	// call that takes it. The capacity must be at most maxBufferSlackFactor times
	// the size of the call. Without this limit, a small call could hold a large
	// buffer.
	//
	// The limit does not apply to a buffer with a capacity of MinBufferSize.
	// That buffer can serve any call for MinBufferSize bytes or fewer.
	maxBufferSlackFactor = 2

	// evictionSamples is how many random picks the pool makes when it must drop
	// an idle buffer. It drops the oldest picked buffer. A pick can repeat.
	//
	// Finding the oldest of all idle buffers would read the whole free list on
	// each eviction. Few picks keep the cost low and still drop an old buffer in
	// most cases. A pool with at most this many idle buffers compares all of
	// them.
	evictionSamples = 5
)

// BufferPool keeps idle buffers for reuse. [BufferPool.Get] takes a buffer and
// [BufferPool.Put] gives it back.
//
// Get takes the smallest idle buffer that fits. When no idle buffer fits, Get
// allocates a new buffer.
//
// A buffer fits a call of Get for size bytes when its capacity is:
//   - at least size.
//   - at most the larger of size times maxBufferSlackFactor and MinBufferSize.
//
// The idle buffers never hold more capacity than the limit of the pool. When a
// returning buffer would raise the idle capacity above the limit, the pool
// first drops idle buffers. It prefers the buffers that have been idle longest.
// This keeps the pool useful when the sizes of the calls change.
//
// A BufferPool never releases idle buffers by itself. Unlike [sync.Pool], it has
// no garbage collector hook, so time and memory pressure do not shrink it. Put
// drops an idle buffer only to make room for a returning one. The pool keeps
// idle buffers, up to the limit, until the pool becomes unreachable. Keep the
// lifetime of a pool short, for example the duration of one compaction task.
//
// A BufferPool is safe for concurrent use.
//
// Create a BufferPool with [NewBufferPool]. The zero value has a limit of 0. It
// keeps no buffer, and its Get always allocates the exact size.
type BufferPool struct {
	maxIdleBytes int

	// mu guards free, idleBytes and nextSeq.
	mu sync.Mutex
	// free holds the idle buffers, sorted by ascending capacity.
	free []idleBuffer
	// idleBytes is the total capacity of the buffers in free.
	idleBytes int64
	// nextSeq is the sequence number of the next buffer that Put keeps. It
	// orders the idle buffers by age.
	nextSeq uint64
}

type idleBuffer struct {
	buf []byte
	// seq is the value of BufferPool.nextSeq when the buffer became idle. The
	// lowest seq is the oldest buffer.
	seq uint64
}

// NewBufferPool returns an empty pool. maxIdleBytes is the limit of the pool:
// the maximum total capacity of its idle buffers.
//
// NewBufferPool returns an error when maxIdleBytes is below [MinBufferSize].
func NewBufferPool(maxIdleBytes int) (*BufferPool, error) {
	if maxIdleBytes < MinBufferSize {
		return nil, fmt.Errorf("the maximum idle size of a buffer pool is %d bytes, below the minimum of %d bytes", maxIdleBytes, MinBufferSize)
	}
	return &BufferPool{maxIdleBytes: maxIdleBytes}, nil
}

// MaxIdleBytes returns the limit of the pool.
func (p *BufferPool) MaxIdleBytes() int {
	return p.maxIdleBytes
}

// IdleBytes returns the total capacity of the idle buffers.
func (p *BufferPool) IdleBytes() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return int(p.idleBytes)
}

// Get returns a buffer of length size. Its content is undefined. The buffer can
// hold bytes that an earlier caller wrote.
//
// Get returns nil when size is not positive. A new buffer for fewer than
// MinBufferSize bytes has a capacity of MinBufferSize. A pool with a limit of 0
// always allocates the exact size.
//
// The caller owns the buffer until it passes the buffer to [BufferPool.Put]. A
// caller that never calls Put loses only the reuse of the buffer.
func (p *BufferPool) Get(size int) []byte {
	if size <= 0 {
		return nil
	}
	// The pool never keeps a buffer above maxPooledBufferSize, and it keeps no
	// buffer when its limit is 0. No idle buffer can serve this call. Skip the
	// lock and the search. Allocate the exact size, because Put would drop this
	// buffer and spare capacity could never be reused.
	if size > maxPooledBufferSize || p.maxIdleBytes == 0 {
		return make([]byte, size)
	}

	if buf := p.take(size); buf != nil {
		return buf[:size]
	}
	return make([]byte, size, max(size, MinBufferSize))
}

// take removes the smallest idle buffer that fits a call of size bytes and
// returns it. It returns nil when no idle buffer fits.
func (p *BufferPool) take(size int) []byte {
	maxCap := max(maxBufferSlackFactor*size, MinBufferSize)

	p.mu.Lock()
	defer p.mu.Unlock()

	// free is sorted, so the first buffer with a capacity of at least size is
	// the smallest one that fits.
	i, _ := slices.BinarySearchFunc(p.free, size, compareCap)
	if i == len(p.free) || cap(p.free[i].buf) > maxCap {
		return nil
	}

	buf := p.free[i].buf
	p.free = slices.Delete(p.free, i, i+1)
	p.idleBytes -= int64(cap(buf))
	return buf
}

// Put gives buf back to the pool. The caller must not use buf afterwards. The
// caller must not put it twice, because two later calls of Get would then
// share the buffer.
//
// Put accepts a buffer that did not come from [BufferPool.Get]. Put drops buf
// instead of keeping it when:
//   - buf has a capacity below MinBufferSize. This includes the nil from Get.
//   - buf has a capacity above maxPooledBufferSize.
//   - buf has a capacity above the limit of the pool.
//
// Put drops idle buffers when keeping buf would raise the idle capacity above
// the limit. It drops only as many as needed, and prefers the buffers that have
// been idle longest.
func (p *BufferPool) Put(buf []byte) {
	c := cap(buf)
	if c < MinBufferSize || c > maxPooledBufferSize || c > p.maxIdleBytes {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	// c is at most the limit, so len(p.free) evictions are enough: the pool is
	// then empty. The idle capacity counter is never wrong in correct code. The
	// bound protects against potential bugs in the counter, which would make the
	// loop evict from an empty pool. Keep no buffer then, so that the pool never
	// exceeds its limit.
	for range len(p.free) {
		if p.idleBytes+int64(c) <= int64(p.maxIdleBytes) {
			break
		}
		p.evictOldestSampledLocked()
	}
	if p.idleBytes+int64(c) > int64(p.maxIdleBytes) {
		return
	}

	i, _ := slices.BinarySearchFunc(p.free, c, compareCap)
	p.free = slices.Insert(p.free, i, idleBuffer{buf: buf[:0], seq: p.nextSeq})
	p.nextSeq++
	p.idleBytes += int64(c)
}

// evictOldestSampledLocked drops the oldest of evictionSamples random picks
// from the idle buffers. A pick can repeat. It compares all idle buffers when
// there are at most evictionSamples. The caller must hold p.mu and p.free must
// not be empty.
func (p *BufferPool) evictOldestSampledLocked() {
	var oldest int
	if n := len(p.free); n <= evictionSamples {
		for i := 1; i < n; i++ {
			if p.free[i].seq < p.free[oldest].seq {
				oldest = i
			}
		}
	} else {
		oldest = rand.IntN(n)
		for range evictionSamples - 1 {
			if i := rand.IntN(n); p.free[i].seq < p.free[oldest].seq {
				oldest = i
			}
		}
	}

	p.idleBytes -= int64(cap(p.free[oldest].buf))
	p.free = slices.Delete(p.free, oldest, oldest+1)
}

func compareCap(b idleBuffer, c int) int {
	return cmp.Compare(cap(b.buf), c)
}
