package limits

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPartitionForTenant(t *testing.T) {
	const numPartitions = 8
	seen := make(map[int32]struct{})
	for i := 0; i < 100; i++ {
		tenant := fmt.Sprintf("tenant-%d", i)
		partition := PartitionForTenant(tenant, numPartitions)
		require.GreaterOrEqual(t, partition, int32(0))
		require.Less(t, partition, int32(numPartitions))
		// The partition must be stable, as the producer, the frontend and
		// the instances must all agree on it.
		require.Equal(t, partition, PartitionForTenant(tenant, numPartitions))
		seen[partition] = struct{}{}
	}
	// Tenants must be spread over the partitions, or one instance would own
	// them all.
	require.Len(t, seen, numPartitions)
}
