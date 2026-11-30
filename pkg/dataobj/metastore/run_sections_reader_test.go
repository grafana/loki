package metastore

import (
	"context"
	"errors"
	"iter"
	"slices"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"golang.org/x/sync/semaphore"

	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
)

func TestRemoteRunSectionsReader(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	layout := streams.DefaultShardLayout()

	fixture := newResolverFixture(t, indexpointers.NewShardBuckets(layout), func(add func(path string, build func(b *indexobj.Builder))) {
		for _, path := range []string{"obj-1", "obj-2", "obj-3"} {
			add(path, func(b *indexobj.Builder) {
				observeLabelPostings(b, path, 0, 1, labels.FromStrings("app", "foo", "env", path), now.Add(-time.Hour), 1)
				observeLabelPostings(b, path, 0, 2, labels.FromStrings("app", "bar", "env", path), now.Add(-time.Hour), 1)
			})
		}
	})
	request := SectionsRequest{
		Start:    now.Add(-3 * time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}

	expected, err := fixture.local.Sections(ctx, request)
	require.NoError(t, err)
	require.Len(t, expected.Sections, 3)

	metastoreWith := func(reader RemoteRunReader, maxLocalFallbacks int) *ObjectMetastore {
		return NewObjectMetastore(fixture.bucket, Config{}, log.NewNopLogger(), prometheus.NewRegistry(), WithRemoteRunReader(reader, maxLocalFallbacks))
	}

	t.Run("reads a run that the reader asks to leave to the metastore, and lists every section once", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) {
				for i := range runs {
					if !yield(RemoteRunResult{RunIndex: i, Fallback: true}, nil) {
						return
					}
				}
			}
		}}

		got, err := metastoreWith(reader, 0).Sections(ctx, request)
		require.NoError(t, err)
		requireSameSections(t, expected.Sections, got.Sections)
	})

	t.Run("reads the runs that the reader ends without an answer", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(_ func(RemoteRunResult, error) bool) {}
		}}

		got, err := metastoreWith(reader, 0).Sections(ctx, request)
		require.NoError(t, err)
		requireSameSections(t, expected.Sections, got.Sections)
	})

	t.Run("ends the request with the error of the reader", func(t *testing.T) {
		failure := errors.New("the resolver rejected the request")
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) { yield(RemoteRunResult{}, failure) }
		}}

		_, err := metastoreWith(reader, 0).Sections(ctx, request)
		require.ErrorIs(t, err, failure)
	})

	t.Run("fails when the reader answers for a run twice", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) {
				yield(RemoteRunResult{RunIndex: 0, Fallback: true}, nil)
				yield(RemoteRunResult{RunIndex: 0, Fallback: true}, nil)
			}
		}}

		_, err := metastoreWith(reader, 0).Sections(ctx, request)
		require.EqualError(t, err, "the resolver answered twice for run 0")
	})

	t.Run("fails when the reader answers for a run that the request does not have", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) { yield(RemoteRunResult{RunIndex: len(runs)}, nil) }
		}}

		_, err := metastoreWith(reader, 0).Sections(ctx, request)
		require.EqualError(t, err, "the resolver answered for run 3 of 3 runs")
	})

	t.Run("turns a panic of the reader into an error", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(_ func(RemoteRunResult, error) bool) { panic("boom") }
		}}

		_, err := metastoreWith(reader, 0).Sections(ctx, request)
		require.EqualError(t, err, "resolving index runs through the resolver: boom")
	})

	t.Run("does not call the reader for a request that carries the tag resolver=local", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) { yield(RemoteRunResult{}, errors.New("must not run")) }
		}}

		tagged := httpreq.InjectQueryTags(ctx, "source=test,resolver=local")
		got, err := metastoreWith(reader, 0).Sections(tagged, request)
		require.NoError(t, err)
		requireSameSections(t, expected.Sections, got.Sections)
		require.Zero(t, reader.calls.Load())
	})

	t.Run("calls the reader for a request that carries another value of the resolver tag", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(_ func(RemoteRunResult, error) bool) {}
		}}

		tagged := httpreq.InjectQueryTags(ctx, "resolver=remote")
		_, err := metastoreWith(reader, 0).Sections(tagged, request)
		require.NoError(t, err)
		require.EqualValues(t, 1, reader.calls.Load())
	})

	t.Run("gives up waiting for a slot of the request when the request ends", func(t *testing.T) {
		reader := &remoteRunSectionsReader{local: localRunSectionsReader{m: fixture.local}}

		canceled, cancel := context.WithCancelCause(ctx)
		cancel(errors.New("request ended"))
		result := reader.readRunLocally(canceled, semaphore.NewWeighted(1), request, indexRun{entries: []IndexEntry{{Path: "obj-1"}}})

		require.EqualError(t, result.err, "waiting for a slot to read a run of the request: request ended")
	})

	t.Run("fails with the error of the context when the context ends before the reader answered every run", func(t *testing.T) {
		canceled, cancel := context.WithCancel(ctx)
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(_ func(RemoteRunResult, error) bool) { cancel() }
		}}

		got, err := metastoreWith(reader, 0).Sections(canceled, request)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, got.Sections)
	})

	t.Run("fails when the reader asks to read a run and also returns its sections", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) {
				yield(RemoteRunResult{RunIndex: 0, Fallback: true, ReadRows: 1}, nil)
			}
		}}

		_, err := metastoreWith(reader, 0).Sections(ctx, request)
		require.EqualError(t, err, "the resolver answered for run 0 with both sections and a request to read the run")
	})

	t.Run("fails when the reader returns a negative row count", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) { yield(RemoteRunResult{RunIndex: 0, ReadRows: -1}, nil) }
		}}

		_, err := metastoreWith(reader, 0).Sections(ctx, request)
		require.EqualError(t, err, "the resolver answered for run 0 with -1 rows")
	})

	// answering resolves a run with a run resolver, as the resolver component does.
	answering := NewRunResolver(fixture.local, RunResolverConfig{Cache: RunEntryCacheConfig{MaxBytes: 64 << 20}}, log.NewNopLogger(), prometheus.NewRegistry())

	t.Run("lists every section when the reader answers one run, asks for another, and leaves the third unanswered", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(ctx context.Context, req SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) {
				resolution, err := answering.ResolveRun(ctx, req, runs[0])
				if err != nil {
					yield(RemoteRunResult{}, err)
					return
				}
				if !yield(RemoteRunResult{RunIndex: 0, Sections: resolution.Sections, ReadRows: resolution.ReadRows}, nil) {
					return
				}
				yield(RemoteRunResult{RunIndex: 1, Fallback: true}, nil)
			}
		}}

		got, err := metastoreWith(reader, 0).Sections(ctx, request)
		require.NoError(t, err)
		requireSameSections(t, expected.Sections, got.Sections)
	})

	t.Run("counts the rows that the reader reports", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(ctx context.Context, req SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) {
				for i, run := range runs {
					resolution, err := answering.ResolveRun(ctx, req, run)
					if err != nil {
						yield(RemoteRunResult{}, err)
						return
					}
					if !yield(RemoteRunResult{RunIndex: i, Sections: resolution.Sections, ReadRows: 7}, nil) {
						return
					}
				}
			}
		}}
		reg := prometheus.NewRegistry()
		metastore := NewObjectMetastore(fixture.bucket, Config{}, log.NewNopLogger(), reg, WithRemoteRunReader(reader, 0))

		_, err := metastore.Sections(ctx, request)
		require.NoError(t, err)

		require.EqualValues(t, 21, gatherHistogram(t, reg, "loki_metastore_stream_filter_sections_total").GetSampleSum())
	})

	t.Run("reads every run itself with a cap of one local read at a time", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(_ func(RemoteRunResult, error) bool) {}
		}}
		bounded, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()

		got, err := metastoreWith(reader, 1).Sections(bounded, request)
		require.NoError(t, err)
		requireSameSections(t, expected.Sections, got.Sections)
	})

	// startGatedSections starts a request in which the reader leaves every run to the metastore, and
	// every index object holds its reads. It returns the number of index objects that a read reached,
	// and a function that lets the reads go and waits for the request.
	startGatedSections := func(t *testing.T, parallelism int) (reached func() int, finish func()) {
		t.Helper()

		gated := newGatedBucket(fixture.bucket)
		var gates []*readGate
		for _, entry := range fixture.entries(ctx, t, request) {
			gates = append(gates, gated.hold(entry.Path, nil))
		}
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) {
				for i := range runs {
					if !yield(RemoteRunResult{RunIndex: i, Fallback: true}, nil) {
						return
					}
				}
			}
		}}
		metastore := NewObjectMetastore(gated, Config{}, log.NewNopLogger(), prometheus.NewRegistry(), WithRemoteRunReader(reader, 0))
		metastore.parallelism = parallelism

		done := make(chan error, 1)
		go func() {
			_, err := metastore.Sections(ctx, request)
			done <- err
		}()

		reached = func() int {
			count := 0
			for _, gate := range gates {
				select {
				case <-gate.entered:
					count++
				default:
				}
			}
			return count
		}
		finish = func() {
			for _, gate := range gates {
				gate.open()
			}
			require.NoError(t, <-done)
		}
		return reached, finish
	}

	t.Run("reads one run at a time when the request allows one read", func(t *testing.T) {
		reached, finish := startGatedSections(t, 1)

		require.Eventually(t, func() bool { return reached() >= 1 }, 10*time.Second, 5*time.Millisecond)
		require.Never(t, func() bool { return reached() > 1 }, 300*time.Millisecond, 10*time.Millisecond)
		finish()
	})

	t.Run("reads several runs at the same time when the request allows several reads", func(t *testing.T) {
		reached, finish := startGatedSections(t, 3)

		require.Eventually(t, func() bool { return reached() == 3 }, 10*time.Second, 5*time.Millisecond)
		finish()
	})

	t.Run("waits for a free local read slot before it reads a run that the reader left unanswered", func(t *testing.T) {
		reader := &scriptedRunReader{run: func(_ context.Context, _ SectionsRequest, _ [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(_ func(RemoteRunResult, error) bool) {}
		}}
		capped := metastoreWith(reader, 1)
		require.NoError(t, capped.fallbackSlots.Acquire(t.Context(), 1))

		waiting, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_, err := capped.Sections(waiting, request)
		require.ErrorIs(t, err, context.DeadlineExceeded)

		capped.fallbackSlots.Release(1)
		got, err := capped.Sections(ctx, request)
		require.NoError(t, err)
		requireSameSections(t, expected.Sections, got.Sections)
	})

	t.Run("cancels the context of the reader when the caller leaves after the first batch", func(t *testing.T) {
		readerContexts := make(chan context.Context, 1)
		reader := &scriptedRunReader{run: func(ctx context.Context, _ SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			readerContexts <- ctx
			return func(yield func(RemoteRunResult, error) bool) {
				for i := range runs {
					if !yield(RemoteRunResult{RunIndex: i, Fallback: true}, nil) {
						return
					}
				}
			}
		}}

		batches := 0
		for _, err := range metastoreWith(reader, 0).SectionsStream(ctx, request) {
			require.NoError(t, err)
			batches++
			break
		}

		require.Equal(t, 1, batches)
		readerContext := <-readerContexts
		require.Eventually(t, func() bool { return readerContext.Err() != nil }, 10*time.Second, 5*time.Millisecond)
	})
}

