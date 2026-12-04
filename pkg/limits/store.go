package limits

import (
	"errors"
	"fmt"
	"hash/fnv"
	"iter"
	"sync"
	"time"

	"github.com/coder/quartz"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/limits/proto"
)

// The number of stripe locks.
const numStripes = 64

var (
	errOutsideActiveWindow = errors.New("outside active time window")
)

var (
	tenantStreamsDesc = prometheus.NewDesc(
		"loki_ingest_limits_streams",
		"The current number of streams per tenant and policy, including streams outside the active window.",
		[]string{"tenant", "policy"},
		nil,
	)
	tenantActiveStreamsDesc = prometheus.NewDesc(
		"loki_ingest_limits_active_streams",
		"The current number of active streams per tenant and policy.",
		[]string{"tenant", "policy"},
		nil,
	)
)

// getPolicyBucketAndStreamsLimit determines which policy bucket to use and the max streams limit
// for a given tenant and policy. Returns the policy bucket name and the max streams limit.
// The policy bucket will be the input policy name only if the max streams limit is overridden for the policy.
//
// The limit is returned as configured. All streams of a tenant are in the
// same partition, so the partition holds everything the limit applies to and
// it is not divided between partitions.
//
// It is shared by usageStore and streamShardStore so both derive the same
// policy bucket.
func getPolicyBucketAndStreamsLimit(limits Limits, tenant, policy string) (policyBucket string, maxStreams uint64) {
	if policy != noPolicy {
		if policyMaxStreams, exists := limits.PolicyMaxGlobalStreamsPerUser(tenant, policy); exists {
			return policy, uint64(policyMaxStreams) // Use policy-specific bucket
		}
	}
	return noPolicy, uint64(limits.MaxGlobalStreamsPerUser(tenant)) // Use default bucket (noPolicy)
}

// resolveIdleExpiry returns how long a stream in the policy bucket may go
// unseen before it is evicted by EvictIdle, or 0 if the bucket has no idle
// expiry. The shared noPolicy bucket never has one, as it holds the streams
// of every policy that does not override the stream limits.
//
// It is shared by usageStore and streamShardStore so both evict the same
// streams.
func resolveIdleExpiry(limits Limits, tenant, policyBucket string) time.Duration {
	if policyBucket == noPolicy {
		return 0
	}
	expiry, ok := limits.PolicyLimitsServiceStreamsExpiry(tenant, policyBucket)
	if !ok || expiry <= 0 {
		return 0
	}
	return expiry
}

// policyBucketUsage is the per-policy-bucket state of a partition in
// usageStore and streamShardStore.
type policyBucketUsage interface {
	map[uint64]streamUsage | *streamShardPolicyUsage
}

// tenantIdleExpiries returns the idle expiry of each of the tenant's policy
// buckets that has one, resolving each policy once rather than once per
// partition.
func tenantIdleExpiries[B policyBucketUsage](limits Limits, tenant string, partitions map[int32]map[string]B) map[string]time.Duration {
	var expiries map[string]time.Duration
	seen := make(map[string]struct{})
	for _, policies := range partitions {
		for policy := range policies {
			if _, ok := seen[policy]; ok {
				continue
			}
			seen[policy] = struct{}{}
			if expiry := resolveIdleExpiry(limits, tenant, policy); expiry > 0 {
				if expiries == nil {
					expiries = make(map[string]time.Duration)
				}
				expiries[policy] = expiry
			}
		}
	}
	return expiries
}

// usageStore stores per-tenant stream usage data.
type usageStore struct {
	activeWindow  time.Duration
	rateWindow    time.Duration
	bucketSize    time.Duration
	numBuckets    int
	numPartitions int
	stripes       []map[string]tenantUsage
	locks         []stripeLock
	limits        Limits

	// Used for tests.
	clock quartz.Clock
}

const noPolicy = ""

// addTenantPolicy adds n to the count for the tenant and policy in m,
// creating the per-tenant map if it does not exist.
func addTenantPolicy(m map[string]map[string]uint64, tenant, policy string, n uint64) {
	policies, ok := m[tenant]
	if !ok {
		policies = make(map[string]uint64)
		m[tenant] = policies
	}
	policies[policy] += n
}

