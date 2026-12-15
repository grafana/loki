package index

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bits-and-blooms/bloom/v3"
	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/fixtures"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// failingBucket fails every upload, which is the simplest way to make a real
// index build fail.
type failingBucket struct {
	objstore.Bucket
}

func (failingBucket) Upload(_ context.Context, _ string, _ io.Reader, _ ...objstore.ObjectUploadOption) error {
	return errors.New("mock upload error")
}

func newTestSimpleIndexer(t *testing.T, bucket objstore.Bucket) (*SimpleIndexer, prometheus.Gatherer) {
	t.Helper()
	reg := prometheus.NewRegistry()
	idx, err := newTestSimpleIndexerWithMetrics(t, bucket, reg)
	require.NoError(t, err)
	return idx, reg
}

func newTestSimpleIndexerWithMetrics(t *testing.T, bucket objstore.Bucket, reg prometheus.Registerer) (*SimpleIndexer, error) {
	t.Helper()
	metrics := NewIndexerMetrics(reg)

	return NewSimpleIndexer(testCalculatorConfig, nil, log.NewNopLogger(), bucket,
		metrics, indexobj.NewBuilderMetrics(reg), NewCalculatorMetrics(reg), fakeTenantOverrides{}, rangeio.NewDefaultConfig)
}