func TestSectionsStreamWithMixedCopies(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	layout := streams.DefaultShardLayout()

	// Two index objects list the same section. The first lists two streams, and the second lists one.
	fixture := newResolverFixture(t, indexpointers.NewShardBuckets(layout), func(add func(path string, build func(b *indexobj.Builder))) {
		add("two-streams", func(b *indexobj.Builder) {
			observeLabelPostings(b, "shared", 0, 1, labels.FromStrings("app", "foo", "env", "a"), now.Add(-time.Hour), 1)
			observeLabelPostings(b, "shared", 0, 2, labels.FromStrings("app", "foo", "env", "b"), now.Add(-time.Hour), 1)
		})
		add("one-stream", func(b *indexobj.Builder) {
			observeLabelPostings(b, "shared", 0, 1, labels.FromStrings("app", "foo", "env", "a"), now.Add(-time.Hour), 1)
		})
	})
	request := SectionsRequest{
		Start:    now.Add(-3 * time.Hour),
		End:      now.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}
	answering := NewRunResolver(fixture.local, RunResolverConfig{Cache: RunEntryCacheConfig{MaxBytes: 64 << 20}}, log.NewNopLogger(), prometheus.NewRegistry())

	// answerFromCache answers the runs that fromCache selects from the cache, and leaves the others to
	// the metastore.
	answerFromCache := func(fromCache func(smallest, i int) bool) *scriptedRunReader {
		return &scriptedRunReader{run: func(ctx context.Context, req SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
			return func(yield func(RemoteRunResult, error) bool) {
				resolutions := make([]RunResolution, len(runs))
				smallest := 0
				for i, run := range runs {
					resolution, err := answering.ResolveRun(ctx, req, run)
					if err != nil {
						yield(RemoteRunResult{}, err)
						return
					}
					resolutions[i] = resolution
					if resolution.ReadRows < resolutions[smallest].ReadRows {
						smallest = i
					}
				}
				for i := range runs {
					result := RemoteRunResult{RunIndex: i, Fallback: true}
					if fromCache(smallest, i) {
						result = RemoteRunResult{RunIndex: i, Sections: resolutions[i].Sections, ReadRows: resolutions[i].ReadRows, FromCache: true}
					}
					if !yield(result, nil) {
						return
					}
				}
			}
		}}
	}
	metastoreWith := func(reader RemoteRunReader) *ObjectMetastore {
		return NewObjectMetastore(fixture.bucket, Config{}, log.NewNopLogger(), prometheus.NewRegistry(), WithRemoteRunReader(reader, 0))
	}

	t.Run("lists the section once and counts the nested copy when the cache lists a subset of the streams of the local read", func(t *testing.T) {
		metastore := metastoreWith(answerFromCache(func(smallest, i int) bool { return i == smallest }))

		got, err := metastore.Sections(ctx, request)
		require.NoError(t, err)

		require.Len(t, got.Sections, 1)
		ids := slices.Clone(got.Sections[0].StreamIDs)
		slices.Sort(ids)
		require.Contains(t, [][]int64{{1}, {1, 2}}, ids, "the first copy to arrive stays")
		require.EqualValues(t, 1, testutil.ToFloat64(metastore.metrics.nestedDuplicateSectionsTotal))
	})

	t.Run("fails when two copies from the cache list different streams", func(t *testing.T) {
		metastore := metastoreWith(answerFromCache(func(_, _ int) bool { return true }))

		_, err := metastore.Sections(ctx, request)
		require.ErrorIs(t, err, errDifferentSectionStatistics)
	})

	t.Run("fails when the copy from the cache lists more streams than the local copy", func(t *testing.T) {
		metastore := metastoreWith(answerFromCache(func(smallest, i int) bool { return i != smallest }))

		_, err := metastore.Sections(ctx, request)
		require.ErrorIs(t, err, errDifferentSectionStatistics)
	})

	t.Run("fails when two local copies list different streams", func(t *testing.T) {
		metastore := metastoreWith(answerFromCache(func(_, _ int) bool { return false }))

		_, err := metastore.Sections(ctx, request)
		require.ErrorIs(t, err, errDifferentSectionStatistics)
	})
}

