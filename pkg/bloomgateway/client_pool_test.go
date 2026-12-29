package bloomgateway

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/health/grpc_health_v1"
)

type provider struct {
	mu        sync.Mutex
	addresses []string
}

func (p *provider) Addresses() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.addresses
}

func (p *provider) UpdateAddresses(newAddresses []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addresses = newAddresses
}

func TestJumpHashClientPool_UpdateLoop(t *testing.T) {
	interval := 100 * time.Millisecond

	provider := &provider{}
	provider.UpdateAddresses([]string{"localhost:9095"})
	pool, err := NewJumpHashClientPool(nil, provider, interval, log.NewNopLogger())
	require.NoError(t, err)
	require.Len(t, pool.Addrs(), 1)
	require.Equal(t, "127.0.0.1:9095", pool.Addrs()[0].String())

	// update address list
	provider.UpdateAddresses([]string{"localhost:9095", "localhost:9096"})
	// wait refresh interval
	time.Sleep(2 * interval)
	// pool has been updated
	require.Len(t, pool.Addrs(), 2)
	require.Equal(t, "127.0.0.1:9095", pool.Addrs()[0].String())
	require.Equal(t, "127.0.0.1:9096", pool.Addrs()[1].String())
}

type mockPoolClient struct {
	grpc_health_v1.HealthClient
	closed atomic.Bool
}

func (c *mockPoolClient) Close() error {
	c.closed.Store(true)
	return nil
}

func newMockClientFactory() ClientFactory {
	return func(_ string) (client.PoolClient, error) {
		return &mockPoolClient{}, nil
	}
}

// newTestPool returns a pool whose update loop does not run on its own, so
// tests call updateLoop directly to control when the server list is updated.
func newTestPool(t *testing.T, addresses ...string) (*JumpHashClientPool, *provider) {
	t.Helper()
	provider := &provider{}
	provider.UpdateAddresses(addresses)
	pool, err := NewJumpHashClientPool(newMockClientFactory(), provider, time.Hour, log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(pool.Stop)
	return pool, provider
}

func getMockClient(t *testing.T, pool *JumpHashClientPool, addr string) *mockPoolClient {
	t.Helper()
	c, err := pool.GetClientFor(addr)
	require.NoError(t, err)
	return c.(*mockPoolClient)
}

func TestJumpHashClientPool_ClosesClientsForRemovedAddresses(t *testing.T) {
	pool, provider := newTestPool(t, "127.0.0.1:9095", "127.0.0.1:9096")

	kept := getMockClient(t, pool, "127.0.0.1:9095")
	removed := getMockClient(t, pool, "127.0.0.1:9096")

	provider.UpdateAddresses([]string{"127.0.0.1:9095"})
	require.NoError(t, pool.updateLoop(context.Background()))

	require.True(t, removed.closed.Load(), "client for removed address must be closed")
	require.False(t, kept.closed.Load(), "client for remaining address must not be closed")
	require.Same(t, kept, getMockClient(t, pool, "127.0.0.1:9095"))

	// A server that comes back gets a new client instead of the closed one.
	provider.UpdateAddresses([]string{"127.0.0.1:9095", "127.0.0.1:9096"})
	require.NoError(t, pool.updateLoop(context.Background()))

	readded := getMockClient(t, pool, "127.0.0.1:9096")
	require.NotSame(t, removed, readded)
	require.False(t, readded.closed.Load())
}

// The provider can return hostnames, while clients are cached by the resolved
// address returned by Addr. Clients must not be removed because of that
// difference (see https://github.com/grafana/loki/pull/14367).
func TestJumpHashClientPool_KeepsClientsForHostnameAddresses(t *testing.T) {
	pool, _ := newTestPool(t, "localhost:9095")

	addr, err := pool.Addr("key")
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:9095", addr)
	c := getMockClient(t, pool, addr)

	require.NoError(t, pool.updateLoop(context.Background()))
	require.NoError(t, pool.updateLoop(context.Background()))

	require.False(t, c.closed.Load())
	require.Same(t, c, getMockClient(t, pool, addr))
}

func TestJumpHashClientPool_KeepsClientsWhenServerUpdateFails(t *testing.T) {
	pool, provider := newTestPool(t, "127.0.0.1:9095")
	c := getMockClient(t, pool, "127.0.0.1:9095")

	// An address without a port cannot be resolved, so the server list is not updated.
	provider.UpdateAddresses([]string{"127.0.0.1"})
	require.NoError(t, pool.updateLoop(context.Background()))

	require.Len(t, pool.Addrs(), 1)
	require.False(t, c.closed.Load())
	require.Same(t, c, getMockClient(t, pool, "127.0.0.1:9095"))
}