func TestSimpleIndexer_Index(t *testing.T) {
	t.Run("should upload an index describing the data object", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		idx, _ := newTestSimpleIndexer(t, bucket)

		const objPath = "objects/test"
		res, err := idx.Index(t.Context(), createTestLogObject(t, 1), objPath)
		require.NoError(t, err)

		require.Contains(t, bucket.Objects(), res.Path)
		require.Len(t, bucket.Objects(), 1, "one index object per data object")

		// The range is what the caller records in the Table of Contents, so it
		// must describe the data object: its tenant and the span of the
		// fixture's entries.
		tr := res.TimeRange
		require.Equal(t, "tenant-0", tr.Tenant)
		require.Equal(t, time.Unix(10, 0).UTC(), tr.MinTime)
		require.Equal(t, time.Unix(25, 0).UTC(), tr.MaxTime)

		// Read the uploaded bytes back: they must decode as an index object
		// holding postings, and no streams section.
		idxObj, err := dataobj.FromBucket(t.Context(), bucket, res.Path, 0, rangeio.DefaultRangesReader())
		require.NoError(t, err)
		require.GreaterOrEqual(t, idxObj.Sections().Count(postings.CheckSection), 1)
		require.Zero(t, idxObj.Sections().Count(streams.CheckSection))

		// The index points back at the data object it was built from.
		require.Equal(t, []string{objPath}, indexedObjectPaths(t, idxObj))
	})

	t.Run("should upload the index to the index directory of the tenant of the data object", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		idx, _ := newTestSimpleIndexer(t, bucket)

		res, err := idx.Index(t.Context(), createTestLogObject(t, 1), "objects/test")
		require.NoError(t, err)

		require.Regexp(t, "^indexes/tenants/tenant-0/[0-9a-f]{2}/[0-9a-f]{54}$", res.Path)
		stored, err := bucket.Get(t.Context(), res.Path)
		require.NoError(t, err)
		defer stored.Close()
		wantPath, err := dataobj.ObjectKey(dataobj.IndexDirectory, "tenant-0", stored, dataobj.ObjectKeyPrefixSize)
		require.NoError(t, err)
		require.Equal(t, wantPath, res.Path, "the key names the content of the object")
	})

	t.Run("should record level 0 in the file metadata of the uploaded index", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		idx, _ := newTestSimpleIndexer(t, bucket)

		res, err := idx.Index(t.Context(), createTestLogObject(t, 1), "objects/test")
		require.NoError(t, err)

		idxObj, err := dataobj.FromBucket(t.Context(), bucket, res.Path, 0, rangeio.DefaultRangesReader())
		require.NoError(t, err)
		got, ok := idxObj.SizeLeveledCompaction()
		require.True(t, ok)
		require.Equal(t, dataobj.Uncompacted, got)
	})

	t.Run("should report the shard layout that a reader finds in the uploaded index", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		idx, _ := newTestSimpleIndexer(t, bucket)

		layout := streams.NewLayout(streams.MustShardLayoutFromBuckets(8), []string{"label:app"})
		lr := fixtures.NewLogsFixtureBuilder(t, fixtures.WithLayout(layout))
		lr.ForStream(`{app="foo"}`).Entry(10, `{}`, "hello")
		lr.ForStream(`{app="bar"}`).Entry(20, `{}`, "world")
		obj, closer := fixtures.DataObject(t,
			fixtures.LogsSection(t, "tenant-0", lr.Logs()),
			fixtures.StreamsSection(t, "tenant-0", lr.Streams(), fixtures.WithStreamsLayout(layout)),
		)
		t.Cleanup(func() { closer.Close() })

		res, err := idx.Index(t.Context(), obj, "objects/test")
		require.NoError(t, err)

		got, ok := res.ShardBuckets.Layout()
		require.True(t, ok)
		require.Equal(t, layout.ShardLayout(), got)

		idxObj, err := dataobj.FromBucket(t.Context(), bucket, res.Path, 0, rangeio.DefaultRangesReader())
		require.NoError(t, err)
		want, err := indexobj.TenantShardBuckets(t.Context(), idxObj, "tenant-0")
		require.NoError(t, err)
		require.Equal(t, want, res.ShardBuckets)
	})

	t.Run("should reject a data object with more than one tenant before it builds anything", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		idx, reg := newTestSimpleIndexer(t, bucket)

		res, err := idx.Index(t.Context(), createTestLogObject(t, 2), "objects/test")
		require.ErrorIs(t, err, ErrUnprocessableObject)
		require.Empty(t, res.Path)
		require.Empty(t, bucket.Objects(), "a rejected index must not be uploaded")
		require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
		# HELP loki_indexobj_appends_total Total number of appends
		# TYPE loki_indexobj_appends_total counter
		loki_indexobj_appends_total 0
		`), "loki_indexobj_appends_total"))
	})

	t.Run("should propagate an upload failure", func(t *testing.T) {
		idx, _ := newTestSimpleIndexer(t, failingBucket{objstore.NewInMemBucket()})

		res, err := idx.Index(t.Context(), createTestLogObject(t, 1), "objects/test")
		require.ErrorContains(t, err, "mock upload error")
		require.Empty(t, res.Path)
	})

	t.Run("should count an attempt against its outcome", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		idx, reg := newTestSimpleIndexer(t, bucket)

		// Both outcomes are reported from the start, so a rate over failures
		// reads as zero rather than going missing.
		require.Equal(t, uint64(0), indexAttempts(t, reg, resultOK))
		require.Equal(t, uint64(0), indexAttempts(t, reg, resultError))

		obj := createTestLogObject(t, 1)
		_, err := idx.Index(t.Context(), obj, "objects/ok")
		require.NoError(t, err)

		// Reuse the indexer with a bucket that fails, so both outcomes are
		// observed by the same histogram.
		idx.idxBucket = failingBucket{bucket}
		for range 2 {
			_, err = idx.Index(t.Context(), obj, "objects/err")
			require.Error(t, err)
		}

		require.Equal(t, uint64(1), indexAttempts(t, reg, resultOK))
		require.Equal(t, uint64(2), indexAttempts(t, reg, resultError))
	})

	t.Run("should count a cancelled attempt apart from failures", func(t *testing.T) {
		idx, reg := newTestSimpleIndexer(t, objstore.NewInMemBucket())

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := idx.Index(ctx, createTestLogObject(t, 1), "objects/test")
		require.ErrorIs(t, err, context.Canceled)

		require.Equal(t, uint64(1), indexAttempts(t, reg, resultCancelled))
		require.Equal(t, uint64(0), indexAttempts(t, reg, resultError))
		require.Equal(t, uint64(0), indexAttempts(t, reg, resultOK))
	})
}

func TestIndexerMetrics_ObserveIndex(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "success", err: nil, want: resultOK},
		{name: "failure", err: errors.New("boom"), want: resultError},
		{name: "cancelled", err: context.Canceled, want: resultCancelled},
		{name: "wrapped cancellation", err: fmt.Errorf("upload: %w", context.Canceled), want: resultCancelled},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: resultError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			metrics := NewIndexerMetrics(reg)

			metrics.observeIndex(time.Second, tc.err)

			require.Equal(t, uint64(1), indexAttempts(t, reg, tc.want))
		})
	}
}

// indexAttempts reports the number of index attempts recorded for an outcome,
// which is the sample count of that outcome's duration histogram.
func indexAttempts(t *testing.T, g prometheus.Gatherer, result string) uint64 {
	t.Helper()

	const name = "loki_dataobj_builder_index_duration_seconds"
	mfs, err := g.Gather()
	require.NoError(t, err)

	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "result" && l.GetValue() == result {
					return m.GetHistogram().GetSampleCount()
				}
			}
		}
		t.Fatalf("metric %q has no series with result=%q", name, result)
	}
	t.Fatalf("metric %q was not gathered", name)
	return 0
}

// TestSimpleIndexer_IndexConcurrently indexes several data objects at once.
// Sharing one calculator would merge their indexes into a single object, so
// each call building its own is what keeps the results independent. Run with
// -race to also cover the shared metrics.
func TestSimpleIndexer_IndexConcurrently(t *testing.T) {
	bucket := objstore.NewInMemBucket()
	idx, _ := newTestSimpleIndexer(t, bucket)

	const objects = 8

	// Build the objects up front: the fixtures are not concurrency-safe.
	objs := make([]*dataobj.Object, objects)
	for i := range objs {
		objs[i] = createTestLogObject(t, 1)
	}

	var wg sync.WaitGroup
	results := make([]Result, objects)
	errs := make([]error, objects)
	for i := range objects {
		wg.Go(func() {
			results[i], errs[i] = idx.Index(t.Context(), objs[i], fmt.Sprintf("objects/test-%d", i))
		})
	}
	wg.Wait()

	require.NoError(t, errors.Join(errs...))

	// Each data object gets its own index, pointing only at that object.
	paths := make(map[string]struct{}, objects)
	for i, res := range results {
		require.NotEmpty(t, res.Path)
		idxObj, err := dataobj.FromBucket(t.Context(), bucket, res.Path, 0, rangeio.DefaultRangesReader())
		require.NoError(t, err)
		require.Equal(t, []string{fmt.Sprintf("objects/test-%d", i)}, indexedObjectPaths(t, idxObj))
		paths[res.Path] = struct{}{}
	}
	require.Len(t, paths, objects)
	require.Len(t, bucket.Objects(), objects)
}

// TestSimpleIndexer_SharesDownstreamMetrics covers the reason the calculator
// and builder metrics are passed in: they are created per data object, so they
// report through the sets the caller registered rather than registering their
// own, which would fail on the second object.
func TestSimpleIndexer_SharesDownstreamMetrics(t *testing.T) {
	idx, reg := newTestSimpleIndexer(t, objstore.NewInMemBucket())

	obj := createTestLogObject(t, 1)
	for i := range 2 {
		_, err := idx.Index(t.Context(), obj, fmt.Sprintf("objects/test-%d", i))
		require.NoError(t, err)
	}

	require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
	# HELP loki_indexobj_flush_total Total number of flushes.
	# TYPE loki_indexobj_flush_total counter
	loki_indexobj_flush_total 2
	`), "loki_indexobj_flush_total"))

	n, err := testutil.GatherAndCount(reg, "loki_index_calculator_step_duration_seconds")
	require.NoError(t, err)
	require.Positive(t, n)
}