func TestResolverTag(t *testing.T) {
	tagged := func(tags string) context.Context { return httpreq.InjectQueryTags(t.Context(), tags) }

	t.Run("returns the value of the tag in lower case", func(t *testing.T) {
		require.Equal(t, "local", resolverTag(tagged("resolver=LOCAL")))
	})

	t.Run("finds the tag among other tags", func(t *testing.T) {
		require.Equal(t, "remote", resolverTag(tagged("source=test,resolver=remote,feature=x")))
	})

	t.Run("returns no value for a request without the tag", func(t *testing.T) {
		require.Empty(t, resolverTag(tagged("source=test")))
		require.Empty(t, resolverTag(t.Context()))
	})
}

func TestDescriptorsOf(t *testing.T) {
	t.Run("builds the descriptor that the local read path builds for the same rows", func(t *testing.T) {
		section := SectionStreams{
			Section:        postings.SectionRef{ObjectPath: "obj", SectionIndex: 3},
			StreamBitmap:   streamBitsetOf([]int64{1, 9, 10}),
			MinTimestamp:   100,
			MaxTimestamp:   200,
			AmbiguousNames: []string{"env", "env", "app"},
		}

		var want *DataobjSectionDescriptor
		for _, row := range expandResults([]SectionStreams{section}) {
			if want == nil {
				want = newSectionDescriptor(row)
				continue
			}
			want.merge(row)
		}

		got := descriptorsOf([]SectionStreams{section}, "run", false)
		require.Len(t, got, 1)
		require.Equal(t, want, got[0].DataobjSectionDescriptor)
		require.Equal(t, "run", got[0].IndexRun)
	})

	t.Run("marks the descriptors that the cache of the resolver component listed", func(t *testing.T) {
		sections := []SectionStreams{{Section: postings.SectionRef{ObjectPath: "obj"}, StreamBitmap: []byte{1}}}

		require.True(t, descriptorsOf(sections, "run", true)[0].bucketed)
		require.False(t, descriptorsOf(sections, "run", false)[0].bucketed)
	})

	t.Run("drops a section without a stream because the local read path has no row for it", func(t *testing.T) {
		require.Empty(t, descriptorsOf([]SectionStreams{{Section: postings.SectionRef{ObjectPath: "obj", SectionIndex: 0}}}, "run", false))
	})
}

// scriptedRunReader is a [RemoteRunReader] that answers as its function says.
type scriptedRunReader struct {
	calls atomic.Int32
	run   func(ctx context.Context, req SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error]
}

func (r *scriptedRunReader) ResolveRuns(ctx context.Context, req SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error] {
	r.calls.Add(1)
	return r.run(ctx, req, runs)
}
