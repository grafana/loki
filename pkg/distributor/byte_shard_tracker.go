package distributor

import (
	"math"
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

// byteShardState is the per-stream state kept for the current window.
type byteShardState struct {
	// bytes received for the stream in this window.
	bytes uint64
	// pushes received since the stream entered its current stage. Pushes are
	// spread round-robin over the shards of the stage.
	pushes uint64
	// stage is the stage the stream was last in.
	stage uint64
}

type byteShardStripe struct {
	mtx     sync.Mutex
	epoch   int64
	streams map[byteShardKey]*byteShardState
	// Padding to avoid multiple locks being on the same cache line.
	_ [40]byte
}

// ByteShardTracker counts the bytes this distributor has received for each
// stream during the current window and maps that count to a shard number.
//
// Shards are created in stages. Stage k has k shards that fill in parallel, each
// up to shardSize bytes, so stage k covers k*shardSize bytes:
//
//	stage 1: shard 0 (no shard)  (first shardSize bytes, no shard label)
//	stage 2: shards 1 and 2      (next 2*shardSize bytes)
//	stage 3: shards 3, 4 and 5   (next 3*shardSize bytes)
//
// Shard 0 is special: it means the stream is not sharded.
//
// A shard number is never reused once its stage is over, until the window ends
// and all counts reset. Within a stage, pushes are spread round-robin over the
// shards, so the shards fill at about the same rate.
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
		t.stripes[i].streams = make(map[byteShardKey]*byteShardState)
	}
	return t
}

// Record adds n bytes to the stream's count for the current window and returns
// the shard the push belongs to. Shard 0 means the stream is not sharded. The stage is determined by the count before n
// is added, so a push that crosses a stage boundary stays whole in the stage it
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
		clear(s.streams)
		s.epoch = epoch
	}

	k := byteShardKey{tenant: tenant, hash: streamHash}
	st := s.streams[k]
	if st == nil {
		st = &byteShardState{}
		s.streams[k] = st
	}

	stage := byteShardStage(st.bytes / t.size())
	if stage != st.stage {
		st.stage = stage
		st.pushes = 0
	}
	// The first shard of stage k is the number of shards in earlier stages,
	// k*(k-1)/2. Stage 1 has one shard, 0, which means no shard.
	shard := int(stage*(stage-1)/2 + st.pushes%stage)
	st.pushes++
	if n > 0 {
		st.bytes += uint64(n)
	}
	return shard
}

// byteShardStage returns the 1-based stage for a stream that has received the
// given number of shard sizes. Stage k starts after k*(k-1)/2 shard sizes.
func byteShardStage(units uint64) uint64 {
	k := uint64((1 + math.Sqrt(1+8*float64(units))) / 2)
	// Correct for floating point error.
	for k*(k-1)/2 > units {
		k--
	}
	for (k+1)*k/2 <= units {
		k++
	}
	return max(k, 1)
}
