package metastore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	dskitmetrics "github.com/grafana/dskit/metrics"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"github.com/thanos-io/objstore/providers/filesystem"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/bucketstat"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/dataobj/uploader"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
	"github.com/grafana/loki/v3/pkg/xcap"
	"github.com/grafana/loki/v3/pkg/xcap/xcaptest"
)

const (
	tenantID = "test-tenant"
)

var (
	// now is fixed so that test data around it, such as ToC entries for now±1m,
	// stays inside one ToC window.
	now = time.Date(2025, 1, 1, 15, 0, 0, 0, time.UTC)

	// our streams won't use any log lines, therefore leave them out of the Entry structs
	testStreams = []logproto.Stream{
		{
			Labels:  `{app="foo", env="prod"}`,
			Entries: []logproto.Entry{{Timestamp: now.Add(-2 * time.Hour)}},
		},
		{
			Labels:  `{app="foo", env="dev"}`,
			Entries: []logproto.Entry{{Timestamp: now}},
		},
		{
			Labels:  `{app="bar", env="prod"}`,
			Entries: []logproto.Entry{{Timestamp: now.Add(5 * time.Second)}},
		},
		{
			Labels:  `{app="bar", env="dev"}`,
			Entries: []logproto.Entry{{Timestamp: now.Add(8 * time.Minute)}},
		},
		{
			Labels:  `{app="baz", env="prod", team="a"}`,
			Entries: []logproto.Entry{{Timestamp: now.Add(12 * time.Minute)}},
		},
		{
			Labels:  `{app="foo", env="prod"}`,
			Entries: []logproto.Entry{{Timestamp: now.Add(-12 * time.Hour)}},
		},
		{
			Labels:  `{app="foo", env="prod"}`,
			Entries: []logproto.Entry{{Timestamp: now.Add(12 * time.Hour)}},
		},
	}
)

// Similar to store_test.go -- we need a populated dataobj/builder/metastore to test labels and values
type testDataBuilder struct {
	t      testing.TB
	bucket objstore.Bucket

	builders map[string]*logsobj.Builder
	meta     *TableOfContentsWriter
	uploader *uploader.Uploader
}

// addStreamAndFlush flushes stream into its own object, records it in the
// tenant's ToCs and returns the object's path.
func (b *testDataBuilder) addStreamAndFlush(tenant string, stream logproto.Stream) string {
	builder := b.builderFor(tenant)
	err := builder.Append(stream, now)
	require.NoError(b.t, err)

	timeRanges := []dataobj.TimeRange{builder.TimeRange()}
	obj, closer, err := builder.FlushAndSort(b.t.Context())
	require.NoError(b.t, err)
	defer closer.Close()

	path, err := b.uploader.Upload(b.t.Context(), obj)
	require.NoError(b.t, err)

	require.NoError(b.t, writeTimeRanges(context.Background(), b.meta, path, timeRanges))
	return path
}

// getRecordingBucket records the names of every object read through Get, and counts the reads
// through GetRange.
type getRecordingBucket struct {
	objstore.Bucket

	mtx   sync.Mutex
	names []string

	rangeReads atomic.Int64
}

func (b *getRecordingBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	b.mtx.Lock()
	b.names = append(b.names, name)
	b.mtx.Unlock()
	return b.Bucket.Get(ctx, name)
}

func (b *getRecordingBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	b.rangeReads.Inc()
	return b.Bucket.GetRange(ctx, name, off, length)
}

func (b *getRecordingBucket) tocReads() []string {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	var out []string
	// The metastore adds the index prefix before a read reaches this bucket.
	for _, name := range b.names {
		if strings.HasPrefix(name, IndexStoragePrefix+"/"+TocPrefix) {
			out = append(out, name)
		}
	}
	return out
}

func TestObjectMetastore_ReadsOnlyQueriedTenantToCs(t *testing.T) {
	const (
		tenantA = "tenant-a"
		tenantB = "tenant-b"
	)

	builder := newTestDataBuilder(t)
	var pathsA, pathsB []string
	for _, stream := range testStreams {
		pathsA = append(pathsA, builder.addStreamAndFlush(tenantA, stream))
		pathsB = append(pathsB, builder.addStreamAndFlush(tenantB, logproto.Stream{
			Labels:  `{app="only-in-b"}`,
			Entries: stream.Entries,
		}))
	}

	var (
		start = now.Add(-24 * time.Hour)
		end   = now.Add(24 * time.Hour)
	)

	// Tenant B's objects are reachable through its own ToCs, so tenant A not
	// seeing them below is down to ToC isolation rather than missing data.
	gotB, err := newTestObjectMetastore(builder.bucket).DataObjects(user.InjectOrgID(context.Background(), tenantB), start, end)
	require.NoError(t, err)
	require.ElementsMatch(t, pathsB, gotB)

	for _, tc := range []struct {
		name  string
		query func(ctx context.Context, t *testing.T, mstore *ObjectMetastore)
	}{
		{
			name: "GetIndexes",
			query: func(ctx context.Context, t *testing.T, mstore *ObjectMetastore) {
				resp, err := mstore.GetIndexes(ctx, GetIndexesRequest{Start: start, End: end})
				require.NoError(t, err)
				require.NotEmpty(t, resp.TableOfContentsPaths)
				for _, path := range resp.TableOfContentsPaths {
					require.True(t, strings.HasSuffix(path, "/"+tenantA+"/toc.toc"), "unexpected ToC path %s", path)
				}
				var got []string
				for _, idx := range resp.Indexes {
					got = append(got, idx.Path)
				}
				require.ElementsMatch(t, pathsA, got)
			},
		},
		{
			name: "DataObjects",
			query: func(ctx context.Context, t *testing.T, mstore *ObjectMetastore) {
				got, err := mstore.DataObjects(ctx, start, end)
				require.NoError(t, err)
				require.ElementsMatch(t, pathsA, got)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := &getRecordingBucket{Bucket: builder.bucket}
			mstore := newTestObjectMetastore(bucket)
			ctx := user.InjectOrgID(context.Background(), tenantA)

			tc.query(ctx, t, mstore)

			tocReads := bucket.tocReads()
			require.NotEmpty(t, tocReads)
			for _, name := range tocReads {
				require.True(t, strings.HasSuffix(name, "/"+tenantA+"/toc.toc"), "read ToC %s of another tenant", name)
			}
		})
	}
}

func TestObjectMetastore_Sections_StreamMatchers(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), tenantID)

	builder, err := indexobj.NewBuilder(tenantID, logsobj.BuilderBaseConfig{
		TargetPageSize:    1024 * 1024,
		TargetObjectSize:  10 * 1024 * 1024,
		TargetSectionSize: 128,
	}, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)

	require.NoError(t, err)

	for i, ts := range testStreams {
		lbls, err := syntax.ParseLabels(ts.Labels)
		require.NoError(t, err)

		observeLabelPostings(builder, "test-path", 1, int64(i), lbls, ts.Entries[0].Timestamp, int64(len(ts.Entries[0].Line)))
	}

	// Build and store the object
	timeRanges := []dataobj.TimeRange{builder.TimeRange()}

	obj, closer, err := builder.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	bucket := objstore.NewInMemBucket()
	indexBucket := NewIndexBucket(bucket)

	uploader := uploader.New(uploader.Config{SHAPrefixSize: 2}, indexBucket, log.NewNopLogger())
	require.NoError(t, uploader.RegisterMetrics(prometheus.NewPedanticRegistry()))

	path, err := uploader.Upload(context.Background(), obj)
	require.NoError(t, err)

	metastoreTocWriter := NewTableOfContentsWriter(indexBucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	err = writeTimeRanges(context.Background(), metastoreTocWriter, path, timeRanges)
	require.NoError(t, err)

	mstore := newTestObjectMetastore(bucket)

	tests := []struct {
		name       string
		matchers   []*labels.Matcher
		predicates []*labels.Matcher
		start, end time.Time
		wantCount  int
	}{
		{
			name: "single matcher returns matching sections",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
			},
			predicates: nil,
			start:      now.Add(-time.Hour),
			end:        now.Add(time.Hour),
			wantCount:  1,
		},
		{
			name: "non-existent matcher",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "doesnotexist"),
			},
			predicates: nil,
			start:      now.Add(-time.Hour),
			end:        now.Add(time.Hour),
			wantCount:  0,
		},
		{
			name: "matching selector with unsupported predicate type",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
			},
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchRegexp, "bar", "something"),
			},
			start:     now.Add(-time.Hour),
			end:       now.Add(time.Hour),
			wantCount: 1,
		},
		{
			name: "stream matcher with not matching predicate returns no matching sections",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
			},
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "bar", "something"),
			},
			start:     now.Add(-time.Hour),
			end:       now.Add(time.Hour),
			wantCount: 0,
		},
		{
			name: "matcher returns no matching sections if time range ends before the section in its ToC window",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
			},
			predicates: nil,
			start:      now.Add(-12 * time.Hour).Truncate(MetastoreWindowSize),
			end:        now.Add(-12*time.Hour - time.Nanosecond),
			wantCount:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, capture := xcap.NewCapture(ctx, nil)

			sectionsResp, err := mstore.Sections(ctx, SectionsRequest{Start: tt.start, End: tt.end, Matchers: tt.matchers, Predicates: tt.predicates})
			require.NoError(t, err)
			require.Len(t, sectionsResp.Sections, tt.wantCount)

			require.Positive(t, xcap.ValueFromRegion[int64](capture, RegionSections, StatMetastoreSectionsDuration))
			require.Positive(t, xcap.Value[int64](capture, bucketstat.StatObjectRequestsGet))
			require.Positive(t, xcap.Value[int64](capture, bucketstat.StatObjectBytesDownloaded))

			var getIndexesDuration dto.Metric
			require.NoError(t, mstore.metrics.getIndexesTotalDuration.WithLabelValues(resultSuccess).(prometheus.Histogram).Write(&getIndexesDuration))
			require.Positive(t, getIndexesDuration.GetHistogram().GetSampleCount())
		})
	}
}

func TestObjectMetastore_Sections_PredicateMatchers(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), tenantID)

	builder, err := indexobj.NewBuilder(tenantID, logsobj.BuilderBaseConfig{
		TargetPageSize:    1024 * 1024,
		TargetObjectSize:  10 * 1024 * 1024,
		TargetSectionSize: 128,
	}, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)

	require.NoError(t, err)

	observeLabelPostings(builder, "test-path", 0, 1, labels.FromStrings("app", "foo"), now.Add(-3*time.Hour), 5)
	observeLabelPostings(builder, "test-path", 0, 1, labels.FromStrings("app", "foo"), now.Add(-2*time.Hour), 0)

	observeBloomPostings(t, builder, "test-path", 0, 1, now.Add(-3*time.Hour), "traceID", "abcd", "1234")
	observeBloomPostings(t, builder, "test-path", 0, 1, now.Add(-3*time.Hour), "spanID", "wxyz")

	// Build and store the object
	timeRanges := []dataobj.TimeRange{builder.TimeRange()}

	obj, closer, err := builder.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	bucket := objstore.NewInMemBucket()
	indexBucket := NewIndexBucket(bucket)

	uploader := uploader.New(uploader.Config{SHAPrefixSize: 2}, indexBucket, log.NewNopLogger())
	require.NoError(t, uploader.RegisterMetrics(prometheus.NewPedanticRegistry()))

	path, err := uploader.Upload(context.Background(), obj)
	require.NoError(t, err)

	metastoreTocWriter := NewTableOfContentsWriter(indexBucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	err = writeTimeRanges(context.Background(), metastoreTocWriter, path, timeRanges)
	require.NoError(t, err)

	mstore := newTestObjectMetastore(bucket)

	tests := []struct {
		name       string
		predicates []*labels.Matcher
		wantCount  int
	}{
		{
			name:       "no predicates returns all sections",
			predicates: nil,
			wantCount:  1,
		},
		{
			name: "single predicate returns matching sections",
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "traceID", "abcd"),
			},
			wantCount: 1,
		},
		{
			name: "multiple valid predicates returns matching sections",
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "traceID", "abcd"),
				labels.MustNewMatcher(labels.MatchEqual, "spanID", "wxyz"),
			},
			wantCount: 1,
		},
		{
			name: "missing predicates returns no sections",
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "traceID", "cdef"),
			},
			wantCount: 0,
		},
		{
			name: "partial missing predicates returns no sections",
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "traceID", "abcd"),
				labels.MustNewMatcher(labels.MatchEqual, "spanID", "cdef"),
			},
			wantCount: 0,
		},
		{
			name: "multiple missing predicates returns no sections",
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "traceID", "5678"),
				labels.MustNewMatcher(labels.MatchEqual, "spanID", "cdef"),
			},
			wantCount: 0,
		},
	}

	matchers := []*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sectionsResp, err := mstore.Sections(ctx, SectionsRequest{Start: now.Add(-3 * time.Hour), End: now.Add(time.Hour), Matchers: matchers, Predicates: tt.predicates})
			require.NoError(t, err)
			require.Len(t, sectionsResp.Sections, tt.wantCount)
		})
	}
}

func TestObjectMetastore_Sections_ShardBucketRange(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)

	observation := func(objectPath string, streamID int64, bucket uint32) postings.LabelObservation {
		return postings.LabelObservation{
			ObjectPath: objectPath, SectionIndex: 0, ColumnName: "app", LabelValue: "foo",
			StreamID: streamID, Time: postings.At(now), ShardBucket: bucket,
		}
	}

	bucketClient := objstore.NewInMemBucket()
	t.Cleanup(func() { require.NoError(t, bucketClient.Close()) })

	// The two index objects cover disjoint bands of buckets, so a range selects one.
	lowIndex := createIndexObject(ctx, t, bucketClient, []postings.LabelObservation{observation("obj-low", 1, 0), observation("obj-low", 2, 3)})
	highIndex := createIndexObject(ctx, t, bucketClient, []postings.LabelObservation{observation("obj-high", 1, 20), observation("obj-high", 2, 31)})

	m := newTestObjectMetastore(bucketClient)

	requestWithBucketRange := func(bucketRange *postings.ShardBucketRange) SectionsRequest {
		return SectionsRequest{
			Start:           now.Add(-time.Hour),
			End:             now.Add(time.Hour),
			Matchers:        []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
			StreamHashRange: hashRangeOfBuckets(streams.DefaultShardLayout(), bucketRange),
		}
	}

	requestWithBucketRangeAndReturnStreamsByObject := func(t *testing.T, bucketRange *postings.ShardBucketRange) map[string][]int64 {
		t.Helper()

		resp, err := m.Sections(ctx, requestWithBucketRange(bucketRange))
		require.NoError(t, err)

		out := map[string][]int64{}
		for _, section := range resp.Sections {
			ids := slices.Clone(section.StreamIDs)
			slices.Sort(ids)
			out[section.ObjectPath] = ids
		}
		return out
	}

	t.Run("no range resolves the sections of every index object", func(t *testing.T) {
		require.Equal(t, map[string][]int64{"obj-low": {1, 2}, "obj-high": {1, 2}}, requestWithBucketRangeAndReturnStreamsByObject(t, nil))
	})

	t.Run("a range resolves only the sections whose buckets overlap it, with every stream of their rows", func(t *testing.T) {
		require.Equal(t, map[string][]int64{"obj-low": {1, 2}}, requestWithBucketRangeAndReturnStreamsByObject(t, &postings.ShardBucketRange{From: 0, To: 3}))
		require.Equal(t, map[string][]int64{"obj-high": {1, 2}}, requestWithBucketRangeAndReturnStreamsByObject(t, &postings.ShardBucketRange{From: 31, To: 31}))
	})

	t.Run("a range between the buckets of every section resolves no section", func(t *testing.T) {
		require.Empty(t, requestWithBucketRangeAndReturnStreamsByObject(t, &postings.ShardBucketRange{From: 4, To: 19}))
	})

	t.Run("a range that resolves no section leaves the resolved-sections ratio sum finite", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		recording := NewObjectMetastore(bucketClient, Config{}, log.NewNopLogger(), reg)

		resp, err := recording.Sections(ctx, requestWithBucketRange(&postings.ShardBucketRange{From: 4, To: 19}))
		require.NoError(t, err)
		require.Empty(t, resp.Sections)

		families, err := dskitmetrics.NewMetricFamilyMapFromGatherer(reg)
		require.NoError(t, err)
		ratio, err := dskitmetrics.FindHistogramWithNameAndLabels(families, "loki_metastore_resolved_sections_ratio")
		require.NoError(t, err)
		require.False(t, math.IsNaN(ratio.GetSampleSum()), "the ratio of no section to no resolved section is not a number")
	})

	t.Run("a section that two postings index objects list with the same streams resolves once", func(t *testing.T) {
		bucketClient := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, bucketClient.Close()) })

		shared := []postings.LabelObservation{observation("test-path", 1, 0), observation("test-path", 2, 3)}
		createIndexObject(ctx, t, bucketClient, shared)
		createIndexObject(ctx, t, bucketClient, append(slices.Clone(shared), observation("other-path", 1, 0)))

		resp, err := newTestObjectMetastore(bucketClient).Sections(ctx, requestWithBucketRange(&postings.ShardBucketRange{From: 0, To: 3}))
		require.NoError(t, err)

		var paths []string
		for _, section := range resp.Sections {
			paths = append(paths, section.ObjectPath)
		}
		require.ElementsMatch(t, []string{"test-path", "other-path"}, paths)
	})

	t.Run("two index objects that list disjoint streams for a section still fail under a range", func(t *testing.T) {
		bucketClient := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, bucketClient.Close()) })

		createIndexObject(ctx, t, bucketClient, []postings.LabelObservation{observation("test-path", 1, 0)})
		createIndexObject(ctx, t, bucketClient, []postings.LabelObservation{observation("test-path", 2, 0)})

		_, err := newTestObjectMetastore(bucketClient).Sections(ctx, requestWithBucketRange(&postings.ShardBucketRange{From: 0, To: 0}))
		require.ErrorIs(t, err, errDifferentSectionStreams)
	})

	t.Run("a range that starts after it ends fails and names an index object", func(t *testing.T) {
		_, err := m.Sections(ctx, requestWithBucketRange(&postings.ShardBucketRange{From: 5, To: 1}))
		require.ErrorContains(t, err, "invalid shard bucket range [5, 1]")
		require.Regexp(t, regexp.QuoteMeta(lowIndex)+"|"+regexp.QuoteMeta(highIndex), err.Error())
	})
}

