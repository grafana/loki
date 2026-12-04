package limits

import "github.com/cespare/xxhash/v2"

// PartitionForTenant returns the partition of the metadata topic that holds
// the state of the tenant. All streams of a tenant live in one partition, and
// so are consumed by one instance per zone, which is why the limits for a
// tenant can be enforced without dividing them between partitions.
//
// It is used by the producer, the frontend, the limits checker and the store,
// which must all agree, so changing it moves tenants between partitions.
func PartitionForTenant(tenant string, numPartitions int) int32 {
	return int32(xxhash.Sum64String(tenant) % uint64(numPartitions))
}
