package metastore

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/uploader"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
)

const (
	bloomBenchObjects           = 10
	bloomBenchSectionsPerObject = 12
	bloomBenchApps              = 30
	bloomBenchPodsPerSection    = 200
	bloomBenchPodPool           = 2000
	bloomBenchIDsPerSection     = 50_000
	bloomBenchNeedleSection     = 3
	bloomBenchNeedle            = "trace-3-17"
)

var bloomBenchLevels = []string{"level-0", "level-1", "level-2", "level-3", "level-4"}

// BenchmarkSectionsFromIndexRun_BloomLookup resolves the sections of one index run with each bloom
// lookup mode. It reports three values for each call: the bytes that it reads from the bucket, the
// requests that it makes, and the sections that it returns. The bucket holds the index object and
// the table of contents. The sections resolver cache is off, so each call loads the admissions.
//
// The index object has four structured metadata columns with filters of different sizes. All
// filters share one page of the name column. So a read that tests the filters inside the reader
// downloads the filters of every column.
func BenchmarkSectionsFromIndexRun_BloomLookup(b *testing.B) {
	data := buildBloomBenchIndex(b)
	b.Logf("index: %d logs sections, %.1f MiB", bloomBenchObjects*bloomBenchSectionsPerObject, float64(data.indexBytes)/(1<<20))

	selectors := []struct {
		name     string
		matchers []*labels.Matcher
	}{
		{"selector matches every section", []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "cluster", "prod")}},
		{"selector matches 4 sections", []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "app-3")}},
	}

	predicates := []struct {
		name       string
		predicates []*labels.Matcher
	}{
		{"no predicate", nil},
		{"level hit in every section", equalMatcher("level", "level-1")},
		{"level hit in no section", equalMatcher("level", "level-absent")},
		{"pod hit in about 10 percent of sections", equalMatcher("pod", "pod-7")},
		{"user with 50k values, common value in every section", equalMatcher("user", "anonymous")},
		{"trace_id with 50k values, needle in one section", equalMatcher("trace_id", bloomBenchNeedle)},
		{"trace_id with 50k values, absent value", equalMatcher("trace_id", "trace-absent")},
		{"level hit in every section and trace_id needle", append(equalMatcher("level", "level-1"), equalMatcher("trace_id", bloomBenchNeedle)...)},
	}

	modes := []bloomLookupMode{bloomLookupCurrent, bloomLookupSkip, bloomLookupLazy}

	baseCtx := user.InjectOrgID(b.Context(), tenantID)
	for _, selector := range selectors {
		for _, predicate := range predicates {
			request := SectionsRequest{
				Start: data.start, End: data.end, Matchers: selector.matchers, Predicates: predicate.predicates,
			}

			run := bloomBenchRun(baseCtx, b, data.metastore, request)
			reference, _, err := data.metastore.SectionsFromIndexRun(baseCtx, request, run)
			require.NoError(b, err)
			want := len(reference)

			for _, mode := range modes {
				b.Run(fmt.Sprintf("%s/%s/%s", selector.name, predicate.name, mode), func(b *testing.B) {
					ctx := httpreq.InjectQueryTags(baseCtx, bloomModeTag+"="+mode.String())

					var (
						got        int
						startBytes = data.bucket.bytes.Load()
						startGets  = data.bucket.gets.Load()
					)
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						sections, _, err := data.metastore.SectionsFromIndexRun(ctx, request, run)
						require.NoError(b, err)
						got = len(sections)
					}
					b.StopTimer()

					if mode == bloomLookupSkip {
						require.GreaterOrEqual(b, got, want, "skipping the bloom must not prune more sections")
					} else {
						require.Equal(b, want, got, "the mode must return the same sections as the current mode")
					}
					b.ReportMetric(float64(got), "sections")
					b.ReportMetric(float64(data.bucket.bytes.Load()-startBytes)/float64(b.N)/(1<<20), "MiB-read/op")
					b.ReportMetric(float64(data.bucket.gets.Load()-startGets)/float64(b.N), "gets/op")
				})
			}
		}
	}
}

// bloomBenchData is a metastore over one index object with the postings of many logs sections.
type bloomBenchData struct {
	bucket     *byteCountingBucket
	metastore  *ObjectMetastore
	start, end time.Time
	indexBytes int64
}

