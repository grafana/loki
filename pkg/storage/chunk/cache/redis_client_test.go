package cache

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedisClient(t *testing.T) {
	single, err := mockRedisClientSingle()
	require.Nil(t, err)
	defer single.Close()

	cluster, err := mockRedisClientCluster()
	require.Nil(t, err)
	defer cluster.Close()

	ctx := context.Background()

	tests := []struct {
		name   string
		client *RedisClient
	}{
		{
			name:   "single redis client",
			client: single,
		},
		{
			name:   "cluster redis client",
			client: cluster,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keys := []string{"key1", "key2", "key3"}
			bufs := [][]byte{[]byte("data1"), []byte("data2"), []byte("data3")}
			miss := []string{"miss1", "miss2"}

			// set values
			err := tt.client.MSet(ctx, keys, bufs)
			require.Nil(t, err)

			// get keys
			values, err := tt.client.MGet(ctx, keys)
			require.Nil(t, err)
			require.Len(t, values, len(keys))
			for i, value := range values {
				require.Equal(t, values[i], value)
			}

			// get missing keys
			values, err = tt.client.MGet(ctx, miss)
			require.Nil(t, err)
			require.Len(t, values, len(miss))
			for _, value := range values {
				require.Nil(t, value)
			}
		})
	}
}

func mockRedisClientSingle() (*RedisClient, error) {
	redisServer, err := miniredis.Run()
	if err != nil {
		return nil, err
	}
	return &RedisClient{
		expiration: time.Minute,
		timeout:    100 * time.Millisecond,
		rdb: redis.NewClient(&redis.Options{
			Addr: redisServer.Addr(),
		}),
	}, nil
}

func mockRedisClientCluster() (*RedisClient, error) {
	redisServer1, err := miniredis.Run()
	if err != nil {
		return nil, err
	}
	redisServer2, err := miniredis.Run()
	if err != nil {
		return nil, err
	}
	return &RedisClient{
		expiration: time.Minute,
		timeout:    100 * time.Millisecond,
		rdb: redis.NewClusterClient(&redis.ClusterOptions{
			Addrs: []string{
				redisServer1.Addr(),
				redisServer2.Addr(),
			},
		}),
	}, nil
}

func Test_deriveEndpoints(t *testing.T) {
	const (
		upstream   = "upstream"
		downstream = "downstream"
		lookback   = "localhost"
	)

	tests := []struct {
		name      string
		endpoints string
		lookup    func(host string) ([]string, error)
		want      []string
		wantErr   string
	}{
		{
			name:      "single endpoint",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{upstream}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream)},
			wantErr: "",
		},
		{
			name:      "multiple endpoints",
			endpoints: fmt.Sprintf("%s:6379,%s:6379", upstream, downstream), // note the space
			lookup: func(host string) ([]string, error) {
				return []string{host}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream), fmt.Sprintf("%s:6379", downstream)},
			wantErr: "",
		},
		{
			name:      "all loopback",
			endpoints: fmt.Sprintf("%s:6379", lookback),
			lookup: func(_ string) ([]string, error) {
				return []string{"::1", "127.0.0.1"}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", lookback)},
			wantErr: "",
		},
		{
			name:      "multiple loopback IPv4 addresses",
			endpoints: fmt.Sprintf("%s:6379", lookback),
			lookup: func(_ string) ([]string, error) {
				return []string{"127.0.0.1", "127.0.0.2"}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", lookback)},
			wantErr: "",
		},
		{
			name:      "dual-stack non-loopback address",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"192.0.2.10", "2001:db8::10"}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream)},
			wantErr: "",
		},
		{
			name:      "dual-stack non-loopback address reversed order",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"2001:db8::10", "192.0.2.10"}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream)},
			wantErr: "",
		},
		{
			name:      "duplicate IPv4 addresses",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"192.0.2.10", "192.0.2.10"}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream)},
			wantErr: "",
		},
		{
			name:      "IPv4 and IPv4-mapped IPv6 for same host",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"192.0.2.10", "::ffff:192.0.2.10"}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream)},
			wantErr: "",
		},
		{
			name:      "duplicate IPv6 addresses in different textual forms",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"2001:db8::1", "2001:0db8:0:0::1"}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream)},
			wantErr: "",
		},
		{
			name:      "duplicate dual-stack addresses",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"192.0.2.10", "192.0.2.10", "2001:db8::10", "2001:0db8::10"}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream)},
			wantErr: "",
		},
		{
			name:      "dual-stack with zone-scoped link-local IPv6",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"192.0.2.10", "fe80::1%eth0"}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream)},
			wantErr: "",
		},
		{
			name:      "distinct zone-scoped link-local IPv6 addresses",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"fe80::1%eth0", "fe80::1%eth1"}, nil
			},
			want:    []string{"[fe80::1%eth0]:6379", "[fe80::1%eth1]:6379"},
			wantErr: "",
		},
		{
			name:      "multiple distinct IPv4 addresses",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"192.0.2.10", "192.0.2.11"}, nil
			},
			want:    []string{"192.0.2.10:6379", "192.0.2.11:6379"},
			wantErr: "",
		},
		{
			name:      "multiple distinct IPv6 addresses",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"2001:db8::10", "2001:db8::11"}, nil
			},
			want:    []string{"[2001:db8::10]:6379", "[2001:db8::11]:6379"},
			wantErr: "",
		},
		{
			name:      "dual-stack multi-node cluster",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"192.0.2.10", "192.0.2.11", "2001:db8::10", "2001:db8::11"}, nil
			},
			want:    []string{"192.0.2.10:6379", "192.0.2.11:6379", "[2001:db8::10]:6379", "[2001:db8::11]:6379"},
			wantErr: "",
		},
		{
			name:      "asymmetric multi-node dual-stack",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"192.0.2.10", "192.0.2.11", "2001:db8::10"}, nil
			},
			want:    []string{"192.0.2.10:6379", "192.0.2.11:6379", "[2001:db8::10]:6379"},
			wantErr: "",
		},
		{
			name:      "mixed loopback and non-loopback IPv4",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{"127.0.0.1", "192.0.2.10"}, nil
			},
			want:    []string{"127.0.0.1:6379", "192.0.2.10:6379"},
			wantErr: "",
		},
		{
			name:      "non-loopback address resolving to multiple addresses",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{upstream, downstream}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream), fmt.Sprintf("%s:6379", downstream)},
			wantErr: "",
		},
		{
			name:      "empty DNS result",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return []string{}, nil
			},
			want:    []string{fmt.Sprintf("%s:6379", upstream)},
			wantErr: "",
		},
		{
			name:      "no such host",
			endpoints: fmt.Sprintf("%s:6379", upstream),
			lookup: func(_ string) ([]string, error) {
				return nil, fmt.Errorf("no such host")
			},
			want:    nil,
			wantErr: "no such host",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := deriveEndpoints(tt.endpoints, tt.lookup)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equalf(t, tt.want, got, "failed to derive correct endpoints from %v", tt.endpoints)
		})
	}
}

