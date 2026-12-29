package querier

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	stditer "iter"
	"maps"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/metrics"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"go.uber.org/atomic"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/dataobj/objtest"
	dataobjstreams "github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/labelaccess"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/dataobjread"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
	utiltest "github.com/grafana/loki/v3/pkg/util/test"

	"github.com/grafana/loki/pkg/push"
)

// objectComponents are the components of the metadata metrics that open the log objects of a query.
// The metastore component opens the index objects.
var objectComponents = []string{"streams-reader", "logs-reader"}

func TestNewDataObjStore(t *testing.T) {
	builder := objtest.NewBuilder(t)
	builder.Append(testCtx(t), logproto.Stream{Labels: `{app="a"}`, Entries: []push.Entry{entry(t, 1, "one")}})
	builder.Close()

	t.Run("it fails without a chunk store, which every delegated method needs", func(t *testing.T) {
		_, err := NewDataObjStore(nil, builder.Location().Bucket, builder.Metastore(), nil)
		require.ErrorContains(t, err, "chunk store")
	})

	t.Run("it fails without a bucket", func(t *testing.T) {
		_, err := NewDataObjStore(&chunkStoreSpy{}, nil, builder.Metastore(), nil)
		require.ErrorContains(t, err, "bucket")
	})

	t.Run("it fails without a metastore", func(t *testing.T) {
		_, err := NewDataObjStore(&chunkStoreSpy{}, builder.Location().Bucket, nil, nil)
		require.ErrorContains(t, err, "metastore")
	})

	t.Run("it fails without a range I/O config function", func(t *testing.T) {
		_, err := NewDataObjStore(&chunkStoreSpy{}, builder.Location().Bucket, builder.Metastore(), nil, WithDataObjRangeIOConfig(nil))
		require.EqualError(t, err, "data object store: range I/O config function must not be nil")
	})

	t.Run("it fails when the range I/O config function fails", func(t *testing.T) {
		newConfig := func() (rangeio.Config, error) { return rangeio.Config{}, errors.New("no pool") }

		_, err := NewDataObjStore(&chunkStoreSpy{}, builder.Location().Bucket, builder.Metastore(), nil, WithDataObjRangeIOConfig(newConfig))

		require.EqualError(t, err, "data object store: building the range I/O config: no pool")
	})
}

func TestWithDataObjMaxConcurrency(t *testing.T) {
	builder := objtest.NewBuilder(t)
	builder.Append(testCtx(t), logproto.Stream{Labels: `{app="a"}`, Entries: []push.Entry{entry(t, 1, "one")}})
	builder.Close()

	newStore := func(opts ...DataObjStoreOption) *DataObjStore {
		store, err := NewDataObjStore(&chunkStoreSpy{}, builder.Location().Bucket, builder.Metastore(), nil, opts...)
		require.NoError(t, err)
		return store
	}

	t.Run("the default is the reader's default concurrency", func(t *testing.T) {
		require.Equal(t, dataobjread.DefaultMaxConcurrency, newStore().maxConcurrency)
	})

	t.Run("a positive value replaces the default", func(t *testing.T) {
		require.Equal(t, 100, newStore(WithDataObjMaxConcurrency(100)).maxConcurrency)
	})

	t.Run("a value below one becomes one", func(t *testing.T) {
		require.Equal(t, 1, newStore(WithDataObjMaxConcurrency(0)).maxConcurrency)
		require.Equal(t, 1, newStore(WithDataObjMaxConcurrency(-5)).maxConcurrency)
	})
}

func TestWithDataObjRangeIOConfig(t *testing.T) {
	stream := logproto.Stream{
		Labels:  `{app="a", env="prod"}`,
		Entries: []push.Entry{entry(t, 1, "one"), entry(t, 2, "two")},
	}
	const query = `sum by (app) (count_over_time({env="prod"}[1m]))`

	t.Run("builds one range I/O config when the store is created", func(t *testing.T) {
		var calls int

		newTestDataObjStore(t, []logproto.Stream{stream}, withRangeIOConfig(func() (rangeio.Config, error) {
			calls++
			return rangeio.DefaultConfig(), nil
		}))

		require.Equal(t, 1, calls)
	})

	t.Run("builds one range I/O config for each query", func(t *testing.T) {
		var calls int
		store := newTestDataObjStore(t, []logproto.Stream{stream}, withRangeIOConfig(func() (rangeio.Config, error) {
			calls++
			return rangeio.DefaultConfig(), nil
		}))
		callsBeforeQueries := calls

		store.selectSamples(testCtx(t), query, at(0), at(10))
		store.selectSamples(testCtx(t), query, at(0), at(10))

		require.Equal(t, 2, calls-callsBeforeQueries)
	})

	t.Run("reads each query through the buffer pool of that query only", func(t *testing.T) {
		var pools []*rangeio.BufferPool
		store := newTestDataObjStore(t, []logproto.Stream{stream}, withRangeIOConfig(func() (rangeio.Config, error) {
			pool, err := rangeio.NewBufferPool(rangeio.DefaultBufferPoolSize)
			if err != nil {
				return rangeio.Config{}, err
			}
			pools = append(pools, pool)
			cfg := rangeio.DefaultConfig()
			cfg.BufferPool = pool
			return cfg, nil
		}))
		// The check call of NewDataObjStore made one pool. Keep only the pools of the queries.
		pools = nil

		store.selectSamples(testCtx(t), query, at(0), at(10))
		require.Len(t, pools, 1)
		firstIdle := pools[0].IdleBytes()
		store.selectSamples(testCtx(t), query, at(0), at(10))

		require.Len(t, pools, 2)
		require.Positive(t, firstIdle)
		require.Equal(t, firstIdle, pools[0].IdleBytes())
		require.Positive(t, pools[1].IdleBytes())
	})

	t.Run("fails the query when the range I/O config stops building after the store is created", func(t *testing.T) {
		var calls int
		store := newTestDataObjStore(t, []logproto.Stream{stream}, withRangeIOConfig(func() (rangeio.Config, error) {
			calls++
			if calls == 1 {
				return rangeio.DefaultConfig(), nil
			}
			return rangeio.Config{}, errors.New("no pool")
		}))

		_, err := store.selectSamplesIter(testCtx(t), query, at(0), at(10))

		require.EqualError(t, err, "building the range I/O config of the query: no pool")
	})
}

func TestWithDataObjMetadataCache(t *testing.T) {
	appStream := logproto.Stream{
		Labels:  `{app="a", env="prod"}`,
		Entries: []push.Entry{entry(t, 1, "one"), entry(t, 2, "two")},
	}
	otherStream := logproto.Stream{
		Labels:  `{app="b", env="prod"}`,
		Entries: []push.Entry{entry(t, 1, "beta")},
	}
	const query = `sum by (app) (count_over_time({env="prod"}[1m]))`

	t.Run("opening an object loads its metadata through the cache", func(t *testing.T) {
		spy := newMetadataCacheSpy()
		reg := prometheus.NewRegistry()
		store := newTestDataObjStore(t, []logproto.Stream{appStream}, withMetadataCache(spy), withRegisterer(reg))

		store.selectSamples(testCtx(t), query, at(0), at(10))

		require.Len(t, spy.callKeys(), 1, "the query opens the one object through the cache")
		require.Equal(t, 1, spy.loadCount())
		got := gatherMetadataMetrics(t, reg, objectComponents...)
		require.Equal(t, 1.0, got.onDemandCacheRequests, "the open looks up the cache")
		require.Zero(t, got.onDemandCacheBytes)
		require.Positive(t, got.onDemandStorageBytes, "the miss loads the metadata from object storage")
		require.Equal(t, 1.0, got.onDemandStorageRequests, "the cached region holds the metadata that the sections read, so they read nothing more")
		require.Zero(t, got.prefetchStorageRequests+got.prefetchCacheRequests, "the metadata cache is not the prefetcher")
	})

	t.Run("a second query is served from the cache without loading again", func(t *testing.T) {
		spy := newMetadataCacheSpy()
		reg := prometheus.NewRegistry()
		store := newTestDataObjStore(t, []logproto.Stream{appStream}, withMetadataCache(spy), withRegisterer(reg))

		store.selectSamples(testCtx(t), query, at(0), at(10))
		store.selectSamples(testCtx(t), query, at(0), at(10))

		require.Len(t, spy.callKeys(), 2, "each query opens the object through the cache")
		require.Equal(t, 1, spy.loadCount(), "only the first query loads the metadata")
		got := gatherMetadataMetrics(t, reg, objectComponents...)
		require.Equal(t, 2.0, got.onDemandCacheRequests, "each query looks up the cache")
		require.Positive(t, got.onDemandCacheBytes)
		require.Equal(t, got.onDemandStorageBytes, got.onDemandCacheBytes, "the second query takes from the cache the bytes that the first query loaded")
		require.Equal(t, 1.0, got.onDemandStorageRequests)
	})

	t.Run("each object loads its own metadata once", func(t *testing.T) {
		spy := newMetadataCacheSpy()
		reg := prometheus.NewRegistry()
		store := newTestDataObjStore(t, []logproto.Stream{appStream, otherStream}, withObjectPerStream(), withMetadataCache(spy), withRegisterer(reg))

		store.selectSamples(testCtx(t), query, at(0), at(10))
		store.selectSamples(testCtx(t), query, at(0), at(10))

		require.Len(t, spy.distinctKeys(), 2, "two objects have two cache keys")
		require.Equal(t, 2, spy.loadCount())
		got := gatherMetadataMetrics(t, reg, objectComponents...)
		require.Equal(t, 4.0, got.onDemandCacheRequests, "two queries look up the cache for each of the two objects")
		require.Equal(t, 2.0, got.onDemandStorageRequests, "each object loads once")
		require.Equal(t, got.onDemandStorageBytes, got.onDemandCacheBytes, "the second query takes from the cache the bytes that the first query loaded")
	})

	t.Run("returns the same samples from a cached object as from a freshly loaded one", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		store := newTestDataObjStore(t, []logproto.Stream{appStream, otherStream}, withMetadataCache(newMetadataCacheSpy()), withRegisterer(reg))

		loaded := store.selectSamples(testCtx(t), query, at(0), at(10))
		cached := store.selectSamples(testCtx(t), query, at(0), at(10))

		require.NotEmpty(t, loaded)
		require.Equal(t, loaded, cached)
		got := gatherMetadataMetrics(t, reg, objectComponents...)
		require.Positive(t, got.onDemandCacheBytes)
		require.Equal(t, got.onDemandStorageBytes, got.onDemandCacheBytes, "the cached query takes from the cache the bytes that the first query loaded")
	})

	t.Run("returns samples without a cache when none is configured", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		store := newTestDataObjStore(t, []logproto.Stream{appStream}, withRegisterer(reg))

		got := store.selectSamples(testCtx(t), query, at(0), at(10))

		require.NotEmpty(t, got)
		direct := gatherMetadataMetrics(t, reg, objectComponents...)
		require.Zero(t, direct.onDemandCacheRequests)
		require.Positive(t, direct.onDemandStorageBytes, "without a cache, the open reads the head of the object from object storage")
		require.Equal(t, 1.0, direct.onDemandStorageRequests, "the head read holds the metadata that the sections read, so they read nothing more")
	})
}

