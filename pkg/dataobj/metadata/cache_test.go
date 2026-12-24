package metadata

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/dataobj/bucketstat"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/util/test"
	"github.com/grafana/loki/v3/pkg/xcap"
	"github.com/grafana/loki/v3/pkg/xcap/xcaptest"
)

func TestCache_MaxItemBytes(t *testing.T) {
	require.Equal(t, int64(1024), newTestCache(cache.NewMockCache(), 1024, nil).MaxItemBytes())
	require.Equal(t, int64(math.MaxInt64), newTestCache(cache.NewMockCache(), 0, nil).MaxItemBytes(), "a non-positive value means no limit")
	require.Equal(t, int64(math.MaxInt64), newTestCache(cache.NewMockCache(), -1, nil).MaxItemBytes(), "a non-positive value means no limit")
}

func TestCache_GetOrLoadMetadataRegion(t *testing.T) {
	t.Run("a miss loads and stores, a later call is served as a hit", func(t *testing.T) {
		mc := cache.NewMockCache()
		c := newTestCache(mc, 0, nil)

		var loads int
		load := func(ctx context.Context) ([]byte, error) {
			loads++
			recordStorageRead(ctx, bucketstat.StatObjectRequestsGetRange, len("metadata-blob"))
			return []byte("metadata-blob"), nil
		}
		ctx, recorded := xcaptest.NewRegion(t)

		// Miss: loads and stores.
		got, err := c.GetOrLoadMetadataRegion(ctx, "obj", load)
		require.NoError(t, err)
		require.Equal(t, []byte("metadata-blob"), got)
		require.Equal(t, 1, loads)
		require.Contains(t, mc.GetInternal(), keyPrefix+"obj")
		require.Equal(t, float64(1), testutil.ToFloat64(c.misses))
		require.Zero(t, testutil.ToFloat64(c.hits))
		require.Equal(t, int64(1), recorded(StatMetadataRequestsToCache))
		require.Zero(t, recorded(StatMetadataBytesFromCache))
		require.Equal(t, int64(1), recorded(StatMetadataRequestsToStorage))
		require.Equal(t, int64(len("metadata-blob")), recorded(StatMetadataBytesFromStorage))

		// Hit: served from the cache, no reload.
		got, err = c.GetOrLoadMetadataRegion(ctx, "obj", load)
		require.NoError(t, err)
		require.Equal(t, []byte("metadata-blob"), got)
		require.Equal(t, 1, loads, "second call is a cache hit")
		require.Equal(t, float64(1), testutil.ToFloat64(c.hits))
		require.Equal(t, float64(1), testutil.ToFloat64(c.misses), "the hit must not also count as a miss")
		require.Equal(t, int64(2), recorded(StatMetadataRequestsToCache))
		require.Equal(t, int64(len("metadata-blob")), recorded(StatMetadataBytesFromCache))
		require.Equal(t, int64(1), recorded(StatMetadataRequestsToStorage), "the hit sends no request")
		require.Equal(t, int64(len("metadata-blob")), recorded(StatMetadataBytesFromStorage))
	})

	t.Run("concurrent calls for a missing key share one lookup and one load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const n = 8

			backend := &gatedFetchCache{Cache: cache.NewMockCache(), release: make(chan struct{})}
			c := newTestCache(backend, 0, nil)
			ctx, recorded := xcaptest.NewRegion(t)

			var loads atomic.Int64
			load := func(ctx context.Context) ([]byte, error) {
				loads.Add(1)
				recordStorageRead(ctx, bucketstat.StatObjectRequestsGetRange, len("blob"))
				return []byte("blob"), nil
			}

			results := make([][]byte, n)
			errs := make([]error, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					results[i], errs[i] = c.GetOrLoadMetadataRegion(ctx, "obj", load)
				})
			}

			// Wait until every call waits for the lookup that blocks in Fetch.
			synctest.Wait()
			close(backend.release)
			wg.Wait()

			for i, r := range results {
				require.NoError(t, errs[i])
				require.Equal(t, []byte("blob"), r)
			}
			require.Equal(t, int64(1), backend.fetches.Load())
			require.Equal(t, int64(1), loads.Load())
			require.Equal(t, float64(1), testutil.ToFloat64(c.misses))
			require.Equal(t, int64(1), recorded(StatMetadataRequestsToCache))
			require.Equal(t, int64(1), recorded(StatMetadataRequestsToStorage))
			require.Equal(t, int64(len("blob")), recorded(StatMetadataBytesFromStorage))
		})
	})

	t.Run("concurrent calls for different keys each send their own lookup and get their own value", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			backend := &gatedFetchCache{Cache: cache.NewMockCache(), release: make(chan struct{})}
			c := newTestCache(backend, 0, nil)

			keys := []string{"a", "b"}
			results := make([][]byte, len(keys))
			errs := make([]error, len(keys))
			var wg sync.WaitGroup
			for i, key := range keys {
				wg.Go(func() {
					results[i], errs[i] = c.GetOrLoadMetadataRegion(t.Context(), key, func(context.Context) ([]byte, error) {
						return []byte("blob-" + key), nil
					})
				})
			}
			synctest.Wait()
			close(backend.release)
			wg.Wait()

			require.NoError(t, errors.Join(errs...))
			require.Equal(t, [][]byte{[]byte("blob-a"), []byte("blob-b")}, results)
			require.Equal(t, int64(len(keys)), backend.fetches.Load())
		})
	})

	t.Run("a fetch error falls back to a load instead of failing the call", func(t *testing.T) {
		mc := cache.NewMockCache()
		mc.SetErr(nil, errors.New("fetch boom"))
		c := newTestCache(mc, 0, nil)
		ctx, recorded := xcaptest.NewRegion(t)

		var loads int
		got, err := c.GetOrLoadMetadataRegion(ctx, "obj", func(ctx context.Context) ([]byte, error) {
			loads++
			recordStorageRead(ctx, bucketstat.StatObjectRequestsGetRange, len("blob"))
			return []byte("blob"), nil
		})
		require.NoError(t, err, "a fetch error degrades to a load, it does not fail the call")
		require.Equal(t, []byte("blob"), got)
		require.Equal(t, 1, loads)
		require.Equal(t, int64(1), recorded(StatMetadataRequestsToCache), "a failed lookup counts")
		require.Zero(t, recorded(StatMetadataBytesFromCache))
		require.Equal(t, int64(1), recorded(StatMetadataRequestsToStorage))
		require.Equal(t, int64(len("blob")), recorded(StatMetadataBytesFromStorage))
		require.Equal(t, float64(1), testutil.ToFloat64(c.errors.WithLabelValues("fetch")))
		require.Zero(t, testutil.ToFloat64(c.misses), "a fetch error is not a fact about the key, so it must not also count as a miss")
	})

	t.Run("a call with a canceled context returns its error and starts no lookup or load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := newTestCache(cache.NewMockCache(), 0, nil)

			regionCtx, recorded := xcaptest.NewRegion(t)
			ctx, cancel := context.WithCancel(regionCtx)
			cancel()

			_, err := c.GetOrLoadMetadataRegion(ctx, "obj", func(context.Context) ([]byte, error) {
				t.Error("load must not run: the context was already done")
				return nil, nil
			})
			synctest.Wait()

			require.ErrorIs(t, err, context.Canceled)
			require.Zero(t, recorded(StatMetadataRequestsToCache))
		})
	})

	t.Run("a lookup that exceeds the configured lookup timeout degrades to a load with the configured load timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := CacheConfig{LookupTimeout: 3 * time.Second, LoadTimeout: 7 * time.Second}
			backend := &gatedFetchCache{Cache: cache.NewMockCache(), release: make(chan struct{})}
			c := NewCache(backend, cfg, 0, KindLogsCache, NewCacheMetrics(nil), nil)

			var lookupTime, loadTimeLeft, storeTimeLeft time.Duration
			backend.onStore = func(ctx context.Context) {
				deadline, _ := ctx.Deadline()
				storeTimeLeft = time.Until(deadline)
			}
			start := time.Now()
			got, err := c.GetOrLoadMetadataRegion(t.Context(), "obj", func(ctx context.Context) ([]byte, error) {
				lookupTime = time.Since(start)
				deadline, _ := ctx.Deadline()
				loadTimeLeft = time.Until(deadline)
				return []byte("blob"), nil
			})

			require.NoError(t, err)
			require.Equal(t, []byte("blob"), got)
			require.Equal(t, cfg.LookupTimeout, lookupTime)
			require.Equal(t, cfg.LoadTimeout, loadTimeLeft)
			require.Equal(t, cfg.LoadTimeout, storeTimeLeft)
			require.Equal(t, float64(1), testutil.ToFloat64(c.errors.WithLabelValues("fetch")))
			require.Zero(t, testutil.ToFloat64(c.misses))
		})
	})

	t.Run("a caller that cancels during the lookup does not fail the callers that share it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mc := cache.NewMockCache()
			require.NoError(t, mc.Store(t.Context(), []string{keyPrefix + "obj"}, [][]byte{[]byte("blob")}))
			backend := &gatedFetchCache{Cache: mc, release: make(chan struct{})}
			c := newTestCache(backend, 0, nil)
			load := func(context.Context) ([]byte, error) {
				t.Error("load must not run: the key is cached")
				return nil, nil
			}

			starterCtx, cancel := context.WithCancel(t.Context())
			var (
				wg                  sync.WaitGroup
				starterErr, joinErr error
				joined              []byte
			)
			wg.Go(func() { _, starterErr = c.GetOrLoadMetadataRegion(starterCtx, "obj", load) })
			synctest.Wait()
			wg.Go(func() { joined, joinErr = c.GetOrLoadMetadataRegion(t.Context(), "obj", load) })
			synctest.Wait()

			cancel()
			synctest.Wait()
			close(backend.release)
			wg.Wait()

			require.ErrorIs(t, starterErr, context.Canceled)
			require.NoError(t, joinErr)
			require.Equal(t, []byte("blob"), joined)
			require.Equal(t, int64(1), backend.fetches.Load())
			require.Zero(t, testutil.ToFloat64(c.errors.WithLabelValues("fetch")))
			require.Equal(t, float64(1), testutil.ToFloat64(c.hits))
		})
	})

	t.Run("a store error is logged but still returns the loaded value", func(t *testing.T) {
		mc := cache.NewMockCache()
		mc.SetErr(errors.New("store boom"), nil)
		logger := &test.CapturingLogger{}
		c := newTestCache(mc, 0, logger)

		got, err := c.GetOrLoadMetadataRegion(context.Background(), "obj", func(context.Context) ([]byte, error) {
			return []byte("blob"), nil
		})
		require.NoError(t, err, "a store error is logged, not surfaced")
		require.Equal(t, []byte("blob"), got)
		require.Equal(t, float64(1), testutil.ToFloat64(c.errors.WithLabelValues("store")))
		require.Len(t, logger.Entries(), 1, "the store error is logged exactly once")
		require.Contains(t, logger.Entries()[0], "data object metadata cache store failed")
	})

	t.Run("a region larger than MaxItemBytes is never stored, even though the backend would accept it", func(t *testing.T) {
		mc := cache.NewMockCache()
		logger := &test.CapturingLogger{}
		c := newTestCache(mc, 3, logger)

		got, err := c.GetOrLoadMetadataRegion(context.Background(), "obj", func(context.Context) ([]byte, error) {
			return []byte("blob"), nil // 4 bytes, over the 3-byte limit
		})
		require.NoError(t, err, "the loaded value is still returned even though it was not stored")
		require.Equal(t, []byte("blob"), got)
		require.Empty(t, mc.GetInternal(), "an oversized region must never reach the backend")
		require.Equal(t, float64(1), testutil.ToFloat64(c.errors.WithLabelValues("store")))
		require.Len(t, logger.Entries(), 1)
		require.Contains(t, logger.Entries()[0], "data object metadata cache store skipped: region exceeds configured max item size")
	})

	t.Run("the context of the lookup and of the load keeps the values of the call that starts the lookup", func(t *testing.T) {
		backend := &gatedFetchCache{Cache: cache.NewMockCache(), release: make(chan struct{})}
		close(backend.release)
		c := newTestCache(backend, 0, nil)

		type ctxKey struct{}
		ctx := context.WithValue(t.Context(), ctxKey{}, "trace-id-123")

		var lookupValue, loadValue any
		backend.onFetch = func(fetchCtx context.Context) { lookupValue = fetchCtx.Value(ctxKey{}) }
		_, err := c.GetOrLoadMetadataRegion(ctx, "obj", func(loadCtx context.Context) ([]byte, error) {
			loadValue = loadCtx.Value(ctxKey{})
			return []byte("blob"), nil
		})
		require.NoError(t, err)
		require.Equal(t, "trace-id-123", lookupValue)
		require.Equal(t, "trace-id-123", loadValue)
	})

	t.Run("a caller's own cancellation does not abort the shared load for other callers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mc := cache.NewMockCache()
			c := newTestCache(mc, 0, nil)

			inLoad := make(chan struct{})
			release := make(chan struct{})
			var loads atomic.Int64
			load := func(ctx context.Context) ([]byte, error) {
				loads.Add(1)
				close(inLoad)
				<-release
				return []byte("blob"), ctx.Err()
			}

			// A caller triggers the load, then has its context canceled while the load is in flight.
			ctx, cancel := context.WithCancel(context.Background())
			callerErr := make(chan error, 1)
			go func() {
				_, err := c.GetOrLoadMetadataRegion(ctx, "obj", load)
				callerErr <- err
			}()
			<-inLoad
			cancel()
			require.Error(t, <-callerErr, "the canceled caller returns its own cancellation")

			// The load was detached from the caller, so it completes and caches despite the cancellation.
			close(release)
			synctest.Wait()
			_, bufs, _, _ := mc.Fetch(context.Background(), []string{keyPrefix + "obj"})
			require.Len(t, bufs, 1, "the detached load must still complete and store")

			// A later call is served from that cached value; load is not run again.
			got, err := c.GetOrLoadMetadataRegion(context.Background(), "obj", func(context.Context) ([]byte, error) {
				t.Error("load must not run: the value was cached by the detached load")
				return nil, nil
			})
			require.NoError(t, err)
			require.Equal(t, []byte("blob"), got)
			require.Equal(t, int64(1), loads.Load())
		})
	})

	t.Run("a load error surfaces to the caller", func(t *testing.T) {
		c := newTestCache(cache.NewMockCache(), 0, nil)

		_, err := c.GetOrLoadMetadataRegion(context.Background(), "obj", func(context.Context) ([]byte, error) {
			return nil, errors.New("load boom")
		})
		require.Error(t, err)
	})

	t.Run("a load that reaches its time limit returns an error that is not a deadline error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := newTestCache(cache.NewMockCache(), 0, nil)

			_, err := c.GetOrLoadMetadataRegion(t.Context(), "obj", func(ctx context.Context) ([]byte, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})

			require.EqualError(t, err, "loading the metadata of obj failed: context deadline exceeded")
			require.NotErrorIs(t, err, context.DeadlineExceeded)
		})
	})

	// A sentinel error wrapped by load must survive the singleflight round-trip unchanged: errors.Is
	// must still match it, so a caller (such as decoder.metadataViaCache) can distinguish a specific,
	// non-fatal load failure from a generic one. It must also not be misclassified as a Fetch-side
	// backend error: this is a load failure, which happens after Fetch has already missed.
	t.Run("a sentinel error wrapped by load survives the singleflight round trip", func(t *testing.T) {
		mc := cache.NewMockCache()
		c := newTestCache(mc, 0, nil)
		sentinel := errors.New("cannot cache this region")

		_, err := c.GetOrLoadMetadataRegion(context.Background(), "obj", func(context.Context) ([]byte, error) {
			return nil, fmt.Errorf("wrapped: %w", sentinel)
		})
		require.ErrorIs(t, err, sentinel)
		require.Zero(t, testutil.ToFloat64(c.errors.WithLabelValues("fetch")), "a load failure is not a Fetch-side backend error")
		require.Empty(t, mc.GetInternal(), "a failed load must not be stored")
	})
}

