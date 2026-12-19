package compactor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// testLogObject is a log object with one section that holds the streams with
// service_name values from minValue to maxValue.
type testLogObject struct {
	path               string
	minValue, maxValue string
}

// seedPairIndex writes an index of objects with the sort schema schema, and
// adds it to the ToC of imWindow.
func seedPairIndex(ctx context.Context, t *testing.T, bucket objstore.Bucket, path, schema string, objects ...testLogObject) {
	t.Helper()
	buildCurrentIndexWithStats(ctx, t, bucket, "acme", path, pairStats(schema, objects...))
}

// pairStats returns the stats rows of objects with the sort schema schema,
// which must name one label. Each object has 100 bytes per value.
func pairStats(schema string, objects ...testLogObject) []stats.Stat {
	label := strings.TrimPrefix(schema, "label:")
	var rows []stats.Stat
	for _, object := range objects {
		for _, value := range []string{object.minValue, object.maxValue} {
			rows = append(rows, stats.Stat{
				ObjectPath: object.path, SectionIndex: 0, SortSchema: schema,
				Labels:       map[string]string{label: value},
				MinTimestamp: imWindow().Add(time.Hour).UnixNano(), MaxTimestamp: imWindow().Add(2 * time.Hour).UnixNano(),
				RowCount: 1, UncompressedSize: 100,
			})
		}
	}
	return rows
}

// pairSourcePaths returns the paths of the source index objects of job.
func pairSourcePaths(job pairJob) []string { return job.replaces().sourcePaths() }