func TestWithDataObjMetadataPrefetcher(t *testing.T) {
	appStream := logproto.Stream{
		Labels:  `{app="a", env="prod"}`,
		Entries: []push.Entry{entry(t, 1, "level=info one", "level", "info"), entry(t, 2, "level=warn two", "level", "warn")},
	}
	otherStream := logproto.Stream{
		Labels:  `{app="b", env="prod"}`,
		Entries: []push.Entry{entry(t, 1, "level=info beta", "level", "info", "trace_id", "t1")},
	}
	streams := []logproto.Stream{appStream, otherStream}

	// metadataRegionEnd returns where the metadata regions of the data object that the store reads end.
	// The store holds one object.
	metadataRegionEnd := func(t *testing.T, store *testDataObjStore) int64 {
		t.Helper()

		resp, err := store.metastore.Sections(testCtx(t), metastore.SectionsRequest{
			Start:    at(0),
			End:      at(100),
			Matchers: syntax.MustParseLogSelector(`{env="prod"}`, true).Matchers(),
		})
		require.NoError(t, err)
		require.NotEmpty(t, resp.Sections)

		return objtest.MetadataRegionEnd(t, store.bucket, resp.Sections[0].ObjectPath)
	}

	queries := map[string]string{
		"a count that reads no metadata column": `sum by (app) (count_over_time({env="prod"}[1m]))`,
		"a grouping on one metadata column":     `sum by (level) (count_over_time({env="prod"}[1m]))`,
		"a bytes count that reads the message":  `sum by (app) (bytes_over_time({env="prod"}[1m]))`,
		"a line filter and a metadata filter":   `sum by (app) (count_over_time({env="prod"} |= "info" | level="info" [1m]))`,
		"a count that keeps every label":        `count_over_time({env="prod"}[1m])`,
	}
	for name, query := range queries {
		t.Run("returns the same samples as without the prefetcher, and reads no metadata from object storage once warm: "+name, func(t *testing.T) {
			want := newTestDataObjStore(t, streams).selectSamples(testCtx(t), query, at(0), at(10))
			require.NotEmpty(t, want)

			reg := prometheus.NewRegistry()
			recorder := &rangeRecorder{}
			store := newTestDataObjStore(t, streams, withMetadataPrefetcher(newTestPrefetcher(t)), withBucketWrapper(recorder.wrap), withRegisterer(reg))

			require.Equal(t, want, store.selectSamples(testCtx(t), query, at(0), at(10)), "cold")
			cold := gatherMetadataMetrics(t, reg, objectComponents...)
			recorder.reset()
			require.Equal(t, want, store.selectSamples(testCtx(t), query, at(0), at(10)), "warm")
			warm := gatherMetadataMetrics(t, reg, objectComponents...).minus(cold)
			require.NotZero(t, recorder.total(), "the data pages still come from object storage")
			require.Zero(t, recorder.readsBelow(metadataRegionEnd(t, store)), "reads inside the metadata region")

			require.Positive(t, cold.prefetchStorageBytes, "the cold query loads the metadata from object storage")
			require.Positive(t, cold.prefetchStorageRequests)
			require.Zero(t, cold.onDemandStorageBytes, "the prefetch covers the metadata that the query reads")
			require.Zero(t, cold.onDemandStorageRequests)
			require.GreaterOrEqual(t, cold.prefetchStorageBytes, warm.prefetchCacheBytes, "the cold query downloads the whole head of the object, and the warm query takes the part of it that the response holds")
			require.Positive(t, warm.prefetchCacheBytes)
			require.Positive(t, warm.prefetchCacheRequests)
			require.Zero(t, warm.prefetchStorageBytes)
			require.Zero(t, warm.prefetchStorageRequests)
			require.Zero(t, warm.onDemandStorageBytes)
			require.Zero(t, warm.onDemandStorageRequests)
		})
	}
}

