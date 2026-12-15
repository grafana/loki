package ingester

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/kafka/testkafka"
	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestShouldOwnPartition(t *testing.T) {
	now := time.Now()
	partition := func(state ring.PartitionState, since time.Duration) ring.PartitionDesc {
		return ring.PartitionDesc{State: state, StateTimestamp: now.Add(-since).Unix()}
	}
	for _, tc := range []struct {
		name      string
		partition ring.PartitionDesc
		want      bool
	}{
		{name: "active", partition: partition(ring.PartitionActive, 10*time.Hour), want: true},
		{name: "pending", partition: partition(ring.PartitionPending, time.Minute)},
		{name: "inactive for less than the retain period", partition: partition(ring.PartitionInactive, testRetain-time.Minute), want: true},
		{name: "inactive for the retain period", partition: partition(ring.PartitionInactive, testRetain)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, shouldOwnPartition(tc.partition, testRetain, now))
		})
	}
}

// ringTestKVs are the ingesters' rings in memory.
type ringTestKVs struct {
	instances, partitions kv.Client
}

func newRingTestKVs(t *testing.T) ringTestKVs {
	t.Helper()
	instances, instancesCloser := consul.NewInMemoryClient(ring.GetCodec(), log.NewNopLogger(), nil)
	t.Cleanup(func() { _ = instancesCloser.Close() })
	partitions, partitionsCloser := consul.NewInMemoryClient(ring.GetPartitionRingCodec(), log.NewNopLogger(), nil)
	t.Cleanup(func() { _ = partitionsCloser.Close() })
	return ringTestKVs{instances: instances, partitions: partitions}
}

// ingesterConfig makes the ingesters' config use the rings.
func (k ringTestKVs) ingesterConfig(cfg *Config) {
	cfg.LifecyclerConfig.RingConfig.KVStore.Mock = k.instances
	cfg.LifecyclerConfig.RingConfig.HeartbeatTimeout = time.Minute
	cfg.LifecyclerConfig.HeartbeatPeriod = 100 * time.Millisecond
	cfg.KafkaIngestion.PartitionRingConfig.KVStore.Mock = k.partitions
}

// setPartition sets the state of partition 0, since when it was set.
func (k ringTestKVs) setPartition(t *testing.T, state ring.PartitionState, since time.Time) {
	t.Helper()
	require.NoError(t, k.partitions.CAS(context.Background(), PartitionRingKey, func(in any) (any, bool, error) {
		desc := ring.GetOrCreatePartitionRingDesc(in)
		if _, ok := desc.Partitions[0]; !ok {
			desc.AddPartition(0, state, since)
		}
		p := desc.Partitions[0]
		p.State, p.StateTimestamp = state, since.Unix()
		desc.Partitions[0] = p
		return desc, true, nil
	}))
}

func (k ringTestKVs) removePartition(t *testing.T) {
	t.Helper()
	require.NoError(t, k.partitions.CAS(context.Background(), PartitionRingKey, func(in any) (any, bool, error) {
		desc := ring.GetOrCreatePartitionRingDesc(in)
		desc.RemovePartition(0)
		return desc, true, nil
	}))
}

// addOwner adds id to the owners of partition 0, as a replica's run that
// crashed leaves it.
func (k ringTestKVs) addOwner(t *testing.T, id string, now time.Time) {
	t.Helper()
	require.NoError(t, k.partitions.CAS(context.Background(), PartitionRingKey, func(in any) (any, bool, error) {
		desc := ring.GetOrCreatePartitionRingDesc(in)
		desc.AddOrUpdateOwner(id, ring.OwnerActive, 0, now)
		return desc, true, nil
	}))
}

func (k ringTestKVs) owners(t *testing.T) []string {
	t.Helper()
	in, err := k.partitions.Get(context.Background(), PartitionRingKey)
	require.NoError(t, err)
	var owners []string
	for id := range ring.GetOrCreatePartitionRingDesc(in).Owners {
		owners = append(owners, id)
	}
	return owners
}