func TestObjectMetastore_Sections_StreamHashRange(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)

	observation := func(objectPath string, bucket uint32) postings.LabelObservation {
		return postings.LabelObservation{
			ObjectPath: objectPath, SectionIndex: 0, ColumnName: "app", LabelValue: "foo",
			StreamID: 1, Time: postings.At(now), ShardBucket: bucket,
		}
	}

	// The two index objects have layouts of 8 and 64 buckets. In both, one section lies in the
	// upper half of the hashes and one in the lower half. Buckets 5 and 40 are in the upper half.
	bucketClient := objstore.NewInMemBucket()
	t.Cleanup(func() { require.NoError(t, bucketClient.Close()) })
	createIndexObject(ctx, t, bucketClient, []postings.LabelObservation{
		observation("obj-8-lower", 1), observation("obj-8-upper", 5),
	}, streams.NewLayout(streams.MustShardLayoutFromBuckets(8), nil))
	createIndexObject(ctx, t, bucketClient, []postings.LabelObservation{
		observation("obj-64-lower", 20), observation("obj-64-upper", 40),
	}, streams.NewLayout(streams.MustShardLayoutFromBuckets(64), nil))
	m := newTestObjectMetastore(bucketClient)

	resolvedObjects := func(t *testing.T, hashRange *streams.HashRange) []string {
		t.Helper()

		resp, err := m.Sections(ctx, SectionsRequest{
			Start:           now.Add(-time.Hour),
			End:             now.Add(time.Hour),
			Matchers:        []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
			StreamHashRange: hashRange,
		})
		require.NoError(t, err)
		return objectPathsOf(resp.Sections)
	}

	t.Run("prunes each index object with the shard layout that it records", func(t *testing.T) {
		upperHalf := &streams.HashRange{From: 1 << 63, To: math.MaxUint64}
		require.ElementsMatch(t, []string{"obj-8-upper", "obj-64-upper"}, resolvedObjects(t, upperHalf))
	})

	t.Run("resolves every section when the range covers every bucket of each layout", func(t *testing.T) {
		everything := &streams.HashRange{From: 0, To: math.MaxUint64}
		require.ElementsMatch(t, []string{"obj-8-lower", "obj-8-upper", "obj-64-lower", "obj-64-upper"}, resolvedObjects(t, everything))
	})

	t.Run("resolves every section when the request has no range", func(t *testing.T) {
		require.ElementsMatch(t, []string{"obj-8-lower", "obj-8-upper", "obj-64-lower", "obj-64-upper"}, resolvedObjects(t, nil))
	})
}

// indexedLine is one log line an index object records for a section of a log object.
type indexedLine struct {
	objectPath string
	section    int64
	streamID   int64
	labels     string
	timestamp  time.Time
}

// addIndexObject builds an index object holding lines, uploads it under the index prefix of
// bucket, adds it to the ToC and returns its path. The key of an uploaded object comes from its
// content, so two index objects need different lines to get different keys.
func addIndexObject(t *testing.T, bucket objstore.Bucket, lines []indexedLine) string {
	t.Helper()

	builder, err := indexobj.NewBuilder(tenantID, logsobj.BuilderBaseConfig{
		TargetPageSize:    1024 * 1024,
		TargetObjectSize:  10 * 1024 * 1024,
		TargetSectionSize: 128,
	}, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)

	require.NoError(t, err)

	for _, line := range lines {
		lbls, err := syntax.ParseLabels(line.labels)
		require.NoError(t, err)

		observeLabelPostings(builder, line.objectPath, line.section, line.streamID, lbls, line.timestamp, 1)
	}

	timeRanges := []dataobj.TimeRange{builder.TimeRange()}
	obj, closer, err := builder.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	indexBucket := NewIndexBucket(bucket)
	up := uploader.New(uploader.Config{SHAPrefixSize: 2}, indexBucket, log.NewNopLogger())
	require.NoError(t, up.RegisterMetrics(prometheus.NewPedanticRegistry()))
	path, err := up.Upload(t.Context(), obj)
	require.NoError(t, err)

	toc := NewTableOfContentsWriter(indexBucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	require.NoError(t, writeTimeRanges(t.Context(), toc, path, timeRanges))
	return path
}

func TestObjectMetastore_Sections_DuplicateSections(t *testing.T) {
	// addPostingsIndexObject builds an index object with only a postings section, uploads it under
	// the index prefix of bucket, adds it to the ToC and returns its path. The metastore reads it in
	// the postings flow, which reports no row count or size.
	addPostingsIndexObject := func(t *testing.T, bucket objstore.Bucket, observations []postings.LabelObservation) string {
		t.Helper()

		obj, closer := buildIndexObject(t, tenantID, observations)
		t.Cleanup(closer)

		indexBucket := NewIndexBucket(bucket)
		up := uploader.New(uploader.Config{SHAPrefixSize: 2}, indexBucket, log.NewNopLogger())
		require.NoError(t, up.RegisterMetrics(prometheus.NewPedanticRegistry()))
		path, err := up.Upload(context.Background(), obj)
		require.NoError(t, err)

		toc := NewTableOfContentsWriter(indexBucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
		require.NoError(t, toc.WriteEntry(context.Background(), tenantID, TableOfContentsEntry{
			Path:      path,
			StartTime: now.Add(-time.Minute),
			EndTime:   now.Add(time.Minute),
		}))
		return path
	}

	ctx := user.InjectOrgID(context.Background(), tenantID)
	request := SectionsRequest{
		Start:    now.Add(-time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}

	sectionOfTestObject := []indexedLine{
		{objectPath: "test-path", section: 1, streamID: 1, labels: `{app="foo", env="prod"}`, timestamp: now},
		{objectPath: "test-path", section: 1, streamID: 1, labels: `{app="foo", env="prod"}`, timestamp: now.Add(time.Second)},
		{objectPath: "test-path", section: 1, streamID: 2, labels: `{app="foo", env="dev"}`, timestamp: now},
	}
	sectionOfOtherObject := []indexedLine{
		{objectPath: "other-path", section: 1, streamID: 1, labels: `{app="foo", env="prod"}`, timestamp: now},
	}

	observe := func(objectPath string, streamID int64) postings.LabelObservation {
		return postings.LabelObservation{ObjectPath: objectPath, SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: streamID, Time: postings.At(now)}
	}

	requireDuplicateSections := func(t *testing.T, reg *prometheus.Registry, wantIdentical, wantDiverged int) {
		t.Helper()

		require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(fmt.Sprintf(`
		# HELP loki_metastore_duplicate_sections_total Total number of duplicate sections found when more than one index object describes the same section. A section in N index objects counts N-1 with diverged=false. The copies of a diverged section disagree on the streams, the row count or the size. That fails the section lookup at the first one, so diverged=true counts at most one for each lookup
		# TYPE loki_metastore_duplicate_sections_total counter
		loki_metastore_duplicate_sections_total{diverged="false"} %d
		loki_metastore_duplicate_sections_total{diverged="true"} %d
		`, wantIdentical, wantDiverged)), "loki_metastore_duplicate_sections_total"))
	}

	t.Run("returns the duplicate section once when two index objects list the same streams", func(t *testing.T) {
		single := objstore.NewInMemBucket()
		addIndexObject(t, single, sectionOfTestObject)
		singleMetastore, singleReg, _ := newTestMetastore(single)
		want, err := singleMetastore.Sections(ctx, request)
		require.NoError(t, err)
		require.Len(t, want.Sections, 1)
		requireDuplicateSections(t, singleReg, 0, 0)

		duplicated := objstore.NewInMemBucket()
		firstIndex := addIndexObject(t, duplicated, sectionOfTestObject)
		secondIndex := addIndexObject(t, duplicated, append(append([]indexedLine{}, sectionOfTestObject...), sectionOfOtherObject...))
		duplicatedMetastore, duplicatedReg, logs := newTestMetastore(duplicated)
		got, err := duplicatedMetastore.Sections(ctx, request)
		require.NoError(t, err)

		byKey := map[SectionKey]*DataobjSectionDescriptor{}
		for _, section := range got.Sections {
			byKey[section.SectionKey] = section
		}
		require.Len(t, got.Sections, len(byKey), "a section was returned twice")

		duplicatedSection := byKey[want.Sections[0].SectionKey]
		require.NotNil(t, duplicatedSection)
		require.ElementsMatch(t, want.Sections[0].StreamIDs, duplicatedSection.StreamIDs)
		requireDuplicateSections(t, duplicatedReg, 1, 0)
		require.Contains(t, logs.String(), "level=info")
		require.Contains(t, logs.String(), firstIndex)
		require.Contains(t, logs.String(), secondIndex)
	})

	t.Run("keeps the sections of different objects", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		addIndexObject(t, bucket, sectionOfTestObject)
		addIndexObject(t, bucket, sectionOfOtherObject)
		mstore, reg, _ := newTestMetastore(bucket)

		got, err := mstore.Sections(ctx, request)
		require.NoError(t, err)

		var paths []string
		for _, section := range got.Sections {
			paths = append(paths, section.ObjectPath)
		}
		require.ElementsMatch(t, []string{"test-path", "other-path"}, paths)
		requireDuplicateSections(t, reg, 0, 0)
	})

	t.Run("adds one to the duplicate sections metric per extra index object describing a section", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		addIndexObject(t, bucket, sectionOfTestObject)
		addIndexObject(t, bucket, append(append([]indexedLine{}, sectionOfTestObject...), sectionOfOtherObject...))
		addIndexObject(t, bucket, append(append([]indexedLine{}, sectionOfTestObject...), indexedLine{
			objectPath: "third-path", section: 1, streamID: 1, labels: `{app="foo", env="prod"}`, timestamp: now,
		}))
		mstore, reg, _ := newTestMetastore(bucket)

		_, err := mstore.Sections(ctx, request)
		require.NoError(t, err)

		requireDuplicateSections(t, reg, 2, 0)
	})

	t.Run("returns the duplicate section once when two postings index objects list the same streams", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		addPostingsIndexObject(t, bucket, []postings.LabelObservation{observe("src-obj", 1), observe("src-obj", 2)})
		addPostingsIndexObject(t, bucket, []postings.LabelObservation{observe("src-obj", 1), observe("src-obj", 2), observe("other-obj", 1)})
		mstore, reg, _ := newTestMetastore(bucket)

		got, err := mstore.Sections(ctx, request)
		require.NoError(t, err)

		streamsByObject := map[string][]int64{}
		for _, section := range got.Sections {
			require.NotContains(t, streamsByObject, section.ObjectPath, "a section was returned twice")
			streamsByObject[section.ObjectPath] = section.StreamIDs
		}
		require.ElementsMatch(t, []int64{1, 2}, streamsByObject["src-obj"])
		require.Contains(t, streamsByObject, "other-obj")
		requireDuplicateSections(t, reg, 1, 0)
	})

	t.Run("fails the lookup when two postings index objects list different streams of a section", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		firstIndex := addPostingsIndexObject(t, bucket, []postings.LabelObservation{observe("src-obj", 1), observe("src-obj", 2)})
		secondIndex := addPostingsIndexObject(t, bucket, []postings.LabelObservation{observe("src-obj", 1), observe("src-obj", 2), observe("src-obj", 3)})
		mstore, reg, logs := newTestMetastore(bucket)

		_, err := mstore.Sections(ctx, request)

		require.ErrorIs(t, err, errDifferentSectionStreams)
		require.Contains(t, logs.String(), "level=error")
		require.Contains(t, logs.String(), "object=src-obj")
		require.Contains(t, logs.String(), "section=0")
		require.Contains(t, logs.String(), firstIndex)
		require.Contains(t, logs.String(), secondIndex)
		requireDuplicateSections(t, reg, 0, 1)
	})
}

func TestObjectMetastore_Sections(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	request := SectionsRequest{
		Start:    now.Add(-time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}

	t.Run("returns no section with the error when the sequence fails after a batch", func(t *testing.T) {
		stream1 := postings.LabelObservation{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)}
		stream2 := postings.LabelObservation{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 2, Time: postings.At(now)}
		stream3 := postings.LabelObservation{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 3, Time: postings.At(now)}
		bucket := objstore.NewInMemBucket()
		createIndexObject(ctx, t, bucket, []postings.LabelObservation{stream1, stream2})
		createIndexObject(ctx, t, bucket, []postings.LabelObservation{stream1, stream2, stream3})
		m, _, _ := newTestMetastore(bucket)

		resp, err := m.Sections(ctx, request)

		require.ErrorIs(t, err, errDifferentSectionStreams)
		require.Empty(t, resp.Sections)
	})

	t.Run("returns no section with the error and reads nothing when the request has no matcher", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		addIndexObject(t, inMem, sectionOf("object-a"))
		bucket := &getRecordingBucket{Bucket: inMem}
		m, _, _ := newTestMetastore(bucket)
		noMatcher := request
		noMatcher.Matchers = nil

		resp, err := m.Sections(ctx, noMatcher)

		require.ErrorIs(t, err, errNoMatchers)
		require.Empty(t, resp.Sections)
		require.Empty(t, bucket.names)
	})
}

func TestObjectMetastore_MetadataCache(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	request := SectionsRequest{
		Start:    now.Add(-time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}

	t.Run("resolves a cached index object without reading it from object storage", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		addIndexObject(t, inMem, sectionOf("object-a"))
		bucket := &getRecordingBucket{Bucket: inMem}
		m, _ := newTestMetastoreWithCache(bucket)

		cold, err := m.Sections(ctx, request)
		require.NoError(t, err)
		require.NotEmpty(t, cold.Sections)
		require.Positive(t, bucket.rangeReads.Load())

		bucket.rangeReads.Store(0)
		warm, err := m.Sections(ctx, request)
		require.NoError(t, err)
		require.Zero(t, bucket.rangeReads.Load())
		require.Equal(t, cold.Sections, warm.Sections)
	})

	t.Run("reads the ToC from object storage on every resolution and never caches it", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		addIndexObject(t, inMem, sectionOf("object-a"))
		bucket := &getRecordingBucket{Bucket: inMem}
		m, memoryCache := newTestMetastoreWithCache(bucket)

		_, err := m.Sections(ctx, request)
		require.NoError(t, err)
		tocReadsPerResolution := len(bucket.tocReads())
		require.Positive(t, tocReadsPerResolution)

		_, err = m.Sections(ctx, request)
		require.NoError(t, err)

		require.Len(t, bucket.tocReads(), 2*tocReadsPerResolution)
		require.NotEmpty(t, memoryCache.GetInternal(), "the index object is cached, so the check below is not vacuous")
		for key := range memoryCache.GetInternal() {
			require.NotContains(t, key, TocPrefix)
		}
	})
}

func TestWithRangesReader(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	request := SectionsRequest{
		Start:    now.Add(-time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}
	requestWithPredicate := request
	requestWithPredicate.Predicates = []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "env", "prod")}
	cacheConfig := Config{SectionsResolverCache: SectionsResolverCacheConfig{Enabled: true, MaxMemoryBytes: 1 << 30, ResolveTimeout: time.Minute}}

	tests := []struct {
		name   string
		config Config
		read   func(t *testing.T, m *ObjectMetastore, bucket objstore.Bucket)
	}{
		{
			name: "reads the index objects through the buffer pool when it resolves sections",
			read: func(t *testing.T, m *ObjectMetastore, _ objstore.Bucket) {
				_, err := m.Sections(ctx, request)
				require.NoError(t, err)
			},
		},
		{
			name: "reads the index objects through the buffer pool when it resolves the sections of an index run",
			read: func(t *testing.T, m *ObjectMetastore, bucket objstore.Bucket) {
				run := prunedRunOf(ctx, t, newTestObjectMetastore(bucket), request)
				_, err := m.SectionsFromIndexRun(ctx, requestWithPredicate, run)
				require.NoError(t, err)
			},
		},
		{
			name:   "reads the index objects through the buffer pool when the sections resolver cache loads the sections of an index run",
			config: cacheConfig,
			read: func(t *testing.T, m *ObjectMetastore, bucket objstore.Bucket) {
				run := prunedRunOf(ctx, t, newTestObjectMetastore(bucket), request)
				_, err := m.SectionsFromIndexRun(ctx, requestWithPredicate, run)
				require.NoError(t, err)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bucket := objstore.NewInMemBucket()
			addIndexObject(t, bucket, sectionOf("object-a"))
			pool, err := rangeio.NewBufferPool(rangeio.DefaultBufferPoolSize)
			require.NoError(t, err)
			cfg := rangeio.DefaultConfig()
			cfg.BufferPool = pool
			m := newTestObjectMetastoreWithConfig(bucket, tc.config, WithRangesReader(rangeio.NewRangesReader(cfg)))

			tc.read(t, m, bucket)

			require.Positive(t, pool.IdleBytes())
		})
	}
}