func TestDataObjStore_SelectSamples(t *testing.T) {
	appStream := logproto.Stream{
		Labels:  `{app="a", env="prod"}`,
		Entries: []push.Entry{entry(t, 1, "one"), entry(t, 2, "two"), entry(t, 3, "three")},
	}
	otherStream := logproto.Stream{
		Labels:  `{app="b", env="prod"}`,
		Entries: []push.Entry{entry(t, 1, "beta")},
	}
	metadataStream := logproto.Stream{
		Labels: `{app="c"}`,
		Entries: []push.Entry{
			entry(t, 1, "err", "level", "error"),
			entry(t, 2, "warn", "level", "warn"),
			entry(t, 3, "blank", "level", ""),
		},
	}
	packedStream := logproto.Stream{
		Labels: `{app="k"}`,
		Entries: []push.Entry{
			entry(t, 1, `{"verb":"warn","_entry":"one"}`),
			entry(t, 2, `{"verb":"info","_entry":"two"}`),
		},
	}

	t.Run("a timestamp-first request is served by the chunk store", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})

		it, err := store.selectSamplesIter(testCtx(t), `sum by (app) (count_over_time({app="a"}[1m]))`, at(0), at(10),
			func(req *logproto.SampleQueryRequest) { req.Order = logproto.SAMPLE_ORDER_BY_TIMESTAMP })
		require.NoError(t, err)
		require.NoError(t, it.Close())

		require.Equal(t, 1, store.chunkStore.selectSamplesCalls, "a timestamp-first request must reach the chunk store")
	})

	t.Run("a literal expression reads no section and yields no sample", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})
		got := store.selectSamples(testCtx(t), `vector(1)`, at(0), at(10))
		require.Empty(t, got)
		require.Zero(t, store.chunkStore.selectSamplesCalls, "a stream-first request must not reach the chunk store")
	})

	t.Run("a selector with no stream matcher fails rather than returning an empty result", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})
		it, err := store.selectSamplesIter(testCtx(t), `sum by (app) (count_over_time({__name__=~".+"}[1m]))`, at(0), at(10))
		require.NoError(t, err)
		require.False(t, it.Next())
		require.EqualError(t, it.Err(), "resolving data object sections: at least one stream matcher is required")
		require.Error(t, it.Close(), "Close must report the failure the query ended with")
	})

	t.Run("sum(count_over_time) counts every line of the matching stream", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream, otherStream})
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="a"}[1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{app="a"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(appStream.Labels)},
			{Labels: `{app="a"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(appStream.Labels)},
			{Labels: `{app="a"}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(appStream.Labels)},
		}, got)
	})

	t.Run("it counts the object-store requests and bytes of the query for the metastore and the streams reader, and no failed request, and reports its objects and downloaded bytes in the query stats, the same through a metastore gateway whose cache covers a repeat of the query", func(t *testing.T) {
		randomStream := logproto.Stream{Labels: `{app="a", env="prod"}`, Entries: randomLineEntries(t, 4000, 300)}
		const query = `sum by (app) (count_over_time({env="prod"} |= "zz" [1m]))`
		cacheConfig := metastore.Config{SectionsResolverCache: metastore.SectionsResolverCacheConfig{Enabled: true, MaxMemoryBytes: 1 << 30, ResolveTimeout: time.Minute}}

		for _, layout := range []struct {
			name                                                                             string
			opts                                                                             []testStoreOption
			wantLogsCompacted, wantLogsUncompacted, wantIndexCompacted, wantIndexUncompacted int64
		}{
			{
				name:                 "counts two uncompacted logs objects and one uncompacted index object when the builder wrote them",
				wantLogsUncompacted:  2,
				wantIndexUncompacted: 1,
			},
			{
				name:               "counts two compacted logs objects and one compacted index object when the compactor marked them",
				opts:               []testStoreOption{withCompacted()},
				wantLogsCompacted:  2,
				wantIndexCompacted: 1,
			},
		} {
			t.Run(layout.name, func(t *testing.T) {
				reg := prometheus.NewRegistry()
				store := newTestDataObjStore(t, []logproto.Stream{randomStream, otherStream}, append(layout.opts, withObjectPerStream(), withRegisterer(reg))...)
				statsCtx, ctx := stats.NewContext(testCtx(t))

				store.selectSamples(ctx, query, at(0), at(10))

				families, err := metrics.NewMetricFamilyMapFromGatherer(reg)
				require.NoError(t, err)
				seriesValue := func(name string, labelNamesAndValues ...string) float64 {
					series := metrics.FindMetricsInFamilyMatchingLabels(families[name], labelNamesAndValues...)
					require.Len(t, series, 1, "series of %s with labels %v", name, labelNamesAndValues)
					return series[0].GetCounter().GetValue()
				}

				require.Positive(t, seriesValue("loki_querier_dataobj_object_store_requests_total", "component", "metastore", "operation", "get"))
				require.Positive(t, seriesValue("loki_querier_dataobj_object_store_requests_total", "component", "metastore", "operation", "get_range"))
				require.Positive(t, seriesValue("loki_querier_dataobj_object_store_requests_total", "component", "streams-reader", "operation", "get_range"))
				require.Positive(t, seriesValue("loki_querier_dataobj_fetched_compressed_bytes_total", "component", "metastore"))
				require.Positive(t, seriesValue("loki_querier_dataobj_fetched_compressed_bytes_total", "component", "streams-reader"))
				require.Positive(t, seriesValue("loki_querier_dataobj_fetched_compressed_bytes_total", "component", "logs-reader"))
				require.Zero(t, families.SumCounters("loki_querier_dataobj_object_store_requests_failed_total"))
				directReads := gatherMetadataMetrics(t, reg, objectComponents...)
				require.Zero(t, directReads.onDemandCacheRequests)
				require.Zero(t, directReads.prefetchStorageRequests+directReads.prefetchCacheRequests, "without a prefetcher, nothing counts in the prefetch phase")
				require.Positive(t, directReads.onDemandStorageBytes, "without a cache, opening an object reads its head from object storage")
				require.Positive(t, directReads.onDemandStorageRequests)
				require.LessOrEqual(t, directReads.onDemandStorageBytes, seriesValue("loki_querier_dataobj_fetched_compressed_bytes_total", "component", "streams-reader")+seriesValue("loki_querier_dataobj_fetched_compressed_bytes_total", "component", "logs-reader"),
					"the metadata that the opens read is part of the downloaded bytes")

				got := statsCtx.Result(0, 0, 0).Querier.Store.Dataobj
				require.Equal(t, layout.wantLogsCompacted, got.LogsCompactedObjectsCount)
				require.Equal(t, layout.wantLogsUncompacted, got.LogsUncompactedObjectsCount)
				require.Equal(t, layout.wantIndexCompacted, got.IndexCompactedObjectsCount)
				require.Equal(t, layout.wantIndexUncompacted, got.IndexUncompactedObjectsCount)
				require.Positive(t, got.LogsDownloadedBytes)
				require.Positive(t, got.IndexDownloadedBytes)
				require.Equal(t,
					seriesValue("loki_querier_dataobj_fetched_compressed_bytes_total", "component", "streams-reader")+seriesValue("loki_querier_dataobj_fetched_compressed_bytes_total", "component", "logs-reader"),
					float64(got.LogsDownloadedBytes))
				require.Less(t, float64(got.IndexDownloadedBytes), seriesValue("loki_querier_dataobj_fetched_compressed_bytes_total", "component", "metastore"),
					"the metastore counter also holds the table of contents, which the query stats leave out")

				localStats := got
				localStats.SectionsResolutionMaxTime = 0
				gatewayReg := prometheus.NewRegistry()
				viaGateway, gatewayRuns := newTestDataObjStoreViaMetastoreGateway(t, store, cacheConfig, gatewayReg)

				firstStats := dataObjStatsOf(t, viaGateway, query)
				firstRuns := gatewayRuns.Load()

				require.Positive(t, firstRuns, "the gateway resolved the runs, so the comparison does not compare the local read with itself")
				require.Equal(t, localStats, firstStats, "the first run through the gateway reads the index objects, as the local read does")
				require.Equal(t, dataObjCounters(t, reg), dataObjCounters(t, gatewayReg))

				repeatedStats := dataObjStatsOf(t, viaGateway, query)

				require.Equal(t, 2*firstRuns, gatewayRuns.Load(), "the store sent the query twice, and the cache answered the second time")
				want := localStats
				want.IndexObjectsResolvedFromCacheCount = localStats.IndexCompactedObjectsCount + localStats.IndexUncompactedObjectsCount
				want.IndexCompactedObjectsCount, want.IndexUncompactedObjectsCount, want.IndexDownloadedBytes = 0, 0, 0
				require.Equal(t, want, repeatedStats, "the repeated query reads no index object, and the cache covers the ones that the first run opened")
			})
		}
	})

	t.Run("it reports the checked, pruned and ambiguous sections through a metastore gateway, and none without a gateway", func(t *testing.T) {
		traceStreams := []logproto.Stream{
			{Labels: `{app="a", env="prod"}`, Entries: []push.Entry{entry(t, 1, "one", "trace_id", "t1")}},
			{Labels: `{app="b", env="prod"}`, Entries: []push.Entry{entry(t, 1, "two", "trace_id", "t2")}},
		}
		cacheConfig := metastore.Config{SectionsResolverCache: metastore.SectionsResolverCacheConfig{Enabled: true, MaxMemoryBytes: 1 << 30, ResolveTimeout: time.Minute}}
		store := newTestDataObjStore(t, traceStreams, withObjectPerStream())
		viaGateway, _ := newTestDataObjStoreViaMetastoreGateway(t, store, cacheConfig, prometheus.NewRegistry())
		const (
			traceQuery          = `sum by (app) (count_over_time({env="prod"} | trace_id="t1" [1m]))`
			ambiguousAndTraceID = `sum by (app) (count_over_time({env="prod"} | app="a" | trace_id="t1" [1m]))`
		)

		local := dataObjStatsOf(t, store, traceQuery)
		pruned := dataObjStatsOf(t, viaGateway, traceQuery)
		passedByAmbiguity := dataObjStatsOf(t, viaGateway, ambiguousAndTraceID)

		require.Zero(t, local.BloomCheckedSectionsCount)
		require.Zero(t, local.BloomPrunedSectionsCount)
		require.Equal(t, int64(2), pruned.BloomCheckedSectionsCount, "one section for each stream")
		require.Equal(t, int64(1), pruned.BloomPrunedSectionsCount, "the bloom of the other stream does not hold t1")
		require.Zero(t, pruned.BloomAmbiguousSectionsCount)
		require.Equal(t, int64(2), passedByAmbiguity.BloomCheckedSectionsCount)
		require.Equal(t, int64(1), passedByAmbiguity.BloomPrunedSectionsCount)
		require.Equal(t, int64(1), passedByAmbiguity.BloomAmbiguousSectionsCount, "app is a stream label of the stream that the bloom filters keep")
	})

	t.Run("the window includes a line at the start bound and excludes one at the end bound", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="a"}[1m]))`, at(1), at(3))
		require.Equal(t, []sampleRow{
			{Labels: `{app="a"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(appStream.Labels)},
			{Labels: `{app="a"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(appStream.Labels)},
		}, got)
	})

	t.Run("sum(bytes_over_time) measures the line length", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})
		got := store.selectSamples(testCtx(t), `sum by (app) (bytes_over_time({app="a"}[1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{app="a"}`, TimestampSec: 1, Value: 3, StreamHash: streamHashOf(appStream.Labels)},
			{Labels: `{app="a"}`, TimestampSec: 2, Value: 3, StreamHash: streamHashOf(appStream.Labels)},
			{Labels: `{app="a"}`, TimestampSec: 3, Value: 5, StreamHash: streamHashOf(appStream.Labels)},
		}, got)
	})

	t.Run("a line filter drops the lines it does not match", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="a"} |= "t" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{app="a"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(appStream.Labels)},
			{Labels: `{app="a"}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(appStream.Labels)},
		}, got)
	})

	t.Run("it pushes down every line filter when no stage modifies the line", func(t *testing.T) {
		filterStream := logproto.Stream{
			Labels: `{app="f"}`,
			Entries: []push.Entry{
				entry(t, 1, "alpha"),
				entry(t, 2, "beta"),
				entry(t, 3, "alpha beta"),
				entry(t, 4, "beta alpha"),
			},
		}
		store := newTestDataObjStore(t, []logproto.Stream{filterStream})
		statsCtx, ctx := stats.NewContext(testCtx(t))

		got := store.selectSamples(ctx, `sum by (app) (count_over_time({app="f"} |= "alpha" | logfmt |= "beta" [1m]))`, at(0), at(10))

		require.Equal(t, []sampleRow{
			{Labels: `{app="f"}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(filterStream.Labels)},
			{Labels: `{app="f"}`, TimestampSec: 4, Value: 1, StreamHash: streamHashOf(filterStream.Labels)},
		}, got)

		// The fixture has no other secondary column, so the read reports none when the message is
		// read as a primary column, which happens only when a line filter is pushed down.
		require.Zero(t, statsCtx.Result(time.Second, 0, len(got)).Querier.Store.Dataobj.PostPredicateDecompressedBytes)
	})

	t.Run("it pushes down only the line filters before the stage that modifies the line", func(t *testing.T) {
		filterStream := logproto.Stream{
			Labels: `{app="f"}`,
			Entries: []push.Entry{
				entry(t, 1, "alpha"),
				entry(t, 2, "beta"),
				entry(t, 3, "alpha beta"),
			},
		}
		store := newTestDataObjStore(t, []logproto.Stream{filterStream})
		statsCtx, ctx := stats.NewContext(testCtx(t))

		// The filter on "beta" runs on the formatted line, not the stored one, so the read must ignore
		// it. Pushed down, it would drop row 3, whose stored line has "beta".
		got := store.selectSamples(ctx, `sum by (app) (count_over_time({app="f"} |= "alpha" | line_format "{{.app}}" != "beta" [1m]))`, at(0), at(10))

		require.Equal(t, []sampleRow{
			{Labels: `{app="f"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(filterStream.Labels)},
			{Labels: `{app="f"}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(filterStream.Labels)},
		}, got)
		require.Zero(t, statsCtx.Result(time.Second, 0, len(got)).Querier.Store.Dataobj.PostPredicateDecompressedBytes)
	})

	t.Run("a delete request with a line filter still excludes its lines when the query pushes a line filter", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})

		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="a"} |= "t" [1m]))`, at(0), at(10),
			func(req *logproto.SampleQueryRequest) {
				req.Deletes = []*logproto.Delete{{
					Selector: `{app="a"} |= "three"`,
					Start:    at(0).UnixNano(),
					End:      at(10).UnixNano(),
				}}
			})

		require.Equal(t, []sampleRow{
			{Labels: `{app="a"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(appStream.Labels)},
		}, got)
	})

	t.Run("a bare range aggregation surfaces structured metadata in the output labels", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `count_over_time({app="c"}[1m])`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{app="c", level=""}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{app="c", level="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{app="c", level="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a grouping on a metadata key reads that key and groups by it", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (level) (count_over_time({app="c"}[1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level=""}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{level="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{level="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a metadata equality keeps only the matching rows", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (level) (count_over_time({app="c"} | level="error" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a metadata negation keeps the rows whose value is empty", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (level) (count_over_time({app="c"} | level!="error" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level=""}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{level="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a metadata equality before a parser keeps only the matching rows and reads the other columns for them only", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		statsCtx, ctx := stats.NewContext(testCtx(t))

		got := store.selectSamples(ctx, `sum by (level) (count_over_time({app="c"} | level="error" | logfmt [1m]))`, at(0), at(10))

		require.Equal(t, []sampleRow{
			{Labels: `{level="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
		require.EqualValues(t, 1, statsCtx.Result(time.Second, 0, len(got)).Querier.Store.Dataobj.PostFilterRows)
	})

	t.Run("a metadata inequality before a parser keeps the rows that do not match, including those with no value", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		statsCtx, ctx := stats.NewContext(testCtx(t))

		got := store.selectSamples(ctx, `sum by (level) (count_over_time({app="c"} | level!="error" | logfmt [1m]))`, at(0), at(10))

		require.Equal(t, []sampleRow{
			{Labels: `{level=""}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{level="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
		require.EqualValues(t, 2, statsCtx.Result(time.Second, 0, len(got)).Querier.Store.Dataobj.PostFilterRows)
	})

	t.Run("a negated metadata regular expression before a parser keeps the rows that do not match, including those with no value", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		statsCtx, ctx := stats.NewContext(testCtx(t))

		got := store.selectSamples(ctx, `sum by (level) (count_over_time({app="c"} | level!~"err.*" | logfmt [1m]))`, at(0), at(10))

		require.Equal(t, []sampleRow{
			{Labels: `{level=""}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{level="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
		require.EqualValues(t, 2, statsCtx.Result(time.Second, 0, len(got)).Querier.Store.Dataobj.PostFilterRows)
	})

	t.Run("an or of metadata equalities before a parser keeps the rows that match either", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		statsCtx, ctx := stats.NewContext(testCtx(t))

		got := store.selectSamples(ctx, `sum by (level) (count_over_time({app="c"} | level="error" or level="warn" | logfmt [1m]))`, at(0), at(10))

		require.Equal(t, []sampleRow{
			{Labels: `{level="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{level="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
		require.EqualValues(t, 2, statsCtx.Result(time.Second, 0, len(got)).Querier.Store.Dataobj.PostFilterRows)
	})

	t.Run("a metadata equality after a numeric filter drops a row whose value does not convert without failing the query", func(t *testing.T) {
		numericStream := logproto.Stream{
			Labels: `{app="n"}`,
			Entries: []push.Entry{
				entry(t, 1, "one", "level", "error", "status", "500"),
				entry(t, 2, "two", "level", "warn", "status", "abc"),
				entry(t, 3, "three", "level", "error", "status", "100"),
			},
		}
		store := newTestDataObjStore(t, []logproto.Stream{numericStream})
		statsCtx, ctx := stats.NewContext(testCtx(t))

		got := store.selectSamples(ctx, `sum by (level) (count_over_time({app="n"} | status > 400 | level="error" | logfmt [1m]))`, at(0), at(10))

		require.Equal(t, []sampleRow{
			{Labels: `{level="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(numericStream.Labels)},
		}, got)
		require.EqualValues(t, 2, statsCtx.Result(time.Second, 0, len(got)).Querier.Store.Dataobj.PostFilterRows)
	})

	t.Run("a metadata equality before a line_format keeps only the matching rows", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (level) (count_over_time({app="c"} | level="warn" | line_format "{{.level}}" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a metadata equality before a label_format keeps only the matching rows", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (verb) (count_over_time({app="c"} | level="warn" | label_format verb=level [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{verb="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a metadata equality before a drop keeps only the matching rows", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (level) (count_over_time({app="c"} | level="error" | drop pod [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a filter on a stream label before a parser keeps every row of the stream", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (level) (count_over_time({app="c"} | app="c" | logfmt [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level=""}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{level="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{level="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a filter after a parser reads the parsed label that the stored metadata lacks", func(t *testing.T) {
		parsedStream := logproto.Stream{
			Labels: `{app="p"}`,
			Entries: []push.Entry{
				entry(t, 1, "level=error"),
				entry(t, 2, "level=warn"),
				entry(t, 3, "other=1"),
			},
		}
		store := newTestDataObjStore(t, []logproto.Stream{parsedStream})
		got := store.selectSamples(testCtx(t), `sum by (level) (count_over_time({app="p"} | logfmt | level="error" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(parsedStream.Labels)},
		}, got)
	})

	t.Run("a filter after a regexp stage reads the label that the stage creates", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (verb) (count_over_time({app="c"} | regexp "(?P<verb>.+)" | verb="warn" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{verb="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a filter after a pattern stage reads the label that the stage creates", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (verb) (count_over_time({app="c"} | pattern "<verb>" | verb="warn" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{verb="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a filter after an unpack stage reads the label that the stage creates", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{packedStream})
		got := store.selectSamples(testCtx(t), `sum by (verb) (count_over_time({app="k"} | unpack | verb="warn" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{verb="warn"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(packedStream.Labels)},
		}, got)
	})

	t.Run("a filter after a label_format reads the label that the stage creates", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (verb) (count_over_time({app="c"} | label_format verb=level | verb="warn" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{verb="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a filter after a drop reads the dropped label as absent", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="c"} | drop level | level="" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{app="c"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{app="c"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{app="c"}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a filter after a keep reads the label that the stage removes as absent", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{metadataStream})
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="c"} | keep app | level="" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{app="c"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{app="c"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
			{Labels: `{app="c"}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(metadataStream.Labels)},
		}, got)
	})

	t.Run("a delete request with a line filter excludes the deleted lines", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="a"}[1m]))`, at(0), at(10),
			func(req *logproto.SampleQueryRequest) {
				req.Deletes = []*logproto.Delete{{
					Selector: `{app="a"} |= "two"`,
					Start:    at(0).UnixNano(),
					End:      at(10).UnixNano(),
				}}
			})
		require.Equal(t, []sampleRow{
			{Labels: `{app="a"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(appStream.Labels)},
			{Labels: `{app="a"}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(appStream.Labels)},
		}, got)
	})

	t.Run("an access-control filter drops the streams it denies", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream, otherStream}, withStreamFilterer(denyAppFilterer{app: "a"}))
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({env="prod"}[1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{app="b"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(otherStream.Labels)},
		}, got)
	})

	t.Run("an access-control filter that denies every stream yields no sample and no error", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream, otherStream}, withStreamFilterer(denyEverythingFilterer{}))
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({env="prod"}[1m]))`, at(0), at(10))
		require.Empty(t, got)
	})

	t.Run("several logs sections of one object are all read", func(t *testing.T) {
		var manyStreams []logproto.Stream
		for i := 0; i < 8; i++ {
			manyStreams = append(manyStreams, logproto.Stream{
				Labels:  fmt.Sprintf(`{app="many", idx="%d"}`, i),
				Entries: []push.Entry{entry(t, 1, "line")},
			})
		}
		// A tiny section forces the builder to split these streams across sections.
		store := newTestDataObjStore(t, manyStreams, withSectionSize(flagext.Bytes(1)))
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="many"}[1m]))`, at(0), at(10))
		require.Len(t, got, len(manyStreams))
	})

	t.Run("it reads streams that span sections by row ranges and returns their samples", func(t *testing.T) {
		streams := []logproto.Stream{
			{Labels: `{app="a"}`, Entries: []push.Entry{entry(t, 1, "a1"), entry(t, 2, "a2"), entry(t, 3, "a3")}},
			{Labels: `{app="b"}`, Entries: []push.Entry{entry(t, 1, "b1"), entry(t, 2, "b2")}},
			{Labels: `{app="c"}`, Entries: []push.Entry{entry(t, 1, "c1"), entry(t, 2, "c2"), entry(t, 3, "c3"), entry(t, 4, "c4")}},
		}
		store := newTestDataObjStore(t, streams, withSectionSize(1))

		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app=~"a|c"}[1m]))`, at(0), at(10))

		require.Equal(t, []sampleRow{
			{Labels: `{app="a"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(`{app="a"}`)},
			{Labels: `{app="a"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(`{app="a"}`)},
			{Labels: `{app="a"}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(`{app="a"}`)},
			{Labels: `{app="c"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(`{app="c"}`)},
			{Labels: `{app="c"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(`{app="c"}`)},
			{Labels: `{app="c"}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(`{app="c"}`)},
			{Labels: `{app="c"}`, TimestampSec: 4, Value: 1, StreamHash: streamHashOf(`{app="c"}`)},
		}, got)
	})

	t.Run("it returns each sample with its own stream when the time range drops whole streams", func(t *testing.T) {
		streams := []logproto.Stream{
			{Labels: `{app="a"}`, Entries: []push.Entry{entry(t, 1, "a1"), entry(t, 2, "a2"), entry(t, 3, "a3")}},
			{Labels: `{app="b"}`, Entries: []push.Entry{entry(t, 1, "b1")}},
			{Labels: `{app="c"}`, Entries: []push.Entry{entry(t, 1, "c1")}},
			{Labels: `{app="d"}`, Entries: []push.Entry{entry(t, 5, "d5")}},
		}
		store := newTestDataObjStore(t, streams)

		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app=~"a|b|c|d"}[1m]))`, at(2), at(6))

		require.Equal(t, []sampleRow{
			{Labels: `{app="a"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(`{app="a"}`)},
			{Labels: `{app="a"}`, TimestampSec: 3, Value: 1, StreamHash: streamHashOf(`{app="a"}`)},
			{Labels: `{app="d"}`, TimestampSec: 5, Value: 1, StreamHash: streamHashOf(`{app="d"}`)},
		}, got)
	})

	t.Run("every section is read at each concurrency, including a non-positive one", func(t *testing.T) {
		var manyStreams []logproto.Stream
		for i := 0; i < 8; i++ {
			manyStreams = append(manyStreams, logproto.Stream{
				Labels:  fmt.Sprintf(`{app="many", idx="%d"}`, i),
				Entries: []push.Entry{entry(t, 1, "line")},
			})
		}
		for _, concurrency := range []int{-1, 1, 100} {
			store := newTestDataObjStore(t, manyStreams, withSectionSize(flagext.Bytes(1)), withMaxConcurrency(concurrency))
			got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="many"}[1m]))`, at(0), at(10))
			require.Len(t, got, len(manyStreams), "concurrency %d", concurrency)
		}
	})

	t.Run("several objects are all read", func(t *testing.T) {
		var manyStreams []logproto.Stream
		for i := 0; i < 4; i++ {
			manyStreams = append(manyStreams, logproto.Stream{
				Labels:  fmt.Sprintf(`{app="split", idx="%d"}`, i),
				Entries: []push.Entry{entry(t, 1, "line")},
			})
		}
		store := newTestDataObjStore(t, manyStreams, withObjectPerStream())
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="split"}[1m]))`, at(0), at(10))
		require.Len(t, got, len(manyStreams))
	})

	t.Run("query statistics report the rows and bytes the read decompressed", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})
		statsCtx, ctx := stats.NewContext(testCtx(t))

		got := store.selectSamples(ctx, `sum by (app) (count_over_time({app="a"}[1m]))`, at(0), at(10))
		require.Len(t, got, 3)

		result := statsCtx.Result(time.Second, 0, len(got))
		require.Positive(t, result.Querier.Store.Dataobj.PrePredicateDecompressedBytes, "pre-predicate bytes")
		require.Positive(t, result.Querier.Store.Dataobj.PrePredicateDecompressedRows, "pre-predicate rows")
	})

	t.Run("closing after reading only some samples reports no error", func(t *testing.T) {
		var manyStreams []logproto.Stream
		for i := 0; i < 40; i++ {
			manyStreams = append(manyStreams, logproto.Stream{
				Labels:  fmt.Sprintf(`{app="early", idx="%d"}`, i),
				Entries: []push.Entry{entry(t, 1, "line"), entry(t, 2, "line")},
			})
		}
		// One object per stream, so the planner is still resolving when the read stops.
		store := newTestDataObjStore(t, manyStreams, withObjectPerStream())

		it, err := store.selectSamplesIter(testCtx(t), `sum by (app) (count_over_time({app="early"}[1m]))`, at(0), at(10))
		require.NoError(t, err)
		require.True(t, it.Next())
		require.NoError(t, it.Close(), "stopping early is not a query failure")
	})

	t.Run("a request carrying more than one shard fails rather than reading one of them", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})
		_, err := store.selectSamplesIter(testCtx(t), `sum by (app) (count_over_time({app="a"}[1m]))`, at(0), at(10),
			func(req *logproto.SampleQueryRequest) {
				req.Shards = []string{
					powerOfTwoShard(0, 2).String(),
					powerOfTwoShard(1, 2).String(),
				}
			})
		require.ErrorContains(t, err, "one shard per request")
	})

	t.Run("a query matching no stream yields no sample and no error", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{appStream})
		got := store.selectSamples(testCtx(t), `sum by (app) (count_over_time({app="nothing"}[1m]))`, at(0), at(10))
		require.Empty(t, got)
	})
}

// TestDataObjStore_Sharding asserts that the shards of one query partition its samples: every
// shard's samples together equal the unsharded result, and no series is served by two shards.
func TestDataObjStore_Sharding(t *testing.T) {
	var corpusStreams []logproto.Stream
	for _, app := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		corpusStreams = append(corpusStreams, logproto.Stream{
			Labels:  `{app="` + app + `", env="prod"}`,
			Entries: []push.Entry{entry(t, 1, "line", "level", "info")},
		})
	}

	const query = `sum by (app) (count_over_time({env="prod"}[1m]))`

	for _, of := range []uint32{2, 3, 4, 8, 64} {
		t.Run(fmt.Sprintf("%d shards together return every sample exactly once", of), func(t *testing.T) {
			store := newTestDataObjStore(t, corpusStreams)

			want := store.selectSamples(testCtx(t), query, at(0), at(10))
			require.Len(t, want, len(corpusStreams), "the unsharded query must return one sample per stream")

			var got []sampleRow
			shardsPerSeries := map[string]int{}
			for shard := uint32(0); shard < of; shard++ {
				rows := store.selectSamples(testCtx(t), query, at(0), at(10), func(req *logproto.SampleQueryRequest) {
					req.Shards = []string{powerOfTwoShard(shard, of).String()}
				})
				got = append(got, rows...)
				for _, row := range rows {
					shardsPerSeries[row.Labels]++
				}
			}
			sortSamples(got)

			require.Equal(t, want, got, "the shards together must return the unsharded result")
			for series, shards := range shardsPerSeries {
				require.Equal(t, 1, shards, "series %s was served by %d shards", series, shards)
			}
		})
	}
}

// TestDataObjStore_ShardingAcrossLayouts asserts that the shards of one query read every sample
// once when the data objects of the tenant have different numbers of shard buckets, as they do
// after the tenant changes its shard factor.
//
// The expected samples come from the input, not from an unsharded read. A mistake that the
// unsharded and the sharded reads share cannot hide that way.
func TestDataObjStore_ShardingAcrossLayouts(t *testing.T) {
	const (
		streamCount = 128
		query       = `sum by (app) (count_over_time({env="prod"}[1m]))`
	)

	var (
		objects []testObject
		want    []sampleRow
	)
	for objectIdx, buckets := range []uint32{1, 8, 32, 128, 256} {
		second := 10*objectIdx + 1
		objectStreams := make([]logproto.Stream, 0, streamCount)

		for streamIdx := range streamCount {
			streamLabels := fmt.Sprintf(`{app="app-%d", env="prod"}`, streamIdx)
			objectStreams = append(objectStreams, logproto.Stream{
				Labels:  streamLabels,
				Entries: []push.Entry{entry(t, second, "line")},
			})
			want = append(want, sampleRow{
				Labels:       fmt.Sprintf(`{app="app-%d"}`, streamIdx),
				TimestampSec: int64(second),
				Value:        1,
				StreamHash:   streamHashOf(streamLabels),
			})
		}
		objects = append(objects, testObject{shardBuckets: buckets, streams: objectStreams})
	}
	sortSamples(want)

	store := newTestDataObjStoreOfObjects(t, objects)

	// requireEverySampleOnce runs the query once for each shard and checks that the shards
	// together return the expected samples, and that no stream is served by two shards.
	requireEverySampleOnce := func(t *testing.T, shards []string) {
		t.Helper()

		var got []sampleRow
		shardsPerStream := map[uint64]map[int]struct{}{}
		for shard, annotation := range shards {
			rows := store.selectSamples(testCtx(t), query, at(0), at(100), func(req *logproto.SampleQueryRequest) {
				req.Shards = []string{annotation}
			})
			got = append(got, rows...)
			for _, row := range rows {
				if shardsPerStream[row.StreamHash] == nil {
					shardsPerStream[row.StreamHash] = map[int]struct{}{}
				}
				shardsPerStream[row.StreamHash][shard] = struct{}{}
			}
		}
		sortSamples(got)

		require.Equal(t, want, got)
		for streamHash, servedBy := range shardsPerStream {
			require.Len(t, servedBy, 1, "the stream with hash %d was served by shards %v", streamHash, slices.Collect(maps.Keys(servedBy)))
		}
	}

	t.Run("an unsharded query returns every sample once across objects of 1, 8, 32, 128 and 256 buckets", func(t *testing.T) {
		got := store.selectSamples(testCtx(t), query, at(0), at(100))

		require.Equal(t, want, got)
	})

	for _, of := range []uint32{2, 8, 32, 64, 256} {
		t.Run(fmt.Sprintf("%d power-of-two shards together return every sample once across objects of 1, 8, 32, 128 and 256 buckets", of), func(t *testing.T) {
			shards := make([]string, 0, of)
			for shard := range of {
				shards = append(shards, powerOfTwoShard(shard, of).String())
			}

			requireEverySampleOnce(t, shards)
		})
	}

	for _, n := range []uint64{1, 3, 10} {
		t.Run(fmt.Sprintf("%d bounded shards together return every sample once across objects of 1, 8, 32, 128 and 256 buckets", n), func(t *testing.T) {
			requireEverySampleOnce(t, boundedShardsOfFingerprintSpace(n))
		})
	}
}

// TestDataObjStore_SelectSamplesWithHints checks a request with Logline hint ranges. It must return
// the samples of the same request without hints that lie inside the ranges. The store must also
// read less.
func TestDataObjStore_SelectSamplesWithHints(t *testing.T) {
	const query = `sum by (app) (count_over_time({env="prod"}[1m]))`

	streamA := testStream(t, `{app="a", env="prod"}`, 1, 2, 3, 4, 5, 6)
	streamB := testStream(t, `{app="b", env="prod"}`, 1, 2, 3, 4, 5, 6)

	t.Run("returns the samples inside the hint ranges and none outside them", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{streamA, streamB})

		got := store.selectSamples(testCtx(t), query, at(0), at(10), func(req *logproto.SampleQueryRequest) {
			req.HintRanges = []logproto.HintTimeRange{{Start: at(2), End: at(4)}, {Start: at(5), End: at(6)}}
		})

		require.Equal(t, joinSamples(
			countSamples(t, streamA, 2, 3, 5),
			countSamples(t, streamB, 2, 3, 5),
		), got)
	})

	t.Run("returns no sample and sends no request when every hint range lies outside the request window", func(t *testing.T) {
		spy, reg := &sectionsRequestSpy{}, prometheus.NewRegistry()
		store := newTestDataObjStore(t, []logproto.Stream{streamA}, withMetastoreWrapper(spy.wrap), withRegisterer(reg))

		got := store.selectSamples(testCtx(t), query, at(0), at(10), func(req *logproto.SampleQueryRequest) {
			req.HintRanges = []logproto.HintTimeRange{{Start: at(20), End: at(30)}}
		})

		require.Empty(t, got)
		require.Empty(t, spy.recorded(), "no section resolution")
		require.Zero(t, objectStoreRequests(t, reg))

		store.selectSamples(testCtx(t), query, at(0), at(10))
		require.Positive(t, objectStoreRequests(t, reg), "the same store sends requests for a query without hints")
	})

	t.Run("asks the metastore for the bounds of the hint ranges instead of the request window", func(t *testing.T) {
		spy := &sectionsRequestSpy{}
		store := newTestDataObjStore(t, []logproto.Stream{streamA}, withMetastoreWrapper(spy.wrap))

		got := store.selectSamples(testCtx(t), query, at(0), at(10), func(req *logproto.SampleQueryRequest) {
			req.HintRanges = []logproto.HintTimeRange{{Start: at(5), End: at(6)}, {Start: at(2), End: at(3)}}
		})

		require.Equal(t, countSamples(t, streamA, 2, 5), got)
		requests := spy.recorded()
		require.Len(t, requests, 1)
		require.True(t, requests[0].Start.Equal(at(2)), "start is %s", requests[0].Start)
		require.True(t, requests[0].End.Equal(at(6)), "end is %s", requests[0].End)
	})

	t.Run("skips the sections that lie in a gap between two hint ranges", func(t *testing.T) {
		first := testStream(t, `{app="first", env="prod"}`, 1, 2, 3)
		middle := testStream(t, `{app="middle", env="prod"}`, 50, 51, 52)
		last := testStream(t, `{app="last", env="prod"}`, 100, 101, 102)
		recorder, reg := &rangeRecorder{}, prometheus.NewRegistry()
		store := newTestDataObjStore(t, []logproto.Stream{first, middle, last}, withObjectPerStream(), withBucketWrapper(recorder.wrap), withRegisterer(reg))

		statsCtx, ctx := stats.NewContext(testCtx(t))
		got := store.selectSamples(ctx, query, at(0), at(200), func(req *logproto.SampleQueryRequest) {
			req.HintRanges = []logproto.HintTimeRange{{Start: at(1), End: at(4)}, {Start: at(100), End: at(103)}}
		})

		require.Equal(t, joinSamples(countSamples(t, first, 1, 2, 3), countSamples(t, last, 100, 101, 102)), got)
		require.Len(t, recorder.objectsRead(), 2, "the query opens no object of the middle stream")
		require.Equal(t, 3.0, counterTotal(t, reg, "loki_querier_dataobj_time_range_hint_sections_checked_total"))
		require.Equal(t, 1.0, counterTotal(t, reg, "loki_querier_dataobj_time_range_hint_sections_pruned_total"))
		dataobjStats := statsCtx.Result(time.Second, 0, len(got)).Querier.Store.Dataobj
		require.EqualValues(t, 3, dataobjStats.TimeRangeHintCheckedSectionsCount)
		require.EqualValues(t, 1, dataobjStats.TimeRangeHintPrunedSectionsCount)
	})

	t.Run("returns the unhinted samples inside the ranges when the query pushes down a line filter", func(t *testing.T) {
		const filterQuery = `sum by (app) (count_over_time({app="m"} |= "even" [1m]))`
		entries := make([]push.Entry, 0, 8)
		for second := 1; second <= 8; second++ {
			parity := "odd"
			if second%2 == 0 {
				parity = "even"
			}
			entries = append(entries, entry(t, second, fmt.Sprintf("%s-%d", parity, second)))
		}
		store := newTestDataObjStore(t, []logproto.Stream{{Labels: `{app="m", env="prod"}`, Entries: entries}})
		hints := []logproto.HintTimeRange{{Start: at(4), End: at(7)}}

		unhinted := store.selectSamples(testCtx(t), filterQuery, at(0), at(10))
		got := store.selectSamples(testCtx(t), filterQuery, at(0), at(10), func(req *logproto.SampleQueryRequest) { req.HintRanges = hints })

		want := filterSamples(t, unhinted, at(0), at(10), hints...)
		require.NotEmpty(t, want)
		require.Less(t, len(want), len(unhinted), "the ranges must drop a sample for the test to prove anything")
		require.Equal(t, want, got)
	})

	t.Run("returns the unhinted samples inside seeded random hint ranges across objects and sections", func(t *testing.T) {
		streamLabels := make([]string, 12)
		for i := range streamLabels {
			streamLabels[i] = fmt.Sprintf(`{app="s-%d", env="prod"}`, i)
		}

		const secondsPerObject = 100
		dataRng := rand.New(rand.NewPCG(1, 2))
		var objects []testObject
		for objectIdx, buckets := range []uint32{1, 8, 32} {
			object := testObject{shardBuckets: buckets}
			for _, ls := range streamLabels {
				stream := logproto.Stream{Labels: ls}
				for _, offset := range dataRng.Perm(secondsPerObject - 1)[:5+dataRng.IntN(11)] {
					stream.Entries = append(stream.Entries, entry(t, objectIdx*secondsPerObject+1+offset, "line"))
				}
				object.streams = append(object.streams, stream)
			}
			objects = append(objects, object)
		}

		for _, layout := range []struct {
			name        string
			builderOpts []objtest.Option
		}{
			{name: "with one section for each stream", builderOpts: []objtest.Option{objtest.WithTargetSectionSize(1)}},
			{name: "with one section for every stream of an object"},
		} {
			t.Run(layout.name, func(t *testing.T) {
				store := newTestDataObjStoreOfObjects(t, objects, layout.builderOpts...)

				var nonEmpty, partial int
				for seed := uint64(1); seed <= 20; seed++ {
					rng := rand.New(rand.NewPCG(seed, seed*7+1))

					start, end := at(rng.IntN(30)), at(270+rng.IntN(31))
					hints := make([]logproto.HintTimeRange, 1+rng.IntN(6))
					for i := range hints {
						from := rng.IntN(320)
						hints[i] = logproto.HintTimeRange{Start: at(from), End: at(from + 1 + rng.IntN(60))}
						if bits := uint32(rng.IntN(4)); bits > 0 {
							hints[i].DocumentShardBits, hints[i].DocumentShard = bits, rng.Uint32N(1<<bits)
						}
					}

					unhinted := store.selectSamples(testCtx(t), query, start, end)
					got := store.selectSamples(testCtx(t), query, start, end, func(req *logproto.SampleQueryRequest) { req.HintRanges = hints })

					want := filterSamples(t, unhinted, start, end, hints...)
					require.Equal(t, want, got, "seed %d, window [%s, %s), hints %v", seed, start, end, hints)
					if len(want) > 0 {
						nonEmpty++
					}
					if len(want) < len(unhinted) {
						partial++
					}
				}
				require.Positive(t, nonEmpty, "no seed returned a sample, so the comparison proved nothing")
				require.Positive(t, partial, "no seed dropped a sample, so the comparison proved nothing")
			})
		}
	})
}

// TestDataObjStore_Unwrap reads the number a metric query unwraps out of a metadata column.
func TestDataObjStore_Unwrap(t *testing.T) {
	stream := logproto.Stream{
		Labels: `{app="u"}`,
		Entries: []push.Entry{
			entry(t, 1, "first", "duration", "2"),
			entry(t, 2, "second", "duration", "3"),
			entry(t, 3, "third", "duration", "not-a-number"),
		},
	}

	t.Run("it reads the unwrapped value of each line that converts", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{stream})

		// The error filter drops the line whose value does not convert. Without it the engine
		// would fail the whole query on that line's __error__ label.
		got := store.selectSamples(testCtx(t), `sum by (app) (sum_over_time({app="u"} | unwrap duration | __error__="" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{app="u"}`, TimestampSec: 1, Value: 2, StreamHash: streamHashOf(stream.Labels)},
			{Labels: `{app="u"}`, TimestampSec: 2, Value: 3, StreamHash: streamHashOf(stream.Labels)},
		}, got, "the line that does not convert must be dropped, not read as zero")
	})

	t.Run("a filter on the unwrapped label reads the column it names", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{stream})

		got := store.selectSamples(testCtx(t), `sum by (app) (sum_over_time({app="u"} | unwrap duration | __error__="" | duration > 2 [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{app="u"}`, TimestampSec: 2, Value: 3, StreamHash: streamHashOf(stream.Labels)},
		}, got)
	})

	t.Run("a failed conversion reports a sample with the grouped labels even with no __error__ filter", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{stream})

		got := store.selectSamples(testCtx(t), `sum by (app) (sum_over_time({app="u"} | unwrap duration [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{
				Labels:       `{__error__="SampleExtractionErr", __error_details__="strconv.ParseFloat: parsing \"not-a-number\": invalid syntax", app="u"}`,
				TimestampSec: 3,
				Value:        0,
				StreamHash:   streamHashOf(stream.Labels),
			},
			{Labels: `{app="u"}`, TimestampSec: 1, Value: 2, StreamHash: streamHashOf(stream.Labels)},
			{Labels: `{app="u"}`, TimestampSec: 2, Value: 3, StreamHash: streamHashOf(stream.Labels)},
		}, got)
	})
}

// TestDataObjStore_AccessControl runs the store with the label-based access control filter that
// Loki installs, and checks the policies a gateway sends in the X-Prom-Label-Policy header.
func TestDataObjStore_AccessControl(t *testing.T) {
	const query = `sum by (app) (count_over_time({env=~".+"}[1m]))`

	streams := []logproto.Stream{
		{Labels: `{app="a", env="prod"}`, Entries: []push.Entry{entry(t, 1, "one")}},
		{Labels: `{app="b", env="prod", secret="true"}`, Entries: []push.Entry{entry(t, 1, "two")}},
		{Labels: `{app="c", env="dev", secret="true"}`, Entries: []push.Entry{entry(t, 1, "three")}},
		{Labels: `{app="d", env="dev"}`, Entries: []push.Entry{entry(t, 1, "four")}},
	}
	store := newTestDataObjStore(t, streams, withStreamFilterer(&labelaccess.RequestChunkFilterer{}))

	readStreams := func(ctx context.Context) []string {
		return sampleLabels(store.selectSamples(ctx, query, at(0), at(10)))
	}

	t.Run("returns every stream when the request carries no policy", func(t *testing.T) {
		require.Equal(t, []string{`{app="a"}`, `{app="b"}`, `{app="c"}`, `{app="d"}`}, readStreams(testCtx(t)))
	})

	t.Run("returns only the streams that match a single equality policy", func(t *testing.T) {
		ctx := accessControlContext(t, objtest.Tenant, `{env="prod"}`)
		require.Equal(t, []string{`{app="a"}`, `{app="b"}`}, readStreams(ctx))
	})

	t.Run("returns the streams that match any of several policies", func(t *testing.T) {
		ctx := accessControlContext(t, objtest.Tenant, `{secret!="true", env="prod"}`, `{env="dev"}`)
		require.Equal(t, []string{`{app="a"}`, `{app="c"}`, `{app="d"}`}, readStreams(ctx))
	})

	t.Run("returns every stream when the policy belongs to another tenant", func(t *testing.T) {
		ctx := accessControlContext(t, "another-tenant", `{env="prod"}`)
		require.Equal(t, []string{`{app="a"}`, `{app="b"}`, `{app="c"}`, `{app="d"}`}, readStreams(ctx))
	})

	// The planner does not support aggregated-metrics streams yet. They carry the labels of the streams
	// they summarise in their lines, which a policy cannot check against the stream, so the filterer
	// drops them whenever the request carries a policy.
	t.Run("reads no aggregated-metrics stream when the request carries a policy", func(t *testing.T) {
		aggregated := logproto.Stream{
			Labels: `{__aggregated_metric__="varlog_service"}`,
			Entries: []push.Entry{
				entry(t, 1, `service_name="varlog_service" env="dev" classification="confidential"`),
				entry(t, 2, `service_name="varlog_service" env="dev" classification="secret"`),
				entry(t, 3, `service_name="varlog_service" env="prod" classification="secret"`),
				entry(t, 4, `service_name="varlog_service" env="prod" classification="notsecret"`),
			},
		}
		aggregatedStore := newTestDataObjStore(t, []logproto.Stream{aggregated}, withStreamFilterer(&labelaccess.RequestChunkFilterer{}))

		const aggregatedQuery = `sum by (service_name) (count_over_time({__aggregated_metric__="varlog_service"}[1m]))`
		policies := policySet(t, objtest.Tenant, `{env!="dev", classification!="secret"}`, `{classification!="secret"}`)
		request := httptest.NewRequest(http.MethodGet, "/loki/api/v1/query_range?"+url.Values{
			"query": {aggregatedQuery},
		}.Encode(), nil)
		request.Header.Set("X-Scope-OrgID", objtest.Tenant)
		require.NoError(t, labelaccess.ModifyAggregatedMetricsQuery(request, policies))

		ctx := labelaccess.InjectLabelMatchersContext(testCtx(t), policies)
		got := aggregatedStore.selectSamples(ctx, request.URL.Query().Get("query"), at(0), at(10))
		require.Empty(t, got)

		// Without a policy the unrewritten query reads every line, so the result above is the filterer's doing.
		all := aggregatedStore.selectSamples(testCtx(t), aggregatedQuery, at(0), at(10))
		require.Len(t, all, len(aggregated.Entries))
	})
}

// denyAppFilterer denies every stream whose app label has the given value.
type denyAppFilterer struct{ app string }

func (f denyAppFilterer) ForRequest(context.Context) chunk.Filterer { return f }

func (f denyAppFilterer) ShouldFilter(streamLabels labels.Labels) bool {
	return streamLabels.Get("app") == f.app
}

func (f denyAppFilterer) ShouldFilterReadingLines(streamLabels labels.Labels) bool {
	return f.ShouldFilter(streamLabels)
}

func (f denyAppFilterer) LineFilterForStream(labels.Labels) func([]byte) bool { return nil }

func (f denyAppFilterer) RequiredLabelNames() []string { return []string{"app"} }

func (f denyAppFilterer) PushableLabelMatchers() []*labels.Matcher {
	// Pushing down matchers is not supported.
	return nil
}

// denyEverythingFilterer denies every stream.
type denyEverythingFilterer struct{}

func (f denyEverythingFilterer) ForRequest(context.Context) chunk.Filterer { return f }

func (f denyEverythingFilterer) ShouldFilter(labels.Labels) bool { return true }

func (f denyEverythingFilterer) ShouldFilterReadingLines(labels.Labels) bool { return true }

func (f denyEverythingFilterer) LineFilterForStream(labels.Labels) func([]byte) bool { return nil }

func (f denyEverythingFilterer) RequiredLabelNames() []string { return nil }

func (f denyEverythingFilterer) PushableLabelMatchers() []*labels.Matcher {
	// Pushing down matchers is not supported.
	return nil
}

// chunkStoreSpy counts the SelectSamples calls that reach the chunk store.
type chunkStoreSpy struct {
	Store

	selectSamplesCalls int
}

func (s *chunkStoreSpy) SelectSamples(context.Context, logql.SelectSampleParams) (iter.SampleIterator, error) {
	s.selectSamplesCalls++
	return iter.NoopSampleIterator, nil
}

// sampleRow is one emitted sample with its identity, for order-independent comparison. The read
// path emits samples in no order, so a test compares sets, never sequences.
type sampleRow struct {
	Labels       string
	TimestampSec int64
	Value        float64
	StreamHash   uint64
}

// testDataObjStore is a store over a bucket of data objects, with the chunk store it delegates to.
type testDataObjStore struct {
	t     *testing.T
	store Store

	// chunkStore counts what the store delegated, so a test can tell a served query from a
	// passed-through one.
	chunkStore *chunkStoreSpy

	// metastore and bucket hold the objects that the store reads. The bucket is the one that the objects
	// were written to, without the wrapper that the store reads through.
	metastore metastore.Metastore
	bucket    objstore.BucketReader
}

type testStoreOptions struct {
	sectionSize      flagext.Bytes
	flushEveryStream bool
	filterer         chunk.RequestChunkFilterer
	maxConcurrency   int
	metadataCache    dataobj.MetadataCache
	prefetcher       metadata.Prefetcher
	bucketWrapper    func(objstore.Bucket) objstore.Bucket
	metastoreWrapper func(metastore.Metastore) metastore.Metastore
	registerer       prometheus.Registerer
	compacted        bool
	newRangeIOConfig func() (rangeio.Config, error)
}

type testStoreOption func(*testStoreOptions)

// withCompacted marks the logs objects and the index objects as compacted, as the compactor does.
func withCompacted() testStoreOption {
	return func(o *testStoreOptions) { o.compacted = true }
}

// withSectionSize caps a logs section so the streams span several sections of one object.
func withSectionSize(size flagext.Bytes) testStoreOption {
	return func(o *testStoreOptions) { o.sectionSize = size }
}

// withObjectPerStream flushes after each stream, so each lands in its own data object.
func withObjectPerStream() testStoreOption {
	return func(o *testStoreOptions) { o.flushEveryStream = true }
}

func withMaxConcurrency(n int) testStoreOption {
	return func(o *testStoreOptions) { o.maxConcurrency = n }
}

// withRegisterer registers the store's metrics on reg.
func withRegisterer(reg prometheus.Registerer) testStoreOption {
	return func(o *testStoreOptions) { o.registerer = reg }
}

func withStreamFilterer(filterer chunk.RequestChunkFilterer) testStoreOption {
	return func(o *testStoreOptions) { o.filterer = filterer }
}

func withMetadataCache(metadataCache dataobj.MetadataCache) testStoreOption {
	return func(o *testStoreOptions) { o.metadataCache = metadataCache }
}

// withBucketWrapper wraps the bucket that the store reads.
func withBucketWrapper(wrap func(objstore.Bucket) objstore.Bucket) testStoreOption {
	return func(o *testStoreOptions) { o.bucketWrapper = wrap }
}

// withMetastoreWrapper sets a function that wraps the metastore that the store resolves sections
// through.
func withMetastoreWrapper(wrap func(metastore.Metastore) metastore.Metastore) testStoreOption {
	return func(o *testStoreOptions) { o.metastoreWrapper = wrap }
}

// withRangeIOConfig sets how the store builds the range I/O config of a query.
func withRangeIOConfig(newConfig func() (rangeio.Config, error)) testStoreOption {
	return func(o *testStoreOptions) { o.newRangeIOConfig = newConfig }
}

func withMetadataPrefetcher(prefetcher metadata.Prefetcher) testStoreOption {
	return func(o *testStoreOptions) { o.prefetcher = prefetcher }
}

func newTestDataObjStore(t *testing.T, streams []logproto.Stream, opts ...testStoreOption) *testDataObjStore {
	t.Helper()

	var options testStoreOptions
	for _, opt := range opts {
		opt(&options)
	}

	var builderOpts []objtest.Option
	if options.sectionSize > 0 {
		builderOpts = append(builderOpts, objtest.WithTargetSectionSize(options.sectionSize))
	}
	if options.compacted {
		builderOpts = append(builderOpts, objtest.WithCompacted())
	}

	builder := objtest.NewBuilder(t, builderOpts...)
	ctx := user.InjectOrgID(t.Context(), objtest.Tenant)

	for _, stream := range streams {
		builder.Append(ctx, stream)
		if options.flushEveryStream {
			builder.Flush(ctx)
		}
	}
	builder.Close()

	var storeOpts []DataObjStoreOption
	if options.filterer != nil {
		storeOpts = append(storeOpts, WithDataObjStreamFilterer(options.filterer))
	}

	if options.maxConcurrency != 0 {
		storeOpts = append(storeOpts, WithDataObjMaxConcurrency(options.maxConcurrency))
	}

	if options.metadataCache != nil {
		storeOpts = append(storeOpts, WithDataObjMetadataCache(options.metadataCache))
	}

	if options.prefetcher != nil {
		storeOpts = append(storeOpts, WithDataObjMetadataPrefetcher(options.prefetcher))
	}

	if options.newRangeIOConfig != nil {
		storeOpts = append(storeOpts, WithDataObjRangeIOConfig(options.newRangeIOConfig))
	}

	bucket := builder.Location().Bucket
	storeBucket := bucket
	if options.bucketWrapper != nil {
		storeBucket = options.bucketWrapper(bucket)
	}
	var ms metastore.Metastore = builder.Metastore()
	if options.metastoreWrapper != nil {
		ms = options.metastoreWrapper(ms)
	}
	chunkStore := &chunkStoreSpy{}
	store, err := NewDataObjStore(chunkStore, storeBucket, ms, options.registerer, storeOpts...)
	require.NoError(t, err)

	return &testDataObjStore{t: t, store: store, chunkStore: chunkStore, metastore: ms, bucket: bucket}
}

// selectSamples runs a stream-first metric query and returns its samples as a set.
func (s *testDataObjStore) selectSamples(ctx context.Context, query string, start, end time.Time, mutators ...func(*logproto.SampleQueryRequest)) []sampleRow {
	s.t.Helper()
	it, err := s.selectSamplesIter(ctx, query, start, end, mutators...)
	require.NoError(s.t, err)
	return collectSamples(s.t, it)
}

func (s *testDataObjStore) selectSamplesIter(ctx context.Context, query string, start, end time.Time, mutators ...func(*logproto.SampleQueryRequest)) (iter.SampleIterator, error) {
	expr, err := syntax.ParseSampleExpr(query)
	if err != nil {
		return nil, err
	}
	req := &logproto.SampleQueryRequest{
		Selector: query,
		Start:    start,
		End:      end,
		Order:    logproto.SAMPLE_ORDER_BY_STREAM,
		Plan:     &plan.QueryPlan{AST: expr},
	}
	for _, mutate := range mutators {
		mutate(req)
	}
	return s.store.SelectSamples(ctx, logql.SelectSampleParams{SampleQueryRequest: req})
}

func collectSamples(t *testing.T, it iter.SampleIterator) []sampleRow {
	t.Helper()
	var got []sampleRow
	for it.Next() {
		sample := it.At()
		got = append(got, sampleRow{
			Labels:       it.Labels(),
			TimestampSec: sample.Timestamp / int64(time.Second),
			Value:        sample.Value,
			StreamHash:   it.StreamHash(),
		})
	}
	require.NoError(t, it.Err())
	require.NoError(t, it.Close())
	sortSamples(got)
	return got
}

func sortSamples(rows []sampleRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Labels != rows[j].Labels {
			return rows[i].Labels < rows[j].Labels
		}
		if rows[i].TimestampSec != rows[j].TimestampSec {
			return rows[i].TimestampSec < rows[j].TimestampSec
		}
		if rows[i].Value != rows[j].Value {
			return rows[i].Value < rows[j].Value
		}
		// StreamHash is part of the compared tuple, so it has to be part of the order too.
		// Without it two streams that agree on labels, timestamp and value would sort at random.
		return rows[i].StreamHash < rows[j].StreamHash
	})
}

func testCtx(t *testing.T) context.Context {
	return user.InjectOrgID(t.Context(), objtest.Tenant)
}

// epoch anchors every test timestamp, so a query range reads as plain seconds and the metastore's
// time filter has something stable to match.
var epoch = time.Unix(0, 0).UTC()

// at returns the given number of seconds after [epoch].
func at(second int) time.Time { return epoch.Add(time.Duration(second) * time.Second) }

// entry returns one log line at [at](second), with the given structured metadata as alternating
// name and value arguments.
func entry(t *testing.T, second int, line string, metadata ...string) push.Entry {
	t.Helper()
	require.Zero(t, len(metadata)%2, "metadata must be name and value pairs")

	e := push.Entry{Timestamp: at(second), Line: line}
	for i := 0; i+1 < len(metadata); i += 2 {
		e.StructuredMetadata = append(e.StructuredMetadata, push.LabelAdapter{Name: metadata[i], Value: metadata[i+1]})
	}
	return e
}

// randomLineEntries returns count lines of width random letters, all at [at](1).
//
// Random letters compress poorly. The lines make the logs section large enough that a scan
// downloads its pages, instead of finding them in the prefetched head of the object.
func randomLineEntries(t *testing.T, count, width int) []push.Entry {
	t.Helper()

	rng := rand.New(rand.NewPCG(1, 2))
	line := make([]byte, width)
	entries := make([]push.Entry, count)
	for i := range entries {
		for j := range line {
			line[j] = byte('a' + rng.IntN(26))
		}
		entries[i] = entry(t, 1, string(line))
	}
	return entries
}

// streamHashOf returns the stream hash of a LogQL label set, which is what an emitted sample
// carries to identify its stream.
func streamHashOf(streamLabels string) uint64 {
	parsed, err := syntax.ParseLabels(streamLabels)
	if err != nil {
		panic(err)
	}
	return labels.StableHash(parsed)
}

// powerOfTwoShard builds the shard annotation the query frontend sends.
func powerOfTwoShard(shard, of uint32) *logql.Shard {
	return logql.NewPowerOfTwoShard(index.ShardAnnotation{Shard: shard, Of: of}).Ptr()
}

// TestDataObjStore_MetadataNameCollision reads a metadata key whose name its own stream already
// carries as a label.
//
// LogQL renames the metadata label to <name>_extracted so both reach the output, while the
// column keeps the original name. A query can only name the renamed form, so the projection has
// to read the column behind it.
func TestDataObjStore_MetadataNameCollision(t *testing.T) {
	stream := logproto.Stream{
		Labels: `{app="d", level="info"}`,
		Entries: []push.Entry{
			entry(t, 1, "err", "level", "error"),
			entry(t, 2, "warn", "level", "warn"),
		},
	}

	t.Run("a grouping on the renamed key resolves to the metadata values", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{stream})

		got := store.selectSamples(testCtx(t), `sum by (level_extracted) (count_over_time({app="d"}[1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level_extracted="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(stream.Labels)},
			{Labels: `{level_extracted="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(stream.Labels)},
		}, got, "grouping on the renamed key must not collapse to empty labels")
	})

	t.Run("a filter on the renamed key keeps the rows it matches", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{stream})

		// The matcher names the renamed form, so it must not be pushed as a predicate on a
		// column of that name: no such column exists and every row would be dropped.
		got := store.selectSamples(testCtx(t), `sum by (level_extracted) (count_over_time({app="d"} | level_extracted="error" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level_extracted="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(stream.Labels)},
		}, got)
	})

	t.Run("the stream label of the same name still reaches the output", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{stream})

		got := store.selectSamples(testCtx(t), `sum by (level) (count_over_time({app="d"}[1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level="info"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(stream.Labels)},
			{Labels: `{level="info"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(stream.Labels)},
		}, got)
	})

	t.Run("a key that genuinely ends with the suffix is read under its own name", func(t *testing.T) {
		// No stream label collides here, so nothing is renamed and level_extracted names its own
		// column. This is why the plan reads both names rather than only the trimmed one.
		genuine := logproto.Stream{
			Labels: `{app="e"}`,
			Entries: []push.Entry{
				entry(t, 1, "err", "level_extracted", "error"),
				entry(t, 2, "warn", "level_extracted", "warn"),
			},
		}
		store := newTestDataObjStore(t, []logproto.Stream{genuine})

		got := store.selectSamples(testCtx(t), `sum by (level_extracted) (count_over_time({app="e"}[1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level_extracted="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(genuine.Labels)},
			{Labels: `{level_extracted="warn"}`, TimestampSec: 2, Value: 1, StreamHash: streamHashOf(genuine.Labels)},
		}, got)
	})
}

// TestDataObjStore_RepeatedMetadataFilter filters twice on one metadata key.
//
// Each filter is a pushdown candidate, and the metastore rejects a request that names one column
// twice. Two candidates of the same name must therefore reach it as one, or the query fails
// instead of answering.
func TestDataObjStore_RepeatedMetadataFilter(t *testing.T) {
	stream := logproto.Stream{
		Labels: `{app="r"}`,
		Entries: []push.Entry{
			entry(t, 1, "err", "level", "error"),
			entry(t, 2, "warn", "level", "warn"),
		},
	}

	t.Run("the same equality twice keeps the rows it matches", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{stream})

		got := store.selectSamples(testCtx(t), `sum by (level) (count_over_time({app="r"} | level="error" | level="error" [1m]))`, at(0), at(10))
		require.Equal(t, []sampleRow{
			{Labels: `{level="error"}`, TimestampSec: 1, Value: 1, StreamHash: streamHashOf(stream.Labels)},
		}, got)
	})

	t.Run("two equalities that no row satisfies yield nothing rather than failing", func(t *testing.T) {
		store := newTestDataObjStore(t, []logproto.Stream{stream})

		got := store.selectSamples(testCtx(t), `sum by (level) (count_over_time({app="r"} | level="error" | level="warn" [1m]))`, at(0), at(10))
		require.Empty(t, got)
	})
}

// metadataCacheSpy wraps a metadata.Cache over an in-memory mock backend. It records the key of
// each call and counts the loads.
type metadataCacheSpy struct {
	inner dataobj.MetadataCache

	mu    sync.Mutex
	calls []string
	loads int
}

func newMetadataCacheSpy() *metadataCacheSpy {
	var cfg metadata.CacheConfig
	flagext.DefaultValues(&cfg)
	return &metadataCacheSpy{inner: metadata.NewCache(cache.NewMockCache(), cfg, 0, metadata.KindLogsCache, metadata.NewCacheMetrics(nil), nil)}
}

func (s *metadataCacheSpy) GetOrLoadMetadataRegion(ctx context.Context, key string, load func(context.Context) ([]byte, error)) ([]byte, error) {
	s.mu.Lock()
	s.calls = append(s.calls, key)
	s.mu.Unlock()

	return s.inner.GetOrLoadMetadataRegion(ctx, key, func(ctx context.Context) ([]byte, error) {
		s.mu.Lock()
		s.loads++
		s.mu.Unlock()
		return load(ctx)
	})
}

func (s *metadataCacheSpy) MaxItemBytes() int64 { return s.inner.MaxItemBytes() }

// callKeys returns the key of every call, in call order.
func (s *metadataCacheSpy) callKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *metadataCacheSpy) distinctKeys() []string {
	seen := map[string]struct{}{}
	var out []string
	for _, key := range s.callKeys() {
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			out = append(out, key)
		}
	}
	return out
}

func (s *metadataCacheSpy) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads
}

// metadataMetrics holds the sum, over some components, of the series of the metadata metrics.
type metadataMetrics struct {
	prefetchCacheBytes, prefetchCacheRequests     float64
	prefetchStorageBytes, prefetchStorageRequests float64
	onDemandCacheBytes, onDemandCacheRequests     float64
	onDemandStorageBytes, onDemandStorageRequests float64
}

// gatherMetadataMetrics returns the metadata metrics of the given components that reg holds. Without
// components, it sums every component.
func gatherMetadataMetrics(t *testing.T, reg prometheus.Gatherer, components ...string) metadataMetrics {
	t.Helper()

	families, err := metrics.NewMetricFamilyMapFromGatherer(reg)
	require.NoError(t, err)
	sum := func(name, source, phase string) float64 {
		var total float64
		for _, series := range metrics.FindMetricsInFamilyMatchingLabels(families[name], "source", source, "phase", phase) {
			inComponents := slices.ContainsFunc(components, func(component string) bool {
				return metrics.MatchesLabels(series, "component", component)
			})
			if len(components) == 0 || inComponents {
				total += series.GetCounter().GetValue()
			}
		}
		return total
	}

	const bytesName, requestsName = "loki_querier_dataobj_metadata_bytes_total", "loki_querier_dataobj_metadata_requests_total"
	return metadataMetrics{
		prefetchCacheBytes:      sum(bytesName, "cache", "prefetch"),
		prefetchCacheRequests:   sum(requestsName, "cache", "prefetch"),
		prefetchStorageBytes:    sum(bytesName, "storage", "prefetch"),
		prefetchStorageRequests: sum(requestsName, "storage", "prefetch"),
		onDemandCacheBytes:      sum(bytesName, "cache", "on_demand"),
		onDemandCacheRequests:   sum(requestsName, "cache", "on_demand"),
		onDemandStorageBytes:    sum(bytesName, "storage", "on_demand"),
		onDemandStorageRequests: sum(requestsName, "storage", "on_demand"),
	}
}

// minus returns the metrics that grew since earlier.
func (m metadataMetrics) minus(earlier metadataMetrics) metadataMetrics {
	return metadataMetrics{
		prefetchCacheBytes:      m.prefetchCacheBytes - earlier.prefetchCacheBytes,
		prefetchCacheRequests:   m.prefetchCacheRequests - earlier.prefetchCacheRequests,
		prefetchStorageBytes:    m.prefetchStorageBytes - earlier.prefetchStorageBytes,
		prefetchStorageRequests: m.prefetchStorageRequests - earlier.prefetchStorageRequests,
		onDemandCacheBytes:      m.onDemandCacheBytes - earlier.onDemandCacheBytes,
		onDemandCacheRequests:   m.onDemandCacheRequests - earlier.onDemandCacheRequests,
		onDemandStorageBytes:    m.onDemandStorageBytes - earlier.onDemandStorageBytes,
		onDemandStorageRequests: m.onDemandStorageRequests - earlier.onDemandStorageRequests,
	}
}

// newTestPrefetcher returns a prefetcher with the default config over an in-memory store.
func newTestPrefetcher(t *testing.T) *metadata.CachedPrefetcher {
	t.Helper()

	var cfg metadata.PrefetcherConfig
	cfg.RegisterFlagsWithPrefix("test.", flag.NewFlagSet("test", flag.PanicOnError))

	p, err := metadata.NewCachedPrefetcher(cache.NewMockCache(), 0, cfg, nil, nil)
	require.NoError(t, err)
	t.Cleanup(p.Stop)
	return p
}

// rangeRecorder records where the range reads of a bucket start.
type rangeRecorder struct {
	objstore.Bucket

	mu      sync.Mutex
	offsets []int64
	reads   map[string]int
}

func (r *rangeRecorder) wrap(bucket objstore.Bucket) objstore.Bucket {
	r.Bucket = bucket
	return r
}

func (r *rangeRecorder) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	r.mu.Lock()
	r.offsets = append(r.offsets, off)
	if r.reads == nil {
		r.reads = map[string]int{}
	}
	r.reads[name]++
	r.mu.Unlock()
	return r.Bucket.GetRange(ctx, name, off, length)
}

func (r *rangeRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.offsets = nil
	r.reads = nil
}

// objectsRead returns the sorted names of the objects that the bucket served a range read of.
func (r *rangeRecorder) objectsRead() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.reads))
}

func (r *rangeRecorder) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.offsets)
}

// readsBelow counts the reads that start before end.
func (r *rangeRecorder) readsBelow(end int64) (n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, off := range r.offsets {
		if off < end {
			n++
		}
	}
	return n
}

// boundedShardsOfFingerprintSpace splits the fingerprint space into n adjacent bounded shards, and
// returns them as the query-frontend encodes them. n must not be zero.
func boundedShardsOfFingerprintSpace(n uint64) []string {
	width := math.MaxUint64 / n
	shards := make([]string, 0, n)
	for i := range n {
		shard := logproto.Shard{Bounds: logproto.FPBounds{Min: model.Fingerprint(i * width), Max: model.Fingerprint((i+1)*width - 1)}}
		if i == n-1 {
			shard.Bounds.Max = math.MaxUint64
		}
		shards = append(shards, logql.NewBoundedShard(shard).String())
	}
	return shards
}

// testObject is one data object of a test store: the streams it holds and the number of shard
// buckets it records.
type testObject struct {
	shardBuckets uint32
	streams      []logproto.Stream
}

// newTestDataObjStoreOfObjects writes one data object for each of objects, in order, and returns
// a store over them. Each object records its own number of shard buckets.
func newTestDataObjStoreOfObjects(t *testing.T, objects []testObject, builderOpts ...objtest.Option) *testDataObjStore {
	t.Helper()

	overrides := &shardLayoutOverrides{}
	builder := objtest.NewBuilder(t, append([]objtest.Option{objtest.WithTenantOverrides(overrides)}, builderOpts...)...)
	ctx := user.InjectOrgID(t.Context(), objtest.Tenant)
	for _, object := range objects {
		overrides.layout = dataobjstreams.MustShardLayoutFromBuckets(object.shardBuckets)

		for _, stream := range object.streams {
			builder.Append(ctx, stream)
		}
		builder.Flush(ctx)
	}
	builder.Close()

	bucket := builder.Location().Bucket
	ms := builder.Metastore()
	chunkStore := &chunkStoreSpy{}
	store, err := NewDataObjStore(chunkStore, bucket, ms, nil)
	require.NoError(t, err)

	return &testDataObjStore{t: t, store: store, chunkStore: chunkStore, metastore: ms, bucket: bucket}
}

// shardLayoutOverrides gives every tenant the shard layout in its layout field and no schema labels.
type shardLayoutOverrides struct{ layout dataobjstreams.ShardLayout }

func (o *shardLayoutOverrides) SortSchemaLabels(string) []string { return nil }

func (o *shardLayoutOverrides) DataObjShardLayout(string) dataobjstreams.ShardLayout {
	return o.layout
}

// newTestDataObjStoreViaMetastoreGateway returns a store over the objects of local, whose metastore
// resolves the sections of the index runs via a gateway. The gateway reads the same objects, with a
// metastore of the config gatewayConfig. The store registers its metrics on reg. The counter that it
// returns counts the index runs that the gateway resolved.
func newTestDataObjStoreViaMetastoreGateway(t *testing.T, local *testDataObjStore, gatewayConfig metastore.Config, reg prometheus.Registerer) (*testDataObjStore, *atomic.Int64) {
	t.Helper()

	bucket, ok := local.bucket.(objstore.Bucket)
	require.True(t, ok)

	resolver := &countingResolver{ObjectMetastore: metastore.NewObjectMetastore(bucket, gatewayConfig, nil, nil)}
	client := startMetastoreGatewayClient(t, resolver)
	ms := metastore.NewObjectMetastore(bucket, metastore.Config{}, nil, nil, metastore.WithRemoteSectionsResolver(client))
	chunkStore := &chunkStoreSpy{}
	store, err := NewDataObjStore(chunkStore, bucket, ms, reg)
	require.NoError(t, err)

	return &testDataObjStore{t: t, store: store, chunkStore: chunkStore, metastore: ms, bucket: bucket}, &resolver.runs
}

// countingResolver is a metastore that counts the index runs that it resolves.
type countingResolver struct {
	*metastore.ObjectMetastore
	runs atomic.Int64
}

func (r *countingResolver) SectionsFromIndexRun(ctx context.Context, req metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, error) {
	r.runs.Inc()
	return r.ObjectMetastore.SectionsFromIndexRun(ctx, req, run)
}

// startMetastoreGatewayClient starts a gateway that serves the runs that resolver lists, and returns
// a running client of it. The gateway joins its own ring, in a private in-memory key-value store.
// The gateway and the client stop with t.
func startMetastoreGatewayClient(t *testing.T, resolver *countingResolver) *gateway.Client {
	t.Helper()

	logger := log.NewNopLogger()

	address := utiltest.StartGRPCServer(t, func(s *grpc.Server) {
		gatewaypb.RegisterDataObjMetastoreGatewayServer(s, gateway.NewServer(resolver, nil))
		grpc_health_v1.RegisterHealthServer(s, servingHealthServer{})
	})
	host, portText, err := net.SplitHostPort(address)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)

	kvClient, kvCloser := consul.NewInMemoryClient(ring.GetCodec(), logger, nil)
	t.Cleanup(func() { require.NoError(t, kvCloser.Close()) })

	var gatewayCfg gateway.Config
	flagext.DefaultValues(&gatewayCfg)
	gatewayCfg.Ring.KVStore.Mock = kvClient
	gatewayCfg.Ring.InstanceID = "gateway-0"
	gatewayCfg.Ring.InstanceAddr = host
	gatewayCfg.Ring.InstancePort = port

	reg := prometheus.NewRegistry()

	// The gateway is running when its instance is ACTIVE in the ring. The client reads the ring when
	// it starts, so start the gateway first. Then the client finds the gateway on its first call.
	gw, err := gateway.New(gatewayCfg, logger, reg)
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(t.Context(), gw))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), gw)) })

	var metastoreCfg metastore.Config
	flagext.DefaultValues(&metastoreCfg)
	client, err := gateway.NewClient(gatewayCfg.Ring, metastoreCfg.RemoteSectionsResolver, logger, reg)
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(t.Context(), client))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), client)) })

	return client
}

