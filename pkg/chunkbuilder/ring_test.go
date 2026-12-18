package chunkbuilder

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestService_RegistersItsPartition(t *testing.T) {
	t.Run("as the owner of a new partition, which becomes active", func(t *testing.T) {
		cfg := testConfig(t, 0)
		cfg.PartitionRing.MinOwnersDuration = time.Hour
		s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))

		desc := partitionRing(t, cfg.PartitionRing.KVStore.Mock)
		require.Equal(t, ring.PartitionPending, desc.Partitions[0].State, "a new partition waits for its owners")
		require.Equal(t, []string{"chunk-builder-0"}, ownersOf(desc, 0))
		require.NoError(t, services.StopAndAwaitTerminated(ctx, s))

		cfg.PartitionRing.MinOwnersDuration = 0
		s, _ = newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))
		require.Eventually(t, func() bool {
			return partitionRing(t, cfg.PartitionRing.KVStore.Mock).Partitions[0].State == ring.PartitionActive
		}, 10*time.Second, 10*time.Millisecond, "the partition becomes active once it has enough owners")
		require.NoError(t, services.StopAndAwaitTerminated(ctx, s))
	})

	t.Run("and keeps its owner when it stops", func(t *testing.T) {
		cfg := testConfig(t, 0)
		s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))
		require.NoError(t, services.StopAndAwaitTerminated(ctx, s))

		desc := partitionRing(t, cfg.PartitionRing.KVStore.Mock)
		require.Equal(t, []string{"chunk-builder-0"}, ownersOf(desc, 0), "the owner is removed only after prepare-shutdown, as for ingesters")
	})

	t.Run("after the reader caught up", func(t *testing.T) {
		cfg := testConfig(t, 0)
		reader := newBlockingReader()
		s, _ := newTestServiceWithConfig(t, cfg, nil, nil)
		s.newReader = func(int64) (services.Service, error) { return reader, nil }
		ctx := testContext(t)
		require.NoError(t, s.StartAsync(ctx))

		<-reader.starting
		require.Empty(t, partitionRing(t, cfg.PartitionRing.KVStore.Mock).Partitions, "the partition is not registered while the reader catches up")
		require.Equal(t, services.New, s.ownership.State(), "the streams of the catch-up are not checked")
		close(reader.caughtUp)
		require.NoError(t, s.AwaitRunning(ctx))
		require.Equal(t, []string{"chunk-builder-0"}, ownersOf(partitionRing(t, cfg.PartitionRing.KVStore.Mock), 0))
		require.Equal(t, services.Running, s.ownership.State())
		require.NoError(t, services.StopAndAwaitTerminated(ctx, s))
		require.Equal(t, services.Terminated, s.ownership.State())
	})
}

// A start that times out while the lifecycler waits for its partition stops as
// a running chunk-builder does, since the start was cut short rather than
// failed. The stop cuts the lifecycler's start short, which is no failure of
// its own, and it registered nothing.
func TestService_StopsWhenItsStartTimesOutOnTheLifecycler(t *testing.T) {
	cfg := testConfig(t, 0)
	reader := newFakeReader()
	s, _ := newTestServiceWithConfig(t, cfg, reader, nil)
	// Without creating its partition, the lifecycler waits for it until the
	// start times out.
	s.lifecycler.SetCreatePartitionOnStartup(false)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	require.NoError(t, s.StartAsync(ctx))
	require.NoError(t, s.AwaitTerminated(context.Background()))
	require.Equal(t, services.Terminated, reader.State(), "the reader stops")
	require.Equal(t, services.Failed, s.lifecycler.State(), "the stop cut the lifecycler's start short")
	require.Empty(t, partitionRing(t, cfg.PartitionRing.KVStore.Mock).Partitions)
}

