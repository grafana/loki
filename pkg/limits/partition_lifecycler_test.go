package limits

import (
	"fmt"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/distributor/shardstreams"
	"github.com/grafana/loki/v3/pkg/limits/proto"
)

func TestPartitionLifecycler_RevokeEvictsBothStores(t *testing.T) {
	const numPartitions = 2
	limits := &mockLimits{ShardStreamsConfig: shardstreams.Config{Enabled: true}}
	require.NoError(t, limits.ShardStreamsConfig.DesiredRate.Set("1KB"))

	reg := prometheus.NewRegistry()
	partitionManager, err := newPartitionManager(reg)
	require.NoError(t, err)
	usage, err := newUsageStore(time.Hour, time.Minute, 10*time.Second, numPartitions, limits, reg)
	require.NoError(t, err)
	streamShards, err := newStreamShardStore(time.Hour, time.Minute, 10*time.Second, numPartitions, "zone1", true, limits, reg)
	require.NoError(t, err)

	l := newPartitionLifecycler(partitionManager, nil, usage, streamShards, time.Hour, log.NewNopLogger())

	// Find a tenant in partition 0 and a tenant in partition 1, as all of the
	// streams of a tenant are in the partition of the tenant.
	tenants := make(map[int32]string)
	for i := 0; len(tenants) < numPartitions; i++ {
		tenant := fmt.Sprintf("tenant-%d", i)
		tenants[PartitionForTenant(tenant, numPartitions)] = tenant
	}
	now := time.Now()
	for _, tenant := range tenants {
		metadata := &proto.StreamMetadata{StreamHash: 0x1, TotalSize: 100}
		require.NoError(t, usage.Update(tenant, metadata, now))
		streamShards.checkAndShard(t.Context(), tenant, []*proto.StreamMetadata{metadata}, now)
	}
	require.Equal(t, 2, countTrackedStreams(streamShards))

	// The shard state of a revoked partition has to go the same way as its
	// usage state: keeping it would hold shard budget for streams this
	// instance no longer decides for.
	l.Revoke(t.Context(), nil, map[string][]int32{"topic": {0}})

	require.Equal(t, 1, countTrackedStreams(streamShards))
	streamShards.withLock(tenants[0], func(i int) {
		require.NotContains(t, streamShards.stripes[i][tenants[0]], int32(0))
	})
	streamShards.withLock(tenants[1], func(i int) {
		require.Contains(t, streamShards.stripes[i][tenants[1]], int32(1))
	})
	usage.withRLock(tenants[0], func(i int) {
		require.NotContains(t, usage.stripes[i][tenants[0]], int32(0))
	})
	usage.withRLock(tenants[1], func(i int) {
		require.Contains(t, usage.stripes[i][tenants[1]], int32(1))
	})
}

func TestPartitionLifecycler_RevokeWithoutStreamShardStore(t *testing.T) {
	reg := prometheus.NewRegistry()
	partitionManager, err := newPartitionManager(reg)
	require.NoError(t, err)
	usage, err := newUsageStore(time.Hour, time.Minute, 10*time.Second, 1, &mockLimits{}, reg)
	require.NoError(t, err)

	l := newPartitionLifecycler(partitionManager, nil, usage, nil, time.Hour, log.NewNopLogger())
	l.Revoke(t.Context(), nil, map[string][]int32{"topic": {0}})
}
