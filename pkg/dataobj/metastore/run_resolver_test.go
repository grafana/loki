package metastore

import (
	"context"
	"errors"
	"iter"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/dataobj/uploader"
)

func TestRunResolver(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	layout := streams.DefaultShardLayout()

	var (
		prodFoo   = labels.FromStrings("app", "foo", "env", "prod", "team", "a")
		devFoo    = labels.FromStrings("app", "foo", "env", "dev")
		prodBar   = labels.FromStrings("app", "bar", "env", "prod")
		stagingFo = labels.FromStrings("app", "foo", "env", "staging")
	)

	// Two index objects list sections of the same data object. Each stream has a time range of its
	// own, so a time window drops some of them.
	fixture := newResolverFixture(t, indexpointers.NewShardBuckets(layout), func(add func(path string, build func(b *indexobj.Builder))) {
		add("obj-1", func(b *indexobj.Builder) {
			observeLabelPostings(b, "obj-1", 0, 1, prodFoo, now.Add(-100*time.Minute), 1)
			observeLabelPostings(b, "obj-1", 0, 1, prodFoo, now.Add(-90*time.Minute), 1)
			observeLabelPostings(b, "obj-1", 0, 2, devFoo, now.Add(-80*time.Minute), 1)
			observeLabelPostings(b, "obj-1", 0, 3, prodBar, now.Add(-70*time.Minute), 1)
			observeBloomPostings(t, b, "obj-1", 0, 1, now.Add(-100*time.Minute), "traceID", "abcd")
			observeBloomPostings(t, b, "obj-1", 0, 3, now.Add(-70*time.Minute), "traceID", "wxyz")
		})
		add("obj-2", func(b *indexobj.Builder) {
			observeLabelPostings(b, "obj-1", 1, 1, prodFoo, now.Add(-60*time.Minute), 1)
			observeLabelPostings(b, "obj-2", 0, 1, stagingFo, now.Add(-50*time.Minute), 1)
			observeLabelPostings(b, "obj-2", 0, 2, prodBar, now.Add(-40*time.Minute), 1)
		})
	})

	match := func(t labels.MatchType, name, value string) *labels.Matcher {
		return labels.MustNewMatcher(t, name, value)
	}
	hashRangeOf := func(lbls ...labels.Labels) *streams.HashRange {
		from, to := layout.Buckets(), uint32(0)
		for _, l := range lbls {
			bucket := layout.BucketFromLabels(l)
			from, to = min(from, bucket), max(to, bucket)
		}
		return hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: from, To: to})
	}

	wide := SectionsRequest{Start: now.Add(-3 * time.Hour), End: now.Add(time.Hour)}
	requests := []struct {
		name    string
		request func() SectionsRequest
	}{
		{"an equality matcher", func() SectionsRequest {
			return withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
		}},
		{"a regular expression matcher", func() SectionsRequest {
			return withMatchers(wide, match(labels.MatchRegexp, "app", "foo|bar"))
		}},
		{"a value matcher and a negative matcher", func() SectionsRequest {
			return withMatchers(wide, match(labels.MatchEqual, "app", "foo"), match(labels.MatchNotEqual, "env", "dev"))
		}},
		{"a value matcher and a matcher for a label that no stream has", func() SectionsRequest {
			return withMatchers(wide, match(labels.MatchEqual, "app", "foo"), match(labels.MatchNotEqual, "region", "eu"))
		}},
		{"two value matchers", func() SectionsRequest {
			return withMatchers(wide, match(labels.MatchEqual, "app", "foo"), match(labels.MatchEqual, "env", "prod"))
		}},
		{"a matcher that no stream satisfies", func() SectionsRequest {
			return withMatchers(wide, match(labels.MatchEqual, "app", "missing"))
		}},
		{"a time window that keeps some rows", func() SectionsRequest {
			request := withMatchers(wide, match(labels.MatchRegexp, "app", "foo|bar"))
			request.Start, request.End = now.Add(-65*time.Minute), now.Add(-45*time.Minute)
			return request
		}},
		{"an equality predicate that a bloom filter holds", func() SectionsRequest {
			request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
			request.Predicates = []*labels.Matcher{match(labels.MatchEqual, "traceID", "abcd")}
			return request
		}},
		{"an equality predicate that no bloom filter holds", func() SectionsRequest {
			request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
			request.Predicates = []*labels.Matcher{match(labels.MatchEqual, "traceID", "nope")}
			return request
		}},
		{"a predicate that is not an equality", func() SectionsRequest {
			request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
			request.Predicates = []*labels.Matcher{match(labels.MatchRegexp, "traceID", ".*")}
			return request
		}},
		{"a predicate on a stream label", func() SectionsRequest {
			request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
			request.Predicates = []*labels.Matcher{match(labels.MatchEqual, "env", "prod")}
			return request
		}},
	}

	t.Run("lists the sections and streams of the metastore for requests that name no hash range, with time ranges inside those of the metastore", func(t *testing.T) {
		for _, tc := range requests {
			t.Run(tc.name, func(t *testing.T) {
				request := tc.request()

				expected, err := fixture.local.Sections(ctx, request)
				require.NoError(t, err)
				got, err := fixture.remote.Sections(ctx, request)
				require.NoError(t, err)

				requireSameSections(t, expected.Sections, got.Sections)
			})
		}
	})

	t.Run("lists no stream that the metastore leaves out for the same hash range", func(t *testing.T) {
		for _, tc := range requests {
			t.Run(tc.name, func(t *testing.T) {
				request := tc.request()
				request.StreamHashRange = hashRangeOf(devFoo)

				expected, err := fixture.local.Sections(ctx, request)
				require.NoError(t, err)
				got, err := fixture.remote.Sections(ctx, request)
				require.NoError(t, err)

				expectedStreams := streamIDsBySection(expected.Sections)
				for key, ids := range streamIDsBySection(got.Sections) {
					require.Subset(t, expectedStreams[key], ids, "section %v", key)
				}
			})
		}
	})

	t.Run("lists the stream of the hash range", func(t *testing.T) {
		request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
		request.StreamHashRange = hashRangeOf(devFoo)

		got, err := fixture.remote.Sections(ctx, request)
		require.NoError(t, err)

		require.Contains(t, streamIDsBySection(got.Sections)[SectionKey{ObjectPath: "obj-1", SectionIdx: 0}], int64(2))
	})

	t.Run("builds the entry of a selector once and serves every other request for it from memory", func(t *testing.T) {
		fixture.reader.reset()

		request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
		_, err := fixture.remote.Sections(ctx, request)
		require.NoError(t, err)
		require.True(t, fixture.reader.allResults(CacheResultMissFilled, CacheResultHit), "the first request builds the entries that it needs")

		fixture.reader.reset()
		for _, narrowed := range []SectionsRequest{
			request,
			{Start: now.Add(-65 * time.Minute), End: now.Add(-45 * time.Minute), Matchers: request.Matchers},
			{Start: wide.Start, End: wide.End, Matchers: request.Matchers, StreamHashRange: hashRangeOf(devFoo)},
			{Start: wide.Start, End: wide.End, Matchers: slices.Clone(request.Matchers), Predicates: []*labels.Matcher{match(labels.MatchEqual, "traceID", "abcd")}},
		} {
			_, err := fixture.remote.Sections(ctx, narrowed)
			require.NoError(t, err)
		}
		require.True(t, fixture.reader.allResults(CacheResultHit, CacheResultMissFilled), "only the predicate entry is new")
		require.Positive(t, fixture.reader.count(CacheResultHit))
	})

	t.Run("lists the same sections whatever the order of the matchers", func(t *testing.T) {
		fixture.reader.reset()
		a := withMatchers(wide, match(labels.MatchEqual, "app", "foo"), match(labels.MatchEqual, "env", "prod"))
		b := withMatchers(wide, match(labels.MatchEqual, "env", "prod"), match(labels.MatchEqual, "app", "foo"))

		first, err := fixture.remote.Sections(ctx, a)
		require.NoError(t, err)
		fixture.reader.reset()
		second, err := fixture.remote.Sections(ctx, b)
		require.NoError(t, err)

		requireSameSections(t, first.Sections, second.Sections)
		require.True(t, fixture.reader.allResults(CacheResultHit), "the second order reuses the entry of the first")
	})

	t.Run("rejects a request that cannot succeed on a retry", func(t *testing.T) {
		run := fixture.entries(ctx, t, wide)[:1]
		foo := match(labels.MatchEqual, "app", "foo")

		for name, request := range map[string]SectionsRequest{
			"with no matcher":              wide,
			"with only a filter matcher":   withMatchers(wide, match(labels.MatchNotEqual, "app", "foo")),
			"with a predicate named twice": {Start: wide.Start, End: wide.End, Matchers: []*labels.Matcher{foo}, Predicates: []*labels.Matcher{match(labels.MatchEqual, "traceID", "a"), match(labels.MatchEqual, "traceID", "b")}},
			"with a reverse hash range":    {Start: wide.Start, End: wide.End, Matchers: []*labels.Matcher{foo}, StreamHashRange: &streams.HashRange{From: 5, To: 1}},
		} {
			t.Run(name, func(t *testing.T) {
				_, err := fixture.resolver.ResolveRun(ctx, request, run)
				require.ErrorIs(t, err, ErrInvalidRequest)
			})
		}

		t.Run("with no tenant", func(t *testing.T) {
			_, err := fixture.resolver.ResolveRun(t.Context(), withMatchers(wide, foo), run)
			require.ErrorIs(t, err, ErrInvalidRequest)
		})

		t.Run("with no index object", func(t *testing.T) {
			_, err := fixture.resolver.ResolveRun(ctx, withMatchers(wide, foo), nil)
			require.ErrorIs(t, err, ErrInvalidRequest)
		})
	})

	t.Run("lists no section for another tenant and does not serve it the entry of the first tenant", func(t *testing.T) {
		resolver := NewRunResolver(fixture.local, RunResolverConfig{Cache: RunEntryCacheConfig{MaxBytes: 64 << 20}}, log.NewNopLogger(), prometheus.NewRegistry())
		request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
		run := fixture.entries(ctx, t, wide)[:1]
		otherTenant := user.InjectOrgID(t.Context(), "other-tenant")

		first, err := resolver.ResolveRun(ctx, request, run)
		require.NoError(t, err)
		require.NotEmpty(t, first.Sections)
		require.Equal(t, CacheResultMissFilled, first.CacheResult)

		other, err := resolver.ResolveRun(otherTenant, request, run)
		require.NoError(t, err)
		require.Empty(t, other.Sections)
		require.Equal(t, CacheResultMissFilled, other.CacheResult, "the entry of the first tenant is not the entry of the other tenant")

		again, err := resolver.ResolveRun(ctx, request, run)
		require.NoError(t, err)
		require.Equal(t, first.Sections, again.Sections)
		require.Equal(t, CacheResultHit, again.CacheResult)
	})

	t.Run("reads the run without the cache when the entry says that the run has no shard bucket spans", func(t *testing.T) {
		resolver := NewRunResolver(fixture.local, RunResolverConfig{Cache: RunEntryCacheConfig{MaxBytes: 64 << 20}}, log.NewNopLogger(), prometheus.NewRegistry())
		request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
		run := fixture.entries(ctx, t, wide)[:1]

		key := newSelectorMatchesKey(tenantID, runKeyOf(run), sortedMatchers(request.Matchers), layout)
		_, _, err := resolver.cache.get(ctx, key, func(context.Context) (cachedRunEntry, error) { return noShardBucketSpans{}, nil })
		require.NoError(t, err)

		got, err := resolver.ResolveRun(ctx, request, run)
		require.NoError(t, err)

		require.Equal(t, CacheResultUncached, got.CacheResult)
		require.NotEmpty(t, got.Sections)
		requireSameSections(t, localSectionsOf(ctx, t, fixture.local, request, run), asDescriptors(descriptorsOf(got.Sections, "run", false)))
	})

	t.Run("reads the run without the cache when the check finds no shard bucket spans, and asks only once", func(t *testing.T) {
		resolver := NewRunResolver(fixture.local, RunResolverConfig{Cache: RunEntryCacheConfig{MaxBytes: 64 << 20}}, log.NewNopLogger(), prometheus.NewRegistry())
		var checks atomic.Int32
		resolver.checkShardBucketSpans = func(*postings.Section) error {
			checks.Inc()
			return errors.New("no spans")
		}
		request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
		run := fixture.entries(ctx, t, wide)[:1]

		first, err := resolver.ResolveRun(ctx, request, run)
		require.NoError(t, err)
		checksOfFirst := checks.Load()
		second, err := resolver.ResolveRun(ctx, request, run)
		require.NoError(t, err)

		require.Equal(t, CacheResultUncached, first.CacheResult)
		require.Equal(t, CacheResultUncached, second.CacheResult)
		require.Positive(t, checksOfFirst)
		require.Equal(t, checksOfFirst, checks.Load(), "the cache remembers that the run has no spans")
		requireSameSections(t, localSectionsOf(ctx, t, fixture.local, request, run), asDescriptors(descriptorsOf(first.Sections, "run", false)))
	})

	t.Run("reads a run whose index objects record different shard layouts without the cache", func(t *testing.T) {
		resolver := NewRunResolver(fixture.local, RunResolverConfig{Cache: RunEntryCacheConfig{MaxBytes: 64 << 20}}, log.NewNopLogger(), prometheus.NewRegistry())
		request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
		run := slices.Clone(fixture.entries(ctx, t, wide))
		require.GreaterOrEqual(t, len(run), 2)
		run[1].ShardBuckets = indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(16))

		got, err := resolver.ResolveRun(ctx, request, run)
		require.NoError(t, err)

		require.Equal(t, CacheResultUncached, got.CacheResult)
		require.NotEmpty(t, got.Sections)
		requireSameSections(t, localSectionsOf(ctx, t, fixture.local, request, run), asDescriptors(descriptorsOf(got.Sections, "run", false)))
	})

	t.Run("takes a flight slot to read a run without the cache", func(t *testing.T) {
		unrecorded := newResolverFixture(t, indexpointers.ShardBuckets{}, func(add func(path string, build func(b *indexobj.Builder))) {
			add("obj-1", func(b *indexobj.Builder) {
				observeLabelPostings(b, "obj-1", 0, 1, prodFoo, now.Add(-100*time.Minute), 1)
			})
		})
		resolver := NewRunResolver(unrecorded.local, RunResolverConfig{Cache: RunEntryCacheConfig{MaxBytes: 64 << 20, MaxFlights: 1, QueueTimeout: 20 * time.Millisecond}}, log.NewNopLogger(), prometheus.NewRegistry())
		request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
		run := unrecorded.entries(ctx, t, wide)

		entered, release := make(chan struct{}), make(chan struct{})
		t.Cleanup(func() { close(release) })
		go func() {
			_ = resolver.cache.limit(ctx, tenantID, func(context.Context) error {
				close(entered)
				<-release
				return nil
			})
		}()
		<-entered

		_, err := resolver.ResolveRun(ctx, request, run)
		require.ErrorIs(t, err, ErrFlightQueueFull)
	})

	t.Run("reads a run without a shard layout in the ToC without the cache and lists the same sections", func(t *testing.T) {
		unrecorded := newResolverFixture(t, indexpointers.ShardBuckets{}, func(add func(path string, build func(b *indexobj.Builder))) {
			add("obj-1", func(b *indexobj.Builder) {
				observeLabelPostings(b, "obj-1", 0, 1, prodFoo, now.Add(-100*time.Minute), 1)
				observeLabelPostings(b, "obj-1", 0, 2, devFoo, now.Add(-80*time.Minute), 1)
			})
		})
		request := withMatchers(wide, match(labels.MatchEqual, "app", "foo"))
		request.StreamHashRange = hashRangeOf(devFoo)

		expected, err := unrecorded.local.Sections(ctx, request)
		require.NoError(t, err)
		got, err := unrecorded.remote.Sections(ctx, request)
		require.NoError(t, err)

		requireSameSections(t, expected.Sections, got.Sections)
		require.True(t, unrecorded.reader.allResults(CacheResultUncached))
	})
}

