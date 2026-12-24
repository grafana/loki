package gateway

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/ring"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

const (
	testTokensPerInstance = 64
	testHeartbeatTimeout  = time.Hour
)

func TestIndexRunRingKey(t *testing.T) {
	t.Run("gives fixed keys to known runs, because a changed hash moves most runs to another gateway", func(t *testing.T) {
		withRun := metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/1", RunID: 7}
		withoutRun := metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/1"}

		require.Equal(t, uint32(3861528990), indexRunRingKey("tenant", withRun))
		require.Equal(t, uint32(2684384899), indexRunRingKey("tenant", withoutRun))
	})

	t.Run("gives the same key to every index object of a run", func(t *testing.T) {
		first := metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/1", RunID: 7}
		second := metastore.IndexEntry{Path: "index/b", TableOfContentsPath: "tocs/1", RunID: 7}

		require.Equal(t, indexRunRingKey("tenant", first), indexRunRingKey("tenant", second))
	})

	t.Run("gives different keys to different runs of one table of contents", func(t *testing.T) {
		first := metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/1", RunID: 7}
		second := metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/1", RunID: 8}

		require.NotEqual(t, indexRunRingKey("tenant", first), indexRunRingKey("tenant", second))
	})

	t.Run("gives different keys to runs with the same ID in different tables of contents", func(t *testing.T) {
		first := metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/1", RunID: 7}
		second := metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/2", RunID: 7}

		require.NotEqual(t, indexRunRingKey("tenant", first), indexRunRingKey("tenant", second))
	})

	t.Run("gives different keys to the same run of different tenants", func(t *testing.T) {
		entry := metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/1", RunID: 7}

		require.NotEqual(t, indexRunRingKey("tenant-1", entry), indexRunRingKey("tenant-2", entry))
	})

	t.Run("keys an index object of no run by its path and ignores its table of contents path", func(t *testing.T) {
		first := metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/1"}
		second := metastore.IndexEntry{Path: "index/b", TableOfContentsPath: "tocs/1"}

		require.NotEqual(t, indexRunRingKey("tenant", first), indexRunRingKey("tenant", second))
		require.Equal(t, indexRunRingKey("tenant", first), indexRunRingKey("tenant", metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/2"}))
	})
}

func TestRingOwnership_Owners(t *testing.T) {
	entry := metastore.IndexEntry{Path: "index/a", TableOfContentsPath: "tocs/1", RunID: 7}

	t.Run("returns three gateways when the ring has more than three", func(t *testing.T) {
		o := NewRingOwnership(newTestRing(t, newTestInstances(5)))

		owners, err := o.Owners("tenant", entry)

		require.NoError(t, err)
		require.Len(t, owners.Instances, replicationFactor)
	})

	t.Run("returns every gateway when the ring has fewer than three", func(t *testing.T) {
		o := NewRingOwnership(newTestRing(t, newTestInstances(2)))

		owners, err := o.Owners("tenant", entry)

		require.NoError(t, err)
		require.Len(t, owners.Instances, 2)
	})

	t.Run("returns the same owners in the same order while the ring does not change", func(t *testing.T) {
		o := NewRingOwnership(newTestRing(t, newTestInstances(5)))

		first, err := o.Owners("tenant", entry)
		require.NoError(t, err)
		second, err := o.Owners("tenant", entry)
		require.NoError(t, err)

		require.Equal(t, instanceIDs(first), instanceIDs(second))
	})

	t.Run("moves the next owners up when the first owner is LEAVING", func(t *testing.T) {
		instances := newTestInstances(5)
		before, err := NewRingOwnership(newTestRing(t, instances)).Owners("tenant", entry)
		require.NoError(t, err)
		ids := instanceIDs(before)

		instances[instanceIndex(t, instances, ids[0])].state = ring.LEAVING
		after, err := NewRingOwnership(newTestRing(t, instances)).Owners("tenant", entry)
		require.NoError(t, err)

		require.Equal(t, ids[1:], instanceIDs(after)[:2])
		require.Len(t, after.Instances, replicationFactor)
		require.NotContains(t, instanceIDs(after), ids[0])
	})

	t.Run("skips a JOINING gateway and returns three ACTIVE ones", func(t *testing.T) {
		instances := newTestInstances(5)
		before, err := NewRingOwnership(newTestRing(t, instances)).Owners("tenant", entry)
		require.NoError(t, err)
		ids := instanceIDs(before)

		instances[instanceIndex(t, instances, ids[1])].state = ring.JOINING
		after, err := NewRingOwnership(newTestRing(t, instances)).Owners("tenant", entry)
		require.NoError(t, err)

		require.Equal(t, ids[0], instanceIDs(after)[0])
		require.Equal(t, ids[2], instanceIDs(after)[1])
		require.Len(t, after.Instances, replicationFactor)
		require.NotContains(t, instanceIDs(after), ids[1])
	})

	t.Run("returns fewer than three gateways when the first gateway has a stale heartbeat", func(t *testing.T) {
		instances := newTestInstances(5)
		before, err := NewRingOwnership(newTestRing(t, instances)).Owners("tenant", entry)
		require.NoError(t, err)
		ids := instanceIDs(before)

		instances[instanceIndex(t, instances, ids[0])].staleHeartbeat = true
		after, err := NewRingOwnership(newTestRing(t, instances)).Owners("tenant", entry)
		require.NoError(t, err)

		require.Equal(t, ids[1:], instanceIDs(after))
	})

	t.Run("returns at most one gateway per zone when the ring is zone-aware", func(t *testing.T) {
		instances := newTestInstances(6)
		for i := range instances {
			instances[i].zone = fmt.Sprintf("zone-%d", i%3)
		}
		o := NewRingOwnership(newTestRing(t, instances))

		owners, err := o.Owners("tenant", entry)

		require.NoError(t, err)
		require.Len(t, owners.Instances, 3)
		zones := make(map[string]struct{})
		for _, instance := range owners.Instances {
			zones[instance.Zone] = struct{}{}
		}
		require.Len(t, zones, 3)
	})

	t.Run("returns an error when the ring has no gateway", func(t *testing.T) {
		o := NewRingOwnership(newTestRing(t, nil))

		_, err := o.Owners("tenant", entry)

		require.ErrorIs(t, err, ring.ErrEmptyRing)
	})
}

func TestNewRingClient(t *testing.T) {
	t.Run("returns the gateway as owner to a ring client in the same process", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		cfg := newTestConfig(kvStore, "gateway-0")
		reg := prometheus.NewRegistry()

		g := newTestGateway(t, cfg, reg)
		startService(t, g)

		client, err := NewRingClient(cfg.Ring, log.NewNopLogger(), reg)
		require.NoError(t, err)
		startService(t, client)

		require.Eventually(t, func() bool {
			return client.Ring.InstancesCount() == 1
		}, 10*time.Second, 50*time.Millisecond)

		owners, err := NewRingOwnership(client.Ring).Owners("tenant", metastore.IndexEntry{Path: "index/a"})
		require.NoError(t, err)
		require.Len(t, owners.Instances, 1)
		require.Equal(t, "gateway-0", owners.Instances[0].Id)
	})

	t.Run("returns an error when the heartbeat timeout is 0", func(t *testing.T) {
		cfg := newTestConfig(newTestKVStore(t), "gateway-0")
		cfg.Ring.HeartbeatTimeout = 0

		_, err := NewRingClient(cfg.Ring, log.NewNopLogger(), prometheus.NewRegistry())

		require.EqualError(t, err, "-dataobj.metastore-gateway.ring.heartbeat-timeout must be greater than 0")
	})
}

// newTestInstances returns n ACTIVE instances. The tokens of an instance
// depend only on its index.
func newTestInstances(n int) []testInstance {
	instances := make([]testInstance, 0, n)
	for i := range n {
		rnd := rand.New(rand.NewSource(int64(i)))
		tokens := make([]uint32, testTokensPerInstance)
		for j := range tokens {
			tokens[j] = rnd.Uint32()
		}
		slices.Sort(tokens)
		instances = append(instances, testInstance{id: fmt.Sprintf("gateway-%d", i), state: ring.ACTIVE, tokens: tokens})
	}
	return instances
}

type testInstance struct {
	id             string
	state          ring.InstanceState
	zone           string
	staleHeartbeat bool
	tokens         []uint32
}

// newTestRing returns a running ring that holds instances. The address of an
// instance is its ID. The ring is zone-aware when an instance has a zone.
func newTestRing(t *testing.T, instances []testInstance) *ring.Ring {
	t.Helper()

	desc := ring.NewDesc()
	zoneAware := false
	for _, instance := range instances {
		heartbeat := time.Now()
		if instance.staleHeartbeat {
			heartbeat = heartbeat.Add(-2 * testHeartbeatTimeout)
		}
		zoneAware = zoneAware || instance.zone != ""
		desc.Ingesters[instance.id] = ring.InstanceDesc{
			Id:                  instance.id,
			Addr:                instance.id,
			State:               instance.state,
			Zone:                instance.zone,
			Timestamp:           heartbeat.Unix(),
			RegisteredTimestamp: time.Now().Add(-10 * time.Minute).Unix(),
			Tokens:              instance.tokens,
		}
	}

	kvStore, closer := consul.NewInMemoryClient(ring.GetCodec(), log.NewNopLogger(), nil)
	t.Cleanup(func() { _ = closer.Close() })
	require.NoError(t, kvStore.CAS(t.Context(), ringKey, func(any) (any, bool, error) {
		return desc, true, nil
	}))

	client, err := NewRingClient(
		RingConfig{
			KVStore:              kv.Config{Mock: kvStore},
			HeartbeatTimeout:     testHeartbeatTimeout,
			ZoneAwarenessEnabled: zoneAware,
		},
		log.NewNopLogger(),
		prometheus.NewRegistry(),
	)
	require.NoError(t, err)
	startService(t, client)
	r := client.Ring
	require.Equal(t, len(instances), r.InstancesCount())
	return r
}

func instanceIDs(set ring.ReplicationSet) []string {
	ids := make([]string, 0, len(set.Instances))
	for _, instance := range set.Instances {
		ids = append(ids, instance.Id)
	}
	return ids
}

func instanceIndex(t *testing.T, instances []testInstance, id string) int {
	t.Helper()

	i := slices.IndexFunc(instances, func(instance testInstance) bool { return instance.id == id })
	require.GreaterOrEqual(t, i, 0)
	return i
}
