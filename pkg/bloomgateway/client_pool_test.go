package bloomgateway

import (
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring/client"
	"github.com/stretchr/testify/require"
	grpc_health_v1 "google.golang.org/grpc/health/grpc_health_v1"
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

type fakePoolClient struct {
	grpc_health_v1.HealthClient
	closeCalls int
}

func (c *fakePoolClient) Close() error {
	c.closeCalls++
	return nil
}

func TestJumpHashClientPoolClosesClientsForRemovedAddresses(t *testing.T) {
	provider := &provider{}
	provider.UpdateAddresses([]string{"127.0.0.1:9095", "127.0.0.1:9096"})

	clients := map[string]*fakePoolClient{}
	factory := ClientFactory(func(addr string) (client.PoolClient, error) {
		c := &fakePoolClient{}
		clients[addr] = c
		return c, nil
	})

	pool, err := NewJumpHashClientPool(factory, provider, time.Hour, log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(pool.Stop)

	_, err = pool.GetClientFor("127.0.0.1:9095")
	require.NoError(t, err)
	_, err = pool.GetClientFor("127.0.0.1:9096")
	require.NoError(t, err)

	// 9095 moves away, 9096 stays.
	provider.UpdateAddresses([]string{"127.0.0.1:9096"})
	require.NoError(t, pool.updateLoop(nil))

	require.Equal(t, 1, clients["127.0.0.1:9095"].closeCalls)
	require.Equal(t, 0, clients["127.0.0.1:9096"].closeCalls)

	_, ok := pool.clients["127.0.0.1:9095"]
	require.False(t, ok, "the client for the removed address should be dropped from the pool")
	_, ok = pool.clients["127.0.0.1:9096"]
	require.True(t, ok, "the client for the surviving address should be kept")
}