func TestCache_GetOrLoad(t *testing.T) {
	acceptPrefix := func(prefix string) func([]byte) bool {
		return func(buf []byte) bool { return strings.HasPrefix(string(buf), prefix) }
	}

	t.Run("returns a hit that accept approves and does not load", func(t *testing.T) {
		mc := cache.NewMockCache()
		c := newTestCache(mc, 0, nil)
		ctx, recorded := xcaptest.NewRegion(t)

		_, err := c.GetOrLoad(ctx, "obj", nil, func(ctx context.Context) ([]byte, error) {
			recordStorageRead(ctx, bucketstat.StatObjectRequestsGet, len("fresh-1"))
			return []byte("fresh-1"), nil
		})
		require.NoError(t, err)

		var loads int
		got, err := c.GetOrLoad(ctx, "obj", acceptPrefix("fresh"), func(context.Context) ([]byte, error) {
			loads++
			return []byte("fresh-2"), nil
		})
		require.NoError(t, err)
		require.Equal(t, []byte("fresh-1"), got)
		require.Zero(t, loads)
		require.Equal(t, float64(1), testutil.ToFloat64(c.hits))
		require.Equal(t, int64(2), recorded(StatMetadataRequestsToCache), "GetOrLoad records the statistics of any value, such as a table of contents")
		require.Equal(t, int64(len("fresh-1")), recorded(StatMetadataBytesFromCache))
		require.Equal(t, int64(1), recorded(StatMetadataRequestsToStorage), "a request for a whole object counts")
		require.Equal(t, int64(len("fresh-1")), recorded(StatMetadataBytesFromStorage))
	})

	t.Run("loads, stores over the old value and returns the new bytes when accept rejects the hit", func(t *testing.T) {
		mc := cache.NewMockCache()
		c := newTestCache(mc, 0, nil)

		_, err := c.GetOrLoad(t.Context(), "obj", nil, func(context.Context) ([]byte, error) { return []byte("stale-1"), nil })
		require.NoError(t, err)

		got, err := c.GetOrLoad(t.Context(), "obj", acceptPrefix("fresh"), func(context.Context) ([]byte, error) {
			return []byte("fresh-2"), nil
		})
		require.NoError(t, err)
		require.Equal(t, []byte("fresh-2"), got)
		require.Equal(t, []byte("fresh-2"), mc.GetInternal()[keyPrefix+"obj"])
		require.Zero(t, testutil.ToFloat64(c.hits), "a rejected hit is not a hit")
		require.Equal(t, float64(2), testutil.ToFloat64(c.misses), "the first load and the rejected hit are misses")
	})

	t.Run("loads and stores when the key is missing", func(t *testing.T) {
		mc := cache.NewMockCache()
		c := newTestCache(mc, 0, nil)

		got, err := c.GetOrLoad(t.Context(), "obj", acceptPrefix("fresh"), func(context.Context) ([]byte, error) {
			return []byte("fresh-1"), nil
		})
		require.NoError(t, err)
		require.Equal(t, []byte("fresh-1"), got)
		require.Equal(t, []byte("fresh-1"), mc.GetInternal()[keyPrefix+"obj"])
	})

	t.Run("makes one load for concurrent callers when accept rejects the cached value", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const callers = 8

			mc := cache.NewMockCache()
			c := newTestCache(mc, 0, nil)
			require.NoError(t, mc.Store(t.Context(), []string{keyPrefix + "obj"}, [][]byte{[]byte("stale")}))

			var loads atomic.Int64
			release := make(chan struct{})
			load := func(context.Context) ([]byte, error) {
				loads.Add(1)
				<-release
				return []byte("fresh"), nil
			}

			results := make([][]byte, callers)
			errs := make([]error, callers)
			var wg sync.WaitGroup
			for i := range callers {
				wg.Go(func() {
					results[i], errs[i] = c.GetOrLoad(t.Context(), "obj", acceptPrefix("fresh"), load)
				})
			}

			synctest.Wait()
			close(release)
			wg.Wait()

			require.Equal(t, int64(1), loads.Load())
			for i, got := range results {
				require.NoError(t, errs[i])
				require.Equal(t, []byte("fresh"), got)
			}
		})
	})

	t.Run("degrades to a load when the cache fetch fails", func(t *testing.T) {
		mc := cache.NewMockCache()
		mc.SetErr(nil, errors.New("fetch failure"))
		c := newTestCache(mc, 0, nil)

		got, err := c.GetOrLoad(t.Context(), "obj", acceptPrefix("fresh"), func(context.Context) ([]byte, error) {
			return []byte("fresh"), nil
		})
		require.NoError(t, err)
		require.Equal(t, []byte("fresh"), got)
		require.Equal(t, float64(1), testutil.ToFloat64(c.errors.WithLabelValues("fetch")))
	})

	t.Run("returns a loaded value above the item limit, keeps the rejected one and loads again", func(t *testing.T) {
		mc := cache.NewMockCache()
		c := newTestCache(mc, 8, nil)
		require.NoError(t, mc.Store(t.Context(), []string{keyPrefix + "obj"}, [][]byte{[]byte("stale")}))

		var loads int
		for range 2 {
			got, err := c.GetOrLoad(t.Context(), "obj", acceptPrefix("fresh"), func(context.Context) ([]byte, error) {
				loads++
				return []byte("fresh-and-too-large"), nil
			})
			require.NoError(t, err)
			require.Equal(t, []byte("fresh-and-too-large"), got)
		}

		require.Equal(t, 2, loads)
		require.Equal(t, []byte("stale"), mc.GetInternal()[keyPrefix+"obj"])
	})

	t.Run("stores a loaded value of any size when the cache has no limit", func(t *testing.T) {
		mc := cache.NewMockCache()
		c := newTestCache(mc, 0, nil)
		large := make([]byte, 16<<20)

		got, err := c.GetOrLoad(t.Context(), "obj", nil, func(context.Context) ([]byte, error) { return large, nil })

		require.NoError(t, err)
		require.Len(t, got, len(large))
		require.Contains(t, mc.GetInternal(), keyPrefix+"obj")
	})

	t.Run("accepts every hit when accept is nil", func(t *testing.T) {
		mc := cache.NewMockCache()
		c := newTestCache(mc, 0, nil)
		require.NoError(t, mc.Store(t.Context(), []string{keyPrefix + "obj"}, [][]byte{[]byte("anything")}))

		got, err := c.GetOrLoad(t.Context(), "obj", nil, func(context.Context) ([]byte, error) {
			return nil, errors.New("load must not run")
		})
		require.NoError(t, err)
		require.Equal(t, []byte("anything"), got)
	})
}