func TestObjectMetastore_SectionsStream(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	request := SectionsRequest{
		Start:    now.Add(-time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}

	// collectSectionBatches ranges over seq to its end. It returns the batches that seq yielded and
	// the error that ended it. It fails the test when seq yields an empty batch, a batch with an
	// error, or a value after an error.
	collectSectionBatches := func(t *testing.T, seq iter.Seq2[DataobjSectionDescriptors, error]) ([]DataobjSectionDescriptors, error) {
		t.Helper()

		var (
			batches []DataobjSectionDescriptors
			failure error
		)
		for batch, err := range seq {
			require.NoError(t, failure, "the sequence yielded after an error")
			if err != nil {
				require.Nil(t, batch, "the sequence yielded a batch with an error")
				failure = err
				continue
			}
			require.NotEmpty(t, batch, "the sequence yielded an empty batch")
			batches = append(batches, batch)
		}
		return batches, failure
	}

	// requireOnlyFirstIndexRecorded checks the metrics of a resolution that yielded one batch and then
	// failed or was canceled. Only the first-index metric and stat exist. A resolution records its
	// totals only when it ends without a failure or a cancel.
	requireOnlyFirstIndexRecorded := func(t *testing.T, reg *prometheus.Registry, capture *xcap.Capture) {
		t.Helper()

		require.Equal(t, uint64(1), gatherHistogram(t, reg, "loki_metastore_resolved_sections_first_index_duration_seconds").GetSampleCount())
		require.Positive(t, xcap.ValueFromRegion[int64](capture, RegionSections, StatMetastoreSectionsFirstIndexDuration))
		require.Zero(t, xcap.ValueFromRegion[int64](capture, RegionSections, StatMetastoreSectionsDuration))
		for _, name := range []string{
			"loki_metastore_stream_filter_sections_total",
			"loki_metastore_resolved_sections_total",
			"loki_metastore_resolved_sections_ratio",
			"loki_metastore_resolved_sections_total_duration_seconds",
		} {
			require.Zero(t, gatherHistogram(t, reg, name).GetSampleCount(), name)
		}
	}

	t.Run("yields the first batch while another index object is still blocked", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		addIndexObject(t, inMem, sectionOf("object-fast"))
		slowIndex := addIndexObject(t, inMem, sectionOf("object-slow"))
		bucket := newGatedBucket(inMem)
		gate := bucket.hold(slowIndex, nil)
		m, _, _ := newTestMetastore(bucket)
		boundedCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		next, stop := iter.Pull2(m.SectionsStream(boundedCtx, request))
		defer stop()

		batch, err, ok := next()
		require.NoError(t, boundedCtx.Err(), "the first batch waited for the blocked read")
		require.True(t, ok)
		require.NoError(t, err)
		require.Equal(t, []string{"object-fast"}, objectPathsOf(batch))
		gate.waitUntilHeld(t)

		gate.open()
		batch, err, ok = next()
		require.True(t, ok)
		require.NoError(t, err)
		require.Equal(t, []string{"object-slow"}, objectPathsOf(batch))

		_, _, ok = next()
		require.False(t, ok)
	})

	t.Run("stops the reads in flight and records only the first-index metric when the caller breaks after the first batch", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		addIndexObject(t, inMem, sectionOf("object-fast"))
		slowIndex := addIndexObject(t, inMem, sectionOf("object-slow"))
		bucket := newGatedBucket(inMem)
		gate := bucket.hold(slowIndex, nil)
		gate.proceedOnCancel = true
		m, reg, _ := newTestMetastore(bucket)
		boundedCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		captureCtx, capture := xcap.NewCapture(boundedCtx, nil)

		var batches int
		for batch, err := range m.SectionsStream(captureCtx, request) {
			require.NoError(t, err)
			require.Equal(t, []string{"object-fast"}, objectPathsOf(batch))
			gate.waitUntilHeld(t)
			batches++
			break
		}

		require.NoError(t, boundedCtx.Err(), "the loop waited for the blocked read")
		require.Equal(t, 1, batches)
		require.Zero(t, bucket.inFlight.Load(), "a read outlived the loop")
		requireOnlyFirstIndexRecorded(t, reg, capture)
	})

	t.Run("keeps reading the index objects while the caller holds the first batch and the next read waits for a free slot", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		var indexes []string
		for _, object := range []string{"object-a", "object-b", "object-c", "object-d", "object-e"} {
			indexes = append(indexes, addIndexObject(t, inMem, sectionOf(object)))
		}
		slices.Sort(indexes)
		bucket := newGatedBucket(inMem)
		gate := bucket.hold(indexes[3], nil)
		m, _, _ := newTestMetastore(bucket)
		m.parallelism = 1
		boundedCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		var batches int
		for _, err := range m.SectionsStream(boundedCtx, request) {
			require.NoError(t, err)
			gate.waitUntilHeld(t)
			batches++
			break
		}

		require.NoError(t, boundedCtx.Err(), "the loop waited for the blocked read")
		require.Equal(t, 1, batches)
		require.Zero(t, bucket.inFlight.Load(), "a read outlived the loop")
	})

	t.Run("ends the resolution and records its duration while the caller holds the first batch", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		for _, object := range []string{"object-a", "object-b", "object-c", "object-d"} {
			addIndexObject(t, inMem, sectionOf(object))
		}
		resolved := make(chan struct{})
		var closeResolved sync.Once
		logger := log.LoggerFunc(func(keyvals ...any) error {
			for i := 0; i+1 < len(keyvals); i += 2 {
				if keyvals[i] == "msg" && keyvals[i+1] == "resolved sections" {
					closeResolved.Do(func() { close(resolved) })
				}
			}
			return nil
		})
		reg := prometheus.NewRegistry()
		m := NewObjectMetastore(inMem, Config{}, logger, reg)
		boundedCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		var batches int
		for _, err := range m.SectionsStream(boundedCtx, request) {
			require.NoError(t, err)

			select {
			case <-resolved:
			case <-boundedCtx.Done():
				t.Fatal("the resolution did not end while the caller held the first batch")
			}
			batches++
			break
		}

		require.Equal(t, 1, batches)
		require.Equal(t, uint64(1), gatherHistogram(t, reg, "loki_metastore_resolved_sections_total_duration_seconds").GetSampleCount())
	})

	t.Run("yields the context error and stops when the caller cancels the context after the first batch", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		addIndexObject(t, inMem, sectionOf("object-fast"))
		slowIndex := addIndexObject(t, inMem, sectionOf("object-slow"))
		bucket := newGatedBucket(inMem)
		gate := bucket.hold(slowIndex, nil)
		m, _, _ := newTestMetastore(bucket)
		boundedCtx, cancelTimeout := context.WithTimeout(ctx, 10*time.Second)
		defer cancelTimeout()

		cancelCtx, cancel := context.WithCancel(boundedCtx)
		t.Cleanup(cancel)
		next, stop := iter.Pull2(m.SectionsStream(cancelCtx, request))
		defer stop()

		batch, err, ok := next()
		require.True(t, ok)
		require.NoError(t, err)
		require.Equal(t, []string{"object-fast"}, objectPathsOf(batch))
		gate.waitUntilHeld(t)

		cancel()
		batch, err, ok = next()
		require.True(t, ok)
		require.Nil(t, batch)
		require.ErrorIs(t, err, context.Canceled)

		_, _, ok = next()
		require.False(t, ok)

		require.Zero(t, bucket.inFlight.Load(), "a read outlived the loop")
	})

	t.Run("yields the error of the failed read, not the cancel error of another read, and records only the first-index metric", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		addIndexObject(t, inMem, sectionOf("object-fast"))
		failingIndex := addIndexObject(t, inMem, sectionOf("object-failing"))
		slowIndex := addIndexObject(t, inMem, sectionOf("object-slow"))
		bucket := newGatedBucket(inMem)
		failingGate := bucket.hold(failingIndex, errors.New("storage unavailable"))
		slowGate := bucket.hold(slowIndex, nil)
		m, reg, _ := newTestMetastore(bucket)
		boundedCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		captureCtx, capture := xcap.NewCapture(boundedCtx, nil)

		next, stop := iter.Pull2(m.SectionsStream(captureCtx, request))
		defer stop()

		batch, err, ok := next()
		require.True(t, ok)
		require.NoError(t, err)
		require.Equal(t, []string{"object-fast"}, objectPathsOf(batch))
		failingGate.waitUntilHeld(t)
		slowGate.waitUntilHeld(t)

		failingGate.open()
		_, err, ok = next()
		require.True(t, ok)
		require.ErrorContains(t, err, "storage unavailable")
		require.NotErrorIs(t, err, context.Canceled)

		_, _, ok = next()
		require.False(t, ok)

		require.NoError(t, boundedCtx.Err(), "the sequence waited for a blocked read")
		requireOnlyFirstIndexRecorded(t, reg, capture)
	})

	t.Run("yields an error that names the index object and the panic when opening it panics", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		panickingIndex := addIndexObject(t, inMem, sectionOf("object-a"))
		bucket := newGatedBucket(inMem)
		gate := bucket.hold(panickingIndex, errors.New("corrupt index object"))
		gate.panics = true
		gate.open()
		m, _, logs := newTestMetastore(bucket)

		batches, err := collectSectionBatches(t, m.SectionsStream(ctx, request))

		require.Empty(t, batches)
		require.ErrorContains(t, err, fmt.Sprintf("opening index object %s: panic: corrupt index object", panickingIndex))
		require.Contains(t, logs.String(), "panic opening an index object")
	})

	t.Run("cancels the other index reads when one read fails, even while the caller handles a batch", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		addIndexObject(t, inMem, sectionOf("object-fast"))
		failingIndex := addIndexObject(t, inMem, sectionOf("object-failing"))
		slowIndex := addIndexObject(t, inMem, sectionOf("object-slow"))
		bucket := newGatedBucket(inMem)
		failingGate := bucket.hold(failingIndex, errors.New("storage unavailable"))
		slowGate := bucket.hold(slowIndex, nil)
		m, _, _ := newTestMetastore(bucket)
		boundedCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		var batches int
		for batch, err := range m.SectionsStream(boundedCtx, request) {
			require.NoError(t, err)
			require.Equal(t, []string{"object-fast"}, objectPathsOf(batch))

			failingGate.waitUntilHeld(t)
			slowGate.waitUntilHeld(t)
			failingGate.open()
			slowGate.waitUntilLeft(t)
			batches++
			break
		}

		require.NoError(t, boundedCtx.Err(), "the loop waited for a blocked read")
		require.Equal(t, 1, batches)
		require.Zero(t, bucket.inFlight.Load(), "a read outlived the loop")
	})

	t.Run("yields every section and reads as many index objects at once as the parallelism limit allows", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		var want []string
		for i := range 12 {
			object := fmt.Sprintf("object-%d", i)
			addIndexObject(t, inMem, sectionOf(object))
			want = append(want, object)
		}
		bucket := newGatedBucket(inMem)
		bucket.latency = 2 * time.Millisecond
		m, _, _ := newTestMetastore(bucket)
		m.parallelism = 2
		boundedCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		var got []string
		for batch, err := range m.SectionsStream(boundedCtx, request) {
			require.NoError(t, err)
			got = append(got, objectPathsOf(batch)...)
		}

		require.ElementsMatch(t, want, got)
		require.Equal(t, 2, bucket.peakObjects, "the index objects were not read at the limit")
	})

	t.Run("runs a new resolution each time the caller ranges over the sequence", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		addIndexObject(t, bucket, sectionOf("object-a"))
		addIndexObject(t, bucket, sectionOf("object-b"))
		m, reg, _ := newTestMetastore(bucket)
		sequence := m.SectionsStream(ctx, request)

		for range 2 {
			batches, err := collectSectionBatches(t, sequence)
			require.NoError(t, err)
			require.ElementsMatch(t, []string{"object-a", "object-b"}, objectPathsOf(slices.Concat(batches...)))
		}

		require.Equal(t, uint64(2), gatherHistogram(t, reg, "loki_metastore_resolved_sections_total_duration_seconds").GetSampleCount())
		require.Equal(t, uint64(2), gatherHistogram(t, reg, "loki_metastore_resolved_sections_first_index_duration_seconds").GetSampleCount())
	})

	t.Run("does no work until the caller ranges over the sequence", func(t *testing.T) {
		inMem := objstore.NewInMemBucket()
		addIndexObject(t, inMem, sectionOf("object-a"))
		bucket := &getRecordingBucket{Bucket: inMem}
		m, _, _ := newTestMetastore(bucket)

		_ = m.SectionsStream(ctx, request)

		require.Empty(t, bucket.names)
	})

	t.Run("records the totals, the ratio and both durations when two index objects list the same section", func(t *testing.T) {
		otherApp := indexedLine{objectPath: "other-path", section: 1, streamID: 2, labels: `{app="bar"}`, timestamp: now}
		bucket := objstore.NewInMemBucket()
		addIndexObject(t, bucket, sectionOf("test-path"))
		addIndexObject(t, bucket, append(sectionOf("test-path"), otherApp))
		m, reg, _ := newTestMetastore(bucket)
		captureCtx, capture := xcap.NewCapture(ctx, nil)

		_, err := collectSectionBatches(t, m.SectionsStream(captureCtx, request))

		require.NoError(t, err)
		resolved := gatherHistogram(t, reg, "loki_metastore_resolved_sections_total")
		require.Equal(t, uint64(1), resolved.GetSampleCount())
		require.Equal(t, float64(1), resolved.GetSampleSum())
		require.Equal(t, float64(2), gatherHistogram(t, reg, "loki_metastore_stream_filter_sections_total").GetSampleSum())
		require.InDelta(t, 0.5, gatherHistogram(t, reg, "loki_metastore_resolved_sections_ratio").GetSampleSum(), 1e-9)
		require.Equal(t, uint64(1), gatherHistogram(t, reg, "loki_metastore_resolved_sections_first_index_duration_seconds").GetSampleCount())
		require.Equal(t, uint64(1), gatherHistogram(t, reg, "loki_metastore_resolved_sections_total_duration_seconds").GetSampleCount())
		firstIndex := xcap.ValueFromRegion[int64](capture, RegionSections, StatMetastoreSectionsFirstIndexDuration)
		total := xcap.ValueFromRegion[int64](capture, RegionSections, StatMetastoreSectionsDuration)
		require.Positive(t, firstIndex)
		require.LessOrEqual(t, firstIndex, total)
	})

	t.Run("counts sections, not the streams that they list, in the total and the ratio when two index objects list the same section", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		var shared []postings.LabelObservation
		for streamID := 1; streamID <= 3; streamID++ {
			shared = append(shared, postings.LabelObservation{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: int64(streamID), Time: postings.At(now)})
		}
		unmatched := postings.LabelObservation{ObjectPath: "other-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "bar", StreamID: 4, Time: postings.At(now)}
		createIndexObject(ctx, t, bucket, shared)
		createIndexObject(ctx, t, bucket, append(slices.Clone(shared), unmatched))
		m, reg, _ := newTestMetastore(bucket)

		_, err := collectSectionBatches(t, m.SectionsStream(ctx, request))

		require.NoError(t, err)
		require.Equal(t, float64(1), gatherHistogram(t, reg, "loki_metastore_resolved_sections_total").GetSampleSum())
		require.Equal(t, float64(2), gatherHistogram(t, reg, "loki_metastore_stream_filter_sections_total").GetSampleSum())
		require.InDelta(t, 0.5, gatherHistogram(t, reg, "loki_metastore_resolved_sections_ratio").GetSampleSum(), 1e-9)
	})

	t.Run("fails once and counts one diverged duplicate when several index objects list different streams of a section", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		for streams := 1; streams <= 4; streams++ {
			var observations []postings.LabelObservation
			for streamID := 1; streamID <= streams; streamID++ {
				observations = append(observations, postings.LabelObservation{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: int64(streamID), Time: postings.At(now)})
			}
			createIndexObject(ctx, t, bucket, observations)
		}
		m, _, logs := newTestMetastore(bucket)
		m.parallelism = 1

		_, err := collectSectionBatches(t, m.SectionsStream(ctx, request))

		require.ErrorIs(t, err, errDifferentSectionStreams)
		require.Equal(t, float64(1), testutil.ToFloat64(m.metrics.duplicateSectionsTotal.WithLabelValues(divergedTrue)))
		require.Equal(t, 1, strings.Count(logs.String(), "level=error"))
	})

	t.Run("yields no batch and records no first-index metric when no section resolves", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		addIndexObject(t, bucket, sectionOf("object-a"))
		m, reg, _ := newTestMetastore(bucket)
		unmatched := request
		unmatched.Matchers = []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "doesnotexist")}
		captureCtx, capture := xcap.NewCapture(ctx, nil)

		batches, err := collectSectionBatches(t, m.SectionsStream(captureCtx, unmatched))

		require.NoError(t, err)
		require.Empty(t, batches)
		require.Zero(t, gatherHistogram(t, reg, "loki_metastore_resolved_sections_first_index_duration_seconds").GetSampleCount())
		require.Zero(t, xcap.ValueFromRegion[int64](capture, RegionSections, StatMetastoreSectionsFirstIndexDuration))
	})
}

func TestObjectMetastore_SectionsStream_RemoteSectionsResolver(t *testing.T) {
	// waitTimeout bounds a wait for the resolution to react, so a regression fails the test and does
	// not hang it.
	const waitTimeout = 10 * time.Second

	ctx := user.InjectOrgID(t.Context(), tenantID)
	request := SectionsRequest{
		Start:    now.Add(-time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}

	// Three index objects, each in a run of its own, that list one section each.
	bucket := objstore.NewInMemBucket()
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	indexPaths := make(map[string]string)
	for _, object := range []string{"obj-a", "obj-b", "obj-c"} {
		path := addObservedIndexObject(t, bucket, func(b *indexobj.Builder) {
			observeLabelPostings(b, object, 0, 1, labels.FromStrings("app", "foo", "env", "prod"), now, 1)
		})
		indexPaths[path] = object
	}

	// answerWithGateway answers a run like a gateway that reads the same bucket does.
	gateway := newTestObjectMetastore(bucket)
	answerWithGateway := func(ctx context.Context, req SectionsRequest, run []IndexEntry) ([]DataobjSectionDescriptorWithIndex, error) {
		sections, err := gateway.SectionsFromIndexRun(ctx, req, run)
		return NewDataobjSectionDescriptorsWithIndex(run, sections), err
	}

	// resolve ranges over the sections of one resolution. It returns the object paths and the error
	// that ended the resolution.
	resolve := func(t *testing.T, m *ObjectMetastore) ([]string, error) {
		t.Helper()

		var paths []string
		for batch, err := range m.SectionsStream(ctx, request) {
			if err != nil {
				return nil, err
			}
			paths = append(paths, objectPathsOf(batch)...)
		}
		slices.Sort(paths)
		return paths, nil
	}

	t.Run("resolves the runs with the sections that the remote resolver gives, and observes the sections of each run", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		m := NewObjectMetastore(bucket, Config{}, log.NewNopLogger(), reg, WithRemoteSectionsResolver(remoteResolverFunc(func(_ context.Context, _ SectionsRequest, runs []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error] {
			// The first run has two sections, the second run one, and the third run none, so the
			// resolver yields nothing for it.
			sectionsOfRuns := [][]SectionStreams{
				{
					{Section: postings.SectionRef{ObjectPath: "remote-object", SectionIndex: 0}, StreamBitmap: bitmapOfStreams(1, 2)},
					{Section: postings.SectionRef{ObjectPath: "remote-object", SectionIndex: 1}, StreamBitmap: bitmapOfStreams(3)},
				},
				{
					{Section: postings.SectionRef{ObjectPath: "remote-object", SectionIndex: 2}, StreamBitmap: bitmapOfStreams(1)},
				},
			}
			return func(yield func([]DataobjSectionDescriptorWithIndex, error) bool) {
				for i, sections := range sectionsOfRuns {
					if !yield(NewDataobjSectionDescriptorsWithIndex(runs[i], sections), nil) {
						return
					}
				}
			}
		})))

		paths, err := resolve(t, m)

		require.NoError(t, err)
		require.Equal(t, []string{"remote-object", "remote-object", "remote-object"}, paths, "the metastore read no index object")
		sections := gatherHistogram(t, reg, "loki_metastore_resolved_sections_per_object")
		require.Equal(t, uint64(3), sections.GetSampleCount(), "one observation for each run, also for the run without sections")
		require.Equal(t, 3.0, sections.GetSampleSum())
	})

	t.Run("passes the request and the index objects of each run to the remote resolver", func(t *testing.T) {
		var (
			gotRequest SectionsRequest
			gotRuns    []IndexRun
		)
		m := newTestObjectMetastore(bucket, WithRemoteSectionsResolver(remoteResolverFunc(func(ctx context.Context, req SectionsRequest, runs []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error] {
			gotRequest, gotRuns = req, runs
			return func(yield func([]DataobjSectionDescriptorWithIndex, error) bool) {
				for _, run := range runs {
					answer, err := answerWithGateway(ctx, req, run)
					if !yield(answer, err) {
						return
					}
				}
			}
		})))

		paths, err := resolve(t, m)

		require.NoError(t, err)
		require.Equal(t, []string{"obj-a", "obj-b", "obj-c"}, paths)
		require.Equal(t, request, gotRequest)
		var gotObjects []string
		for _, run := range gotRuns {
			require.Len(t, run, 1)
			gotObjects = append(gotObjects, indexPaths[run[0].Path])
		}
		require.ElementsMatch(t, []string{"obj-a", "obj-b", "obj-c"}, gotObjects)
	})

	t.Run("returns a section once when two runs of the remote resolver give it", func(t *testing.T) {
		shared := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, shared.Close()) })
		for _, own := range []string{"obj-x", "obj-y"} {
			addObservedIndexObject(t, shared, func(b *indexobj.Builder) {
				observeLabelPostings(b, "obj-shared", 0, 1, labels.FromStrings("app", "foo", "env", "prod"), now, 1)
				observeLabelPostings(b, own, 0, 1, labels.FromStrings("app", "foo", "env", "prod"), now, 1)
			})
		}
		sharedGateway := newTestObjectMetastore(shared)
		m := newTestObjectMetastore(shared, WithRemoteSectionsResolver(remoteResolverFunc(func(ctx context.Context, req SectionsRequest, runs []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error] {
			return func(yield func([]DataobjSectionDescriptorWithIndex, error) bool) {
				for _, run := range runs {
					sections, err := sharedGateway.SectionsFromIndexRun(ctx, req, run)
					if !yield(NewDataobjSectionDescriptorsWithIndex(run, sections), err) {
						return
					}
				}
			}
		})))

		paths, err := resolve(t, m)

		require.NoError(t, err)
		require.Equal(t, []string{"obj-shared", "obj-x", "obj-y"}, paths)
	})

	t.Run("does not call the remote resolver when the ToC lists no index object for the time window", func(t *testing.T) {
		var called bool
		m := newTestObjectMetastore(bucket, WithRemoteSectionsResolver(remoteResolverFunc(func(context.Context, SectionsRequest, []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error] {
			called = true
			return func(func([]DataobjSectionDescriptorWithIndex, error) bool) {}
		})))
		oldWindow := request
		oldWindow.Start, oldWindow.End = now.Add(-72*time.Hour), now.Add(-48*time.Hour)

		for batch, err := range m.SectionsStream(ctx, oldWindow) {
			require.NoError(t, err)
			require.Empty(t, batch)
		}

		require.False(t, called)
	})

	t.Run("cancels the remote resolver when the caller leaves the loop", func(t *testing.T) {
		canceled := make(chan struct{})
		m := newTestObjectMetastore(bucket, WithRemoteSectionsResolver(remoteResolverFunc(func(ctx context.Context, req SectionsRequest, runs []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error] {
			return func(yield func([]DataobjSectionDescriptorWithIndex, error) bool) {
				answer, err := answerWithGateway(ctx, req, runs[0])
				if !yield(answer, err) {
					return
				}
				<-ctx.Done()
				close(canceled)
				yield(nil, ctx.Err())
			}
		})))

		left := make(chan struct{})
		go func() {
			defer close(left)
			for range m.SectionsStream(ctx, request) {
				break
			}
		}()

		select {
		case <-left:
		case <-time.After(waitTimeout):
			t.Fatal("the resolution did not return after the caller left the loop")
		}
		select {
		case <-canceled:
		default:
			t.Fatal("the remote resolver did not stop before the resolution returned")
		}
	})

	t.Run("stops the remote resolver and returns the error that fails the resolution", func(t *testing.T) {
		section := postings.SectionRef{ObjectPath: "remote-object"}
		stopped := make(chan struct{})
		m := newTestObjectMetastore(bucket, WithRemoteSectionsResolver(remoteResolverFunc(func(_ context.Context, _ SectionsRequest, runs []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error] {
			return func(yield func([]DataobjSectionDescriptorWithIndex, error) bool) {
				if !yield(NewDataobjSectionDescriptorsWithIndex(runs[0], []SectionStreams{{Section: section, StreamBitmap: bitmapOfStreams(1)}}), nil) {
					return
				}
				if !yield(NewDataobjSectionDescriptorsWithIndex(runs[1], []SectionStreams{{Section: section, StreamBitmap: bitmapOfStreams(2)}}), nil) {
					close(stopped)
					return
				}
				yield(nil, errors.New("the resolution did not stop the resolver"))
			}
		})))

		var got error
		for _, err := range m.SectionsStream(ctx, request) {
			if err != nil {
				got = err
			}
		}

		require.ErrorIs(t, got, errDifferentSectionStreams)
		select {
		case <-stopped:
		default:
			t.Fatal("the remote resolver kept running after the resolution failed")
		}
	})

	t.Run("fails with the error that the remote resolver yields, and observes no run", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		m := NewObjectMetastore(bucket, Config{}, log.NewNopLogger(), reg, WithRemoteSectionsResolver(remoteResolverFunc(func(context.Context, SectionsRequest, []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error] {
			return func(yield func([]DataobjSectionDescriptorWithIndex, error) bool) {
				yield(nil, errors.New("boom"))
			}
		})))

		paths, err := resolve(t, m)

		require.Nil(t, paths)
		require.EqualError(t, err, "boom")
		require.Zero(t, gatherHistogram(t, reg, "loki_metastore_resolved_sections_per_object").GetSampleCount())
	})
}