func (k ringTestKVs) instance(t *testing.T, id string) (ring.InstanceDesc, bool) {
	t.Helper()
	in, err := k.instances.Get(context.Background(), RingKey)
	require.NoError(t, err)
	if in == nil {
		return ring.InstanceDesc{}, false
	}
	desc, ok := in.(*ring.Desc).Ingesters[id]
	return desc, ok
}

func ringTestConfig(t *testing.T) ReadReplicaConfig {
	t.Helper()
	cfg := readReplicaTestConfig(t)
	cfg.Ring.Enabled = true
	cfg.Ring.Zone = "zone-c"
	cfg.Ring.InstanceAddr = "127.0.0.1"
	cfg.Ring.ListenPort = 9095
	require.NoError(t, cfg.Validate())
	return cfg
}

// A replica that starts from the end of its partition misses the retain
// period's records, so it can't answer queriers.
func TestReadReplicaConfig_StartFromEndWithoutRings(t *testing.T) {
	cfg := ringTestConfig(t)
	cfg.StartFromEnd = true
	require.ErrorContains(t, cfg.Validate(), "can't join the rings")
}

// The replica owns its partition while it's ACTIVE, and while it has been
// INACTIVE for less than the retain period.
func TestReadReplica_UpdatePartitionOwner(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	kvs := newRingTestKVs(t)
	cfg := ringTestConfig(t)
	r := newTestReadReplica(t, cfg, kafkaCfg, kvs.ingesterConfig)
	ctx := context.Background()
	now := time.Now()

	r.updatePartitionOwner(ctx, now)
	require.Empty(t, kvs.owners(t), "the partition doesn't exist")

	kvs.setPartition(t, ring.PartitionPending, now)
	r.updatePartitionOwner(ctx, now)
	require.Empty(t, kvs.owners(t), "the partition is PENDING")

	kvs.setPartition(t, ring.PartitionActive, now)
	r.updatePartitionOwner(ctx, now)
	require.Equal(t, []string{cfg.InstanceID}, kvs.owners(t))
	require.Equal(t, 1.0, testutil.ToFloat64(r.replicaMetrics.partitionOwner))

	kvs.setPartition(t, ring.PartitionInactive, now)
	r.updatePartitionOwner(ctx, now.Add(cfg.RetainPeriod-time.Minute))
	require.Equal(t, []string{cfg.InstanceID}, kvs.owners(t), "queriers may still query the INACTIVE partition")
	r.updatePartitionOwner(ctx, now.Add(cfg.RetainPeriod))
	require.Empty(t, kvs.owners(t), "the INACTIVE partition can be deleted")
	require.Equal(t, 0.0, testutil.ToFloat64(r.replicaMetrics.partitionOwner))

	kvs.setPartition(t, ring.PartitionActive, now)
	r.updatePartitionOwner(ctx, now)
	require.Equal(t, []string{cfg.InstanceID}, kvs.owners(t), "the partition is ACTIVE again")

	kvs.removePartition(t)
	r.updatePartitionOwner(ctx, now)
	require.Empty(t, kvs.owners(t), "the partition was deleted")
}

// Once it caught up, the replica joins the ingesters' instance ring without
// tokens, and the owners of its partition. It leaves both when it stops.
func TestReadReplica_JoinsAndLeavesRings(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	kvs := newRingTestKVs(t)
	kvs.setPartition(t, ring.PartitionActive, time.Now())
	cfg := ringTestConfig(t)
	r := newTestReadReplica(t, cfg, kafkaCfg, kvs.ingesterConfig)
	r.partitionStatePollInterval = 10 * time.Millisecond

	_, ok := kvs.instance(t, cfg.InstanceID)
	require.False(t, ok)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), r))
	require.Eventually(t, func() bool {
		_, ok := kvs.instance(t, cfg.InstanceID)
		return ok && len(kvs.owners(t)) == 1
	}, 10*time.Second, 10*time.Millisecond)
	inst, _ := kvs.instance(t, cfg.InstanceID)
	require.Equal(t, ring.ACTIVE, inst.State)
	require.Equal(t, "zone-c", inst.Zone)
	require.Equal(t, "127.0.0.1:9095", inst.Addr)
	require.Empty(t, inst.Tokens, "distributors never write to the replica")
	require.Equal(t, []string{cfg.InstanceID}, kvs.owners(t))

	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), r))
	require.Empty(t, kvs.owners(t))
	_, ok = kvs.instance(t, cfg.InstanceID)
	require.False(t, ok)
}