func TestNewCache(t *testing.T) {
	t.Run("caches of different kinds that share a backend and metrics count under their own kind", func(t *testing.T) {
		reg := prometheus.NewPedanticRegistry()
		metrics := NewCacheMetrics(reg)
		backend := cache.NewMockCache()
		logs := NewCache(backend, defaultCacheConfig(), 0, KindLogsCache, metrics, nil)
		index := NewCache(backend, defaultCacheConfig(), 0, KindIndexCache, metrics, nil)
		load := func(context.Context) ([]byte, error) { return []byte("metadata-blob"), nil }

		_, err := index.GetOrLoadMetadataRegion(t.Context(), "obj", load)
		require.NoError(t, err)
		_, err = logs.GetOrLoadMetadataRegion(t.Context(), "obj", load)
		require.NoError(t, err)

		require.Equal(t, float64(1), testutil.ToFloat64(index.misses))
		require.Zero(t, testutil.ToFloat64(index.hits))
		require.Equal(t, float64(1), testutil.ToFloat64(logs.hits), "the logs cache reads what the index cache stored")
		require.Zero(t, testutil.ToFloat64(logs.misses))

		series, err := testutil.GatherAndCount(reg, "loki_dataobj_metadata_cache_hits_total")
		require.NoError(t, err)
		require.Equal(t, 3, series, "one series for each kind")
	})

	t.Run("stopping a cache stops its backend", func(t *testing.T) {
		backend := &stopCountingCache{Cache: cache.NewMockCache()}
		c := newTestCache(backend, 0, nil)

		c.Stop()

		require.Equal(t, int32(1), backend.stops.Load())
	})
}