func TestObjectMetastore_Sections_PredicatesOnStreamLabels(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), tenantID)

	builder, err := indexobj.NewBuilder(tenantID, logsobj.BuilderBaseConfig{
		TargetPageSize:    1024 * 1024,
		TargetObjectSize:  10 * 1024 * 1024,
		TargetSectionSize: 128,
	}, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)

	require.NoError(t, err)

	// Stream 1: app=foo, env=prod
	observeLabelPostings(builder, "test-path", 0, 1, labels.FromStrings("app", "foo", "env", "prod"), now.Add(-3*time.Hour), 5)

	// Stream 2: app=bar, env=dev
	observeLabelPostings(builder, "test-path", 1, 2, labels.FromStrings("app", "bar", "env", "dev"), now.Add(-1*time.Hour), 10)

	// Stream 3: app=foo, env=dev (shares app label with stream 1, env with stream 2)
	observeLabelPostings(builder, "test-path", 2, 3, labels.FromStrings("app", "foo", "env", "dev"), now.Add(-30*time.Minute), 7)

	// Build and store the object
	timeRanges := []dataobj.TimeRange{builder.TimeRange()}

	obj, closer, err := builder.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	bucket := objstore.NewInMemBucket()
	indexBucket := NewIndexBucket(bucket)

	uploader := uploader.New(uploader.Config{SHAPrefixSize: 2}, indexBucket, log.NewNopLogger())
	require.NoError(t, uploader.RegisterMetrics(prometheus.NewPedanticRegistry()))

	path, err := uploader.Upload(context.Background(), obj)
	require.NoError(t, err)

	metastoreTocWriter := NewTableOfContentsWriter(indexBucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	err = writeTimeRanges(context.Background(), metastoreTocWriter, path, timeRanges)
	require.NoError(t, err)

	mstore := newTestObjectMetastore(bucket)

	tests := []struct {
		name       string
		matchers   []*labels.Matcher
		predicates []*labels.Matcher
		start, end time.Time
		wantCount  int
	}{
		{
			name: "returns every matching section when there are no predicates",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
			},
			predicates: nil,
			start:      now.Add(-4 * time.Hour),
			end:        now.Add(time.Hour),
			wantCount:  2,
		},
		{
			name: "keeps the section when an equality predicate names a stream label of the section",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "bar"),
			},
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "env", "prod"),
			},
			start:     now.Add(-4 * time.Hour),
			end:       now.Add(time.Hour),
			wantCount: 1,
		},
		{
			name: "drops the section when an equality predicate names no stream label and has no bloom hit",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "bar"),
			},
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "team", "sre"),
			},
			start:     now.Add(-4 * time.Hour),
			end:       now.Add(time.Hour),
			wantCount: 0,
		},
		{
			name: "keeps the section when a not-equal predicate names no stream label and has no bloom hit",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "bar"),
			},
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchNotEqual, "team", "sre"),
			},
			start:     now.Add(-4 * time.Hour),
			end:       now.Add(time.Hour),
			wantCount: 1,
		},
		{
			name: "keeps the section when a regex predicate names no stream label and has no bloom hit",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "bar"),
			},
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchRegexp, "team", "s.*"),
			},
			start:     now.Add(-4 * time.Hour),
			end:       now.Add(time.Hour),
			wantCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sectionsResp, err := mstore.Sections(ctx, SectionsRequest{Start: tt.start, End: tt.end, Matchers: tt.matchers, Predicates: tt.predicates})
			require.NoError(t, err)
			require.Len(t, sectionsResp.Sections, tt.wantCount)
		})
	}
}

func TestNewSectionDescriptors(t *testing.T) {
	t.Run("returns no descriptor when there is no result", func(t *testing.T) {
		require.Empty(t, newSectionDescriptors(nil))
	})

	t.Run("gives the Unix epoch for a timestamp of zero", func(t *testing.T) {
		got := newSectionDescriptors([]SectionStreams{{
			Section:      postings.SectionRef{ObjectPath: "test-path", SectionIndex: 0},
			StreamBitmap: bitmapOfStreams(1),
		}})

		require.Len(t, got, 1)
		require.Equal(t, time.Unix(0, 0), got[0].Start)
		require.Equal(t, time.Unix(0, 0), got[0].End)
	})

	t.Run("lists the streams of a section in ascending order and copies the time range of the result", func(t *testing.T) {
		got := newSectionDescriptors([]SectionStreams{{
			Section:      postings.SectionRef{ObjectPath: "test-path", SectionIndex: 3},
			StreamBitmap: bitmapOfStreams(9, 1, 5),
			MinTimestamp: 100,
			MaxTimestamp: 400,
		}})

		require.Equal(t, DataobjSectionDescriptors{{
			SectionKey: SectionKey{ObjectPath: "test-path", SectionIdx: 3},
			StreamIDs:  []int64{1, 5, 9},
			Start:      time.Unix(0, 100),
			End:        time.Unix(0, 400),
		}}, got)
	})

	t.Run("returns one descriptor for each section in the order of the results", func(t *testing.T) {
		got := newSectionDescriptors([]SectionStreams{
			{
				Section:      postings.SectionRef{ObjectPath: "path-b", SectionIndex: 0},
				StreamBitmap: bitmapOfStreams(2),
				MinTimestamp: 10,
				MaxTimestamp: 20,
			},
			{
				Section:      postings.SectionRef{ObjectPath: "path-a", SectionIndex: 1},
				StreamBitmap: bitmapOfStreams(1, 3),
				MinTimestamp: 30,
				MaxTimestamp: 40,
			},
		})

		require.Equal(t, DataobjSectionDescriptors{
			{
				SectionKey: SectionKey{ObjectPath: "path-b", SectionIdx: 0},
				StreamIDs:  []int64{2},
				Start:      time.Unix(0, 10),
				End:        time.Unix(0, 20),
			},
			{
				SectionKey: SectionKey{ObjectPath: "path-a", SectionIdx: 1},
				StreamIDs:  []int64{1, 3},
				Start:      time.Unix(0, 30),
				End:        time.Unix(0, 40),
			},
		}, got)
	})
}

// builderFor returns the logs builder of tenant. A logs builder holds one
// tenant, so the test data builder keeps one for each tenant.
func (b *testDataBuilder) builderFor(tenant string) *logsobj.Builder {
	if builder, ok := b.builders[tenant]; ok {
		return builder
	}
	builder, err := logsobj.NewBuilder(tenant, logsobj.BuilderBaseConfig{
		TargetPageSize:    1024 * 1024,      // 1MB
		TargetObjectSize:  10 * 1024 * 1024, // 10MB
		TargetSectionSize: 1024 * 1024,      // 1MB
	}, nil, logsobj.NewBuilderMetrics(), log.NewNopLogger(), logsobj.NoTenantOverrides{})
	require.NoError(b.t, err)
	b.builders[tenant] = builder
	return builder
}

func newTestDataBuilder(t testing.TB) *testDataBuilder {
	bucket := objstore.NewInMemBucket()

	logger := log.NewLogfmtLogger(os.Stdout)
	logger = log.With(logger, "test", t.Name())

	indexBucket := NewIndexBucket(bucket)
	meta := NewTableOfContentsWriter(indexBucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, logger, NewTocWriterMetrics(prometheus.NewPedanticRegistry()), indexobj.NewBuilderMetrics(nil))

	uploader := uploader.New(uploader.Config{SHAPrefixSize: 2}, indexBucket, logger)
	require.NoError(t, uploader.RegisterMetrics(prometheus.NewPedanticRegistry()))

	return &testDataBuilder{
		t:        t,
		bucket:   bucket,
		builders: make(map[string]*logsobj.Builder),
		meta:     meta,
		uploader: uploader,
	}
}

func newTestObjectMetastore(bucket objstore.Bucket, opts ...ObjectMetastoreOption) *ObjectMetastore {
	return newTestObjectMetastoreWithConfig(bucket, Config{}, opts...)
}

func newTestObjectMetastoreWithConfig(bucket objstore.Bucket, cfg Config, opts ...ObjectMetastoreOption) *ObjectMetastore {
	return NewObjectMetastore(bucket, cfg, log.NewNopLogger(), prometheus.NewRegistry(), opts...)
}

// uploadIndexObject uploads obj to a fresh in-memory bucket and returns a
// metastore plus the object's path.
// observeLabelPostings records a label posting for each label of a stream, as
// the index Calculator does for each log line.
func observeLabelPostings(builder *indexobj.Builder, path string, section, streamID int64, lbls labels.Labels, ts time.Time, size int64) {
	shardBucket := streams.DefaultShardLayout().BucketFromLabels(lbls)
	lbls.Range(func(l labels.Label) {
		builder.ObserveLabelPosting(postings.LabelObservation{
			ObjectPath:       path,
			ShardBuckets:     int64(streams.DefaultShardLayout().Buckets()),
			SectionIndex:     section,
			ColumnName:       l.Name,
			LabelValue:       l.Value,
			StreamID:         streamID,
			Time:             postings.At(ts),
			UncompressedSize: size,
			ShardBucket:      shardBucket,
		})
	})
}

// observeBloomPostings records the values of a structured metadata column of a
// stream in a bloom posting.
func observeBloomPostings(t testing.TB, builder *indexobj.Builder, path string, section, streamID int64, ts time.Time, column string, values ...string) {
	t.Helper()

	builder.PrepareBloomColumn(path, section, column, uint(len(values)), int64(streams.DefaultShardLayout().Buckets()))
	for _, value := range values {
		require.NoError(t, builder.ObserveBloomPosting(postings.BloomObservation{
			ObjectPath:   path,
			ShardBuckets: int64(streams.DefaultShardLayout().Buckets()),
			SectionIndex: section,
			ColumnName:   column,
			Value:        value,
			StreamID:     streamID,
			Timestamp:    ts,
		}))
	}
}

func uploadIndexObject(t *testing.T, obj *dataobj.Object) (*ObjectMetastore, string) {
	t.Helper()
	bucket := objstore.NewInMemBucket()
	up := uploader.New(uploader.Config{SHAPrefixSize: 2}, NewIndexBucket(bucket), log.NewNopLogger())
	require.NoError(t, up.RegisterMetrics(prometheus.NewPedanticRegistry()))
	path, err := up.Upload(context.Background(), obj)
	require.NoError(t, err)
	return newTestObjectMetastore(bucket), path
}

func TestIterTableOfContentsPaths(t *testing.T) {
	now := time.Date(2025, 1, 1, 15, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name     string
		start    time.Time
		end      time.Time
		expected []string
	}{
		{
			name:     "within single window",
			start:    now,
			end:      now.Add(1 * time.Hour),
			expected: []string{"tocs/2025-01-01T12_00_00Z/tenant/toc.toc"},
		},
		{
			name:     "same start and end",
			start:    now,
			end:      now,
			expected: []string{"tocs/2025-01-01T12_00_00Z/tenant/toc.toc"},
		},
		{
			name:  "begin at start of window",
			start: now.Add(-3 * time.Hour),
			end:   now,
			expected: []string{
				"tocs/2025-01-01T12_00_00Z/tenant/toc.toc",
			},
		},
		{
			name:  "end at start of next window",
			start: now.Add(-4 * time.Hour),
			end:   now.Add(-3 * time.Hour),
			expected: []string{
				"tocs/2025-01-01T00_00_00Z/tenant/toc.toc",
				"tocs/2025-01-01T12_00_00Z/tenant/toc.toc",
			},
		},
		{
			name:  "start and end in different windows",
			start: now.Add(-12 * time.Hour),
			end:   now,
			expected: []string{
				"tocs/2025-01-01T00_00_00Z/tenant/toc.toc",
				"tocs/2025-01-01T12_00_00Z/tenant/toc.toc",
			},
		},
		{
			name:  "span several windows",
			start: now,
			end:   now.Add(48 * time.Hour),
			expected: []string{
				"tocs/2025-01-01T12_00_00Z/tenant/toc.toc",
				"tocs/2025-01-02T00_00_00Z/tenant/toc.toc",
				"tocs/2025-01-02T12_00_00Z/tenant/toc.toc",
				"tocs/2025-01-03T00_00_00Z/tenant/toc.toc",
				"tocs/2025-01-03T12_00_00Z/tenant/toc.toc",
			},
		},
		{
			name:  "start and end in different years",
			start: time.Date(2024, 12, 31, 3, 0, 0, 0, time.UTC),
			end:   time.Date(2025, 1, 1, 9, 0, 0, 0, time.UTC),
			expected: []string{
				"tocs/2024-12-31T00_00_00Z/tenant/toc.toc",
				"tocs/2024-12-31T12_00_00Z/tenant/toc.toc",
				"tocs/2025-01-01T00_00_00Z/tenant/toc.toc",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iter := IterTableOfContentsPaths("tenant", tc.start, tc.end)
			actual := []string{}
			for path := range iter {
				actual = append(actual, path)
			}
			require.Equal(t, tc.expected, actual)
		})
	}
}

func TestTableOfContentsPath(t *testing.T) {
	window := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	require.Equal(t, "tocs/2025-01-01T12_00_00Z/", TableOfContentsWindowPrefix(window))
	require.Equal(t, "tocs/2025-01-01T12_00_00Z/tenant/toc.toc", TableOfContentsPath("tenant", window))
}

func TestListTableOfContentsTenants(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bucket func(t *testing.T) objstore.Bucket
	}{
		{name: "in-memory", bucket: func(*testing.T) objstore.Bucket { return objstore.NewInMemBucket() }},
		{name: "filesystem", bucket: func(t *testing.T) objstore.Bucket {
			bucket, err := filesystem.NewBucket(t.TempDir())
			require.NoError(t, err)
			return bucket
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				ctx    = t.Context()
				window = time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
				other  = window.Add(MetastoreWindowSize)
				bucket = tc.bucket(t)
			)
			for _, name := range []string{
				TableOfContentsPath("tenant-b", window),
				TableOfContentsPath("tenant-a", window),
				TableOfContentsPath("tenant-c", other),
				TableOfContentsWindowPrefix(window) + "not-a-toc.txt",
				// A shared ToC from before ToCs were split per tenant.
				"tocs/2025-01-01T12_00_00Z.toc",
			} {
				require.NoError(t, bucket.Upload(ctx, name, strings.NewReader("")))
			}

			tenants, err := ListTableOfContentsTenants(ctx, bucket, window)
			require.NoError(t, err)
			require.Equal(t, []string{"tenant-a", "tenant-b"}, tenants)

			tenants, err = ListTableOfContentsTenants(ctx, bucket, window.Add(-MetastoreWindowSize))
			require.NoError(t, err)
			require.Empty(t, tenants)
		})
	}
}