// tenantUsage contains the per-partition stream usage for a tenant.
// The structure is: partition -> policy -> streamHash -> streamUsage
// Policy "" (noPolicy) represents streams that don't match any specific policy.
type tenantUsage map[int32]map[string]map[uint64]streamUsage

// streamUsage represents the metadata for a stream loaded from the kafka topic.
// It contains the minimal information to count per tenant active streams and
// rate limits.
type streamUsage struct {
	hash       uint64
	lastSeenAt int64
	// TODO(grobinson): This is a quick fix to allow us to keep testing
	// correctness.
	lastProducedAt int64
	// TODO(grobinson): Rate buckets are not used as we have decided to defer
	// implementing rate limits to a later date in the future.
	totalSize   uint64
	rateBuckets []rateBucket

	// The policy bucket for this stream if any.
	// Policy "" (noPolicy) represents streams that don't match any specific policy
	// or for which the policy did not have a custom stream limit.
	// NOTE(salvacorts): if we find this is using too much memory, we can use a hash
	// of the policy string instead. That way we can store a int64 instead of a string.
	policy string
}

// RateBucket represents the bytes received during a specific time interval
// It is used to calculate the rate limit for a stream.
type rateBucket struct {
	timestamp int64  // start of the interval
	size      uint64 // bytes received during this interval
}

type stripeLock struct {
	sync.RWMutex
	// Padding to avoid multiple locks being on the same cache line.
	_ [40]byte
}

// newUsageStore returns a new UsageStore.
func newUsageStore(activeWindow, rateWindow, bucketSize time.Duration, numPartitions int, limits Limits, reg prometheus.Registerer) (*usageStore, error) {
	s := &usageStore{
		activeWindow:  activeWindow,
		rateWindow:    rateWindow,
		bucketSize:    bucketSize,
		numBuckets:    int(rateWindow / bucketSize),
		numPartitions: numPartitions,
		stripes:       make([]map[string]tenantUsage, numStripes),
		locks:         make([]stripeLock, numStripes),
		limits:        limits,
		clock:         quartz.NewReal(),
	}
	for i := range s.stripes {
		s.stripes[i] = make(map[string]tenantUsage)
	}
	if err := reg.Register(s); err != nil {
		return nil, fmt.Errorf("failed to register metrics: %w", err)
	}
	return s, nil
}

// ActiveStreams returns an iterator over all active streams. As this method
// acquires a read lock, the iterator must not block.
func (s *usageStore) ActiveStreams() iter.Seq2[string, streamUsage] {
	// To prevent time moving forward while iterating, use the current time
	// to check the active and rate window.
	var (
		now                = s.clock.Now()
		withinActiveWindow = s.newActiveWindowFunc(now)
		withinRateWindow   = s.newRateWindowFunc(now)
	)
	return func(yield func(string, streamUsage) bool) {
		s.forEachRLock(func(i int) {
			for tenant, partitions := range s.stripes[i] {
				for _, policies := range partitions {
					for _, streams := range policies {
						for _, stream := range streams {
							if withinActiveWindow(stream.lastSeenAt) {
								stream.rateBuckets = getActiveRateBuckets(
									stream.rateBuckets,
									withinRateWindow,
								)
								if !yield(tenant, stream) {
									return
								}
							}
						}
					}
				}
			}
		})
	}
}

// TenantActiveStreams returns an iterator over all active streams for the
// tenant. As this method acquires a read lock, the iterator must not block.
func (s *usageStore) TenantActiveStreams(tenant string) iter.Seq2[string, streamUsage] {
	// To prevent time moving forward while iterating, use the current time
	// to check the active and rate window.
	var (
		now                = s.clock.Now()
		withinActiveWindow = s.newActiveWindowFunc(now)
		withinRateWindow   = s.newRateWindowFunc(now)
	)
	return func(yield func(string, streamUsage) bool) {
		s.withRLock(tenant, func(i int) {
			for _, policies := range s.stripes[i][tenant] {
				for _, streams := range policies {
					for _, stream := range streams {
						if withinActiveWindow(stream.lastSeenAt) {
							stream.rateBuckets = getActiveRateBuckets(
								stream.rateBuckets,
								withinRateWindow,
							)
							if !yield(tenant, stream) {
								return
							}
						}
					}
				}
			}
		})
	}
}