// A replica that restarts after a crash removes the owner its crashed run
// left, so that queriers don't query it while it catches up, and answers
// queries that reach it anyway with an error, so that queriers ask another
// zone.
func TestReadReplica_ServesOnlyOnceCaughtUp(t *testing.T) {
	cluster, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	// Hold the replica in its catch-up: it lists the partition's offsets to
	// pick its start offset.
	release := make(chan struct{})
	cluster.ControlKey(kmsg.ListOffsets.Int16(), func(kmsg.Request) (kmsg.Response, error, bool) {
		cluster.SleepControl(func() { <-release })
		return nil, nil, false
	})
	releaseOnce := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	t.Cleanup(releaseOnce)

	kvs := newRingTestKVs(t)
	now := time.Now()
	kvs.setPartition(t, ring.PartitionActive, now)
	cfg := ringTestConfig(t)
	kvs.addOwner(t, cfg.InstanceID, now)
	r := newTestReadReplica(t, cfg, kafkaCfg, kvs.ingesterConfig)
	r.partitionStatePollInterval = 10 * time.Millisecond
	ctx := user.InjectOrgID(context.Background(), replicaTestTenant)
	requireNotServing := func() {
		t.Helper()
		_, err := r.GetChunkIDs(ctx, &logproto.GetChunkIDsRequest{})
		require.Equal(t, codes.Unavailable, status.Code(err), "GetChunkIDs: %v", err)
		err = r.Query(&logproto.QueryRequest{Selector: `{app="a"}`, End: now, Limit: 10}, &mockQuerierServer{ctx: ctx})
		require.Equal(t, codes.Unavailable, status.Code(err), "Query: %v", err)
	}
	requireNotServing()

	require.NoError(t, r.StartAsync(context.Background()))
	require.Eventually(t, func() bool {
		return len(kvs.owners(t)) == 0
	}, 10*time.Second, 10*time.Millisecond, "the replica removes the owner its crashed run left")
	require.Equal(t, services.Starting, r.State())
	requireNotServing()

	releaseOnce()
	require.NoError(t, r.AwaitRunning(context.Background()))
	_, err := r.GetChunkIDs(ctx, &logproto.GetChunkIDsRequest{})
	require.NoError(t, err)
	require.Empty(t, queryLines(t, r, `{app="a"}`))
	require.Eventually(t, func() bool {
		return len(kvs.owners(t)) == 1
	}, 10*time.Second, 10*time.Millisecond, "the replica owns its partition once it caught up")

	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), r))
	requireNotServing()
}