// resolverFixture is a bucket with index objects, a metastore that reads them itself, and a metastore
// that resolves its runs through a [RunResolver].
type resolverFixture struct {
	bucket   objstore.Bucket
	local    *ObjectMetastore
	remote   *ObjectMetastore
	resolver *RunResolver
	reader   *directRunReader
}

// newResolverFixture builds the index objects that populate describes, and registers each in the ToC
// with shardBuckets.
func newResolverFixture(t *testing.T, shardBuckets indexpointers.ShardBuckets, populate func(add func(path string, build func(b *indexobj.Builder)))) *resolverFixture {
	t.Helper()

	bucket := objstore.NewInMemBucket()
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	indexBucket := NewIndexBucket(bucket)
	tocWriter := NewTableOfContentsWriter(indexBucket, DefaultTocWriterBackoffConfig, DefaultTocBuilderConfig, log.NewNopLogger(), NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))

	populate(func(_ string, build func(b *indexobj.Builder)) {
		builder, err := indexobj.NewBuilder(tenantID, logsobj.BuilderBaseConfig{
			TargetPageSize:          1024 * 1024,
			TargetObjectSize:        10 * 1024 * 1024,
			TargetSectionSize:       128,
			BufferSize:              1024 * 1024,
			SectionStripeMergeLimit: 2,
		}, nil, indexobj.NewBuilderMetrics(nil), nil)
		require.NoError(t, err)
		build(builder)

		obj, closer, err := builder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { _ = closer.Close() })

		up := uploader.New(uploader.Config{SHAPrefixSize: 2}, indexBucket, log.NewNopLogger())
		require.NoError(t, up.RegisterMetrics(prometheus.NewPedanticRegistry()))
		path, err := up.Upload(t.Context(), obj)
		require.NoError(t, err)

		require.NoError(t, tocWriter.WriteEntry(t.Context(), tenantID, TableOfContentsEntry{
			Path:         path,
			StartTime:    now.Add(-2 * time.Hour),
			EndTime:      now.Add(time.Hour),
			ShardBuckets: shardBuckets,
		}))
	})

	fixture := &resolverFixture{bucket: bucket, local: newTestObjectMetastore(bucket)}
	fixture.resolver = NewRunResolver(fixture.local, RunResolverConfig{Cache: RunEntryCacheConfig{MaxBytes: 64 << 20}}, log.NewNopLogger(), prometheus.NewRegistry())
	fixture.reader = &directRunReader{resolver: fixture.resolver}
	fixture.remote = NewObjectMetastore(bucket, Config{}, log.NewNopLogger(), prometheus.NewRegistry(), WithRemoteRunReader(fixture.reader, 0))
	return fixture
}

