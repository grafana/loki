package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

func TestNew(t *testing.T) {
	t.Run("returns a service that has not started", func(t *testing.T) {
		g := newTestGateway(t, newTestConfig(newTestKVStore(t), "gateway-0"), prometheus.NewRegistry())

		require.Equal(t, services.New, g.State())
	})

	t.Run("returns an error when the instance ID does not end with a number", func(t *testing.T) {
		_, err := New(newTestConfig(newTestKVStore(t), "gateway"), log.NewNopLogger(), prometheus.NewRegistry())

		require.EqualError(t, err, `-dataobj.metastore-gateway.ring.instance-id "gateway" must end with a dash and a number, for example gateway-0`)
	})

	t.Run("returns an error when the instance zone is not in the list of zones", func(t *testing.T) {
		cfg := newTestConfig(newTestKVStore(t), "gateway-0")
		cfg.Ring.InstanceZone = "zone-c"
		cfg.Ring.SpreadMinimizingZones = []string{"zone-a", "zone-b"}

		_, err := New(cfg, log.NewNopLogger(), prometheus.NewRegistry())

		require.EqualError(t, err, `-dataobj.metastore-gateway.ring.instance-availability-zone "zone-c" is not in -dataobj.metastore-gateway.ring.spread-minimizing-zones "zone-a,zone-b"`)
	})

	t.Run("returns an error when the heartbeat timeout is 0", func(t *testing.T) {
		cfg := newTestConfig(newTestKVStore(t), "gateway-0")
		cfg.Ring.HeartbeatTimeout = 0

		_, err := New(cfg, log.NewNopLogger(), prometheus.NewRegistry())

		require.EqualError(t, err, "-dataobj.metastore-gateway.ring.heartbeat-timeout must be greater than 0")
	})
}

func TestGateway_Ring(t *testing.T) {
	t.Run("is ACTIVE in the ring with 512 tokens when it is running", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		g := newTestGateway(t, newTestConfig(kvStore, "gateway-0"), prometheus.NewRegistry())

		startService(t, g)

		instance := getRingInstance(t, kvStore, "gateway-0")
		require.Equal(t, ring.ACTIVE, instance.State)
		require.Len(t, instance.Tokens, 512)
	})

	t.Run("advertises the instance port when it is set", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		cfg := newTestConfig(kvStore, "gateway-0")
		cfg.Ring.InstancePort = 9095
		cfg.Ring.ListenPort = 7777
		startService(t, newTestGateway(t, cfg, prometheus.NewRegistry()))

		require.Equal(t, "127.0.0.1:9095", getRingInstance(t, kvStore, "gateway-0").Addr)
	})

	t.Run("advertises the listen port when there is no instance port", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		cfg := newTestConfig(kvStore, "gateway-0")
		cfg.Ring.InstancePort = 0
		cfg.Ring.ListenPort = 7777
		startService(t, newTestGateway(t, cfg, prometheus.NewRegistry()))

		require.Equal(t, "127.0.0.1:7777", getRingInstance(t, kvStore, "gateway-0").Addr)
	})

	t.Run("registers the instance in its zone", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		cfg := newTestConfig(kvStore, "gateway-0")
		cfg.Ring.InstanceZone = "zone-b"
		cfg.Ring.SpreadMinimizingZones = []string{"zone-a", "zone-b"}
		startService(t, newTestGateway(t, cfg, prometheus.NewRegistry()))

		require.Equal(t, "zone-b", getRingInstance(t, kvStore, "gateway-0").Zone)
	})

	t.Run("is not in the ring after it stops", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		g := newTestGateway(t, newTestConfig(kvStore, "gateway-0"), prometheus.NewRegistry())
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), g))

		require.NoError(t, services.StopAndAwaitTerminated(t.Context(), g))

		require.NotContains(t, getRing(t, kvStore).Ingesters, "gateway-0")
	})

	t.Run("registers the same tokens after a restart", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		cfg := newTestConfig(kvStore, "gateway-3")

		first := newTestGateway(t, cfg, prometheus.NewRegistry())
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), first))
		tokensBefore := getRingInstance(t, kvStore, "gateway-3").Tokens
		require.NoError(t, services.StopAndAwaitTerminated(t.Context(), first))

		second := newTestGateway(t, cfg, prometheus.NewRegistry())
		startService(t, second)

		require.Equal(t, tokensBefore, getRingInstance(t, kvStore, "gateway-3").Tokens)
	})

	t.Run("registers different tokens for different instances", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		for _, id := range []string{"gateway-0", "gateway-1"} {
			g := newTestGateway(t, newTestConfig(kvStore, id), prometheus.NewRegistry())
			startService(t, g)
		}

		require.NotEqual(t, getRingInstance(t, kvStore, "gateway-0").Tokens, getRingInstance(t, kvStore, "gateway-1").Tokens)
	})

	t.Run("removes an instance whose last heartbeat is older than 10 heartbeat timeouts and keeps a younger one", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		putStaleInstance(t, kvStore, "gateway-9", time.Now().Add(-time.Hour))
		putStaleInstance(t, kvStore, "gateway-8", time.Now().Add(-5*time.Minute))
		g := newTestGateway(t, newTestConfig(kvStore, "gateway-0"), prometheus.NewRegistry())

		startService(t, g)

		require.Eventually(t, func() bool {
			_, found := getRing(t, kvStore).Ingesters["gateway-9"]
			return !found
		}, 10*time.Second, 50*time.Millisecond)
		require.Contains(t, getRing(t, kvStore).Ingesters, "gateway-8")
	})

	t.Run("serves the ring page", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		g := newTestGateway(t, newTestConfig(kvStore, "gateway-0"), prometheus.NewRegistry())
		startService(t, g)

		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dataobj-metastore-gateway/ring", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "gateway-0")
	})

	t.Run("returns an error when it cannot leave the ring", func(t *testing.T) {
		kvStore := &failingKVStore{Client: newTestKVStore(t)}
		g := newTestGateway(t, newTestConfig(kvStore, "gateway-0"), prometheus.NewRegistry())
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), g))

		kvStore.failCAS.Store(true)
		err := services.StopAndAwaitTerminated(t.Context(), g)

		require.ErrorContains(t, err, "leave the gateway ring")
	})

	t.Run("fails with the ring manager error when the ring manager stops with an error", func(t *testing.T) {
		kvStore := &failingKVStore{Client: newTestKVStore(t)}
		g := newTestGateway(t, newTestConfig(kvStore, "gateway-0"), prometheus.NewRegistry())
		startService(t, g)

		kvStore.failCAS.Store(true)
		g.ring.RingLifecycler.StopAsync()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		require.Error(t, g.AwaitTerminated(ctx))
		require.Equal(t, services.Failed, g.State())
		require.ErrorContains(t, g.FailureCase(), "gateway subservice failed: service dataobj-metastore-gateway ring manager failed")
	})
}

