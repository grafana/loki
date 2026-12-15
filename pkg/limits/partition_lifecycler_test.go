package limits

import (
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/limits/proto"
)

func TestPartitionLifecycler_RevokeEvictsUsage(t *testing.T) {
	const numPartitions = 2
	reg := prometheus.NewRegistry()
	partitionManager, err := newPartitionManager(reg)
	require.NoError(t, err)
	usage, err := newUsageStore(time.Hour, time.Minute, 10*time.Second, numPartitions, &mockLimits{}, reg)
	require.NoError(t, err)

	l := newPartitionLifecycler(partitionManager, nil, usage, time.Hour, log.NewNopLogger())

	// Stream 0x2 hashes to partition 0, stream 0x1 to partition 1.
	now := time.Now()
	for _, streamHash := range []uint64{0x1, 0x2} {
		metadata := &proto.StreamMetadata{StreamHash: streamHash, TotalSize: 100}
		require.NoError(t, usage.Update("test", metadata, now))
	}

	l.Revoke(t.Context(), nil, map[string][]int32{"topic": {0}})

	usage.withRLock("test", func(i int) {
		require.NotContains(t, usage.stripes[i]["test"], int32(0))
		require.Contains(t, usage.stripes[i]["test"], int32(1))
	})
}
