package distributor

import (
	"sync"
	"time"
)

const (
	// bytesPerShard is how many bytes of a stream all distributors together
	// send to one shard before it rotates to the next. Each distributor uses
	// its share: bytesPerShard divided by the number of healthy distributors.
	bytesPerShard = 600 * 1024 * 1024

	// byteShardWindow is how long a distributor accumulates bytes for a stream
	// before it resets back to shard 0.
	byteShardWindow = time.Hour

	byteShardStripes = 1 << 10
)

type byteShardKey struct {
	tenant string
	hash   uint64
}

type byteShardStripe struct {
	mtx   sync.Mutex
	epoch int64
	bytes map[byteShardKey]uint64
	// Padding to avoid multiple locks being on the same cache line.
	_ [40]byte
}

// ByteShardTracker counts the bytes this distributor has received for each
// stream during the current window and maps that count to a shard number: the
// first shardSize bytes are shard 0, the next shardSize are shard 1, and so
// on. All counts reset when the window ends.
//
// The counts are local to the distributor. Each distributor sees only its share
// of a stream's traffic, so shardSize is bytesPerShard divided by the number of
// healthy distributors. The shard numbers are an approximation and different
// distributors rotate independently. If the number of healthy distributors
// changes during a window, shardSize changes with it and a stream's shard can
// jump or move back.
type ByteShardTracker struct {
	stripes []byteShardStripe
	window  time.Duration
	size    func() uint64
	now     func() time.Time
}

// NewByteShardTracker creates a tracker that moves a stream to the next shard
// every bytesPerShard/healthyDistributors bytes and resets every
// byteShardWindow. healthyDistributors returns the number of healthy
// distributors in the ring. If it is nil or returns less than 1, one
// distributor is assumed.
func NewByteShardTracker(healthyDistributors func() int) *ByteShardTracker {
	return newByteShardTracker(func() uint64 {
		n := 1
		if healthyDistributors != nil {
			n = max(1, healthyDistributors())
		}
		return max(1, bytesPerShard/uint64(n))
	}, byteShardWindow, time.Now)
}

func newByteShardTracker(size func() uint64, window time.Duration, now func() time.Time) *ByteShardTracker {
	t := &ByteShardTracker{
		stripes: make([]byteShardStripe, byteShardStripes),
		window:  window,
		size:    size,
		now:     now,
	}
	for i := range t.stripes {
		t.stripes[i].bytes = make(map[byteShardKey]uint64)
	}
	return t
}

// Record adds n bytes to the stream's count for the current window and returns
// the shard the push belongs to. The shard is determined by the count before n
// is added, so a push that crosses a boundary stays whole in the shard it
// started in.
//
// Windows are aligned to the wall clock (e.g. on the hour) so distributors
// reset at the same time.
func (t *ByteShardTracker) Record(tenant string, streamHash uint64, n int) int {
	epoch := t.now().UnixNano() / int64(t.window)

	s := &t.stripes[streamHash&(byteShardStripes-1)]
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if s.epoch != epoch {
		// A new window has started. Drop everything in this stripe, which also
		// frees streams that stopped sending.
		clear(s.bytes)
		s.epoch = epoch
	}

	size := t.size()
	k := byteShardKey{tenant: tenant, hash: streamHash}
	before := s.bytes[k]
	if n > 0 {
		s.bytes[k] = before + uint64(n)
	}
	return int(before / size)
}