func TestObjectMetastore_readIndexSections(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	request := SectionsRequest{
		Start:    now.Add(-time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}

	t.Run("returns the sections of the index object with its path", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		indexPath := createIndexObject(ctx, t, bucket, []postings.LabelObservation{
			{ObjectPath: "object-a", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
			{ObjectPath: "object-b", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
		})

		sections, err := newTestObjectMetastore(bucket).readIndexSections(ctx, request, IndexRun{{Path: indexPath}})

		require.NoError(t, err)
		require.Len(t, sections, 2)
		require.Equal(t, []string{"object-a", "object-b"}, []string{sections[0].ObjectPath, sections[1].ObjectPath})
		require.Equal(t, indexPath, sections[0].IndexRun)
		require.Equal(t, indexPath, sections[1].IndexRun)
	})

	t.Run("returns the sections in the order of the object path and the section index", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		indexPath := createIndexObject(ctx, t, bucket, []postings.LabelObservation{
			{ObjectPath: "object-b", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
			{ObjectPath: "object-a", SectionIndex: 1, ColumnName: "app", LabelValue: "foo", StreamID: 2, Time: postings.At(now)},
			{ObjectPath: "object-a", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 3, Time: postings.At(now)},
			{ObjectPath: "object-a", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
		})

		sections, err := newTestObjectMetastore(bucket).readIndexSections(ctx, request, IndexRun{{Path: indexPath}})

		require.NoError(t, err)
		var got []DataobjSectionDescriptor
		for _, section := range sections {
			got = append(got, DataobjSectionDescriptor{SectionKey: section.SectionKey, StreamIDs: section.StreamIDs})
		}
		require.Equal(t, []DataobjSectionDescriptor{
			{SectionKey: SectionKey{ObjectPath: "object-a", SectionIdx: 0}, StreamIDs: []int64{1, 3}},
			{SectionKey: SectionKey{ObjectPath: "object-a", SectionIdx: 1}, StreamIDs: []int64{2}},
			{SectionKey: SectionKey{ObjectPath: "object-b", SectionIdx: 0}, StreamIDs: []int64{1}},
		}, got)
	})

	t.Run("observes the sections resolved once for the index run", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		indexPath := createIndexObject(ctx, t, bucket, []postings.LabelObservation{
			{ObjectPath: "object-a", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
			{ObjectPath: "object-a", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 2, Time: postings.At(now)},
			{ObjectPath: "object-b", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
		})
		m, reg, _ := newTestMetastore(bucket)

		_, err := m.readIndexSections(ctx, request, IndexRun{{Path: indexPath}})

		require.NoError(t, err)
		resolved := gatherHistogram(t, reg, "loki_metastore_resolved_sections_per_object")
		require.Equal(t, uint64(1), resolved.GetSampleCount())
		require.Equal(t, float64(2), resolved.GetSampleSum())
	})

	t.Run("returns no section and observes zero sections resolved when the index object lists no section for the request", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		indexPath := createIndexObject(ctx, t, bucket, []postings.LabelObservation{
			{ObjectPath: "object-a", SectionIndex: 0, ColumnName: "app", LabelValue: "bar", StreamID: 1, Time: postings.At(now)},
		})
		m, reg, _ := newTestMetastore(bucket)

		sections, err := m.readIndexSections(ctx, request, IndexRun{{Path: indexPath}})

		require.NoError(t, err)
		require.Empty(t, sections)
		resolved := gatherHistogram(t, reg, "loki_metastore_resolved_sections_per_object")
		require.Equal(t, uint64(1), resolved.GetSampleCount())
		require.Zero(t, resolved.GetSampleSum())
	})

	t.Run("returns an error that names the index run and observes no metric when the context has no tenant ID", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		indexPath := createIndexObject(ctx, t, bucket, []postings.LabelObservation{
			{ObjectPath: "object-a", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
		})
		m, reg, _ := newTestMetastore(bucket)

		sections, err := m.readIndexSections(t.Context(), request, IndexRun{{Path: indexPath}})

		require.EqualError(t, err, "resolving "+indexPath+": extracting org ID: no org id")
		require.Empty(t, sections)
		require.Zero(t, gatherHistogram(t, reg, "loki_metastore_resolved_sections_per_object").GetSampleCount())
	})

	t.Run("returns an error that names the index object when the index object does not exist", func(t *testing.T) {
		m, reg, _ := newTestMetastore(objstore.NewInMemBucket())

		sections, err := m.readIndexSections(ctx, request, IndexRun{{Path: "missing-index-object"}})

		require.ErrorContains(t, err, "resolving missing-index-object: ")
		require.Empty(t, sections)
		require.Zero(t, gatherHistogram(t, reg, "loki_metastore_resolved_sections_per_object").GetSampleCount())
	})

	t.Run("returns an error that names the index run and observes no sections resolved when the read fails", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		indexPath := createIndexObject(ctx, t, bucket, []postings.LabelObservation{
			{ObjectPath: "object-a", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
		})
		readCtx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		m, reg, _ := newTestMetastore(&cancelAfterReadBucket{Bucket: bucket, cancel: cancel})

		sections, err := m.readIndexSections(readCtx, request, IndexRun{{Path: indexPath}})

		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "resolving "+indexPath+": ")
		require.Empty(t, sections)
		require.Zero(t, gatherHistogram(t, reg, "loki_metastore_resolved_sections_per_object").GetSampleCount())
	})

	t.Run("returns an error that names the index run when the read panics", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		indexPath := createIndexObject(ctx, t, bucket, []postings.LabelObservation{
			{ObjectPath: "object-a", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
		})
		m := newTestObjectMetastore(bucket)
		m.metrics = nil // The read observes its metrics when it ends, so a nil value makes it panic.

		sections, err := m.readIndexSections(ctx, request, IndexRun{{Path: indexPath}})

		require.ErrorContains(t, err, "resolving "+indexPath+": panic: ")
		require.Empty(t, sections)
	})

	t.Run("returns only the sections with a row in the time range of the request", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		before, inside, after := now.Add(-3*time.Hour), now.Add(-30*time.Minute), now.Add(3*time.Hour)
		indexPath := createIndexObject(ctx, t, bucket, []postings.LabelObservation{
			{ObjectPath: "object-a", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(before)},
			{ObjectPath: "object-b", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 2, Time: postings.At(inside)},
			{ObjectPath: "object-c", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 3, Time: postings.At(after)},
		})

		sections, err := newTestObjectMetastore(bucket).readIndexSections(ctx, request, IndexRun{{Path: indexPath}})

		require.NoError(t, err)
		require.Len(t, sections, 1)
		require.Equal(t, "object-b", sections[0].ObjectPath)
		require.Equal(t, inside.UnixNano(), sections[0].Start.UnixNano())
		require.Equal(t, inside.UnixNano(), sections[0].End.UnixNano())
	})

	t.Run("prunes sections on the blooms of structured metadata columns only", func(t *testing.T) {
		builder, err := indexobj.NewBuilder(tenantID, logsobj.BuilderBaseConfig{
			TargetPageSize:    1024 * 1024,
			TargetObjectSize:  10 * 1024 * 1024,
			TargetSectionSize: 128,
		}, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)

		require.NoError(t, err)

		observeLabelPostings(builder, "test-path", 0, 1, labels.FromStrings("app", "foo"), now.Add(-3*time.Hour), 5)
		observeLabelPostings(builder, "test-path", 0, 1, labels.FromStrings("app", "foo"), now.Add(-2*time.Hour), 0)

		// Only traceID has a bloom. The stream label app has none.
		observeBloomPostings(t, builder, "test-path", 0, 1, now.Add(-3*time.Hour), "traceID", "abcd")

		obj, closer, err := builder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { _ = closer.Close() })

		bucket := objstore.NewInMemBucket()

		uploader := uploader.New(uploader.Config{SHAPrefixSize: 2}, NewIndexBucket(bucket), log.NewNopLogger())
		require.NoError(t, uploader.RegisterMetrics(prometheus.NewPedanticRegistry()))

		path, err := uploader.Upload(t.Context(), obj)
		require.NoError(t, err)

		mstore := newTestObjectMetastore(bucket)

		tests := []struct {
			name          string
			matchers      []*labels.Matcher
			predicates    []*labels.Matcher
			expectResults bool
		}{
			{
				name: "returns the section when the predicate is on a stream label without a bloom",
				matchers: []*labels.Matcher{
					labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
				},
				predicates: []*labels.Matcher{
					labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
				},
				expectResults: true,
			},
			{
				name: "returns the section when the bloom of a metadata column holds the predicate value",
				matchers: []*labels.Matcher{
					labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
				},
				predicates: []*labels.Matcher{
					labels.MustNewMatcher(labels.MatchEqual, "traceID", "abcd"),
				},
				expectResults: true,
			},
			{
				name: "returns no section when the bloom of a metadata column lacks the predicate value",
				matchers: []*labels.Matcher{
					labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
				},
				predicates: []*labels.Matcher{
					labels.MustNewMatcher(labels.MatchEqual, "traceID", "not-in-bloom"),
				},
				expectResults: false,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				sections, err := mstore.readIndexSections(ctx, SectionsRequest{
					Start:      now.Add(-4 * time.Hour),
					End:        now.Add(time.Hour),
					Matchers:   tt.matchers,
					Predicates: tt.predicates,
				}, IndexRun{{Path: path}})
				require.NoError(t, err)

				require.Equal(t, tt.expectResults, len(sections) > 0)
			})
		}
	})

	t.Run("prunes sections on the blooms of the columns outside the deny list", func(t *testing.T) {
		buildIndexOfTwoSections := func(t *testing.T, denyList []string) (*ObjectMetastore, string) {
			t.Helper()
			builder, err := indexobj.NewBuilder(tenantID, logsobj.BuilderBaseConfig{
				TargetPageSize:    1024 * 1024,
				TargetObjectSize:  10 * 1024 * 1024,
				TargetSectionSize: 1024 * 1024,
			}, nil, indexobj.NewBuilderMetrics(nil),
				denyList, dataobj.Uncompacted)
			require.NoError(t, err)

			for section, observed := range []string{"1700000000000000001", "1700000000000000002"} {
				s := int64(section)
				observeLabelPostings(builder, "test-path", s, 1, labels.FromStrings("app", "foo"), now.Add(-3*time.Hour), 5)
				observeBloomPostings(t, builder, "test-path", s, 1, now.Add(-3*time.Hour), "observed_timestamp", observed)
				observeBloomPostings(t, builder, "test-path", s, 1, now.Add(-3*time.Hour), "traceID", []string{"abcd", "efgh"}[section])
			}

			obj, closer, err := builder.Flush()
			require.NoError(t, err)
			t.Cleanup(func() { _ = closer.Close() })
			return uploadIndexObject(t, obj)
		}

		sectionsFor := func(t *testing.T, mstore *ObjectMetastore, path string, predicates ...*labels.Matcher) []int64 {
			t.Helper()
			sections, err := mstore.readIndexSections(ctx, SectionsRequest{
				Start:      now.Add(-4 * time.Hour),
				End:        now.Add(time.Hour),
				Matchers:   []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
				Predicates: predicates,
			}, IndexRun{{Path: path}})
			require.NoError(t, err)

			var sectionIndexes []int64
			for _, section := range sections {
				sectionIndexes = append(sectionIndexes, section.SectionIdx)
			}
			return sectionIndexes
		}

		observed := func(value string) *labels.Matcher {
			return labels.MustNewMatcher(labels.MatchEqual, "observed_timestamp", value)
		}
		traceID := func(value string) *labels.Matcher {
			return labels.MustNewMatcher(labels.MatchEqual, "traceID", value)
		}

		t.Run("does not prune sections on a denied column, so no matching line is lost", func(t *testing.T) {
			mstore, path := buildIndexOfTwoSections(t, []string{"observed_timestamp"})

			require.Equal(t, []int64{0}, sectionsFor(t, mstore, path, traceID("abcd")), "pruning on other columns must stay on")
			require.Equal(t, []int64{0, 1}, sectionsFor(t, mstore, path, observed("1700000000000000001")))
			require.Equal(t, []int64{0, 1}, sectionsFor(t, mstore, path, observed("1700000000000000002")))
			require.Equal(t, []int64{0, 1}, sectionsFor(t, mstore, path, observed("1700000000000000003")))
		})

		t.Run("keeps pruning other columns while a denied column is in the same query", func(t *testing.T) {
			mstore, path := buildIndexOfTwoSections(t, []string{"observed_timestamp"})

			require.Equal(t, []int64{1}, sectionsFor(t, mstore, path, observed("1700000000000000001"), traceID("efgh")))
			require.Empty(t, sectionsFor(t, mstore, path, observed("1700000000000000001"), traceID("not-in-bloom")))
		})

		t.Run("prunes on the column when the deny list is empty", func(t *testing.T) {
			mstore, path := buildIndexOfTwoSections(t, nil)

			require.Equal(t, []int64{0}, sectionsFor(t, mstore, path, observed("1700000000000000001")))
			require.Empty(t, sectionsFor(t, mstore, path, observed("1700000000000000003")))
		})
	})
}