// A replica in the rings answers queries with Unavailable while its disk is
// full, and until it caught up afterwards, so that queriers ask another zone
// instead of getting what it didn't consume.
func TestReadReplica_NotServingBehindAfterDiskFull(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	kvs := newRingTestKVs(t)
	kvs.setPartition(t, ring.PartitionActive, time.Now())
	r := newTestReadReplica(t, ringTestConfig(t), kafkaCfg, kvs.ingesterConfig)
	r.diskUsage = func(string) (float64, error) { return 0.5, nil }
	startReadReplica(t, r)
	ctx := user.InjectOrgID(context.Background(), replicaTestTenant)
	code := func() codes.Code {
		t.Helper()
		_, err := r.GetChunkIDs(ctx, &logproto.GetChunkIDsRequest{})
		return status.Code(err)
	}
	require.Equal(t, codes.OK, code())

	r.diskFull.Store(true)
	require.Equal(t, codes.Unavailable, code())
	err := r.Query(&logproto.QueryRequest{Selector: `{app="a"}`, End: time.Now(), Limit: 10}, &mockQuerierServer{ctx: ctx})
	require.Equal(t, codes.Unavailable, status.Code(err), "Query: %v", err)

	r.diskFull.Store(false)
	r.behindAfterDiskFull.Store(true)
	require.Equal(t, codes.Unavailable, code())

	r.behindAfterDiskFull.Store(false)
	require.Equal(t, codes.OK, code())
}

// Once its disk has space again, a replica in the rings answers queries again
// only when it reached the end offset its partition had at a previous sweep.
func TestReadReplica_CatchesUpAfterDiskFull(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	now := time.Now()
	for i := range 3 {
		produce(t, kafkaCfg, now, `{app="a"}`, logproto.Entry{Timestamp: now.Add(time.Duration(i) * time.Second), Line: fmt.Sprintf("a%d", i)})
	}
	// newReplica returns a replica that isn't started, so that only the test
	// moves its offset, and whose disk is as full as *usage says.
	newReplica := func(t *testing.T, cfg ReadReplicaConfig, usage *float64) *ReadReplica {
		r := newTestReadReplica(t, cfg, kafkaCfg, newRingTestKVs(t).ingesterConfig)
		r.diskUsage = func(string) (float64, error) { return *usage, nil }
		return r
	}

	usage := 0.95
	r := newReplica(t, ringTestConfig(t), &usage)
	r.nextOffset.Store(1)
	r.sweep(now)
	require.True(t, r.diskFull.Load())
	require.False(t, r.behindAfterDiskFull.Load())

	usage = 0.5
	r.sweep(now)
	require.False(t, r.diskFull.Load())
	require.True(t, r.behindAfterDiskFull.Load(), "it missed the records produced while its disk was full")
	require.Equal(t, 1.0, testutil.ToFloat64(r.replicaMetrics.behindAfterDiskFull))
	require.Equal(t, int64(3), r.caughtUpTarget)

	r.nextOffset.Store(2)
	r.sweep(now)
	require.True(t, r.behindAfterDiskFull.Load())

	r.nextOffset.Store(3)
	r.sweep(now)
	require.False(t, r.behindAfterDiskFull.Load())
	require.Zero(t, testutil.ToFloat64(r.replicaMetrics.behindAfterDiskFull))

	t.Run("a replica that is caught up serves at once", func(t *testing.T) {
		usage := 0.95
		r := newReplica(t, ringTestConfig(t), &usage)
		r.nextOffset.Store(3)
		r.sweep(now)
		usage = 0.5
		r.sweep(now)
		require.False(t, r.diskFull.Load())
		require.False(t, r.behindAfterDiskFull.Load())
	})

	t.Run("rings off", func(t *testing.T) {
		usage := 0.95
		r := newReplica(t, readReplicaTestConfig(t), &usage)
		r.sweep(now)
		usage = 0.5
		r.sweep(now)
		require.False(t, r.behindAfterDiskFull.Load(), "queriers don't query it")
	})
}

func TestReadReplica_PrepareShutdownHandler(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	r := newTestReadReplica(t, readReplicaTestConfig(t), kafkaCfg)
	for method, want := range map[string]int{
		http.MethodGet:    http.StatusOK,
		http.MethodPost:   http.StatusOK,
		http.MethodDelete: http.StatusOK,
		http.MethodPut:    http.StatusMethodNotAllowed,
	} {
		w := httptest.NewRecorder()
		r.PrepareShutdownHandler(w, httptest.NewRequest(method, "/read-replica/prepare_shutdown", nil))
		require.Equal(t, want, w.Code, method)
	}
}