func TestNew_TakesThePartitionFromTheInstanceID(t *testing.T) {
	for _, tc := range []struct {
		name       string
		instanceID string
		partition  int32
	}{
		{name: "the ordinal suffix", instanceID: "chunk-builder-3", partition: 3},
		{name: "a hostname with several dashes", instanceID: "chunk-builder-zone-a-2", partition: 2},
		{name: "an ordinal suffix of 0 with local", instanceID: "chunk-builder-local-0", partition: 0},
		{name: "partition 0 for a local hostname, as for ingesters", instanceID: "laptop.local", partition: 0},
		{name: "partition 0 for a .lan hostname, as for ingesters", instanceID: "laptop.lan", partition: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext(t)
			cfg := testConfig(t, 0)
			cfg.InstanceID = tc.instanceID
			s, err := newTestKafkaService(testKafkaConfig(t, 4), cfg, prometheus.NewRegistry())
			require.NoError(t, err)
			require.NoError(t, services.StartAndAwaitRunning(ctx, s))
			defer func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s)) }()

			desc := partitionRing(t, cfg.PartitionRing.KVStore.Mock)
			require.Equal(t, []string{tc.instanceID}, ownersOf(desc, tc.partition))
			require.Len(t, desc.Partitions, 1)
		})
	}

	t.Run("fails with an ordinal suffix that local overrides", func(t *testing.T) {
		cfg := testConfig(t, 0)
		cfg.InstanceID = "chunk-builder-local-3"
		_, err := newTestKafkaService(testKafkaConfig(t, 4), cfg, prometheus.NewRegistry())
		require.EqualError(t, err, "the instance ID chunk-builder-local-3 has the ordinal suffix 3 but maps to partition 0, as for partition ingesters, because it contains local: set -chunk-builder.instance-id to an ID without local")
	})

	t.Run("fails without an ordinal suffix", func(t *testing.T) {
		cfg := testConfig(t, 0)
		cfg.InstanceID = "chunk-builder"
		_, err := newTestKafkaService(testKafkaConfig(t, 1), cfg, prometheus.NewRegistry())
		require.EqualError(t, err, "calculating the chunk-builder partition ID: chunk-builder does not contain a partition ID")
	})
}

func TestNewPartitionLifecycler_UsesItsOwnRingKey(t *testing.T) {
	cfg := testConfig(t, 0)
	l, _, err := newPartitionLifecycler(cfg, 2, prometheus.NewRegistry(), log.NewNopLogger())
	require.NoError(t, err)
	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, l))
	require.NoError(t, services.StopAndAwaitTerminated(ctx, l))

	store := cfg.PartitionRing.KVStore.Mock
	ingesterRing, err := store.Get(ctx, "ingester-partitions-key")
	require.NoError(t, err)
	require.Nil(t, ingesterRing, "the ingesters' partition ring is not touched")
	require.Equal(t, []string{"chunk-builder-0"}, ownersOf(partitionRing(t, store), 2))
}

// partitionRing returns the chunk-builders' partition ring in store.
func partitionRing(t *testing.T, store kv.Client) *ring.PartitionRingDesc {
	t.Helper()
	v, err := store.Get(t.Context(), PartitionRingKey)
	require.NoError(t, err)
	return ring.GetOrCreatePartitionRingDesc(v)
}

// A prepared stop reads the partition ring again until the owner is gone, so
// a KV store that serves stale reads, as consul does by default, does not make
// a clean stop look failed.
func TestCheckOwnerRemoved_ReadsTheRingAgainAfterAStaleRead(t *testing.T) {
	store := &staleKV{Client: newTestKV(t), stale: 2}
	require.NoError(t, store.CAS(t.Context(), PartitionRingKey, func(any) (any, bool, error) {
		desc := ring.NewPartitionRingDesc()
		desc.AddPartition(0, ring.PartitionActive, time.Now())
		desc.AddOrUpdateOwner("chunk-builder-0", ring.OwnerActive, 0, time.Now())
		return desc, true, nil
	}))
	store.old = partitionRing(t, store.Client)
	require.NoError(t, removeOwner(t.Context(), store, "chunk-builder-0"))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, checkOwnerRemoved(ctx, store, "chunk-builder-0", 0))
	require.Equal(t, 3, store.gets, "two stale reads, then the update")

	// An owner that stays fails the check once ctx ends.
	store.stale = 1 << 30
	ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	require.EqualError(t, checkOwnerRemoved(ctx, store, "chunk-builder-0", 0), "the owner chunk-builder-0 of partition 0 is still in the partition ring")
}

// A staleKV serves old for its first stale reads.
type staleKV struct {
	kv.Client
	old   *ring.PartitionRingDesc
	stale int
	gets  int
}

func (s *staleKV) Get(ctx context.Context, key string) (any, error) {
	s.gets++
	if s.gets <= s.stale {
		return s.old, nil
	}
	return s.Client.Get(ctx, key)
}

// ownersOf returns the owners of partition in desc, sorted.
func ownersOf(desc *ring.PartitionRingDesc, partition int32) []string {
	var owners []string
	for id, o := range desc.Owners {
		if o.OwnedPartition == partition {
			owners = append(owners, id)
		}
	}
	slices.Sort(owners)
	return owners
}

// A blockingReader starts once caughtUp is closed, as a reader that catches
// up in starting.
type blockingReader struct {
	*services.BasicService
	starting chan struct{}
	caughtUp chan struct{}
}

func newBlockingReader() *blockingReader {
	r := &blockingReader{starting: make(chan struct{}), caughtUp: make(chan struct{})}
	r.BasicService = services.NewIdleService(func(ctx context.Context) error {
		close(r.starting)
		select {
		case <-r.caughtUp:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}, nil)
	return r
}