func TestPlanPairWindow(t *testing.T) {
	ctx := context.Background()
	now := imWindow().Add(time.Hour)
	const schema = "label:service_name"

	newCoordinator := func(t *testing.T, bucket objstore.Bucket) *coordinator {
		return newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{}, fixedClock(now), newFakeLimits("acme"))
	}

	t.Run("merges K pairs of one level and leaves the pairs that do not fill a merge", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/c", schema, testLogObject{"logs/c", "a", "z"})
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Equal(t, 3, plan.indexRuns)
		require.Len(t, plan.jobs, 1)
		merge, ok := plan.jobs[0].(*pairMerge)
		require.True(t, ok)
		require.Len(t, merge.scope.sources, 2)
		require.Equal(t, 1, merge.level)
		require.Len(t, merge.logTasks, 1)
		require.Len(t, merge.logTasks[0].Runs, 2)
		require.Equal(t, int64(400), merge.logTasks[0].InputBytes)
	})

	t.Run("keeps the log objects of one log run together as one pair", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a-0", "a", "b"}, testLogObject{"logs/a-1", "c", "d"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Len(t, plan.jobs, 1)
		merge, ok := plan.jobs[0].(*pairMerge)
		require.True(t, ok)
		require.ElementsMatch(t, []string{"indexes/a", "indexes/b"}, pairSourcePaths(merge))
	})

	t.Run("splits an index run whose log objects form more than one log run", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a-0", "a", "c"}, testLogObject{"logs/a-1", "b", "d"})
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Len(t, plan.jobs, 1)
		split, ok := plan.jobs[0].(*pairSplit)
		require.True(t, ok)
		require.Equal(t, []string{"indexes/a"}, pairSourcePaths(split))
		require.Len(t, split.logRuns, 2)
	})

	t.Run("leaves a legacy index run as it is and plans the merges of the pairs when legacy index runs are ignored", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/legacy", schema, testLogObject{"logs/legacy-0", "a", "c"}, testLogObject{"logs/legacy-1", "b", "d"})
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, ignoreLegacy)
		require.NoError(t, err)
		require.Len(t, plan.legacy, 1)
		require.Equal(t, []string{"indexes/legacy"}, plan.legacy[0].indexRun.paths())
		require.Len(t, plan.legacy[0].logRuns, 2)
		require.Len(t, plan.jobs, 1)
		_, isMerge := plan.jobs[0].(*pairMerge)
		require.True(t, isMerge)
		require.ElementsMatch(t, []string{"indexes/a", "indexes/b"}, pairSourcePaths(plan.jobs[0]))
	})

	t.Run("skips the index runs that a running job leases", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{indexes: map[string]struct{}{"indexes/a": {}}}, splitLegacy)
		require.NoError(t, err)
		require.Equal(t, 2, plan.indexRuns)
		require.Empty(t, plan.jobs)
	})

	t.Run("never merges pairs of different stream layouts", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", "label:app", testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Empty(t, plan.jobs)
	})

	t.Run("skips every index run that shares a log object with another index run", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/shared", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/shared", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/c", schema, testLogObject{"logs/c", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/d", schema, testLogObject{"logs/d", "a", "z"})
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Len(t, plan.jobs, 1)
		require.ElementsMatch(t, []string{"indexes/c", "indexes/d"}, pairSourcePaths(plan.jobs[0]))
		require.Equal(t, float64(2), testutil.ToFloat64(c.metrics.pairSkippedIndexesTotal.WithLabelValues("acme", pairSkipReasonSharedLogObject)))
	})

	t.Run("skips an index run that shares a log object with a planned job", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{logObjects: map[string]struct{}{"logs/a": {}}}, splitLegacy)
		require.NoError(t, err)
		require.Empty(t, plan.jobs)
		require.Equal(t, float64(1), testutil.ToFloat64(c.metrics.pairSkippedIndexesTotal.WithLabelValues("acme", pairSkipReasonSharedLogObject)))
	})

	t.Run("plans no job in a window where the stats of an index run fail to read", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/c", schema, testLogObject{"logs/c", "a", "z"})
		failing := indexReadBucket{Bucket: bucket, onRead: func(_ context.Context, name string) error {
			if name == "indexes/a" {
				return errors.New("read failed")
			}
			return nil
		}}
		c := newCoordinator(t, failing)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Equal(t, 1, plan.statsReadFailures)
		require.Equal(t, 3, plan.indexRuns)
		require.Empty(t, plan.jobs)
		require.Equal(t, float64(1), testutil.ToFloat64(c.metrics.pairSkippedIndexesTotal.WithLabelValues("acme", pairSkipReasonReadFailed)))
	})

	t.Run("skips and counts as corrupt a legacy index run whose index objects have no posting key order", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildIndexWithStatsAndPostings(ctx, t, bucket, "acme", "indexes/run-a", pairStats(schema, testLogObject{"logs/x", "a", "c"}))
		buildIndexWithStatsAndPostings(ctx, t, bucket, "acme", "indexes/run-b", pairStats(schema, testLogObject{"logs/y", "b", "d"}))
		pointer := func(path string) indexpointers.IndexPointer {
			return indexpointers.IndexPointer{Path: path, StartTs: imWindow().Add(time.Hour), EndTs: imWindow().Add(2 * time.Hour), RunID: 1, RunLength: 2}
		}
		writeToCWithPointers(ctx, t, bucket, "acme", imWindow(), pointer("indexes/run-a"), pointer("indexes/run-b"))
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Empty(t, plan.jobs)
		require.Equal(t, float64(1), testutil.ToFloat64(c.metrics.corruptIndexesTotal.WithLabelValues("acme", phaseLabelPairMerge)))
	})

	t.Run("skips and counts a corrupt index run", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildMixedLayoutIndex(ctx, t, bucket, "acme", "indexes/corrupt")
		writeToCReferencing(ctx, t, bucket, "acme", imWindow(), "indexes/corrupt")
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Empty(t, plan.jobs)
		require.Zero(t, plan.statsReadFailures)
		require.Equal(t, float64(1), testutil.ToFloat64(c.metrics.corruptIndexesTotal.WithLabelValues("acme", phaseLabelPairMerge)))
	})

	t.Run("skips and counts an index run without stats rows", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/postings-only")
		writeToCReferencing(ctx, t, bucket, "acme", imWindow(), "indexes/postings-only")
		c := newCoordinator(t, bucket)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Empty(t, plan.jobs)
		require.Equal(t, float64(1), testutil.ToFloat64(c.metrics.pairSkippedIndexesTotal.WithLabelValues("acme", pairSkipReasonNoStats)))
	})

	t.Run("skips a merge with a sort prefix above the maximum key size", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)
		c.cfg.MaxLogKeySize = flagext.Bytes(199)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Empty(t, plan.jobs)
		require.Equal(t, float64(1), testutil.ToFloat64(c.metrics.logMergeSkippedMergesTotal.WithLabelValues("acme")))
	})

	t.Run("skips a merge of exactly the maximum run size of the tenant without counting a skipped merge", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		limits := newFakeLimits("acme")
		limits.setMaxLogsRunUncompressedBytes("acme", 400)
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{}, fixedClock(now), limits)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Empty(t, plan.jobs)
		require.Zero(t, testutil.ToFloat64(c.metrics.logMergeSkippedMergesTotal.WithLabelValues("acme")))
	})

	t.Run("plans a merge below the maximum run size of the tenant", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		limits := newFakeLimits("acme")
		limits.setMaxLogsRunUncompressedBytes("acme", 401)
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{}, fixedClock(now), limits)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Len(t, plan.jobs, 1)
	})

	t.Run("plans a merge after the maximum run size of the tenant is removed at runtime", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		limits := newFakeLimits("acme")
		limits.setMaxLogsRunUncompressedBytes("acme", 400)
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{}, fixedClock(now), limits)
		planner := c.newPairPlanner(newLogSectionsCache("acme", c.metrics))

		plan, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Empty(t, plan.jobs)

		limits.setMaxLogsRunUncompressedBytes("acme", 0)
		plan, err = planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Len(t, plan.jobs, 1)
	})

	t.Run("a merge in a key window reads no keys again", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)
		cache := newLogSectionsCache("acme", c.metrics)
		cache.retainWindows([]time.Time{imWindow()})
		planner := c.newPairPlanner(cache)
		_, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)

		plan, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)

		require.Len(t, plan.jobs, 1)
		require.Zero(t, testutil.ToFloat64(c.metrics.pairStatsKeyReadsTotal.WithLabelValues("acme")))
	})

	t.Run("a merge outside the key windows reads the keys of its sources again only when they come from the cache and plans the same merge", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)
		c.cfg.MaxLogTaskSize = flagext.Bytes(200)
		planner := c.newPairPlanner(newLogSectionsCache("acme", c.metrics))
		keyReads := func() float64 { return testutil.ToFloat64(c.metrics.pairStatsKeyReadsTotal.WithLabelValues("acme")) }

		fromBucket, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Zero(t, keyReads())
		fromCache, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)

		require.Equal(t, float64(2), keyReads())
		require.Len(t, fromBucket.jobs, 1)
		require.Len(t, fromCache.jobs, 1)
		wantMerge, ok := fromBucket.jobs[0].(*pairMerge)
		require.True(t, ok)
		gotMerge, ok := fromCache.jobs[0].(*pairMerge)
		require.True(t, ok)
		require.Equal(t, wantMerge.logTasks, gotMerge.logTasks)
		require.Equal(t, wantMerge.scope, gotMerge.scope)
	})

	t.Run("a merge whose keys fail to read is skipped and counted as a read failure and as a key read", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		counting := newCountingBucket(bucket)
		c := newCoordinator(t, counting.wrapped())
		planner := c.newPairPlanner(newLogSectionsCache("acme", c.metrics))
		_, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)

		counting.fail.Store(true)
		plan, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)

		require.Empty(t, plan.jobs)
		require.Equal(t, 1, plan.keyReadFailures)
		require.False(t, plan.isComplete())
		require.Equal(t, float64(2), testutil.ToFloat64(c.metrics.pairSkippedIndexesTotal.WithLabelValues("acme", pairSkipReasonReadFailed)))
		require.Equal(t, float64(1), testutil.ToFloat64(c.metrics.pairStatsKeyReadsTotal.WithLabelValues("acme")))
	})

	t.Run("a merge whose keys fail to read does not stop the other merges of its layout group", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		for _, path := range []string{"indexes/a", "indexes/b", "indexes/c", "indexes/d"} {
			seedPairIndex(ctx, t, bucket, path, schema, testLogObject{path + ".log", "a", "z"})
		}
		var failReads atomic.Bool
		failing := indexReadBucket{Bucket: bucket, onRead: func(_ context.Context, name string) error {
			if failReads.Load() && name == "indexes/a" {
				return errors.New("read failed")
			}
			return nil
		}}
		c := newCoordinator(t, failing)
		planner := c.newPairPlanner(newLogSectionsCache("acme", c.metrics))
		_, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)

		failReads.Store(true)
		plan, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)

		require.Len(t, plan.jobs, 1)
		require.Equal(t, 1, plan.keyReadFailures)
		require.NotContains(t, pairSourcePaths(plan.jobs[0]), "indexes/a")
	})

	t.Run("a merge with a log object of no pair counts as an unknown pair and not as a key read failure", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)
		planner := c.newPairPlanner(newLogSectionsCache("acme", c.metrics))
		plan, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Len(t, plan.pairs, 2)
		orphan := plan.pairs[1]
		orphan.indexRun = runOfPath("indexes/b")
		orphan.logSections = nil

		merges, keyReadFailures := planner.planMerges(ctx, log.NewNopLogger(), "acme", imWindow(), []pair{plan.pairs[0], orphan}, rangeio.DefaultRangesReader())

		require.Empty(t, merges)
		require.Zero(t, keyReadFailures)
		require.Equal(t, float64(2), testutil.ToFloat64(c.metrics.pairSkippedIndexesTotal.WithLabelValues("acme", pairSkipReasonUnknownPair)))
		require.Zero(t, testutil.ToFloat64(c.metrics.pairSkippedIndexesTotal.WithLabelValues("acme", pairSkipReasonReadFailed)))
	})

	t.Run("a merge whose keys are not read because the context is done counts as a key read failure but not as a read failure", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)
		planner := c.newPairPlanner(newLogSectionsCache("acme", c.metrics))
		_, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		cached, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()

		merges, keyReadFailures := planner.planMerges(cancelled, log.NewNopLogger(), "acme", imWindow(), cached.pairs, rangeio.DefaultRangesReader())

		require.Empty(t, merges)
		require.Equal(t, 1, keyReadFailures)
		require.Zero(t, testutil.ToFloat64(c.metrics.pairSkippedIndexesTotal.WithLabelValues("acme", pairSkipReasonReadFailed)))
	})

	t.Run("splits a merge above the maximum task size into log tasks by sort prefix", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)
		c.cfg.MaxLogTaskSize = flagext.Bytes(200)

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Len(t, plan.jobs, 1)
		merge, ok := plan.jobs[0].(*pairMerge)
		require.True(t, ok)
		require.Len(t, merge.logTasks, 2)
		var inputBytes int64
		for _, task := range merge.logTasks {
			inputBytes += task.InputBytes
		}
		require.Equal(t, int64(400), inputBytes)
	})

	t.Run("reads the index objects through a new buffer pool in each call", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		seedPairIndex(ctx, t, bucket, "indexes/b", schema, testLogObject{"logs/b", "a", "z"})
		c := newCoordinator(t, bucket)
		var pools []*rangeio.BufferPool
		c.newRangeIOConfig = func() (rangeio.Config, error) {
			cfg, err := rangeio.DefaultConfigWithBufferPool(64 << 20)
			pools = append(pools, cfg.BufferPool)
			return cfg, err
		}
		planner := c.newPairPlanner(newLogSectionsCache("acme", c.metrics))

		_, err := planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		_, err = planner.planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)

		require.Len(t, pools, 2)
		require.NotSame(t, pools[0], pools[1])
		require.Positive(t, pools[0].IdleBytes())
	})

	t.Run("returns an error when the range I/O config fails to build", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairIndex(ctx, t, bucket, "indexes/a", schema, testLogObject{"logs/a", "a", "z"})
		c := newCoordinator(t, bucket)
		c.newRangeIOConfig = func() (rangeio.Config, error) { return rangeio.Config{}, errors.New("no pool") }

		_, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)

		require.EqualError(t, err, "building the range I/O config: no pool")
	})

	t.Run("has no work in a window without a ToC", func(t *testing.T) {
		c := newCoordinator(t, objstore.NewInMemBucket())

		plan, err := c.newPairPlanner(newLogSectionsCache("acme", c.metrics)).planWindow(ctx, "acme", imWindow(), leaseSnapshot{}, splitLegacy)
		require.NoError(t, err)
		require.Equal(t, pairWindowPlan{}, plan)
	})
}
