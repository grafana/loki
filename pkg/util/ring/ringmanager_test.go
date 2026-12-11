package ring

import (
	"context"
	"errors"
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

const (
	testInstanceID = "instance-1"
	testTokens     = 8
)

func newTestServerRingManager(t *testing.T) *RingManager {
	t.Helper()
	kvStore, closer := consul.NewInMemoryClient(ring.GetCodec(), log.NewNopLogger(), nil)
	t.Cleanup(func() { _ = closer.Close() })

	cfg := RingConfig{
		KVStore:          kv.Config{Mock: kvStore},
		HeartbeatPeriod:  100 * time.Millisecond,
		HeartbeatTimeout: time.Minute,
		InstanceID:       testInstanceID,
		InstanceAddr:     "127.0.0.1",
		InstancePort:     9095,
	}
	rm, err := NewRingManager("test", ServerMode, cfg, 1, 8, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	return rm
}

func instanceState(t *testing.T, rm *RingManager) ring.InstanceState {
	t.Helper()
	desc, err := rm.Ring.GetInstance(testInstanceID)
	if err != nil {
		return ring.PENDING
	}
	return desc.State
}

func TestRingManager_NoBeforeActiveGoesActive(t *testing.T) {
	rm := newTestServerRingManager(t)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), rm))
	t.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.Background(), rm) })

	require.Equal(t, ring.ACTIVE, instanceState(t, rm))
}

func TestRingManager_BeforeActiveHoldsJoining(t *testing.T) {
	rm := newTestServerRingManager(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	rm.SetBeforeActive(func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	require.NoError(t, rm.StartAsync(context.Background()))
	t.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.Background(), rm) })

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("before-active hook was not called")
	}

	// While the hook runs, the instance stays JOINING and the service is not running.
	for range 5 {
		require.Equal(t, ring.JOINING, instanceState(t, rm))
		require.Equal(t, services.Starting, rm.State())
		time.Sleep(100 * time.Millisecond)
	}

	close(release)
	require.NoError(t, rm.AwaitRunning(context.Background()))
	require.Equal(t, ring.ACTIVE, instanceState(t, rm))
}

func TestRingManager_BeforeActiveErrorFailsStart(t *testing.T) {
	rm := newTestServerRingManager(t)
	rm.SetBeforeActive(func(context.Context) error { return errors.New("preload failed") })

	err := services.StartAndAwaitRunning(context.Background(), rm)
	require.ErrorContains(t, err, "preload failed")
	require.Equal(t, services.Failed, rm.State())
}

func TestRingManagerOptions(t *testing.T) {
	t.Run("registers the instance under the name when there is no ring key", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		rm := newTestRingManagerOnStore(t, "test-name", kvStore)

		startRingManager(t, rm)

		require.Contains(t, getTestRing(t, kvStore, "test-name").Ingesters, testInstanceID)
	})

	t.Run("replaces the tokens that the ring holds for the instance when there is a token generator", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		putTestInstance(t, kvStore, "test-name", testInstanceID, newSequentialTokens(2*testTokens))
		want := ring.NewRandomTokenGeneratorWithSeed(1).GenerateTokens(testTokens, nil)
		rm := newTestRingManagerOnStore(t, "test-name", kvStore, WithTokenGenerator(ring.NewRandomTokenGeneratorWithSeed(1)))

		startRingManager(t, rm)

		require.ElementsMatch(t, want, getTestRing(t, kvStore, "test-name").Ingesters[testInstanceID].Tokens)
	})

	t.Run("keeps the tokens that the ring holds for the instance when there is no token generator", func(t *testing.T) {
		kvStore := newTestKVStore(t)
		tokens := newSequentialTokens(testTokens)
		putTestInstance(t, kvStore, "test-name", testInstanceID, tokens)
		rm := newTestRingManagerOnStore(t, "test-name", kvStore)

		startRingManager(t, rm)

		require.ElementsMatch(t, tokens, getTestRing(t, kvStore, "test-name").Ingesters[testInstanceID].Tokens)
	})
}

func TestRingManager_Stop(t *testing.T) {
	t.Run("returns an error and ends Failed when the instance cannot leave the ring", func(t *testing.T) {
		kvStore := &failingKVStore{Client: newTestKVStore(t)}
		rm := newTestRingManagerOnStore(t, "test-name", kvStore)
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), rm))

		kvStore.failCAS.Store(true)
		err := services.StopAndAwaitTerminated(t.Context(), rm)

		require.ErrorContains(t, err, "stop test-name ring manager subservices")
		require.Equal(t, services.Failed, rm.State())
	})
}

func newTestKVStore(t *testing.T) kv.Client {
	t.Helper()

	kvStore, closer := consul.NewInMemoryClient(ring.GetCodec(), log.NewNopLogger(), nil)
	t.Cleanup(func() { _ = closer.Close() })
	return kvStore
}

func newTestRingManagerOnStore(t *testing.T, name string, kvStore kv.Client, opts ...RingManagerOption) *RingManager {
	t.Helper()

	rm, err := NewRingManager(name, ServerMode, newTestRingConfig(kvStore), 1, testTokens, log.NewNopLogger(), prometheus.NewRegistry(), opts...)
	require.NoError(t, err)
	return rm
}

func getTestRing(t *testing.T, kvStore kv.Client, key string) *ring.Desc {
	t.Helper()

	value, err := kvStore.Get(t.Context(), key)
	require.NoError(t, err)
	if value == nil {
		return ring.NewDesc()
	}
	return value.(*ring.Desc)
}

func startRingManager(t *testing.T, rm *RingManager) {
	t.Helper()

	require.NoError(t, services.StartAndAwaitRunning(t.Context(), rm))
	t.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.WithoutCancel(t.Context()), rm) })
}

func newTestRingConfig(kvStore kv.Client) RingConfig {
	return RingConfig{
		KVStore:          kv.Config{Mock: kvStore},
		HeartbeatPeriod:  100 * time.Millisecond,
		HeartbeatTimeout: time.Minute,
		InstanceID:       testInstanceID,
		InstanceAddr:     "127.0.0.1",
		InstancePort:     9095,
	}
}

func newSequentialTokens(n int) []uint32 {
	tokens := make([]uint32, n)
	for i := range tokens {
		tokens[i] = uint32(i + 1)
	}
	return tokens
}

func putTestInstance(t *testing.T, kvStore kv.Client, key, instanceID string, tokens []uint32) {
	t.Helper()

	require.NoError(t, kvStore.CAS(t.Context(), key, func(any) (any, bool, error) {
		desc := ring.NewDesc()
		desc.Ingesters[instanceID] = ring.InstanceDesc{
			Id:        instanceID,
			Addr:      "127.0.0.1:9095",
			State:     ring.ACTIVE,
			Tokens:    tokens,
			Timestamp: time.Now().Unix(),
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