func TestObjectMetastore_SectionsFromIndexRun(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	layout := streams.DefaultShardLayout()

	var (
		prodFoo    = labels.FromStrings("app", "foo", "env", "prod")
		devFoo     = labels.FromStrings("app", "foo", "env", "dev")
		stagingFoo = labels.FromStrings("app", "foo", "env", "staging")
		prodBar    = labels.FromStrings("app", "bar", "env", "prod")
	)

	// Two logs sections of two data objects. Only the first one has bloom filters.
	labelsAndBlooms := objstore.NewInMemBucket()
	t.Cleanup(func() { require.NoError(t, labelsAndBlooms.Close()) })
	addObservedIndexObject(t, labelsAndBlooms, func(b *indexobj.Builder) {
		observeLabelPostings(b, "obj-1", 0, 1, prodFoo, now.Add(-100*time.Minute), 1)
		observeLabelPostings(b, "obj-1", 0, 2, devFoo, now.Add(-80*time.Minute), 1)
		observeLabelPostings(b, "obj-1", 0, 3, prodBar, now.Add(-70*time.Minute), 1)
		observeBloomPostings(t, b, "obj-1", 0, 1, now.Add(-100*time.Minute), "traceID", "abcd", "efgh")
		observeBloomPostings(t, b, "obj-1", 0, 1, now.Add(-100*time.Minute), "spanID", "s1")
		observeLabelPostings(b, "obj-2", 0, 1, stagingFoo, now.Add(-50*time.Minute), 1)
		observeLabelPostings(b, "obj-2", 0, 2, prodBar, now.Add(-40*time.Minute), 1)
	})
	labelsAndBloomsStore := newTestObjectMetastore(labelsAndBlooms)

	// One run of two index objects. The labels of a stream sit in different index objects.
	splitRun := newRunMetastore(t,
		runFile{observations: slices.Concat(
			streamObservations(1, "app", "api"),
			streamObservations(2, "app", "api"),
			streamObservations(3, "app", "web"),
		)},
		runFile{observations: slices.Concat(
			streamObservations(1, "env", "prod"),
			streamObservations(2, "env", "dev"),
			streamObservations(3, "env", "prod"),
		)},
	)

	// Stream 1 lies in shard bucket 3 and stream 2 in shard bucket 20. They have different label
	// values, so they have different label rows.
	observe := func(value string, streamID int64, bucket uint32, at time.Time) postings.LabelObservation {
		return postings.LabelObservation{
			ObjectPath: "obj-a", SectionIndex: 0, ColumnName: "app", LabelValue: value,
			StreamID: streamID, Time: postings.At(at), ShardBucket: bucket,
		}
	}
	twoBuckets := objstore.NewInMemBucket()
	t.Cleanup(func() { require.NoError(t, twoBuckets.Close()) })
	createIndexObject(ctx, t, twoBuckets, []postings.LabelObservation{
		observe("foo-1", 1, 3, now.Add(-30*time.Second)),
		observe("foo-2", 2, 20, now.Add(30*time.Second)),
	})
	twoBucketsStore := newTestObjectMetastore(twoBuckets)

	match := func(typ labels.MatchType, name, value string) *labels.Matcher {
		return labels.MustNewMatcher(typ, name, value)
	}
	wide := SectionsRequest{Start: now.Add(-3 * time.Hour), End: now.Add(time.Hour)}
	runWindow := SectionsRequest{Start: runTestTime.Add(-time.Minute), End: runTestTime.Add(2 * time.Minute)}
	withRequest := func(request SectionsRequest, matchers []*labels.Matcher, predicates ...*labels.Matcher) SectionsRequest {
		request.Matchers, request.Predicates = matchers, predicates
		return request
	}
	appFoo := match(labels.MatchEqual, "app", "foo")

	for _, test := range []struct {
		name    string
		store   *ObjectMetastore
		request SectionsRequest
		want    map[string][]int64
	}{
		{
			name:    "lists the same sections as Sections for a matcher and a filter",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{appFoo, match(labels.MatchNotEqual, "env", "dev")}),
			want:    map[string][]int64{"obj-1/0": {1}, "obj-2/0": {1}},
		},
		{
			name:    "lists the same sections as Sections for a regular expression matcher",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{match(labels.MatchRegexp, "app", "foo|bar")}),
			want:    map[string][]int64{"obj-1/0": {1, 2, 3}, "obj-2/0": {1, 2}},
		},
		{
			name:    "lists the same sections as Sections for a filter on a label that no stream has",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{appFoo, match(labels.MatchNotEqual, "region", "eu")}),
			want:    map[string][]int64{"obj-1/0": {1, 2}, "obj-2/0": {1}},
		},
		{
			name:    "lists the same sections as Sections for a matcher that no stream satisfies",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{match(labels.MatchEqual, "app", "missing")}),
			want:    map[string][]int64{},
		},
		{
			name:    "lists the same sections as Sections for an equality predicate that a bloom filter holds",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{appFoo}, match(labels.MatchEqual, "traceID", "abcd")),
			want:    map[string][]int64{"obj-1/0": {1, 2}},
		},
		{
			name:    "lists the same sections as Sections for an equality predicate that no bloom filter holds",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{appFoo}, match(labels.MatchEqual, "traceID", "wxyz")),
			want:    map[string][]int64{},
		},
		{
			name:    "lists the same sections as Sections for a predicate that is not an equality",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{appFoo}, match(labels.MatchRegexp, "traceID", "ab.*")),
			want:    map[string][]int64{"obj-1/0": {1, 2}, "obj-2/0": {1}},
		},
		{
			name:    "lists the same sections as Sections for equality predicates on different label names",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{appFoo}, match(labels.MatchEqual, "traceID", "abcd"), match(labels.MatchEqual, "spanID", "s1")),
			want:    map[string][]int64{"obj-1/0": {1, 2}},
		},
		{
			name:    "lists the same sections as Sections for equality predicates when the second one rejects the sections",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{appFoo}, match(labels.MatchEqual, "traceID", "abcd"), match(labels.MatchEqual, "spanID", "wxyz")),
			want:    map[string][]int64{},
		},
		{
			name:    "lists the same sections as Sections for equality predicates when the first one rejects the sections",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{appFoo}, match(labels.MatchEqual, "traceID", "wxyz"), match(labels.MatchEqual, "spanID", "s1")),
			want:    map[string][]int64{},
		},
		{
			name:    "lists the same sections as Sections for several predicates on one label name when only one is a non-empty equality",
			store:   labelsAndBloomsStore,
			request: withRequest(wide, []*labels.Matcher{appFoo}, match(labels.MatchEqual, "traceID", "abcd"), match(labels.MatchNotEqual, "traceID", "wxyz"), match(labels.MatchEqual, "traceID", "")),
			want:    map[string][]int64{"obj-1/0": {1, 2}},
		},
		{
			name:    "lists the same sections as Sections for matchers whose labels sit in different index objects of the run",
			store:   splitRun,
			request: withRequest(runWindow, []*labels.Matcher{match(labels.MatchEqual, "app", "api"), match(labels.MatchEqual, "env", "prod")}),
			want:    map[string][]int64{"obj-a/0": {1}},
		},
		{
			name:    "lists the same sections as Sections for a filter whose label sits in another index object of the run",
			store:   splitRun,
			request: withRequest(runWindow, []*labels.Matcher{match(labels.MatchEqual, "app", "api"), match(labels.MatchNotEqual, "env", "dev")}),
			want:    map[string][]int64{"obj-a/0": {1}},
		},
		{
			name:    "lists the same sections as Sections for a hash range that covers every shard bucket",
			store:   twoBucketsStore,
			request: withHashRange(withRequest(wide, []*labels.Matcher{match(labels.MatchRegexp, "app", "foo-.*")}), hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 0, To: 31})),
			want:    map[string][]int64{"obj-a/0": {1, 2}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			local, err := test.store.Sections(ctx, test.request)
			require.NoError(t, err)
			got, err := test.store.SectionsFromIndexRun(ctx, test.request, prunedRunOf(ctx, t, test.store, test.request))
			require.NoError(t, err)

			require.Equal(t, test.want, streamsOf(local.Sections))
			require.Equal(t, test.want, resolvedStreamsOf(got))
			for _, section := range local.Sections {
				resolved := sectionStreamsOf(t, got, section.SectionKey)
				require.GreaterOrEqual(t, resolved.MinTimestamp, section.Start.UnixNano(), "start of section %v", section.SectionKey)
				require.LessOrEqual(t, resolved.MaxTimestamp, section.End.UnixNano(), "end of section %v", section.SectionKey)
			}
		})
	}

	t.Run("lists only the streams of the rows in the time window where Sections lists every stream of the logs section", func(t *testing.T) {
		request := withRequest(
			SectionsRequest{Start: now.Add(-45 * time.Second), End: now},
			[]*labels.Matcher{match(labels.MatchRegexp, "app", "foo-.*")},
		)

		local, err := twoBucketsStore.Sections(ctx, request)
		require.NoError(t, err)
		got, err := twoBucketsStore.SectionsFromIndexRun(ctx, request, prunedRunOf(ctx, t, twoBucketsStore, request))
		require.NoError(t, err)

		require.Equal(t, map[string][]int64{"obj-a/0": {1, 2}}, streamsOf(local.Sections))
		require.Equal(t, map[string][]int64{"obj-a/0": {1}}, resolvedStreamsOf(got))
	})

	t.Run("lists only the streams of the rows after the start of the time window", func(t *testing.T) {
		request := withRequest(
			SectionsRequest{Start: now.Add(-15 * time.Second), End: now.Add(time.Minute)},
			[]*labels.Matcher{match(labels.MatchRegexp, "app", "foo-.*")},
		)

		got, err := twoBucketsStore.SectionsFromIndexRun(ctx, request, prunedRunOf(ctx, t, twoBucketsStore, request))
		require.NoError(t, err)

		require.Equal(t, map[string][]int64{"obj-a/0": {2}}, resolvedStreamsOf(got))
	})

	t.Run("lists the streams of the shard buckets of the hash range", func(t *testing.T) {
		request := withHashRange(
			withRequest(wide, []*labels.Matcher{match(labels.MatchRegexp, "app", "foo-.*")}),
			hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 20, To: 20}),
		)

		local, err := twoBucketsStore.Sections(ctx, request)
		require.NoError(t, err)
		got, err := twoBucketsStore.SectionsFromIndexRun(ctx, request, prunedRunOf(ctx, t, twoBucketsStore, request))
		require.NoError(t, err)

		require.Equal(t, map[string][]int64{"obj-a/0": {2}}, streamsOf(local.Sections))
		require.Equal(t, map[string][]int64{"obj-a/0": {2}}, resolvedStreamsOf(got))
	})

	t.Run("reads the shard layout from the index object when the entry records none", func(t *testing.T) {
		sharded := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, sharded.Close()) })
		bucketOf8 := func(objectPath string, bucket uint32) postings.LabelObservation {
			return postings.LabelObservation{
				ObjectPath: objectPath, SectionIndex: 0, ColumnName: "app", LabelValue: "foo",
				StreamID: 1, Time: postings.At(now), ShardBucket: bucket,
			}
		}
		createIndexObject(ctx, t, sharded, []postings.LabelObservation{bucketOf8("obj-lower", 1), bucketOf8("obj-upper", 5)},
			streams.NewLayout(streams.MustShardLayoutFromBuckets(8), nil))
		store := newTestObjectMetastore(sharded)
		request := withHashRange(withRequest(wide, []*labels.Matcher{appFoo}), &streams.HashRange{From: 1 << 63, To: math.MaxUint64})

		got, err := store.SectionsFromIndexRun(ctx, request, prunedRunOf(ctx, t, store, request))
		require.NoError(t, err)

		require.Equal(t, map[string][]int64{"obj-upper/0": {1}}, resolvedStreamsOf(got))
	})

	validRun := prunedRunOf(ctx, t, labelsAndBloomsStore, withRequest(wide, []*labels.Matcher{appFoo}))

	for _, test := range []struct {
		name    string
		ctx     context.Context
		request SectionsRequest
		run     []IndexEntry
		wantErr string
	}{
		{
			name:    "returns an invalid request error when the request has no matcher",
			ctx:     ctx,
			request: wide,
			run:     validRun,
			wantErr: "invalid request: at least one stream matcher is required",
		},
		{
			name:    "returns an invalid request error when the run has no index object",
			ctx:     ctx,
			request: withRequest(wide, []*labels.Matcher{appFoo}),
			wantErr: "invalid request: at least one index object is required",
		},
		{
			name:    "returns an invalid request error when the hash range starts after it ends",
			ctx:     ctx,
			request: withHashRange(withRequest(wide, []*labels.Matcher{appFoo}), &streams.HashRange{From: 5, To: 1}),
			run:     validRun,
			wantErr: "invalid request: invalid hash range [5, 1]",
		},
		{
			name:    "returns an invalid request error when the stream selector has only filters",
			ctx:     ctx,
			request: withRequest(wide, []*labels.Matcher{match(labels.MatchNotEqual, "env", "dev")}),
			run:     validRun,
			wantErr: "invalid request: stream selector requires at least one non-filter matcher",
		},
		{
			name:    "returns an invalid request error when the stream selector has only a match-all selector",
			ctx:     ctx,
			request: withRequest(wide, []*labels.Matcher{match(labels.MatchRegexp, "app", ".*")}),
			run:     validRun,
			wantErr: "invalid request: stream selector requires at least one non-filter matcher",
		},
		{
			name:    "returns an invalid request error when two equality predicates have the same name",
			ctx:     ctx,
			request: withRequest(wide, []*labels.Matcher{appFoo}, match(labels.MatchEqual, "traceID", "a"), match(labels.MatchEqual, "traceID", "b")),
			run:     validRun,
			wantErr: `invalid request: duplicate equal-predicate name "traceID" ("a", "b")`,
		},
		{
			name:    "returns an invalid request error when the context has no tenant",
			ctx:     t.Context(),
			request: withRequest(wide, []*labels.Matcher{appFoo}),
			run:     validRun,
			wantErr: "invalid request: extracting org ID: no org id",
		},
		{
			name:    "returns an invalid request error when the context has more than one tenant",
			ctx:     user.InjectOrgID(t.Context(), "tenant-a|tenant-b"),
			request: withRequest(wide, []*labels.Matcher{appFoo}),
			run:     validRun,
			wantErr: "invalid request: extracting org ID: multiple org IDs present",
		},
		{
			name:    "returns an invalid request error when several index objects are in no run",
			ctx:     ctx,
			request: withRequest(wide, []*labels.Matcher{appFoo}),
			run:     []IndexEntry{{Path: "index-a"}, {Path: "index-b"}},
			wantErr: `invalid request: index object "index-a" is in no run, so it cannot be read with "index-b"`,
		},
		{
			name:    "returns an invalid request error when only the middle index object is in another run",
			ctx:     ctx,
			request: withRequest(wide, []*labels.Matcher{appFoo}),
			run:     []IndexEntry{{Path: "index-a", RunID: 1}, {Path: "index-b", RunID: 2}, {Path: "index-c", RunID: 1}},
			wantErr: `invalid request: index objects "index-a" and "index-b" are not in the same run`,
		},
		{
			name:    "returns an invalid request error when only the last index object is in another run",
			ctx:     ctx,
			request: withRequest(wide, []*labels.Matcher{appFoo}),
			run:     []IndexEntry{{Path: "index-a", RunID: 1}, {Path: "index-b", RunID: 1}, {Path: "index-c", RunID: 2}},
			wantErr: `invalid request: index objects "index-a" and "index-c" are not in the same run`,
		},
		{
			name:    "returns an invalid request error when the index objects have different run IDs",
			ctx:     ctx,
			request: withRequest(wide, []*labels.Matcher{appFoo}),
			run:     []IndexEntry{{Path: "index-a", RunID: 1}, {Path: "index-b", RunID: 2}},
			wantErr: `invalid request: index objects "index-a" and "index-b" are not in the same run`,
		},
		{
			name:    "returns an invalid request error when the index objects have the same run ID in different tables of contents",
			ctx:     ctx,
			request: withRequest(wide, []*labels.Matcher{appFoo}),
			run:     []IndexEntry{{Path: "index-a", RunID: 1, TableOfContentsPath: "toc-a"}, {Path: "index-b", RunID: 1, TableOfContentsPath: "toc-b"}},
			wantErr: `invalid request: index objects "index-a" and "index-b" are not in the same run`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := labelsAndBloomsStore.SectionsFromIndexRun(test.ctx, test.request, test.run)

			require.ErrorIs(t, err, ErrInvalidRequest)
			require.EqualError(t, err, test.wantErr)
		})
	}

	t.Run("returns an error that wraps ErrMixedShardLayouts when the index objects of the run record different shard layouts", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, bucket.Close()) })
		createIndexObject(ctx, t, bucket, []postings.LabelObservation{observe("foo-1", 1, 1, now)})
		createIndexObject(ctx, t, bucket, []postings.LabelObservation{observe("foo-2", 2, 1, now)})
		store := newTestObjectMetastore(bucket)
		request := withRequest(wide, []*labels.Matcher{match(labels.MatchRegexp, "app", "foo-.*")})
		run := slices.Clone(prunedRunOf(ctx, t, store, request))
		require.Len(t, run, 2)
		run[0].RunID, run[1].RunID = 1, 1
		run[0].ShardBuckets = indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(8))
		run[1].ShardBuckets = indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(16))

		_, err := store.SectionsFromIndexRun(ctx, request, run)

		require.ErrorIs(t, err, streams.ErrMixedShardLayouts)
		require.EqualError(t, err, fmt.Sprintf("resolving run 1 of %s [%s %s]: %s: 8 and 16 buckets", run[0].TableOfContentsPath, run[0].Path, run[1].Path, streams.ErrMixedShardLayouts))
	})

	t.Run("returns no section and no error when no index object of the run has a postings section of the tenant", func(t *testing.T) {
		request := withRequest(wide, []*labels.Matcher{appFoo})
		otherTenant := user.InjectOrgID(t.Context(), "other-tenant")

		got, err := labelsAndBloomsStore.SectionsFromIndexRun(otherTenant, request, prunedRunOf(ctx, t, labelsAndBloomsStore, request))

		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("returns an error that wraps ErrCorruptIndex when a label row has a shard bucket span outside the layout", func(t *testing.T) {
		request := withRequest(wide, []*labels.Matcher{match(labels.MatchRegexp, "app", "foo-.*")})
		run := slices.Clone(prunedRunOf(ctx, t, twoBucketsStore, request))
		require.Len(t, run, 1)
		run[0].ShardBuckets = indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(8))

		_, err := twoBucketsStore.SectionsFromIndexRun(ctx, request, run)

		require.ErrorIs(t, err, ErrCorruptIndex)
		require.EqualError(t, err, fmt.Sprintf(`resolving %[1]s: index object %[1]s section 0: corrupt index: label row for the label name "app" in obj-a section 0 has shard bucket span [20, 20], which does not fit the 8 buckets of the layout`, run[0].Path))
	})

	t.Run("names the index object and the section of the postings section that has a corrupt label row", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, bucket.Close()) })
		valid, corrupt := labelsInShardBuckets(t, 0, 7), labelsInShardBuckets(t, 8, 31)
		first := addObservedIndexObject(t, bucket, func(b *indexobj.Builder) {
			observeLabelPostings(b, "obj-1", 0, 1, valid, now, 1)
		})
		second := addObservedIndexObject(t, bucket, func(b *indexobj.Builder) {
			require.NoError(t, b.SetLayout(streams.NewLayout(streams.MustShardLayoutFromBuckets(8), nil)))
			require.NoError(t, b.AppendStat("obj-2", 0, 0, nil, now, now, 1, 1))
			observeLabelPostings(b, "obj-2", 0, 1, corrupt, now, 1)
		})
		store := newTestObjectMetastore(bucket)
		eightBuckets := indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(8))
		run := []IndexEntry{
			{Path: first, TableOfContentsPath: "toc", RunID: 1, ShardBuckets: eightBuckets},
			{Path: second, TableOfContentsPath: "toc", RunID: 1, ShardBuckets: eightBuckets},
		}
		request := withRequest(wide, []*labels.Matcher{match(labels.MatchRegexp, "app", "foo-.*")})
		corruptBucket := streams.DefaultShardLayout().BucketFromLabels(corrupt)

		_, err := store.SectionsFromIndexRun(ctx, request, run)

		require.ErrorIs(t, err, ErrCorruptIndex)
		require.EqualError(t, err, fmt.Sprintf(`resolving run 1 of toc [%s %s]: index object %s section 1: corrupt index: label row for the label name "app" in obj-2 section 0 has shard bucket span [%d, %d], which does not fit the 8 buckets of the layout`, first, second, second, corruptBucket, corruptBucket))
	})

	t.Run("names the index object when its shard layout cannot be read", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, bucket.Close()) })
		path := createIndexObject(ctx, t, bucket,
			[]postings.LabelObservation{{ObjectPath: "obj-1", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now), ShardBucket: 1}},
			streams.NewLayout(streams.MustShardLayoutFromBuckets(8), nil), streams.NewLayout(streams.MustShardLayoutFromBuckets(16), nil))
		store := newTestObjectMetastore(bucket)
		request := withRequest(wide, []*labels.Matcher{appFoo})

		_, err := store.SectionsFromIndexRun(ctx, request, prunedRunOf(ctx, t, store, request))

		require.ErrorIs(t, err, indexobj.ErrMixedLayouts)
		require.ErrorContains(t, err, fmt.Sprintf("resolving %[1]s: reading the shard layout of index object %[1]s: ", path))
	})

	t.Run("names the run when an index object of the run cannot be read", func(t *testing.T) {
		store := newRunMetastore(t,
			runFile{observations: streamObservations(1, "app", "api")},
			runFile{observations: streamObservations(1, "env", "prod"), missing: true},
		)
		request := withRequest(runWindow, []*labels.Matcher{match(labels.MatchEqual, "app", "api")})
		indexes, err := store.GetIndexes(ctx, GetIndexesRequest{Start: request.Start, End: request.End})
		require.NoError(t, err)
		require.Len(t, indexes.Indexes, 2)
		first, second := indexes.Indexes[0], indexes.Indexes[1]

		_, err = store.SectionsFromIndexRun(ctx, request, indexes.Indexes)

		require.ErrorContains(t, err, fmt.Sprintf("resolving run %d of %s [%s %s]: prepare obj %s: ", first.RunID, first.TableOfContentsPath, first.Path, second.Path, second.Path))
	})

	t.Run("returns an error that wraps the cancellation when the context is canceled", func(t *testing.T) {
		request := withRequest(wide, []*labels.Matcher{appFoo})
		run := prunedRunOf(ctx, t, labelsAndBloomsStore, request)
		canceled, cancel := context.WithCancel(ctx)
		cancel()

		_, err := labelsAndBloomsStore.SectionsFromIndexRun(canceled, request, run)

		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("records the sections that the equality predicates checked and pruned, and the sections with an ambiguous predicate", func(t *testing.T) {
		traceID := func(value string) *labels.Matcher { return match(labels.MatchEqual, "traceID", value) }
		for _, test := range []struct {
			name       string
			predicates []*labels.Matcher
			want       [3]int64
		}{
			{
				name:       "counts the section that a bloom filter removes as pruned",
				predicates: []*labels.Matcher{traceID("abcd")},
				want:       [3]int64{2, 1, 0},
			},
			{
				name:       "counts every section as pruned when no bloom filter holds the value",
				predicates: []*labels.Matcher{traceID("wxyz")},
				want:       [3]int64{2, 2, 0},
			},
			{
				name:       "counts the sections that have an ambiguous predicate",
				predicates: []*labels.Matcher{match(labels.MatchEqual, "env", "prod")},
				want:       [3]int64{2, 0, 2},
			},
			{
				name:       "counts the section that has one ambiguous predicate and one predicate that passes by bloom hit",
				predicates: []*labels.Matcher{match(labels.MatchEqual, "env", "prod"), traceID("abcd")},
				want:       [3]int64{2, 1, 1},
			},
			{
				name:       "records nothing when no predicate is an equality with a value",
				predicates: []*labels.Matcher{match(labels.MatchRegexp, "traceID", "ab.*"), match(labels.MatchEqual, "traceID", "")},
				want:       [3]int64{},
			},
			{
				name:       "records nothing when the request has no predicate",
				predicates: nil,
				want:       [3]int64{},
			},
		} {
			t.Run(test.name, func(t *testing.T) {
				request := withRequest(wide, []*labels.Matcher{appFoo}, test.predicates...)
				run := prunedRunOf(ctx, t, labelsAndBloomsStore, request)
				regionCtx, recorded := xcaptest.NewRegion(t)

				sections, err := labelsAndBloomsStore.SectionsFromIndexRun(user.InjectOrgID(regionCtx, tenantID), request, run)

				require.NoError(t, err)
				got := [3]int64{recorded(StatMetastoreBloomSectionsChecked), recorded(StatMetastoreBloomSectionsPruned), recorded(StatMetastoreBloomSectionsAmbiguous)}
				require.Equal(t, test.want, got, "checked, pruned and ambiguous sections")
				if got[0] > 0 {
					require.Len(t, sections, int(got[0]-got[1]), "the sections that the call returns are the checked sections that were not pruned")
				}
			})
		}

		t.Run("counts a section once when the hash range covers several shard buckets that list it", func(t *testing.T) {
			request := withRequest(wide, []*labels.Matcher{match(labels.MatchRegexp, "app", "foo-.*")}, match(labels.MatchEqual, "traceID", "abcd"))
			run := prunedRunOf(ctx, t, twoBucketsStore, request)
			regionCtx, recorded := xcaptest.NewRegion(t)

			_, err := twoBucketsStore.SectionsFromIndexRun(user.InjectOrgID(regionCtx, tenantID), request, run)

			require.NoError(t, err)
			require.Equal(t, int64(1), recorded(StatMetastoreBloomSectionsChecked), "the section has streams in two shard buckets")
			require.Equal(t, int64(1), recorded(StatMetastoreBloomSectionsPruned))
		})
	})

	t.Run("with a sections resolver cache", func(t *testing.T) {
		cacheConfig := Config{SectionsResolverCache: SectionsResolverCacheConfig{Enabled: true, MaxMemoryBytes: 1 << 30, ResolveTimeout: time.Minute}}
		traceID := func(value string) *labels.Matcher { return match(labels.MatchEqual, "traceID", value) }
		fooApps := []*labels.Matcher{match(labels.MatchRegexp, "app", "foo-.*")}
		opened := func(recorded func(xcap.Statistic) int64) int64 {
			return recorded(dataobj.StatObjectsOpenedCompacted) + recorded(dataobj.StatObjectsOpenedUncompacted)
		}

		t.Run("lists the same sections as without it, reads no index object for a repeated request, and counts its index objects as resolved from the cache", func(t *testing.T) {
			recording := &getRecordingBucket{Bucket: labelsAndBlooms}
			cached := newTestObjectMetastoreWithConfig(recording, cacheConfig)
			request := withRequest(wide, []*labels.Matcher{appFoo, match(labels.MatchNotEqual, "env", "dev")}, traceID("abcd"))
			run := prunedRunOf(ctx, t, cached, request)
			want, err := labelsAndBloomsStore.SectionsFromIndexRun(ctx, request, run)
			require.NoError(t, err)
			require.NotEmpty(t, want)

			firstCtx, firstRecorded := xcaptest.NewRegion(t)
			first, err := cached.SectionsFromIndexRun(user.InjectOrgID(firstCtx, tenantID), request, run)
			require.NoError(t, err)
			reads := recording.rangeReads.Load()
			secondCtx, secondRecorded := xcaptest.NewRegion(t)
			second, err := cached.SectionsFromIndexRun(user.InjectOrgID(secondCtx, tenantID), request, run)
			require.NoError(t, err)

			requireSameSections(t, want, first)
			requireSameSections(t, want, second)
			require.Positive(t, reads)
			require.Equal(t, reads, recording.rangeReads.Load())
			// The request makes two lookups: one for the matches and one for the equality predicate.
			lookupsOfRequest := int64(2 * len(run))
			require.Equal(t, lookupsOfRequest, opened(firstRecorded), "each lookup that reads opens the index objects of the run")
			require.Zero(t, firstRecorded(StatMetastoreIndexObjectsResolvedFromCache))
			require.Positive(t, firstRecorded(bucketstat.StatObjectBytesDownloaded))
			require.Zero(t, opened(secondRecorded))
			require.Zero(t, secondRecorded(bucketstat.StatObjectBytesDownloaded))
			require.Equal(t, lookupsOfRequest, secondRecorded(StatMetastoreIndexObjectsResolvedFromCache), "each lookup that the cache answers counts the index objects of the run")
			for _, stat := range []xcap.Statistic{StatMetastoreBloomSectionsChecked, StatMetastoreBloomSectionsPruned} {
				require.Positive(t, firstRecorded(stat), stat.Name())
				require.Equal(t, firstRecorded(stat), secondRecorded(stat), "%s does not depend on the state of the cache", stat.Name())
			}
		})

		t.Run("reads no index object for requests with another time window or another hash range, and counts their index objects as resolved from the cache", func(t *testing.T) {
			recording := &getRecordingBucket{Bucket: twoBuckets}
			cached := newTestObjectMetastoreWithConfig(recording, cacheConfig)
			requests := []SectionsRequest{
				withRequest(wide, fooApps),
				withRequest(SectionsRequest{Start: now.Add(-45 * time.Second), End: now}, fooApps),
				withHashRange(withRequest(wide, fooApps), hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 16, To: 31})),
				withHashRange(withRequest(SectionsRequest{Start: now.Add(-10 * time.Second), End: now.Add(time.Minute)}, fooApps), hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 0, To: 7})),
			}
			run := prunedRunOf(ctx, t, cached, requests[0])
			wanted := make([][]SectionStreams, len(requests))
			for i, request := range requests {
				var err error
				wanted[i], err = twoBucketsStore.SectionsFromIndexRun(ctx, request, run)
				require.NoError(t, err)
			}

			var reads int64
			for i, request := range requests {
				regionCtx, recorded := xcaptest.NewRegion(t)
				got, err := cached.SectionsFromIndexRun(user.InjectOrgID(regionCtx, tenantID), request, run)
				require.NoError(t, err)

				requireSameSections(t, wanted[i], got)
				if i == 0 {
					reads = recording.rangeReads.Load()
					require.Positive(t, reads)
					require.Equal(t, int64(len(run)), opened(recorded), "the first request opens the index objects of the run once")
					require.Zero(t, recorded(StatMetastoreIndexObjectsResolvedFromCache))
				} else {
					require.Zero(t, opened(recorded))
					require.Equal(t, int64(len(run)), recorded(StatMetastoreIndexObjectsResolvedFromCache), "the cache answers the matches, so the request counts the index objects of the run")
				}
			}
			require.Equal(t, reads, recording.rangeReads.Load())
		})

		t.Run("reports the same bloom counts as without it for requests with another time window or another hash range", func(t *testing.T) {
			cached := newTestObjectMetastoreWithConfig(twoBuckets, cacheConfig)
			windows := []SectionsRequest{
				wide,
				{Start: now.Add(-45 * time.Second), End: now},
				withHashRange(wide, hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 16, To: 31})),
				withHashRange(SectionsRequest{Start: now.Add(-10 * time.Second), End: now.Add(time.Minute)}, hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 0, To: 7})),
			}
			countsOf := func(store *ObjectMetastore, request SectionsRequest, run IndexRun) [3]int64 {
				regionCtx, recorded := xcaptest.NewRegion(t)
				_, err := store.SectionsFromIndexRun(user.InjectOrgID(regionCtx, tenantID), request, run)
				require.NoError(t, err)
				return [3]int64{recorded(StatMetastoreBloomSectionsChecked), recorded(StatMetastoreBloomSectionsPruned), recorded(StatMetastoreBloomSectionsAmbiguous)}
			}

			for _, test := range []struct {
				name      string
				predicate *labels.Matcher
				counted   int
			}{
				{name: "counts the sections that have an ambiguous predicate as without the cache", predicate: match(labels.MatchEqual, "app", "foo-1"), counted: 2},
				{name: "counts the sections that a bloom filter removes as without the cache", predicate: traceID("abcd"), counted: 1},
			} {
				t.Run(test.name, func(t *testing.T) {
					var counted int64
					for _, window := range windows {
						request := withRequest(window, fooApps, test.predicate)
						run := prunedRunOf(ctx, t, cached, request)

						got := countsOf(cached, request, run)

						require.Equal(t, countsOf(twoBucketsStore, request, run), got)
						counted += got[test.counted]
					}
					require.Positive(t, counted, "the requests count at least one section")
				})
			}
		})

		t.Run("reuses the matches for requests with other predicates, and the admission for requests with other matchers", func(t *testing.T) {
			cached := newTestObjectMetastoreWithConfig(labelsAndBlooms, cacheConfig)
			for _, test := range []struct {
				matchers   []*labels.Matcher
				predicates []*labels.Matcher
			}{
				{[]*labels.Matcher{appFoo}, []*labels.Matcher{traceID("abcd")}},
				{[]*labels.Matcher{appFoo}, []*labels.Matcher{traceID("efgh")}},
				{[]*labels.Matcher{appFoo}, []*labels.Matcher{traceID("abcd"), match(labels.MatchEqual, "spanID", "s1")}},
				{[]*labels.Matcher{match(labels.MatchEqual, "app", "bar")}, []*labels.Matcher{traceID("abcd")}},
			} {
				request := withRequest(wide, test.matchers, test.predicates...)
				run := prunedRunOf(ctx, t, cached, request)
				want, err := labelsAndBloomsStore.SectionsFromIndexRun(ctx, request, run)
				require.NoError(t, err)

				got, err := cached.SectionsFromIndexRun(ctx, request, run)

				require.NoError(t, err)
				requireSameSections(t, want, got)
			}
			require.Equal(t, 2.0, testutil.ToFloat64(cached.sectionsResolverCache.lookups.WithLabelValues("matches", "miss")), "app=foo and app=bar")
			require.Equal(t, 2.0, testutil.ToFloat64(cached.sectionsResolverCache.lookups.WithLabelValues("matches", "hit")))
			require.Equal(t, 3.0, testutil.ToFloat64(cached.sectionsResolverCache.lookups.WithLabelValues("admission", "miss")), "traceID=abcd, traceID=efgh and spanID=s1")
			require.Equal(t, 2.0, testutil.ToFloat64(cached.sectionsResolverCache.lookups.WithLabelValues("admission", "hit")))
		})

		t.Run("keeps the sections of a tenant apart from the sections of another tenant", func(t *testing.T) {
			cached := newTestObjectMetastoreWithConfig(labelsAndBlooms, cacheConfig)
			request := withRequest(wide, []*labels.Matcher{appFoo})
			run := prunedRunOf(ctx, t, cached, request)
			otherTenant := user.InjectOrgID(t.Context(), "other-tenant")

			owner, err := cached.SectionsFromIndexRun(ctx, request, run)
			require.NoError(t, err)
			stranger, err := cached.SectionsFromIndexRun(otherTenant, request, run)
			require.NoError(t, err)
			ownerAgain, err := cached.SectionsFromIndexRun(ctx, request, run)
			require.NoError(t, err)

			require.NotEmpty(t, owner)
			require.Empty(t, stranger)
			requireSameSections(t, owner, ownerAgain)
		})

		t.Run("keeps the sections of an index run apart from the sections of another index run", func(t *testing.T) {
			bucket := objstore.NewInMemBucket()
			t.Cleanup(func() { require.NoError(t, bucket.Close()) })
			first := addObservedIndexObject(t, bucket, func(b *indexobj.Builder) {
				observeLabelPostings(b, "obj-1", 0, 1, prodFoo, now, 1)
				observeBloomPostings(t, b, "obj-1", 0, 1, now, "traceID", "abcd")
			})
			second := addObservedIndexObject(t, bucket, func(b *indexobj.Builder) {
				observeLabelPostings(b, "obj-2", 0, 1, prodFoo, now, 1)
				observeBloomPostings(t, b, "obj-2", 0, 1, now, "traceID", "abcd")
			})
			cached := newTestObjectMetastoreWithConfig(bucket, cacheConfig)
			request := withRequest(wide, []*labels.Matcher{appFoo}, traceID("abcd"))

			gotFirst, err := cached.SectionsFromIndexRun(ctx, request, []IndexEntry{{Path: first, TableOfContentsPath: "toc", RunID: 1}})
			require.NoError(t, err)
			gotSecond, err := cached.SectionsFromIndexRun(ctx, request, []IndexEntry{{Path: second, TableOfContentsPath: "toc", RunID: 2}})
			require.NoError(t, err)

			require.Equal(t, map[string][]int64{"obj-1/0": {1}}, resolvedStreamsOf(gotFirst))
			require.Equal(t, map[string][]int64{"obj-2/0": {1}}, resolvedStreamsOf(gotSecond))
		})

		t.Run("keeps the admission of a predicate for a tenant apart from the admission for another tenant", func(t *testing.T) {
			bucket := objstore.NewInMemBucket()
			t.Cleanup(func() { require.NoError(t, bucket.Close()) })
			observe := func(objectPath string) []postings.LabelObservation {
				return []postings.LabelObservation{
					{ObjectPath: objectPath, SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
					{ObjectPath: objectPath, SectionIndex: 0, ColumnName: "traceID", LabelValue: "x", StreamID: 1, Time: postings.At(now)},
				}
			}
			otherTenant := user.InjectOrgID(t.Context(), "other-tenant")
			first := createIndexObject(ctx, t, bucket, observe("obj-1"))
			otherTenantObject, closeObject := buildIndexObject(t, "other-tenant", observe("obj-2"))
			t.Cleanup(closeObject)
			second := uploadAndRegisterIndexObject(otherTenant, t, NewIndexBucket(bucket), otherTenantObject)
			run := []IndexEntry{{Path: first, TableOfContentsPath: "toc", RunID: 1}, {Path: second, TableOfContentsPath: "toc", RunID: 1}}
			request := withRequest(wide, []*labels.Matcher{appFoo}, traceID("abcd"))
			cached := newTestObjectMetastoreWithConfig(bucket, cacheConfig)

			stranger, err := cached.SectionsFromIndexRun(otherTenant, request, run)
			require.NoError(t, err)
			owner, err := cached.SectionsFromIndexRun(ctx, request, run)
			require.NoError(t, err)

			require.Equal(t, map[string][]int64{"obj-2/0": {1}}, resolvedStreamsOf(stranger))
			require.Equal(t, map[string][]int64{"obj-1/0": {1}}, resolvedStreamsOf(owner))
		})

		t.Run("returns no section and no error for an index run without a postings section of the tenant, whatever the predicate and the hash range", func(t *testing.T) {
			cached := newTestObjectMetastoreWithConfig(labelsAndBlooms, cacheConfig)
			request := withHashRange(withRequest(wide, []*labels.Matcher{appFoo}, traceID("abcd")), hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 0, To: 3}))
			run := prunedRunOf(ctx, t, cached, request)
			otherTenant := user.InjectOrgID(t.Context(), "other-tenant")

			for _, store := range []*ObjectMetastore{labelsAndBloomsStore, cached, cached} {
				got, err := store.SectionsFromIndexRun(otherTenant, request, run)

				require.NoError(t, err)
				require.Nil(t, got)
			}
		})

		t.Run("does not let a request change the values that the next requests share", func(t *testing.T) {
			cached := newTestObjectMetastoreWithConfig(twoBuckets, cacheConfig)
			for _, hashRange := range []*streams.HashRange{
				nil,
				hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 0, To: 7}),
				hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 0, To: 31}),
			} {
				request := withHashRange(withRequest(wide, fooApps), hashRange)
				run := prunedRunOf(ctx, t, cached, request)
				want, err := twoBucketsStore.SectionsFromIndexRun(ctx, request, run)
				require.NoError(t, err)

				first, err := cached.SectionsFromIndexRun(ctx, request, run)
				require.NoError(t, err)
				for i := range first {
					streamBitmap := &first[i].StreamBitmap
					for bit := range streamBitmap.Len() {
						streamBitmap.Set(bit, !streamBitmap.Get(bit))
					}
				}
				second, err := cached.SectionsFromIndexRun(ctx, request, run)
				require.NoError(t, err)

				requireSameSections(t, want, second)
			}
		})

		t.Run("returns an error that wraps ErrCorruptIndex and keeps nothing when the recorded shard layout is too small for a label row", func(t *testing.T) {
			cached := newTestObjectMetastoreWithConfig(twoBuckets, cacheConfig)
			request := withRequest(wide, fooApps, traceID("abcd"))
			run := slices.Clone(prunedRunOf(ctx, t, cached, request))
			run[0].ShardBuckets = indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(8))

			for range 2 {
				_, err := cached.SectionsFromIndexRun(ctx, request, run)
				require.ErrorIs(t, err, ErrCorruptIndex)
			}

			require.Equal(t, 2.0, testutil.ToFloat64(cached.sectionsResolverCache.lookups.WithLabelValues("matches", "miss")))
			require.Zero(t, testutil.ToFloat64(cached.sectionsResolverCache.lookups.WithLabelValues("matches", "hit")))
		})

		t.Run("does not keep the result of a failed read, and counts no index object as resolved from the cache for the failed lookup", func(t *testing.T) {
			gated := newGatedBucket(labelsAndBlooms)
			cached := newTestObjectMetastoreWithConfig(gated, cacheConfig)
			request := withRequest(wide, []*labels.Matcher{appFoo})
			run := prunedRunOf(ctx, t, cached, request)
			failure := errors.New("object store is down")
			gated.hold(run[0].Path, failure).open()
			regionCtx, recorded := xcaptest.NewRegion(t)

			_, err := cached.SectionsFromIndexRun(user.InjectOrgID(regionCtx, tenantID), request, run)
			require.ErrorIs(t, err, failure)
			require.ErrorContains(t, err, "object store is down")
			gated.hold(run[0].Path, nil).open()
			got, err := cached.SectionsFromIndexRun(user.InjectOrgID(regionCtx, tenantID), request, run)

			require.NoError(t, err)
			require.NotEmpty(t, got)
			require.Zero(t, recorded(StatMetastoreIndexObjectsResolvedFromCache))
			require.Positive(t, opened(recorded), "the retry loads the value again, so it opens the index objects")
			require.Equal(t, 2.0, testutil.ToFloat64(cached.sectionsResolverCache.lookups.WithLabelValues("matches", "miss")))
			require.Zero(t, testutil.ToFloat64(cached.sectionsResolverCache.lookups.WithLabelValues("matches", "hit")))
		})

		t.Run("keeps the matches and the admission that a call started, when the call ends and its arguments change", func(t *testing.T) {
			gated := newGatedBucket(labelsAndBlooms)
			cached := newTestObjectMetastoreWithConfig(gated, cacheConfig)
			matchers := []*labels.Matcher{appFoo}
			request := withRequest(wide, matchers, traceID("abcd"))
			run := prunedRunOf(ctx, t, cached, request)
			want, err := labelsAndBloomsStore.SectionsFromIndexRun(ctx, request, run)
			require.NoError(t, err)
			gate := gated.hold(run[0].Path, nil)

			leaving, cancel := context.WithCancel(ctx)
			var wg sync.WaitGroup
			wg.Go(func() {
				_, err := cached.SectionsFromIndexRun(leaving, request, run)
				require.ErrorIs(t, err, context.Canceled)
			})
			gate.waitUntilHeld(t)
			cancel()
			wg.Wait()
			matchers[0] = match(labels.MatchEqual, "app", "bar")
			gate.open()
			require.Eventually(t, func() bool {
				return loadCount(t, cached.sectionsResolverCache, "matches", "success") == 1 && loadCount(t, cached.sectionsResolverCache, "admission", "success") == 1
			}, 10*time.Second, time.Millisecond)

			got, err := cached.SectionsFromIndexRun(ctx, withRequest(wide, []*labels.Matcher{appFoo}, traceID("abcd")), run)

			require.NoError(t, err)
			requireSameSections(t, want, got)
			require.Equal(t, 1.0, testutil.ToFloat64(cached.sectionsResolverCache.lookups.WithLabelValues("matches", "miss")))
			require.Equal(t, 1.0, testutil.ToFloat64(cached.sectionsResolverCache.lookups.WithLabelValues("admission", "miss")))
		})

		t.Run("exports the metrics of the cache and logs a load that failed", func(t *testing.T) {
			gated := newGatedBucket(labelsAndBlooms)
			reg := prometheus.NewRegistry()
			var logs bytes.Buffer
			cached := NewObjectMetastore(gated, cacheConfig, log.NewLogfmtLogger(&logs), reg)
			request := withRequest(wide, []*labels.Matcher{appFoo})
			run := prunedRunOf(ctx, t, cached, request)
			gated.hold(run[0].Path, errors.New("object store is down")).open()

			_, err := cached.SectionsFromIndexRun(ctx, request, run)

			require.ErrorContains(t, err, "object store is down")
			metrics, err := testutil.GatherAndCount(reg, "loki_metastore_sections_resolver_cache_lookups_total")
			require.NoError(t, err)
			require.Positive(t, metrics)
			require.Contains(t, logs.String(), "the sections resolver cache failed to load a value")
		})

		for _, test := range []struct {
			name   string
			config SectionsResolverCacheConfig
		}{
			{name: "the size limit holds no value", config: SectionsResolverCacheConfig{Enabled: true, MaxMemoryBytes: 1, ResolveTimeout: time.Minute}},
		} {
			t.Run("reads the index objects again for a repeated request when "+test.name, func(t *testing.T) {
				recording := &getRecordingBucket{Bucket: labelsAndBlooms}
				cached := newTestObjectMetastoreWithConfig(recording, Config{SectionsResolverCache: test.config})
				request := withRequest(wide, []*labels.Matcher{appFoo})
				run := prunedRunOf(ctx, t, cached, request)

				_, err := cached.SectionsFromIndexRun(ctx, request, run)
				require.NoError(t, err)
				reads := recording.rangeReads.Load()
				_, err = cached.SectionsFromIndexRun(ctx, request, run)
				require.NoError(t, err)

				require.Greater(t, recording.rangeReads.Load(), reads)
			})
		}
	})
}