// TestSimpleIndexer_MultipleInstances covers the reason the metrics are created
// by the caller: several indexers must be able to report to one registry, which
// each of them registering its own metrics would prevent.
func TestSimpleIndexer_MultipleInstances(t *testing.T) {
	reg := prometheus.NewRegistry()
	bucket := objstore.NewInMemBucket()

	metrics := NewIndexerMetrics(reg)
	builderMetrics := indexobj.NewBuilderMetrics(reg)
	calculatorMetrics := NewCalculatorMetrics(reg)

	obj := createTestLogObject(t, 1)
	for i := range 2 {
		idx, err := NewSimpleIndexer(testCalculatorConfig, nil, log.NewNopLogger(), bucket,
			metrics, builderMetrics, calculatorMetrics, fakeTenantOverrides{}, rangeio.NewDefaultConfig)
		require.NoError(t, err)

		_, err = idx.Index(t.Context(), obj, fmt.Sprintf("objects/test-%d", i))
		require.NoError(t, err)
	}

	// Both indexers report through the one registered set.
	require.Equal(t, uint64(2), indexAttempts(t, reg, resultOK))
}

// TestSimpleIndexer_RejectsInvalidConfig checks the config is validated up
// front rather than on the first data object.
func TestSimpleIndexer_RejectsInvalidConfig(t *testing.T) {
	reg := prometheus.NewRegistry()
	metrics := NewIndexerMetrics(reg)

	_, err := NewSimpleIndexer(logsobj.BuilderBaseConfig{}, nil, log.NewNopLogger(),
		objstore.NewInMemBucket(), metrics, indexobj.NewBuilderMetrics(reg), NewCalculatorMetrics(reg), fakeTenantOverrides{}, rangeio.NewDefaultConfig)
	require.Error(t, err)
}