func TestNewBackend(t *testing.T) {
	embeddedConfig := func(prefix string) CacheConfig {
		return CacheConfig{Config: cache.Config{
			Prefix:        prefix,
			EmbeddedCache: cache.EmbeddedCacheConfig{Enabled: true, MaxSizeMB: 1, TTL: time.Minute},
		}}
	}
	memcachedConfig := func(prefix string, maxItemSize int) CacheConfig {
		return CacheConfig{Config: cache.Config{
			Prefix:         prefix,
			MemcacheClient: cache.MemcachedClientConfig{Addresses: "localhost:11211", UpdateInterval: time.Minute, MaxItemSize: maxItemSize},
		}}
	}

	t.Run("returns a working backend for an embedded config", func(t *testing.T) {
		backend, _, err := NewBackend(embeddedConfig("test.metadata-cache."), prometheus.NewRegistry(), log.NewNopLogger())
		require.NoError(t, err)
		t.Cleanup(backend.Stop)

		require.NoError(t, backend.Store(t.Context(), []string{"key"}, [][]byte{[]byte("value")}))
		found, bufs, _, err := backend.Fetch(t.Context(), []string{"key"})
		require.NoError(t, err)
		require.Equal(t, []string{"key"}, found)
		require.Equal(t, [][]byte{[]byte("value")}, bufs)
	})

	t.Run("returns a backend that does not panic when stopped twice", func(t *testing.T) {
		backend, _, err := NewBackend(embeddedConfig("test.metadata-cache."), prometheus.NewRegistry(), log.NewNopLogger())
		require.NoError(t, err)

		require.NotPanics(t, func() {
			backend.Stop()
			backend.Stop()
		})
	})

	t.Run("uses the memcached max item size as the region limit", func(t *testing.T) {
		backend, maxItemBytes, err := NewBackend(memcachedConfig("test.metadata-cache.", 1024), prometheus.NewRegistry(), log.NewNopLogger())
		require.NoError(t, err)
		t.Cleanup(backend.Stop)

		require.Equal(t, int64(1024), maxItemBytes)
	})

	t.Run("reports no limit when the memcached max item size is zero", func(t *testing.T) {
		backend, maxItemBytes, err := NewBackend(memcachedConfig("test.metadata-cache.", 0), prometheus.NewRegistry(), log.NewNopLogger())
		require.NoError(t, err)
		t.Cleanup(backend.Stop)

		require.Zero(t, maxItemBytes)
	})

	t.Run("ignores the memcached max item size when the backend is not memcached", func(t *testing.T) {
		cfg := embeddedConfig("test.metadata-cache.")
		cfg.MemcacheClient.MaxItemSize = 1024

		backend, maxItemBytes, err := NewBackend(cfg, prometheus.NewRegistry(), log.NewNopLogger())
		require.NoError(t, err)
		t.Cleanup(backend.Stop)

		require.Zero(t, maxItemBytes)
	})

	t.Run("returns an error when memcached and redis are both set", func(t *testing.T) {
		cfg := memcachedConfig("test.metadata-cache.", 0)
		cfg.Redis.Endpoint = "localhost:6379"

		_, _, err := NewBackend(cfg, prometheus.NewRegistry(), log.NewNopLogger())
		require.Error(t, err)
	})

	t.Run("does not panic when a sibling memcached cache shares the registry", func(t *testing.T) {
		reg := prometheus.NewRegistry()

		sibling, err := cache.New(memcachedConfig("querier.chunk-cache.", 0).Config, reg, log.NewNopLogger(), stats.ChunkCache, "loki")
		require.NoError(t, err)
		t.Cleanup(sibling.Stop)

		require.NotPanics(t, func() {
			backend, _, err := NewBackend(memcachedConfig("dataobj.metadata-cache.", 0), reg, log.NewNopLogger())
			require.NoError(t, err)
			t.Cleanup(backend.Stop)
		})
	})
}

