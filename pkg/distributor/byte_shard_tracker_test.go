package distributor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestByteShardTracker(t *testing.T) {
	now := time.Date(2026, 1, 1, 10, 15, 0, 0, time.UTC)
	tr := newByteShardTracker(func() uint64 { return 100 }, time.Hour, func() time.Time { return now })

	// Stage 1: the first 100 bytes are shard 0 (no shard).
	require.Equal(t, 0, tr.Record("t", 1, 60))
	require.Equal(t, 0, tr.Record("t", 1, 40))

	// Stage 2: 200 bytes over shards 1 and 2, filled in parallel.
	require.Equal(t, 1, tr.Record("t", 1, 50))
	require.Equal(t, 2, tr.Record("t", 1, 50))
	require.Equal(t, 1, tr.Record("t", 1, 50))
	require.Equal(t, 2, tr.Record("t", 1, 50))

	// Stage 3: 300 bytes over shards 3, 4 and 5. Earlier shards are never reused.
	for range 2 {
		require.Equal(t, 3, tr.Record("t", 1, 50))
		require.Equal(t, 4, tr.Record("t", 1, 50))
		require.Equal(t, 5, tr.Record("t", 1, 50))
	}

	// Stage 4 starts at shard 6.
	require.Equal(t, 6, tr.Record("t", 1, 1))

	// Other streams and tenants are tracked independently.
	require.Equal(t, 0, tr.Record("t", 2, 500))
	require.Equal(t, 0, tr.Record("other", 1, 500))

	// Same window: still counting.
	now = now.Add(44 * time.Minute)
	require.Equal(t, 7, tr.Record("t", 1, 1))

	// The next hour resets everything.
	now = now.Add(time.Minute)
	require.Equal(t, 0, tr.Record("t", 1, 1))
	require.Equal(t, 0, tr.Record("t", 2, 1))
}

func TestByteShardStage(t *testing.T) {
	for units, want := range map[uint64]uint64{0: 1, 1: 2, 2: 2, 3: 3, 5: 3, 6: 4, 9: 4, 10: 5} {
		require.Equal(t, want, byteShardStage(units), "units=%d", units)
	}
}

func TestByteShardTracker_HealthyDistributors(t *testing.T) {
	now := time.Date(2026, 1, 1, 10, 15, 0, 0, time.UTC)
	healthy := 3
	tr := NewByteShardTracker(func() int { return healthy })
	tr.now = func() time.Time { return now }

	// 3 healthy distributors: each moves to the next shard every 200MB.
	perShard := bytesPerShard / 3
	require.Equal(t, 0, tr.Record("t", 1, perShard-1))
	require.Equal(t, 0, tr.Record("t", 1, 1))
	require.Equal(t, 1, tr.Record("t", 1, 1))

	// With 1 healthy distributor the shard size is the full bytesPerShard, so
	// the stream's count (perShard+1) is still in stage 1.
	healthy = 1
	require.Equal(t, 0, tr.Record("t", 1, 1))

	// No healthy distributors (e.g. the ring is not ready) is treated as 1.
	healthy = 0
	require.Equal(t, 0, tr.Record("t", 1, 1))

	// A nil function is treated as 1 distributor.
	tr = NewByteShardTracker(nil)
	tr.now = func() time.Time { return now }
	require.Equal(t, 0, tr.Record("t", 1, bytesPerShard-1))
	require.Equal(t, 0, tr.Record("t", 1, 1))
	require.Equal(t, 1, tr.Record("t", 1, 1))
}