func (s *usageStore) Update(tenant string, metadata *proto.StreamMetadata, seenAt time.Time) error {
	policyBucket, _ := getPolicyBucketAndStreamsLimit(s.limits, tenant, metadata.IngestionPolicy)
	expiry := resolveIdleExpiry(s.limits, tenant, policyBucket)

	cutOff := s.activeWindow
	if expiry > 0 {
		cutOff = min(s.activeWindow, expiry)
	}
	if seenAt.Before(s.clock.Now().Add(-cutOff)) {
		return errOutsideActiveWindow
	}

	partition := s.getPartitionForTenant(tenant)
	s.withLock(tenant, func(i int) {
		s.update(i, tenant, partition, policyBucket, metadata, seenAt)
	})
	return nil
}

func (s *usageStore) UpdateCond(tenant string, metadata []*proto.StreamMetadata, seenAt time.Time) ([]*proto.StreamMetadata, []*proto.StreamMetadata, []*proto.StreamMetadata, error) {
	if !s.withinActiveWindow(seenAt.UnixNano()) {
		return nil, nil, nil, errOutsideActiveWindow
	}
	var (
		now       = s.clock.Now()
		toProduce = make([]*proto.StreamMetadata, 0, len(metadata))
		accepted  = make([]*proto.StreamMetadata, 0, len(metadata))
		rejected  = make([]*proto.StreamMetadata, 0, len(metadata))
		cutoff    = seenAt.Add(-s.activeWindow).UnixNano()
	)
	s.withLock(tenant, func(i int) {
		for _, m := range metadata {
			partition := s.getPartitionForTenant(tenant)

			// Determine which policy bucket to use and the max streams limit
			policyBucket, maxStreams := getPolicyBucketAndStreamsLimit(s.limits, tenant, m.IngestionPolicy)

			s.checkInitMap(i, tenant, partition, policyBucket)
			streams := s.stripes[i][tenant][partition][policyBucket]
			stream, ok := streams[m.StreamHash]

			// If the stream does not exist, or exists but has expired,
			// we need to check if accepting it would exceed the maximum
			// stream limit.
			if !ok || stream.lastSeenAt < cutoff {
				if ok {
					// The stream has expired, delete it so it doesn't count
					// towards the active streams.
					delete(streams, m.StreamHash)
				}

				// If the configured max streams limit is _not_ unlimited, check if the stream would exceed the limit.
				if maxStreams > 0 {
					// Get the total number of streams, including expired
					// streams. While we would like to count just the number of
					// active streams, this would mean iterating all streams
					// in the partition which is O(N) instead of O(1). Instead,
					// we accept that expired streams will be counted towards the
					// limit until evicted.
					numStreams := uint64(len(s.stripes[i][tenant][partition][policyBucket]))

					if numStreams >= maxStreams {
						rejected = append(rejected, m)
						continue
					}
				}
			}
			s.update(i, tenant, partition, policyBucket, m, seenAt)
			// Hard-coded produce cutoff of 1 minute.
			produceCutoff := now.Add(-time.Minute).UnixNano()
			if stream.lastProducedAt < produceCutoff {
				s.setLastProducedAt(i, tenant, partition, m.StreamHash, policyBucket, now)
				toProduce = append(toProduce, m)
			}
			accepted = append(accepted, m)
		}
	})
	return toProduce, accepted, rejected, nil
}

// markProduced marks this stream's metadata as already produced, so
// UpdateCond does not produce a second record for it within the produce
// interval. Enabling stream sharding durability then does not change the
// number of records on the topic. It reports whether the stream is tracked.
//
// An untracked stream is ignored rather than created: an entry created here
// would count towards the stream limits with a zero lastSeenAt until it is
// evicted.
func (s *usageStore) markProduced(tenant string, metadata *proto.StreamMetadata, now time.Time) bool {
	partition := s.getPartitionForTenant(tenant)
	policyBucket, _ := getPolicyBucketAndStreamsLimit(s.limits, tenant, metadata.IngestionPolicy)
	var marked bool
	s.withLock(tenant, func(i int) {
		if _, ok := s.stripes[i][tenant][partition][policyBucket][metadata.StreamHash]; !ok {
			return
		}
		s.setLastProducedAt(i, tenant, partition, metadata.StreamHash, policyBucket, now)
		marked = true
	})
	return marked
}