// indexedObjectPaths returns the distinct data object paths the stats sections point at.
func indexedObjectPaths(t *testing.T, obj *dataobj.Object) []string {
	t.Helper()

	seen := make(map[string]struct{})
	for _, row := range readAllStats(t, obj) {
		seen[row.ObjectPath] = struct{}{}
	}

	paths := make([]string, 0, len(seen))
	for path := range seen {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

// fakeTenantOverrides is a [TenantOverrides] that gives each tenant its own
// bloom deny list. A tenant that is not in the map has an empty list.
type fakeTenantOverrides map[string][]string

func (o fakeTenantOverrides) DataObjBloomDenyList(tenant string) []string { return o[tenant] }

func TestSimpleIndexer_BloomDenyList(t *testing.T) {
	overrides := fakeTenantOverrides{"tenant-a": {"observed_timestamp"}}

	for _, tc := range []struct {
		tenant      string
		wantPassAll bool
	}{
		{tenant: "tenant-a", wantPassAll: true},
		{tenant: "tenant-b", wantPassAll: false},
	} {
		t.Run("indexes the data object of "+tc.tenant, func(t *testing.T) {
			bucket := objstore.NewInMemBucket()
			reg := prometheus.NewRegistry()
			idx, err := NewSimpleIndexer(testCalculatorConfig, nil, log.NewNopLogger(), bucket,
				NewIndexerMetrics(reg), indexobj.NewBuilderMetrics(reg), NewCalculatorMetrics(reg), overrides, rangeio.NewDefaultConfig)
			require.NoError(t, err)

			// Every line has a real value in both columns.
			lr := fixtures.NewLogsFixtureBuilder(t)
			lr.ForStream(`{app="foo"}`).Entry(10, `{observed_timestamp="1", trace_id="1"}`, "hello")
			obj, closer := fixtures.DataObject(t,
				fixtures.LogsSection(t, tc.tenant, lr.Logs()),
				fixtures.StreamsSection(t, tc.tenant, lr.Streams()),
			)
			t.Cleanup(func() { closer.Close() })

			res, err := idx.Index(t.Context(), obj, "objects/test")
			require.NoError(t, err)

			idxObj, err := dataobj.FromBucket(t.Context(), bucket, res.Path, 0, rangeio.DefaultRangesReader())
			require.NoError(t, err)

			matches := func(row postings.Row, value string) bool {
				var filter bloom.BloomFilter
				require.NoError(t, filter.UnmarshalBinary(row.BloomFilter))
				return filter.Test([]byte(value))
			}
			seen := map[string]bool{}
			for _, sec := range idxObj.Sections().Filter(postings.CheckSection) {
				section, err := postings.Open(t.Context(), sec, postings.SectionRef{})
				require.NoError(t, err)
				r := postings.NewReader(postings.ReaderOptions{ProjectedColumns: section.Columns()})
				require.NoError(t, r.Open(t.Context()))
				t.Cleanup(func() { _ = r.Close() })
				rows := postings.NewRowReader(t.Context(), r)
				for rows.Next() {
					row := rows.At()
					if row.Kind != postings.KindBloom {
						continue
					}
					seen[row.ColumnName] = true
					require.True(t, matches(row, "1"), "column %s must match its own value", row.ColumnName)
					switch row.ColumnName {
					case "observed_timestamp":
						require.Equal(t, tc.wantPassAll, matches(row, "2"))
					case "trace_id":
						require.False(t, matches(row, "2"))
					}
				}
				require.NoError(t, rows.Err())
			}
			require.Equal(t, map[string]bool{"observed_timestamp": true, "trace_id": true}, seen)
		})
	}
}