// servingHealthServer reports the gateway as healthy. The client pool checks the health of a gateway
// from time to time and drops the connection to a gateway that fails the check.
type servingHealthServer struct {
	grpc_health_v1.UnimplementedHealthServer
}

func (servingHealthServer) Check(context.Context, *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}

// dataObjStatsOf runs the metric query on the store and returns the data-object statistics of the
// query, without the time to resolve the sections, which differs between two runs.
func dataObjStatsOf(t *testing.T, store *testDataObjStore, query string) stats.Dataobj {
	t.Helper()

	statsCtx, ctx := stats.NewContext(testCtx(t))
	store.selectSamples(ctx, query, at(0), at(10))

	got := statsCtx.Result(0, 0, 0).Querier.Store.Dataobj
	got.SectionsResolutionMaxTime = 0
	return got
}

// dataObjCounters returns the value of each counter of the data-object read path in reg, by the name
// of the series with its labels. It leaves out the counters that measure time.
func dataObjCounters(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	counters := map[string]float64{}
	for _, family := range families {
		if !strings.HasPrefix(family.GetName(), "loki_querier_dataobj_") || strings.Contains(family.GetName(), "seconds") {
			continue
		}
		for _, metric := range family.GetMetric() {
			pairs := make([]string, 0, len(metric.GetLabel()))
			for _, label := range metric.GetLabel() {
				pairs = append(pairs, label.GetName()+"="+label.GetValue())
			}
			sort.Strings(pairs)
			counters[family.GetName()+"{"+strings.Join(pairs, ",")+"}"] = metric.GetCounter().GetValue()
		}
	}
	return counters
}