// Evict evicts all streams that have not been seen within the window.
func (s *usageStore) Evict() map[string]int {
	cutoff := s.clock.Now().Add(-s.activeWindow).UnixNano()
	evicted := make(map[string]int)
	s.forEachLock(func(i int) {
		for tenant, partitions := range s.stripes[i] {
			for partition, policies := range partitions {
				for policy, streams := range policies {
					for streamHash, stream := range streams {
						if stream.lastSeenAt < cutoff {
							delete(s.stripes[i][tenant][partition][policy], streamHash)
							evicted[tenant]++
						}
					}
				}
			}
		}
	})
	return evicted
}

// EvictIdle evicts the streams of policy buckets with an idle expiry that
// have not been seen within it, see [resolveIdleExpiry].
func (s *usageStore) EvictIdle() map[string]int {
	now := s.clock.Now()
	evicted := make(map[string]int)
	s.forEachLock(func(i int) {
		for tenant, partitions := range s.stripes[i] {
			expiries := tenantIdleExpiries(s.limits, tenant, partitions)
			for _, policies := range partitions {
				for policy, expiry := range expiries {
					cutoff := now.Add(-expiry).UnixNano()
					streams := policies[policy]
					for streamHash, stream := range streams {
						if stream.lastSeenAt < cutoff {
							delete(streams, streamHash)
							evicted[tenant]++
						}
					}
				}
			}
		}
	})
	return evicted
}

// EvictPartitions evicts all streams for the specified partitions.
func (s *usageStore) EvictPartitions(partitionsToEvict []int32) {
	s.forEachLock(func(i int) {
		for tenant, partitions := range s.stripes[i] {
			for _, partitionToEvict := range partitionsToEvict {
				delete(partitions, partitionToEvict)
			}
			if len(partitions) == 0 {
				delete(s.stripes[i], tenant)
			}
		}
	})
}

// Describe implements [prometheus.Collector].
func (s *usageStore) Describe(descs chan<- *prometheus.Desc) {
	descs <- tenantStreamsDesc
	descs <- tenantActiveStreamsDesc
}

// Collect implements [prometheus.Collector].
func (s *usageStore) Collect(metrics chan<- prometheus.Metric) {
	var (
		cutoff = s.clock.Now().Add(-s.activeWindow).UnixNano()
		active = make(map[string]map[string]uint64)
		total  = make(map[string]map[string]uint64)
	)
	// Count both the total number of active streams and the total number of
	// streams for each tenant and policy.
	s.forEachRLock(func(i int) {
		for tenant, partitions := range s.stripes[i] {
			for _, policies := range partitions {
				for policy, streams := range policies {
					for _, stream := range streams {
						addTenantPolicy(total, tenant, policy, 1)
						if stream.lastSeenAt >= cutoff {
							addTenantPolicy(active, tenant, policy, 1)
						}
					}
				}
			}
		}
	})
	for tenant, policies := range active {
		for policy, numActiveStreams := range policies {
			metrics <- prometheus.MustNewConstMetric(
				tenantActiveStreamsDesc,
				prometheus.GaugeValue,
				float64(numActiveStreams),
				tenant,
				policy,
			)
		}
	}
	for tenant, policies := range total {
		for policy, numStreams := range policies {
			metrics <- prometheus.MustNewConstMetric(
				tenantStreamsDesc,
				prometheus.GaugeValue,
				float64(numStreams),
				tenant,
				policy,
			)
		}
	}
}

func (s *usageStore) update(i int, tenant string, partition int32, policyBucket string, metadata *proto.StreamMetadata, seenAt time.Time) {
	s.checkInitMap(i, tenant, partition, policyBucket)
	streamHash := metadata.StreamHash
	// Get the stats for the stream.
	stream, ok := s.stripes[i][tenant][partition][policyBucket][streamHash]
	cutoff := seenAt.Add(-s.activeWindow).UnixNano()
	// If the stream does not exist, or it has expired, reset it.
	if !ok || stream.lastSeenAt < cutoff {
		stream.hash = streamHash
		stream.totalSize = 0
		stream.policy = policyBucket
	}
	seenAtUnixNano := seenAt.UnixNano()
	if stream.lastSeenAt <= seenAtUnixNano {
		stream.lastSeenAt = seenAtUnixNano
	}
	s.stripes[i][tenant][partition][policyBucket][streamHash] = stream
}

