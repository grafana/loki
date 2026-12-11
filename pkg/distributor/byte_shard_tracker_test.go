package distributor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestByteShardTracker(t *testing.T) {
	now := time.Date(2026, 1, 1, 10, 15, 0, 0, time.UTC)
	tr := newByteShardTracker(func() uint64 { return 100 }, time.Hour, func() time.Time { return now })

	// 0-100 bytes is shard 0.
	require.Equal(t, 0, tr.Record("t", 1, 60))
	require.Equal(t, 0, tr.Record("t", 1, 40))
	// Exactly 100 bytes received, so the next push starts shard 1.
	require.Equal(t, 1, tr.Record("t", 1, 150))
	// 250 bytes received: shard 2.
	require.Equal(t, 2, tr.Record("t", 1, 1))

	// Other streams and tenants are tracked independently.
	require.Equal(t, 0, tr.Record("t", 2, 500))
	require.Equal(t, 0, tr.Record("other", 1, 500))
	require.Equal(t, 5, tr.Record("t", 2, 1))

	// Same window: still counting.
	now = now.Add(44 * time.Minute)
	require.Equal(t, 2, tr.Record("t", 1, 1))

	// The next hour resets everything to shard 0.
	now = now.Add(time.Minute)
	require.Equal(t, 0, tr.Record("t", 1, 1))
	require.Equal(t, 0, tr.Record("t", 2, 1))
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
	// the stream's count (perShard+1) is still in shard 0.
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