func newTestKVStore(t *testing.T) kv.Client {
	t.Helper()

	kvStore, closer := consul.NewInMemoryClient(ring.GetCodec(), log.NewNopLogger(), nil)
	t.Cleanup(func() { _ = closer.Close() })
	return kvStore
}

func newTestConfig(kvStore kv.Client, instanceID string) Config {
	return Config{Ring: RingConfig{
		KVStore:          kv.Config{Mock: kvStore},
		HeartbeatPeriod:  50 * time.Millisecond,
		HeartbeatTimeout: time.Minute,
		InstanceID:       instanceID,
		InstanceAddr:     "127.0.0.1",
		InstancePort:     9095,
	}}
}

// startService starts svc and stops it when the test ends. The cleanup context
// does not derive its cancellation from the test, because the test context is
// already canceled when cleanups run.
func startService(t *testing.T, svc services.Service) {
	t.Helper()

	require.NoError(t, services.StartAndAwaitRunning(t.Context(), svc))
	t.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.WithoutCancel(t.Context()), svc) })
}

func newTestGateway(t *testing.T, cfg Config, reg prometheus.Registerer) *Gateway {
	t.Helper()

	g, err := New(cfg, log.NewNopLogger(), reg)
	require.NoError(t, err)
	return g
}

func getRing(t *testing.T, kvStore kv.Client) *ring.Desc {
	t.Helper()

	value, err := kvStore.Get(t.Context(), ringKey)
	require.NoError(t, err)
	if value == nil {
		return ring.NewDesc()
	}
	return value.(*ring.Desc)
}

func getRingInstance(t *testing.T, kvStore kv.Client, instanceID string) ring.InstanceDesc {
	t.Helper()

	instance, found := getRing(t, kvStore).Ingesters[instanceID]
	require.True(t, found, "instance %s is not in the ring", instanceID)
	return instance
}

func putStaleInstance(t *testing.T, kvStore kv.Client, instanceID string, lastHeartbeat time.Time) {
	t.Helper()

	require.NoError(t, kvStore.CAS(t.Context(), ringKey, func(in any) (any, bool, error) {
		desc := ring.GetOrCreateRingDesc(in)
		desc.Ingesters[instanceID] = ring.InstanceDesc{
			Id:        instanceID,
			Addr:      "127.0.0.2:9095",
			State:     ring.ACTIVE,
			Tokens:    []uint32{1, 2, 3},
			Timestamp: lastHeartbeat.Unix(),
		}
		return desc, true, nil
	}))
}

// failingKVStore fails every CAS while failCAS is true.
type failingKVStore struct {
	kv.Client

	failCAS atomic.Bool
}

func (s *failingKVStore) CAS(ctx context.Context, key string, f func(in any) (out any, retry bool, err error)) error {
	if s.failCAS.Load() {
		return errors.New("the KV store is down")
	}
	return s.Client.CAS(ctx, key, f)
}