// sectionsRequestSpy records the section requests that reach a metastore.
type sectionsRequestSpy struct {
	metastore.Metastore

	mu       sync.Mutex
	requests []metastore.SectionsRequest
}

func (s *sectionsRequestSpy) wrap(inner metastore.Metastore) metastore.Metastore {
	s.Metastore = inner
	return s
}

func (s *sectionsRequestSpy) SectionsStream(ctx context.Context, req metastore.SectionsRequest) stditer.Seq2[metastore.DataobjSectionDescriptors, error] {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	return s.Metastore.SectionsStream(ctx, req)
}

func (s *sectionsRequestSpy) recorded() []metastore.SectionsRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// objectStoreRequests returns the number of object-store requests that the queries of reg sent. It
// sums every component and operation.
func objectStoreRequests(t *testing.T, reg prometheus.Gatherer) float64 {
	t.Helper()

	families, err := metrics.NewMetricFamilyMapFromGatherer(reg)
	require.NoError(t, err)
	return families.SumCounters("loki_querier_dataobj_object_store_requests_total")
}

// counterTotal returns the sum of the counter name over its series in reg.
func counterTotal(t *testing.T, reg prometheus.Gatherer, name string) float64 {
	t.Helper()

	families, err := metrics.NewMetricFamilyMapFromGatherer(reg)
	require.NoError(t, err)
	return families.SumCounters(name)
}