func TestObjectMetastore_openIndexObjects(t *testing.T) {
	t.Run("keeps the path of each entry", func(t *testing.T) {
		ctx := user.InjectOrgID(t.Context(), tenantID)
		bucket := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, bucket.Close()) })
		first := createIndexObject(ctx, t, bucket, []postings.LabelObservation{{ObjectPath: "obj-1", SectionIndex: 0, ColumnName: "app", LabelValue: "a", StreamID: 1, Time: postings.At(now)}})
		second := createIndexObject(ctx, t, bucket, []postings.LabelObservation{{ObjectPath: "obj-2", SectionIndex: 0, ColumnName: "app", LabelValue: "b", StreamID: 1, Time: postings.At(now)}})
		store := newTestObjectMetastore(bucket)

		objects, err := store.openIndexObjects(ctx, []IndexEntry{{Path: second}, {Path: first}}, indexPrefetchBytes)

		require.NoError(t, err)
		require.Equal(t, []string{second, first}, []string{objects[0].path, objects[1].path})
	})
}

func TestNewIndexBucket(t *testing.T) {
	t.Run("writes objects under the index/v0 prefix of the wrapped bucket", func(t *testing.T) {
		underlying := objstore.NewInMemBucket()

		require.NoError(t, NewIndexBucket(underlying).Upload(t.Context(), "tocs/a", strings.NewReader("toc")))

		require.Equal(t, "toc", readObject(t, underlying, "index/v0/tocs/a"))
	})

	t.Run("reads objects stored under the index/v0 prefix of the wrapped bucket", func(t *testing.T) {
		underlying := objstore.NewInMemBucket()
		require.NoError(t, underlying.Upload(t.Context(), "index/v0/indexes/b", strings.NewReader("index")))

		require.Equal(t, "index", readObject(t, NewIndexBucket(underlying), "indexes/b"))
	})
}