func (s *usageStore) setLastProducedAt(i int, tenant string, partition int32, streamHash uint64, policy string, now time.Time) {
	stream := s.stripes[i][tenant][partition][policy][streamHash]
	stream.lastProducedAt = now.UnixNano()
	s.stripes[i][tenant][partition][policy][streamHash] = stream
}

// forEachRLock executes fn with a shared lock for each stripe.
func (s *usageStore) forEachRLock(fn func(i int)) {
	for i := range s.stripes {
		s.locks[i].RLock()
		fn(i)
		s.locks[i].RUnlock()
	}
}

// forEachLock executes fn with an exclusive lock for each stripe.
func (s *usageStore) forEachLock(fn func(i int)) {
	for i := range s.stripes {
		s.locks[i].Lock()
		fn(i)
		s.locks[i].Unlock()
	}
}

// withRLock executes fn with a shared lock on the stripe.
func (s *usageStore) withRLock(tenant string, fn func(i int)) {
	i := s.getStripe(tenant)
	s.locks[i].RLock()
	defer s.locks[i].RUnlock()
	fn(i)
}

// withLock executes fn with an exclusive lock on the stripe.
func (s *usageStore) withLock(tenant string, fn func(i int)) {
	i := s.getStripe(tenant)
	s.locks[i].Lock()
	defer s.locks[i].Unlock()
	fn(i)
}

// getStripe returns the stripe index for the tenant.
func (s *usageStore) getStripe(tenant string) int {
	h := fnv.New32()
	_, _ = h.Write([]byte(tenant))
	return int(h.Sum32() % uint32(len(s.locks)))
}

// getPartitionForTenant returns the partition for the tenant.
func (s *usageStore) getPartitionForTenant(tenant string) int32 {
	return PartitionForTenant(tenant, s.numPartitions)
}

// withinActiveWindow returns true if t is within the active window.
func (s *usageStore) withinActiveWindow(t int64) bool {
	return s.clock.Now().Add(-s.activeWindow).UnixNano() <= t
}

// newActiveWindowFunc returns a func that returns true if t is within
// the active window. It memoizes the start of the active time window.
func (s *usageStore) newActiveWindowFunc(now time.Time) func(t int64) bool {
	activeWindowStart := now.Add(-s.activeWindow).UnixNano()
	return func(t int64) bool {
		return activeWindowStart <= t
	}
}

// withinRateWindow returns true if t is within the rate window.
// func (s *usageStore) withinRateWindow(t int64) bool {
// 	return s.clock.Now().Add(-s.rateWindow).UnixNano() <= t
// }

// newRateWindowFunc returns a func that returns true if t is within
// the rate window. It memoizes the start of the rate time window.
func (s *usageStore) newRateWindowFunc(now time.Time) func(t int64) bool {
	rateWindowStart := now.Add(-s.rateWindow).UnixNano()
	return func(t int64) bool {
		return rateWindowStart <= t
	}
}

// checkInitMap checks if the maps for the tenant and partition are
// initialized, and if not, initializes them. It must not be called without
// the stripe lock for i.
func (s *usageStore) checkInitMap(i int, tenant string, partition int32, policy string) {
	if _, ok := s.stripes[i][tenant]; !ok {
		s.stripes[i][tenant] = make(tenantUsage)
	}
	if _, ok := s.stripes[i][tenant][partition]; !ok {
		s.stripes[i][tenant][partition] = make(map[string]map[uint64]streamUsage)
	}
	if _, ok := s.stripes[i][tenant][partition][policy]; !ok {
		s.stripes[i][tenant][partition][policy] = make(map[uint64]streamUsage)
	}
}

// Used in tests. Is not goroutine-safe.
func (s *usageStore) setForTests(tenant string, stream streamUsage) {
	partition := s.getPartitionForTenant(tenant)
	s.withLock(tenant, func(i int) {
		s.checkInitMap(i, tenant, partition, stream.policy)
		s.stripes[i][tenant][partition][stream.policy][stream.hash] = stream
	})
}

// getActiveRateBuckets returns the buckets within the active window.
func getActiveRateBuckets(buckets []rateBucket, withinRateWindow func(int64) bool) []rateBucket {
	result := make([]rateBucket, 0, len(buckets))
	for _, bucket := range buckets {
		if withinRateWindow(bucket.timestamp) {
			result = append(result, bucket)
		}
	}
	return result
}
