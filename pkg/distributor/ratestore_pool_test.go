package distributor

import (
	"context"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/ring"
	ring_client "github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/ingester"
	"github.com/grafana/loki/v3/pkg/ingester/client"
	limits_frontend "github.com/grafana/loki/v3/pkg/limits/frontend"
	limits_frontend_client "github.com/grafana/loki/v3/pkg/limits/frontend/client"
	"github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/util/constants"
	loki_net "github.com/grafana/loki/v3/pkg/util/net"
	"github.com/grafana/loki/v3/pkg/validation"
)

// deadIngester accepts TCP connections and closes them at once, so a gRPC
// client never gets a working connection to it and keeps redialing. It counts
// the dials.
type deadIngester struct {
	lis   net.Listener
	dials atomic.Int64
}

func newDeadIngester(t *testing.T) *deadIngester {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	d := &deadIngester{lis: lis}
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			d.dials.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = lis.Close() })
	return d
}

func (d *deadIngester) addr() string { return d.lis.Addr().String() }

func setRingIngesters(t *testing.T, kvStore kv.Client, addrs ...string) {
	t.Helper()
	descs := map[string]ring.InstanceDesc{}
	for i, addr := range addrs {
		descs[addr] = ring.InstanceDesc{
			Addr:                addr,
			State:               ring.ACTIVE,
			Timestamp:           time.Now().Unix(),
			RegisteredTimestamp: time.Now().Add(-10 * time.Minute).Unix(),
			Tokens:              []uint32{uint32(i + 1)},
		}
	}
	require.NoError(t, kvStore.CAS(context.Background(), ingester.RingKey, func(_ interface{}) (interface{}, bool, error) {
		return &ring.Desc{Ingesters: descs}, true, nil
	}))
}

// newRateStoreTestDistributor starts a distributor whose rate store polls the
// ingesters in kvStore, with short pool cleanup and rate update periods.
func newRateStoreTestDistributor(t *testing.T, kvStore kv.Client) *Distributor {
	t.Helper()

	ingestersRing, err := ring.New(ring.Config{
		KVStore:           kv.Config{Mock: kvStore},
		HeartbeatTimeout:  60 * time.Minute,
		ReplicationFactor: 1,
	}, ingester.RingKey, ingester.RingKey, nil, nil)
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), ingestersRing))
	t.Cleanup(func() { ingestersRing.StopAsync() })

	limitsFrontendRing, err := ring.New(ring.Config{
		KVStore:           kv.Config{Mock: kvStore},
		HeartbeatTimeout:  60 * time.Minute,
		ReplicationFactor: 1,
	}, limits_frontend.RingKey, limits_frontend.RingKey, nil, nil)
	require.NoError(t, err)

	partitionRing, err := ring.NewPartitionRing(ring.PartitionRingDesc{
		Partitions: map[int32]ring.PartitionDesc{0: {Id: 0, Tokens: []uint32{1}, State: ring.PartitionActive, StateTimestamp: time.Now().Unix()}},
		Owners:     map[string]ring.OwnerDesc{"owner0": {OwnedPartition: 0, State: ring.OwnerActive, UpdatedTimestamp: time.Now().Unix()}},
	})
	require.NoError(t, err)

	loopbackName, err := loki_net.LoopbackInterfaceName()
	require.NoError(t, err)

	var distributorConfig Config
	var clientConfig client.Config
	flagext.DefaultValues(&distributorConfig, &clientConfig)
	distributorConfig.DistributorRing.HeartbeatPeriod = 100 * time.Millisecond
	distributorConfig.DistributorRing.InstanceID = "distributor-0"
	distributorConfig.DistributorRing.KVStore.Mock = kvStore
	distributorConfig.DistributorRing.InstanceAddr = "127.0.0.1"
	distributorConfig.DistributorRing.InstanceInterfaceNames = []string{loopbackName}
	distributorConfig.RateStore.StreamRateUpdateInterval = 50 * time.Millisecond
	distributorConfig.RateStore.IngesterReqTimeout = 50 * time.Millisecond
	clientConfig.PoolConfig.ClientCleanupPeriod = 50 * time.Millisecond
	// The dead ingesters fail every health check, so with health checks on
	// cleanUnhealthy could drop the departed client too. Without them only the
	// ring can remove it.
	clientConfig.PoolConfig.HealthCheckIngesters = false

	limits := &validation.Limits{}
	flagext.DefaultValues(limits)
	limits.ShardStreams.Enabled = true
	overrides, err := validation.NewOverrides(*limits, nil)
	require.NoError(t, err)

	d, err := New(distributorConfig, ingester.Config{MaxChunkAge: 2 * time.Hour}, clientConfig, runtime.DefaultTenantConfigs(),
		ingestersRing, mockPartitionRingReader{ring: partitionRing}, overrides, prometheus.NewPedanticRegistry(), constants.Loki,
		nil, nil, limits_frontend_client.Config{}, limitsFrontendRing, 1, log.NewNopLogger())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), d))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), d)) })
	return d
}

// An ingester that leaves the ring must lose its rate store client, or the
// client's gRPC connection keeps redialing the departed ingester's address.
func TestRateStoreClientPoolRemovesIngestersThatLeftTheRing(t *testing.T) {
	kvStore, closer := consul.NewInMemoryClient(ring.GetCodec(), log.NewNopLogger(), nil)
	t.Cleanup(func() { _ = closer.Close() })

	departed := newDeadIngester(t)
	remaining := newDeadIngester(t)
	setRingIngesters(t, kvStore, departed.addr(), remaining.addr())

	d := newRateStoreTestDistributor(t, kvStore)
	pool, ok := d.rateStore.(*rateStore).clientPool.(*ring_client.Pool)
	require.True(t, ok)

	require.Eventually(t, func() bool {
		return slices.Contains(pool.RegisteredAddresses(), departed.addr()) && departed.dials.Load() > 0
	}, 5*time.Second, 10*time.Millisecond, "rate store never dialed the ingester")

	setRingIngesters(t, kvStore, remaining.addr())

	require.Eventually(t, func() bool {
		return !slices.Contains(pool.RegisteredAddresses(), departed.addr())
	}, 5*time.Second, 10*time.Millisecond, "rate store kept a client for an ingester that left the ring")
}