func buildBloomBenchIndex(b *testing.B) *bloomBenchData {
	b.Helper()

	builder, err := indexobj.NewBuilder(tenantID, logsobj.BuilderBaseConfig{
		TargetPageSize:    1024 * 1024,
		TargetObjectSize:  1 << 30,
		TargetSectionSize: 128 << 20,
	}, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
	require.NoError(b, err)

	ts := now.Add(-3 * time.Hour)
	for o := range bloomBenchObjects {
		path := fmt.Sprintf("objects/obj-%03d", o)
		for s := range bloomBenchSectionsPerObject {
			section := o*bloomBenchSectionsPerObject + s
			observeLabelPostings(builder, path, int64(s), 1, labels.FromStrings("app", fmt.Sprintf("app-%d", section%bloomBenchApps), "cluster", "prod"), ts, 100)

			needle := ""
			if section == bloomBenchNeedleSection {
				needle = bloomBenchNeedle
			}
			observeBloomPostings(b, builder, path, int64(s), 1, ts, "level", bloomBenchLevels...)
			observeBloomPostings(b, builder, path, int64(s), 1, ts, "pod", bloomBenchPods(section)...)
			observeBloomPostings(b, builder, path, int64(s), 1, ts, "user", bloomBenchIDs(section, "user", "anonymous")...)
			observeBloomPostings(b, builder, path, int64(s), 1, ts, "trace_id", bloomBenchIDs(section, "trace", needle)...)
		}
	}

	timeRanges := []dataobj.TimeRange{builder.TimeRange()}
	obj, closer, err := builder.Flush()
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, closer.Close()) })

	raw := objstore.NewInMemBucket()
	indexBucket := NewIndexBucket(raw)
	objUploader := uploader.New(uploader.Config{SHAPrefixSize: 2}, indexBucket, log.NewNopLogger())
	require.NoError(b, objUploader.RegisterMetrics(prometheus.NewPedanticRegistry()))
	path, err := objUploader.Upload(b.Context(), obj)
	require.NoError(b, err)

	tocWriter := NewTableOfContentsWriter(indexBucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
	require.NoError(b, writeTimeRanges(b.Context(), tocWriter, path, timeRanges))

	counting := &byteCountingBucket{Bucket: raw}
	return &bloomBenchData{
		bucket:     counting,
		metastore:  newTestObjectMetastore(counting),
		start:      ts.Add(-time.Hour),
		end:        now.Add(time.Hour),
		indexBytes: obj.Size(),
	}
}

// bloomBenchRun returns the index objects that the ToC lists for the request as one run, without the
// index objects that cannot hold a posting of the request.
func bloomBenchRun(ctx context.Context, b *testing.B, m *ObjectMetastore, request SectionsRequest) IndexRun {
	b.Helper()

	indexes, err := m.GetIndexes(ctx, GetIndexesRequest{Start: request.Start, End: request.End})
	require.NoError(b, err)

	run, ok := IndexRun(indexes.Indexes).withPostingsFor(request.Matchers, request.Predicates)
	require.True(b, ok)
	return run
}

func equalMatcher(name, value string) []*labels.Matcher {
	return []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, name, value)}
}

// bloomBenchPods returns the pods of one section. A pod appears in about a tenth of the sections.
func bloomBenchPods(section int) []string {
	rng := rand.New(rand.NewPCG(uint64(section), 1))
	pods := make([]string, 0, bloomBenchPodsPerSection)
	for _, id := range rng.Perm(bloomBenchPodPool)[:bloomBenchPodsPerSection] {
		pods = append(pods, fmt.Sprintf("pod-%d", id))
	}
	return pods
}

// bloomBenchIDs returns bloomBenchIDsPerSection values for one section: the extra value first, when it is
// not empty, and then unique values.
func bloomBenchIDs(section int, prefix, extra string) []string {
	values := make([]string, 0, bloomBenchIDsPerSection)
	if extra != "" {
		values = append(values, extra)
	}
	for j := len(values); j < bloomBenchIDsPerSection; j++ {
		values = append(values, fmt.Sprintf("%s-%d-%d", prefix, section, j))
	}
	return values
}