func TestNewObjectMetastore(t *testing.T) {
	var (
		request      = GetIndexesRequest{Start: now.Add(-time.Hour), End: now.Add(time.Hour)}
		observations = []postings.LabelObservation{{
			ObjectPath: "test-path", SectionIndex: 0, ColumnName: "app", LabelValue: "foo",
			StreamID: 1, Time: postings.At(now),
		}}
		tocPath = TableOfContentsPath(tenantID, tocTestWindow)
		data    = newTOCBytes(t, tenantID, indexpointers.IndexPointer{Path: "index/a", StartTs: tocTestWindow, EndTs: tocTestWindow.Add(time.Hour)})
	)

	newTOCBucket := func(t *testing.T) *tocTestBucket {
		t.Helper()
		bucket := newTOCTestBucket()
		bucket.upload(t, IndexStoragePrefix+"/"+tocPath, data)
		return bucket
	}

	newResolverConfig := func() Config {
		cfg := Config{TOCResolver: testResolverConfig()}
		cfg.TOCResolver.RefreshInterval = 50 * time.Millisecond
		return cfg
	}

	t.Run("builds the sections resolver cache only when the config enables it", func(t *testing.T) {
		enabled := Config{SectionsResolverCache: SectionsResolverCacheConfig{Enabled: true, MaxMemoryBytes: 1 << 20, ResolveTimeout: time.Minute}}
		disabled := Config{SectionsResolverCache: SectionsResolverCacheConfig{Enabled: false, MaxMemoryBytes: 1 << 20, ResolveTimeout: time.Minute}}

		require.NotNil(t, NewObjectMetastore(objstore.NewInMemBucket(), enabled, nil, prometheus.NewRegistry()).sectionsResolverCache)
		require.Nil(t, NewObjectMetastore(objstore.NewInMemBucket(), disabled, nil, prometheus.NewRegistry()).sectionsResolverCache)
	})

	t.Run("resolves index objects stored under the index/v0 prefix of the bucket", func(t *testing.T) {
		ctx := user.InjectOrgID(t.Context(), tenantID)
		bucket := objstore.NewInMemBucket()
		path := createIndexObject(ctx, t, bucket, observations)

		resp, err := NewObjectMetastore(bucket, Config{}, log.NewNopLogger(), prometheus.NewRegistry()).GetIndexes(ctx, request)
		require.NoError(t, err)
		require.Len(t, resp.Indexes, 1)
		require.Equal(t, path, resp.Indexes[0].Path)
	})

	t.Run("resolves no index objects stored at the root of the bucket", func(t *testing.T) {
		ctx := user.InjectOrgID(t.Context(), tenantID)
		bucket := objstore.NewInMemBucket()
		obj, closer := buildIndexObject(t, tenantID, observations)
		t.Cleanup(closer)
		uploadAndRegisterIndexObject(ctx, t, bucket, obj)

		resp, err := NewObjectMetastore(bucket, Config{}, log.NewNopLogger(), prometheus.NewRegistry()).GetIndexes(ctx, request)
		require.NoError(t, err)
		require.Empty(t, resp.Indexes)
	})

	t.Run("reads the ToCs under the index storage prefix and scopes the keys of the shared cache to it", func(t *testing.T) {
		ctx := user.InjectOrgID(t.Context(), tenantID)
		mock := cache.NewMockCache()
		clock := newTestClock()
		bucket := newTOCBucket(t)
		m := NewObjectMetastore(bucket, newResolverConfig(), nil, prometheus.NewPedanticRegistry(),
			WithTOCResolverCache(newTestMetadataCache(mock, 0)))
		m.tocResolver.now = clock.Now

		entries, err := m.listObjects(ctx, tocPath, tocTestWindow, tocTestWindow.Add(time.Hour))
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, 1, bucket.reads(IndexStoragePrefix+"/"+tocPath))
		clock.Advance(time.Minute)
		m.tocResolver.refreshTOCs(t.Context())

		require.Len(t, mock.GetInternal(), 1)
		for key := range mock.GetInternal() {
			require.True(t, strings.HasSuffix(key, ":"+IndexStoragePrefix+"/"+tocPath), key)
		}
	})

	t.Run("refreshes the ToCs of its resolver while it runs and stops refreshing when it stops", func(t *testing.T) {
		bucket := newTOCBucket(t)
		m := NewObjectMetastore(bucket, newResolverConfig(), nil, prometheus.NewPedanticRegistry())
		_, err := m.tocResolver.ReadTOC(t.Context(), tocPath)
		require.NoError(t, err)

		require.NoError(t, services.StartAndAwaitRunning(t.Context(), m))
		require.Eventually(t, func() bool { return bucket.reads(IndexStoragePrefix+"/"+tocPath) >= 3 }, 10*time.Second, 10*time.Millisecond)

		require.NoError(t, services.StopAndAwaitTerminated(t.Context(), m))
		reads := bucket.reads(IndexStoragePrefix + "/" + tocPath)
		time.Sleep(200 * time.Millisecond)
		require.Equal(t, reads, bucket.reads(IndexStoragePrefix+"/"+tocPath), "a stopped metastore does not refresh")
	})
}

// newTestMetastore returns a metastore over bucket, the registry of its metrics and the buffer that
// receives its logs. Several goroutines of one resolution can log, so the buffer sits behind a lock.
// Read the buffer after the resolution ends.
func newTestMetastore(bucket objstore.Bucket) (*ObjectMetastore, *prometheus.Registry, *bytes.Buffer) {
	reg := prometheus.NewRegistry()
	logs := bytes.NewBuffer(nil)
	logger := log.NewLogfmtLogger(log.NewSyncWriter(logs))
	return NewObjectMetastore(bucket, Config{}, logger, reg), reg, logs
}

// createIndexObject uploads an index object under the index prefix of bucket. The object has one
// postings section and one stats section for each of layouts. It adds the object to the ToC and
// returns its path. With no layouts, the index object has no stats section.
func createIndexObject(ctx context.Context, t testing.TB, bucket objstore.Bucket, observations []postings.LabelObservation, layouts ...streams.Layout) string {
	t.Helper()

	obj, closer := buildIndexObject(t, tenantID, observations, layouts...)
	t.Cleanup(closer)
	return uploadAndRegisterIndexObject(ctx, t, NewIndexBucket(bucket), obj)
}

// uploadAndRegisterIndexObject uploads obj to bucket, adds it to the ToC, and returns its path.
func uploadAndRegisterIndexObject(ctx context.Context, t testing.TB, bucket objstore.Bucket, obj *dataobj.Object) string {
	t.Helper()

	up := uploader.New(uploader.Config{SHAPrefixSize: 2}, bucket, log.NewNopLogger())
	require.NoError(t, up.RegisterMetrics(prometheus.NewPedanticRegistry()))
	path, err := up.Upload(ctx, obj)
	require.NoError(t, err)

	toc := NewTableOfContentsWriter(bucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	require.NoError(t, toc.WriteEntry(ctx, tenantID, TableOfContentsEntry{
		Path:      path,
		StartTime: now.Add(-time.Minute),
		EndTime:   now.Add(time.Minute),
	}))
	return path
}

// buildIndexObject builds an index object that holds a tenant postings section with the given label
// postings and one tenant stats section for each of layouts. A stats section records its layout, as
// the index builder writes it. With no layouts, the object has no stats section. observations must
// not be empty when layouts is not.
func buildIndexObject(t testing.TB, tenant string, observations []postings.LabelObservation, layouts ...streams.Layout) (*dataobj.Object, func()) {
	t.Helper()

	postingsBuilder := postings.NewBuilder(nil, 0, 0, 1<<20)
	postingsBuilder.SetTenant(tenant)
	for _, observation := range observations {
		postingsBuilder.ObserveLabelPosting(observation)
	}

	objBuilder := dataobj.NewBuilder(nil)
	require.NoError(t, objBuilder.Append(postingsBuilder))
	for i, layout := range layouts {
		statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), layout)
		statsBuilder.SetTenant(tenant)
		statsBuilder.Append(stats.Stat{ObjectPath: observations[0].ObjectPath, SectionIndex: observations[0].SectionIndex + int64(i)})
		require.NoError(t, objBuilder.Append(statsBuilder))
	}
	obj, closer, err := objBuilder.Flush()
	require.NoError(t, err)
	return obj, func() { _ = closer.Close() }
}

// hashRangeOfBuckets returns the hash range that covers exactly the buckets of bucketRange in
// layout. It returns nil if bucketRange is nil.
func hashRangeOfBuckets(layout streams.ShardLayout, bucketRange *postings.ShardBucketRange) *streams.HashRange {
	if bucketRange == nil {
		return nil
	}
	width := uint(64 - layout.Bits())
	return &streams.HashRange{
		From: uint64(bucketRange.From) << width,
		To:   uint64(bucketRange.To)<<width | (1<<width - 1),
	}
}

func objectPathsOf(sections []*DataobjSectionDescriptor) []string {
	paths := make([]string, 0, len(sections))
	for _, section := range sections {
		paths = append(paths, section.ObjectPath)
	}
	return paths
}

// gatherHistogram returns the histogram that reg holds under name.
func gatherHistogram(t *testing.T, reg *prometheus.Registry, name string) *dto.Histogram {
	t.Helper()

	families, err := dskitmetrics.NewMetricFamilyMapFromGatherer(reg)
	require.NoError(t, err)
	histogram, err := dskitmetrics.FindHistogramWithNameAndLabels(families, name)
	require.NoError(t, err)
	return histogram
}

// sectionOf returns the lines of an index object that lists one section of the log object at
// objectPath.
func sectionOf(objectPath string) []indexedLine {
	return []indexedLine{{objectPath: objectPath, section: 1, streamID: 1, labels: `{app="foo", env="prod"}`, timestamp: now}}
}

// gatedBucket holds back or fails the reads of chosen objects. It counts the reads in flight and the
// most objects read at once.
type gatedBucket struct {
	objstore.Bucket

	// latency delays every read, so that concurrent reads overlap. Set it before the first read.
	latency time.Duration

	mtx     sync.Mutex
	gates   map[string]*readGate
	reading map[string]int

	// peakObjects is the most objects with a read in flight at once. Read it after the reads end.
	peakObjects int

	inFlight atomic.Int64
}

func newGatedBucket(bucket objstore.Bucket) *gatedBucket {
	return &gatedBucket{Bucket: bucket, gates: make(map[string]*readGate), reading: make(map[string]int)}
}

// hold makes every read of the index object at path wait. A read ends when the gate opens or its
// context ends. Once the gate opens, the reads fail with err, or go through when err is nil.
func (b *gatedBucket) hold(path string, err error) *readGate {
	gate := &readGate{entered: make(chan struct{}), left: make(chan struct{}), release: make(chan struct{}), err: err}

	b.mtx.Lock()
	defer b.mtx.Unlock()
	// The metastore adds the index prefix before a read reaches this bucket.
	b.gates[IndexStoragePrefix+"/"+path] = gate
	return gate
}

// enter counts a read in flight and holds it at the gate of its object. It returns the error that
// the read must fail with. The caller must call leave when the read ends, also when err is set.
func (b *gatedBucket) enter(ctx context.Context, name string) (leave func(), err error) {
	b.inFlight.Add(1)
	b.mtx.Lock()
	b.reading[name]++
	b.peakObjects = max(b.peakObjects, len(b.reading))
	b.mtx.Unlock()
	leave = func() {
		b.inFlight.Add(-1)

		b.mtx.Lock()
		defer b.mtx.Unlock()
		if b.reading[name]--; b.reading[name] == 0 {
			delete(b.reading, name)
		}
	}

	if b.latency > 0 {
		select {
		case <-time.After(b.latency):
		case <-ctx.Done():
			return leave, ctx.Err()
		}
	}

	b.mtx.Lock()
	gate := b.gates[name]
	b.mtx.Unlock()
	if gate == nil {
		return leave, nil
	}

	gate.enteredOnce.Do(func() { close(gate.entered) })
	defer gate.leftOnce.Do(func() { close(gate.left) })
	select {
	case <-gate.release:
		if gate.panics {
			panic(gate.err)
		}
		return leave, gate.err
	case <-ctx.Done():
		if gate.proceedOnCancel {
			return leave, nil
		}
		return leave, ctx.Err()
	}
}

func (b *gatedBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	leave, err := b.enter(ctx, name)
	defer leave()
	if err != nil {
		return nil, err
	}
	return b.Bucket.Get(ctx, name)
}

func (b *gatedBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	leave, err := b.enter(ctx, name)
	defer leave()
	if err != nil {
		return nil, err
	}
	return b.Bucket.GetRange(ctx, name, off, length)
}

func (b *gatedBucket) Attributes(ctx context.Context, name string) (objstore.ObjectAttributes, error) {
	leave, err := b.enter(ctx, name)
	defer leave()
	if err != nil {
		return objstore.ObjectAttributes{}, err
	}
	return b.Bucket.Attributes(ctx, name)
}

// readGate holds the reads of one object until the test opens it.
type readGate struct {
	entered     chan struct{}
	enteredOnce sync.Once
	left        chan struct{}
	leftOnce    sync.Once
	release     chan struct{}
	err         error

	// proceedOnCancel lets a held read go through, instead of fail, when its context ends. It models
	// a read that ends without an error after the cancel. Set it before the first read.
	proceedOnCancel bool

	// panics makes a read panic with err when the gate opens. Set it before the first read.
	panics bool
}

// waitUntilHeld blocks until a read of the object reaches the gate.
func (g *readGate) waitUntilHeld(t *testing.T) {
	t.Helper()

	select {
	case <-g.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no read reached the gate")
	}
}

// waitUntilLeft blocks until a held read leaves the gate, whether the gate opened or not.
func (g *readGate) waitUntilLeft(t *testing.T) {
	t.Helper()

	select {
	case <-g.left:
	case <-time.After(10 * time.Second):
		t.Fatal("no read left the gate")
	}
}

func (g *readGate) open() {
	close(g.release)
}

// newTestMetastoreWithCache returns a metastore that caches index objects in the returned in-memory
// backend.
func newTestMetastoreWithCache(bucket objstore.Bucket) (*ObjectMetastore, cache.MockCache) {
	memoryCache := cache.NewMockCache()
	var cfg metadata.CacheConfig
	flagext.DefaultValues(&cfg)
	metadataCache := metadata.NewCache(memoryCache, cfg, 0, metadata.KindIndexCache, metadata.NewCacheMetrics(nil), nil)
	return NewObjectMetastore(bucket, Config{}, log.NewNopLogger(), prometheus.NewRegistry(), WithIndexMetadataCache(metadataCache)), memoryCache
}

func readObject(t *testing.T, bucket objstore.BucketReader, name string) string {
	t.Helper()

	reader, err := bucket.Get(t.Context(), name)
	require.NoError(t, err)
	defer reader.Close()
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	return string(got)
}

// addObservedIndexObject builds an index object for the tenant with the observations that observe
// records, uploads it under the index prefix of bucket, adds it to the ToC and returns its path.
func addObservedIndexObject(t *testing.T, bucket objstore.Bucket, observe func(*indexobj.Builder)) string {
	t.Helper()

	builder, err := indexobj.NewBuilder(tenantID, logsobj.BuilderBaseConfig{
		TargetPageSize:    1024 * 1024,
		TargetObjectSize:  10 * 1024 * 1024,
		TargetSectionSize: 128,
	}, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
	require.NoError(t, err)
	observe(builder)

	timeRanges := []dataobj.TimeRange{builder.TimeRange()}
	obj, closer, err := builder.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	indexBucket := NewIndexBucket(bucket)
	up := uploader.New(uploader.Config{SHAPrefixSize: 2}, indexBucket, log.NewNopLogger())
	require.NoError(t, up.RegisterMetrics(prometheus.NewPedanticRegistry()))
	path, err := up.Upload(t.Context(), obj)
	require.NoError(t, err)

	toc := NewTableOfContentsWriter(indexBucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	require.NoError(t, writeTimeRanges(t.Context(), toc, path, timeRanges))
	return path
}

// prunedRunOf returns the index objects that the ToC lists for the time range of request as one run,
// without the index objects that cannot hold a posting of the request.
func prunedRunOf(ctx context.Context, t *testing.T, m *ObjectMetastore, request SectionsRequest) IndexRun {
	t.Helper()

	indexes, err := m.GetIndexes(ctx, GetIndexesRequest{Start: request.Start, End: request.End})
	require.NoError(t, err)
	run := IndexRun(indexes.Indexes)
	require.NotEmpty(t, run)
	require.NoError(t, run.checkLength())

	kept, ok := run.withPostingsFor(request.Matchers, request.Predicates)
	require.True(t, ok)
	return kept
}

func withHashRange(request SectionsRequest, hashRange *streams.HashRange) SectionsRequest {
	request.StreamHashRange = hashRange
	return request
}

// resolvedStreamsOf returns the stream IDs of every section, keyed by object path and section index
// as streamsOf does.
func resolvedStreamsOf(sections []SectionStreams) map[string][]int64 {
	out := make(map[string][]int64, len(sections))
	for _, section := range sections {
		var ids []int64
		for id := range section.StreamBitmap.IterValues(true) {
			ids = append(ids, int64(id))
		}
		out[fmt.Sprintf("%s/%d", section.Section.ObjectPath, section.Section.SectionIndex)] = ids
	}
	return out
}

// requireSameSections requires that got lists the same sections as want, with the same streams and
// the same time ranges.
func requireSameSections(t *testing.T, want, got []SectionStreams) {
	t.Helper()

	require.Equal(t, resolvedStreamsOf(want), resolvedStreamsOf(got))
	for _, section := range want {
		resolved := sectionStreamsOf(t, got, SectionKey{ObjectPath: section.Section.ObjectPath, SectionIdx: section.Section.SectionIndex})
		require.Equal(t, section.MinTimestamp, resolved.MinTimestamp)
		require.Equal(t, section.MaxTimestamp, resolved.MaxTimestamp)
	}
}

func sectionStreamsOf(t *testing.T, sections []SectionStreams, key SectionKey) SectionStreams {
	t.Helper()

	for _, section := range sections {
		if section.Section.ObjectPath == key.ObjectPath && section.Section.SectionIndex == key.SectionIdx {
			return section
		}
	}
	require.FailNow(t, "section not listed", "%v", key)
	return SectionStreams{}
}

// labelsInShardBuckets returns labels with the name app whose shard bucket in the default layout is
// between from and to.
func labelsInShardBuckets(t testing.TB, from, to uint32) labels.Labels {
	t.Helper()

	layout := streams.DefaultShardLayout()
	for i := range 1000 {
		lbls := labels.FromStrings("app", fmt.Sprintf("foo-%d", i))
		if bucket := layout.BucketFromLabels(lbls); bucket >= from && bucket <= to {
			return lbls
		}
	}
	require.FailNow(t, "no labels in the shard buckets", "[%d, %d]", from, to)
	return labels.EmptyLabels()
}

// cancelAfterReadBucket cancels a context after it serves a range read.
//
// The first read prefetches a small index object whole. The postings sections and the stream
// selector then open without another read of the bucket. The cancel fails the later scan of the
// postings pages.
type cancelAfterReadBucket struct {
	objstore.Bucket
	cancel context.CancelFunc
}

func (b *cancelAfterReadBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	rc, err := b.Bucket.GetRange(ctx, name, off, length)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(rc)
	if err := errors.Join(err, rc.Close()); err != nil {
		return nil, err
	}
	b.cancel()
	return io.NopCloser(bytes.NewReader(data)), nil
}

// remoteResolverFunc is a remote sections resolver that calls a function.
type remoteResolverFunc func(ctx context.Context, req SectionsRequest, runs []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error]

func (f remoteResolverFunc) SectionsFromIndexRuns(ctx context.Context, req SectionsRequest, runs []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error] {
	return f(ctx, req, runs)
}