func startStandaloneRedisStub(t *testing.T) (addr string, port string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimSpace(line)
					if !strings.HasPrefix(line, "*") {
						continue
					}
					n, err := strconv.Atoi(line[1:])
					if err != nil {
						return
					}
					args := make([]string, 0, n)
					for i := 0; i < n; i++ {
						if _, err := r.ReadString('\n'); err != nil {
							return
						}
						arg, err := r.ReadString('\n')
						if err != nil {
							return
						}
						args = append(args, strings.ToUpper(strings.TrimSpace(arg)))
					}
					if len(args) == 0 {
						continue
					}
					switch args[0] {
					case "HELLO":
						_, _ = c.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
					case "CLIENT":
						_, _ = c.Write([]byte("+OK\r\n"))
					case "PING":
						_, _ = c.Write([]byte("+PONG\r\n"))
					case "CLUSTER":
						_, _ = c.Write([]byte("-ERR This instance has cluster support disabled\r\n"))
					default:
						_, _ = c.Write([]byte("+OK\r\n"))
					}
				}
			}(conn)
		}
	}()

	_, p, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return ln.Addr().String(), p
}

func TestRedisClientDualStackClientSelection(t *testing.T) {
	stubAddr, port := startStandaloneRedisStub(t)

	t.Run("dual-stack standalone selects single-node client and pings", func(t *testing.T) {
		endpoints, err := deriveEndpoints("loki-redis:"+port, func(string) ([]string, error) {
			return []string{"192.0.2.10", "2001:db8::10"}, nil
		})
		require.NoError(t, err)

		rdb := redis.NewUniversalClient(&redis.UniversalOptions{
			Addrs: endpoints,
			Dialer: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", stubAddr)
			},
		})
		defer func() { _ = rdb.Close() }()

		_, isSingle := rdb.(*redis.Client)
		require.True(t, isSingle, "expected *redis.Client for dual-stack standalone host, got %T", rdb)

		client := &RedisClient{
			expiration: time.Minute,
			timeout:    time.Second,
			rdb:        rdb,
		}
		require.NoError(t, client.Ping(context.Background()))
	})

	t.Run("multi-node dual-stack selects cluster client", func(t *testing.T) {
		endpoints, err := deriveEndpoints("loki-redis-cluster:"+port, func(string) ([]string, error) {
			return []string{"192.0.2.10", "192.0.2.11", "2001:db8::10", "2001:db8::11"}, nil
		})
		require.NoError(t, err)

		rdb := redis.NewUniversalClient(&redis.UniversalOptions{
			Addrs: endpoints,
		})
		defer func() { _ = rdb.Close() }()

		_, isCluster := rdb.(*redis.ClusterClient)
		require.True(t, isCluster, "expected *redis.ClusterClient for multi-node dual-stack host, got %T", rdb)
	})
}