// filterSamples returns the rows that the hint iterator of the querier keeps for the hints in the
// window [start, end).
func filterSamples(t *testing.T, rows []sampleRow, start, end time.Time, hints ...logproto.HintTimeRange) []sampleRow {
	t.Helper()

	ranges := iter.NewHintTimeRanges(hints, start, end)
	series := make([]iter.SampleIterator, 0, len(rows))
	for _, row := range rows {
		stream := iter.NewSeriesIterator(logproto.Series{
			Labels:     row.Labels,
			StreamHash: row.StreamHash,
			Samples:    []logproto.Sample{{Timestamp: at(int(row.TimestampSec)).UnixNano(), Value: row.Value}},
		})
		series = append(series, iter.NewHintSampleIterator(stream, ranges))
	}
	return collectSamples(t, iter.NewChainedSampleIterator(series))
}

// testStream returns a stream with one line at each of the given seconds.
func testStream(t *testing.T, streamLabels string, seconds ...int) logproto.Stream {
	t.Helper()

	stream := logproto.Stream{Labels: streamLabels}
	for _, second := range seconds {
		stream.Entries = append(stream.Entries, entry(t, second, "line"))
	}
	return stream
}

// countSamples returns the samples that sum by (app) (count_over_time(...)) emits for the lines of
// stream at the given seconds.
func countSamples(t *testing.T, stream logproto.Stream, seconds ...int) []sampleRow {
	t.Helper()

	parsed, err := syntax.ParseLabels(stream.Labels)
	require.NoError(t, err)

	rows := make([]sampleRow, 0, len(seconds))
	for _, second := range seconds {
		rows = append(rows, sampleRow{
			Labels:       labels.FromStrings("app", parsed.Get("app")).String(),
			TimestampSec: int64(second),
			Value:        1,
			StreamHash:   labels.StableHash(parsed),
		})
	}
	return rows
}

// joinSamples returns the samples of every part, in the order of sortSamples.
func joinSamples(parts ...[]sampleRow) []sampleRow {
	joined := slices.Concat(parts...)
	sortSamples(joined)
	return joined
}