type stopCountingCache struct {
	cache.Cache
	stops atomic.Int32
}

func (c *stopCountingCache) Stop() { c.stops.Inc() }

// gatedFetchCache counts the Fetch calls. It holds each call until release closes or the context ends,
// as the memcached client does.
type gatedFetchCache struct {
	cache.Cache
	fetches atomic.Int64
	release chan struct{}
	onFetch func(context.Context)
	onStore func(context.Context)
}

func (c *gatedFetchCache) Store(ctx context.Context, keys []string, bufs [][]byte, opts ...cache.Option) error {
	if c.onStore != nil {
		c.onStore(ctx)
	}
	return c.Cache.Store(ctx, keys, bufs, opts...)
}

func (c *gatedFetchCache) Fetch(ctx context.Context, keys []string, opts ...cache.Option) ([]string, [][]byte, []string, error) {
	c.fetches.Inc()
	if c.onFetch != nil {
		c.onFetch(ctx)
	}
	select {
	case <-c.release:
		return c.Cache.Fetch(ctx, keys, opts...)
	case <-ctx.Done():
		return nil, nil, nil, ctx.Err()
	}
}

// recordStorageRead records in the region of ctx the statistics of one object-store request that
// downloads the given number of bytes, as the instrumented bucket does.
func recordStorageRead(ctx context.Context, request *xcap.StatisticInt64, downloaded int) {
	region := xcap.RegionFromContext(ctx)
	region.Record(request.Observe(1))
	region.Record(bucketstat.StatObjectBytesDownloaded.Observe(int64(downloaded)))
}

func newTestCache(backend cache.Cache, maxItemBytes int64, logger log.Logger) *Cache {
	return NewCache(backend, defaultCacheConfig(), maxItemBytes, KindLogsCache, NewCacheMetrics(nil), logger)
}

func defaultCacheConfig() CacheConfig {
	var cfg CacheConfig
	flagext.DefaultValues(&cfg)
	return cfg
}