// entries returns the ToC entries of the fixture in the time range of request.
func (f *resolverFixture) entries(ctx context.Context, t *testing.T, request SectionsRequest) []IndexEntry {
	t.Helper()

	resp, err := f.local.GetIndexes(ctx, GetIndexesRequest{Start: request.Start, End: request.End})
	require.NoError(t, err)
	require.NotEmpty(t, resp.Indexes)
	return resp.Indexes
}

// directRunReader is a [RemoteRunReader] that resolves each run in the same process.
type directRunReader struct {
	resolver *RunResolver

	mu          sync.Mutex
	resolutions []RunResolution
}

func (r *directRunReader) ResolveRuns(ctx context.Context, req SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
	return func(yield func(RemoteRunResult, error) bool) {
		for i, run := range runs {
			resolution, err := r.resolver.ResolveRun(ctx, req, run)
			if err != nil {
				yield(RemoteRunResult{}, err)
				return
			}

			r.mu.Lock()
			r.resolutions = append(r.resolutions, resolution)
			r.mu.Unlock()

			result := RemoteRunResult{RunIndex: i, Sections: resolution.Sections, ReadRows: resolution.ReadRows, FromCache: resolution.CacheResult != CacheResultUncached}
			if !yield(result, nil) {
				return
			}
		}
	}
}

func (r *directRunReader) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolutions = nil
}

// count returns the number of runs that were resolved with result.
func (r *directRunReader) count(result CacheResult) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	var n int
	for _, resolution := range r.resolutions {
		if resolution.CacheResult == result {
			n++
		}
	}
	return n
}

// allResults reports whether every run was resolved with one of results, and at least one run was
// resolved.
func (r *directRunReader) allResults(results ...CacheResult) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, resolution := range r.resolutions {
		if !slices.Contains(results, resolution.CacheResult) {
			return false
		}
	}
	return len(r.resolutions) > 0
}

func withMatchers(request SectionsRequest, matchers ...*labels.Matcher) SectionsRequest {
	request.Matchers = matchers
	return request
}

// requireSameSections checks that got lists the sections of expected, with the same streams and the
// same ambiguous predicate names. The time range of a section in got can be narrower than in expected,
// because expected spans the rows of every stream of the section that overlap the time window, and got
// spans the rows that each shard bucket sees.
func requireSameSections(t *testing.T, expected, got DataobjSectionDescriptors) {
	t.Helper()

	byKey := func(sections DataobjSectionDescriptors) map[SectionKey]*DataobjSectionDescriptor {
		out := make(map[SectionKey]*DataobjSectionDescriptor, len(sections))
		for _, section := range sections {
			out[section.SectionKey] = section
		}
		return out
	}
	expectedByKey, gotByKey := byKey(expected), byKey(got)

	require.Equal(t, streamIDsBySection(expected), streamIDsBySection(got))
	for key, section := range gotByKey {
		want := expectedByKey[key]
		require.ElementsMatch(t, want.AmbiguousPredicates, section.AmbiguousPredicates, "ambiguous names of section %v", key)
		require.False(t, section.Start.Before(want.Start), "the start of section %v", key)
		require.False(t, section.End.After(want.End), "the end of section %v", key)
	}
}

func streamIDsBySection(sections DataobjSectionDescriptors) map[SectionKey][]int64 {
	out := make(map[SectionKey][]int64, len(sections))
	for _, section := range sections {
		ids := slices.Clone(section.StreamIDs)
		slices.Sort(ids)
		out[section.SectionKey] = ids
	}
	return out
}

// localSectionsOf reads the run with the local read path of the metastore.
func localSectionsOf(ctx context.Context, t *testing.T, m *ObjectMetastore, request SectionsRequest, run []IndexEntry) DataobjSectionDescriptors {
	t.Helper()

	sections, _, err := m.readIndexSections(ctx, request, indexRun{entries: run})
	require.NoError(t, err)
	return asDescriptors(sections)
}

func asDescriptors(sections []DataobjSectionDescriptorWithIndex) DataobjSectionDescriptors {
	out := make(DataobjSectionDescriptors, 0, len(sections))
	for _, section := range sections {
		out = append(out, section.DataobjSectionDescriptor)
	}
	return out
}
