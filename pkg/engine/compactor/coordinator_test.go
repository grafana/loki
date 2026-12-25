package compactor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/backoff"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	compactionv2pb "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2/proto"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/engine/internal/workflow"
)

// fakeRunner records each runPlan invocation. Tests pass fakeRunner.run to the
// coordinator's dispatchers instead of a real scheduler and worker pair.
type fakeRunner struct {
	mu    sync.Mutex
	calls []runCall
	err   error // returned from every call when non-nil

	// failOnCall, when > 0, makes the Nth run invocation (1-based) return an
	// error while all others succeed. Used to simulate one failed job.
	failOnCall int

	// respond, when non-nil, decides the result of every call after run
	// records it. It overrides err, failOnCall and the default artifact.
	respond runFunc
}

type runCall struct {
	opts workflow.Options
	plan *physical.Plan
	path string
}

func (f *fakeRunner) run(ctx context.Context, opts workflow.Options, plan *physical.Plan) ([]v2.ResultArtifact, error) {
	f.mu.Lock()
	n := len(f.calls) + 1
	path := fmt.Sprintf("indexes/tenants/test/aa/artifact-%02d", n)
	f.calls = append(f.calls, runCall{opts: opts, plan: plan, path: path})
	f.mu.Unlock()
	if f.respond != nil {
		return f.respond(ctx, opts, plan)
	}
	if f.err != nil {
		return nil, f.err
	}
	if f.failOnCall > 0 && n == f.failOnCall {
		return nil, errors.New("fakeRunner: forced failure on call")
	}
	return []v2.ResultArtifact{{Path: path}}, nil
}

func (f *fakeRunner) snapshot() []runCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]runCall(nil), f.calls...)
}

// fakeReplacer records each ReplaceIndexPointers invocation and returns
// configurable (swapped, err) tuples.
type fakeReplacer struct {
	mu      sync.Mutex
	calls   []replaceCall
	swapped bool
	err     error
}

type replaceCall struct {
	window   time.Time
	tenant   string
	oldPaths []string
	newRuns  []metastore.IndexRunEntries
	// newEntries are the entries of newRuns, in order.
	newEntries []metastore.TableOfContentsEntry
}

func (f *fakeReplacer) ReplaceIndexPointers(
	_ context.Context,
	window time.Time,
	tenant string,
	oldPaths []string,
	newRuns []metastore.IndexRunEntries,
) (bool, error) {
	var newEntries []metastore.TableOfContentsEntry
	for _, run := range newRuns {
		newEntries = append(newEntries, run...)
	}
	f.mu.Lock()
	f.calls = append(f.calls, replaceCall{window, tenant, append([]string(nil), oldPaths...), append([]metastore.IndexRunEntries(nil), newRuns...), newEntries})
	f.mu.Unlock()
	return f.swapped, f.err
}

func (f *fakeReplacer) snapshot() []replaceCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]replaceCall(nil), f.calls...)
}

// errBucket wraps a Bucket but fails Get with a non-not-found error, to exercise
// the transient-read-error path in discoverTenants.
// indexReadBucket calls onRead before each read of an object under indexes/.
// When onRead returns an error, the read returns that error and reads nothing.
// done runs after the read returns. Both get the path of the object.
type indexReadBucket struct {
	objstore.Bucket
	onRead func(ctx context.Context, name string) error
	done   func(name string)
}

func (b indexReadBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	if !strings.HasPrefix(name, "indexes/") {
		return b.Bucket.Get(ctx, name)
	}
	if err := b.before(ctx, name); err != nil {
		return nil, err
	}
	defer b.after(name)
	return b.Bucket.Get(ctx, name)
}

func (b indexReadBucket) GetRange(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if !strings.HasPrefix(name, "indexes/") {
		return b.Bucket.GetRange(ctx, name, offset, length)
	}
	if err := b.before(ctx, name); err != nil {
		return nil, err
	}
	defer b.after(name)
	return b.Bucket.GetRange(ctx, name, offset, length)
}

func (b indexReadBucket) before(ctx context.Context, name string) error {
	if b.onRead == nil {
		return nil
	}
	return b.onRead(ctx, name)
}

func (b indexReadBucket) after(name string) {
	if b.done != nil {
		b.done(name)
	}
}

type errBucket struct{ objstore.Bucket }

func (errBucket) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("errBucket: forced read failure")
}
func (errBucket) Iter(context.Context, string, func(string) error, ...objstore.IterOption) error {
	return errors.New("errBucket: forced list failure")
}
func (errBucket) IsObjNotFoundErr(error) bool { return false }

// newTestCoordinator builds a coordinator wired to the supplied fakes plus a
// default-configured Config with K=2.
func newTestCoordinator(t *testing.T, bucket objstore.Bucket, runner *fakeRunner, replacer tocReplacer, clock func() time.Time, limits Limits) *coordinator {
	t.Helper()
	if limits == nil {
		limits = newFakeLimits() // enables nothing by default
	}
	cfg := Config{
		Enabled:             true,
		PollingInterval:     5 * time.Minute,
		MaxRunsPerTask:      2,
		Scheduler:           SchedulerConfig{Endpoint: defaultEndpoint},
		TaskRetryMinBackoff: time.Millisecond,
		TaskRetryMaxBackoff: time.Millisecond,
	}
	metrics := newCoordinatorMetrics(prometheus.NewRegistry())
	logger := log.NewNopLogger()
	return &coordinator{
		cfg:            cfg,
		logger:         logger,
		pairLogger:     logger,
		indexBucket:    bucket,
		pairDispatcher: newPlanDispatcher(logger, runner.run, 0, cfg.TaskMaxRetries, cfg.taskRetryBackoff(), metrics.taskAttemptsTotal),
		publisher:      &tocPublisher{writer: replacer, timeout: 30 * time.Second},
		clock:          clock,
		sleep:          sleepUntil,
		metrics:        metrics,
		limits:         limits,

		logMergePlanningStrategy: newTestLogMergePlanningStrategy(t, cfg.MaxRunsPerTask),
		newRangeIOConfig:         defaultRangeIOConfig,
	}
}

func TestNewCoordinator(t *testing.T) {
	t.Run("passes the task retry settings to the dispatcher", func(t *testing.T) {
		cfg := Config{
			TaskMaxRetries:      2,
			TaskRetryMinBackoff: 3 * time.Second,
			TaskRetryMaxBackoff: 4 * time.Second,
			MaxRunsPerTask:      2,
		}

		c, err := newCoordinator(cfg, log.NewNopLogger(), objstore.NewInMemBucket(), nil, nil, nil, prometheus.NewRegistry(), newFakeLimits(), defaultRangeIOConfig)
		require.NoError(t, err)
		require.Equal(t, 2, c.pairDispatcher.maxRetries)
		require.Equal(t, backoff.Config{MinBackoff: 3 * time.Second, MaxBackoff: 4 * time.Second}, c.pairDispatcher.retryBackoff)
	})

	t.Run("returns an error when max runs per task is below 2", func(t *testing.T) {
		_, err := newCoordinator(Config{MaxRunsPerTask: 1}, log.NewNopLogger(), objstore.NewInMemBucket(), nil, nil, nil, prometheus.NewRegistry(), newFakeLimits(), defaultRangeIOConfig)
		require.Error(t, err)
	})
}

func newTestLogMergePlanningStrategy(t *testing.T, k int) *v2.SizeLeveledStrategy {
	t.Helper()
	s, err := v2.NewSizeLeveledStrategy(v2.DefaultSizeLevelBase, v2.DefaultSizeLevelRatio, k)
	require.NoError(t, err)
	return s
}

// fixedClock returns a clock function pinned to t.
func fixedClock(t time.Time) func() time.Time { return func() time.Time { return t } }

func mergeNodeRuns(t *testing.T, plan *physical.Plan) []*compactionv2pb.RunRef {
	t.Helper()
	root, err := plan.Root()
	require.NoError(t, err)
	switch n := root.(type) {
	case *physical.LogMerge:
		return n.Runs
	case *physical.IndexMerge:
		return n.Runs
	default:
		t.Fatalf("plan root is %T, want LogMerge or IndexMerge", root)
		return nil
	}
}

func buildOverlappingPostingsIndex(ctx context.Context, t *testing.T, bucket objstore.Bucket, tenant, path string) {
	t.Helper()
	buildIndexWithPostings(ctx, t, bucket, tenant, path, 1<<20, []postings.Row{
		{Kind: postings.KindLabel, ObjectPath: path + ".log-0", ColumnName: "service_name", LabelValue: "a", MinTimestamp: 10, MaxTimestamp: 20},
		{Kind: postings.KindLabel, ObjectPath: path + ".log-1", ColumnName: "service_name", LabelValue: "z", MinTimestamp: 30, MaxTimestamp: 40},
	})
}

// buildCurrentIndexWithStats writes an index at path and adds path to the ToC
// for imWindow.
func buildCurrentIndexWithStats(ctx context.Context, t *testing.T, bucket objstore.Bucket, tenant, path string, rows []stats.Stat) {
	t.Helper()
	buildIndexWithStatsAndPostings(ctx, t, bucket, tenant, path, rows)
	writeToCReferencing(ctx, t, bucket, tenant, imWindow(), path)
}

// buildIndexWithStatsAndPostings writes an index at path with rows and one
// postings row for each log section of rows.
func buildIndexWithStatsAndPostings(ctx context.Context, t *testing.T, bucket objstore.Bucket, tenant, path string, rows []stats.Stat) {
	t.Helper()
	seen := make(map[string]bool)
	var postingRows []postings.Row
	for _, row := range rows {
		key := fmt.Sprintf("%s#%d", row.ObjectPath, row.SectionIndex)
		if seen[key] {
			continue
		}
		seen[key] = true
		postingRows = append(postingRows, postings.Row{
			Kind:         postings.KindLabel,
			ObjectPath:   row.ObjectPath,
			SectionIndex: row.SectionIndex,
			ColumnName:   "layout",
			LabelValue:   "current",
			ShardBuckets: int64(streams.DefaultShardLayout().Buckets()),
		})
	}
	buildIndex(ctx, t, bucket, testIndexObject{
		tenant:       tenant,
		path:         path,
		sectionSize:  1 << 21,
		shardBuckets: streams.DefaultShardBuckets,
		stats:        rows,
		postings:     postingRows,
	})
}

// writeToCReferencing adds an entry for each path to the tenant's ToC for
// window. It keeps the entries that exist, so delete the ToC first to replace
// its contents.
func writeToCReferencing(ctx context.Context, t *testing.T, bucket objstore.Bucket, tenant string, window time.Time, paths ...string) {
	t.Helper()
	entries := make([]testIndex, len(paths))
	for i, path := range paths {
		entries[i] = testIndex{path: path, start: window.Add(time.Hour), end: window.Add(2 * time.Hour)}
	}
	writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{tenant: entries})
}

func imWindow() time.Time {
	return time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
}

// seedWindowToC writes a two-index ToC entry per tenant into bucket for the
// given window, so multiple windows can coexist in one bucket. The window is
// encoded into each path to keep paths distinct across windows.
func seedWindowToC(ctx context.Context, t *testing.T, bucket objstore.Bucket, window time.Time, tenants ...string) {
	t.Helper()
	entries := map[string][]testIndex{}
	for _, tn := range tenants {
		prefix := "[REDACTED]" + window.Format("20060102T150405Z") + "/" + tn
		buildOverlappingPostingsIndex(ctx, t, bucket, tn, prefix+"/0")
		buildOverlappingPostingsIndex(ctx, t, bucket, tn, prefix+"/1")
		entries[tn] = []testIndex{
			{path: prefix + "/0", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
			{path: prefix + "/1", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
		}
	}
	writeToCWithIndexes(ctx, t, bucket, entries)
}

func keys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestDiscoverTenants(t *testing.T) {
	current := imWindow()
	prev := current.Add(-metastore.MetastoreWindowSize)
	newC := func(t *testing.T, bucket objstore.Bucket) *coordinator {
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{}, fixedClock(current.Add(time.Hour)), nil)
		c.cfg.Lookback = 1 * metastore.MetastoreWindowSize
		return c
	}

	t.Run("unions the tenants of every window", func(t *testing.T) {
		ctx := t.Context()
		bucket := objstore.NewInMemBucket()
		seedWindowToC(ctx, t, bucket, current, "acme")
		seedWindowToC(ctx, t, bucket, prev, "bravo")

		tenants, err := newC(t, bucket).discoverTenants(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"acme", "bravo"}, keys(tenants))
	})

	t.Run("skips a window with no ToCs and returns the other tenants", func(t *testing.T) {
		ctx := t.Context()
		bucket := objstore.NewInMemBucket()
		seedWindowToC(ctx, t, bucket, prev, "bravo")

		tenants, err := newC(t, bucket).discoverTenants(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"bravo"}, keys(tenants))
	})

	t.Run("ignores a shared ToC from before the per-tenant layout", func(t *testing.T) {
		ctx := t.Context()
		bucket := objstore.NewInMemBucket()
		seedWindowToC(ctx, t, bucket, prev, "bravo")
		legacyPath := strings.TrimSuffix(metastore.TableOfContentsWindowPrefix(current), "/") + ".toc"
		require.NoError(t, bucket.Upload(ctx, legacyPath, strings.NewReader("legacy")))

		tenants, err := newC(t, bucket).discoverTenants(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"bravo"}, keys(tenants))
	})

	t.Run("fails when listing ToCs fails", func(t *testing.T) {
		tenants, err := newC(t, errBucket{objstore.NewInMemBucket()}).discoverTenants(t.Context())
		require.ErrorContains(t, err, "forced list failure")
		require.Nil(t, tenants)
	})
}

func TestCompactionEnabled(t *testing.T) {
	t.Run("returns true for a tenant with compaction enabled", func(t *testing.T) {
		c := newTestCoordinator(t, objstore.NewInMemBucket(), &fakeRunner{}, &fakeReplacer{}, time.Now, newFakeLimits("acme"))
		require.True(t, c.compactionEnabled("acme"))
	})

	t.Run("returns false for a tenant with compaction disabled", func(t *testing.T) {
		c := newTestCoordinator(t, objstore.NewInMemBucket(), &fakeRunner{}, &fakeReplacer{}, time.Now, newFakeLimits())
		require.False(t, c.compactionEnabled("acme"))
	})
}

func TestRunTenant(t *testing.T) {
	t.Run("deletes the tenant's metrics when the loop exits", func(t *testing.T) {
		c := newTestCoordinator(t, objstore.NewInMemBucket(), &fakeRunner{}, &fakeReplacer{}, time.Now, newFakeLimits("acme"))
		c.metrics.lastPlanTimestampSeconds.WithLabelValues("acme").Set(1)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		c.runTenant(ctx, "acme")

		require.Zero(t, testutil.CollectAndCount(c.metrics.lastPlanTimestampSeconds))
	})

	t.Run("runs the coupled planner and deletes its metrics when it stops", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		seedPairs(t, bucket, "indexes/a", "indexes/b")
		c := newPairTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{swapped: true})
		ctx, cancel := context.WithCancel(t.Context())
		var failedJobs float64
		c.sleep = func(context.Context, time.Duration) {
			require.Eventually(t, func() bool {
				failedJobs = pairJobsCount(c, pairJobKindMerge, pairJobOutcomeFailed)
				return failedJobs > 0
			}, 5*time.Second, time.Millisecond)
			cancel()
		}

		c.runTenant(ctx, "acme")

		require.Equal(t, float64(1), failedJobs, "the merge fails, because the fake log merge writes no index")
		require.Zero(t, testutil.CollectAndCount(c.metrics.pairJobsTotal))
	})
}

func TestCoordinatorWindows(t *testing.T) {
	current := imWindow()
	newC := func(lookback time.Duration) *coordinator {
		return &coordinator{cfg: Config{Lookback: lookback}, clock: fixedClock(current.Add(time.Hour))}
	}

	t.Run("returns the current window and the older windows of the lookback, newest first", func(t *testing.T) {
		require.Equal(t, []time.Time{
			current,
			current.Add(-metastore.MetastoreWindowSize),
			current.Add(-2 * metastore.MetastoreWindowSize),
		}, newC(24*time.Hour).windows())
	})

	t.Run("rounds a lookback that is not a whole number of windows up", func(t *testing.T) {
		require.Len(t, newC(13*time.Hour).windows(), 3)
		require.Len(t, newC(12*time.Hour).windows(), 2)
	})

	t.Run("returns 61 windows for a lookback of 30 days", func(t *testing.T) {
		require.Len(t, newC(30*24*time.Hour).windows(), 61)
	})
}

func TestRunsTimeRange(t *testing.T) {
	section := func(minTS, maxTS int64) *compactionv2pb.SectionRef {
		return &compactionv2pb.SectionRef{MinTimestamp: minTS, MaxTimestamp: maxTS}
	}

	tests := []struct {
		name               string
		runs               []*compactionv2pb.RunRef
		wantStart, wantEnd int64
	}{
		{
			name: "spans the earliest start to the latest end across runs and sections",
			runs: []*compactionv2pb.RunRef{
				{Sections: []*compactionv2pb.SectionRef{section(40, 40), section(10, 25)}},
				{Sections: []*compactionv2pb.SectionRef{section(25, 50)}},
			},
			wantStart: 10, wantEnd: 50,
		},
		{
			name:      "uses the bounds of the only section of a single run",
			runs:      []*compactionv2pb.RunRef{{Sections: []*compactionv2pb.SectionRef{section(20, 30)}}},
			wantStart: 20, wantEnd: 30,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, newTimeRange(time.Unix(0, test.wantStart), time.Unix(0, test.wantEnd)), runsTimeRange(test.runs))
		})
	}
}

func TestOutputRuns(t *testing.T) {
	window := imWindow()
	at := func(offset time.Duration) time.Time { return window.Add(offset).UTC() }
	buckets := indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(16))
	planned := []plannedRun{
		{timeRange: newTimeRange(at(time.Hour), at(3*time.Hour)), shardBuckets: buckets},
		{timeRange: newTimeRange(at(2*time.Hour), at(4*time.Hour)), shardBuckets: buckets},
	}
	keys, err := postings.NewKeyRange(
		postings.Key{Kind: postings.KindLabel, ColumnName: "app"},
		postings.Key{Kind: postings.KindLabel, ColumnName: "env"},
	)
	require.NoError(t, err)

	t.Run("returns one run per task with the time range and layout of the task and the posting keys of each artifact", func(t *testing.T) {
		runs, err := outputRuns(planned, [][]v2.ResultArtifact{
			{{Path: "a", PostingKeys: keys}, {Path: "b"}},
			{{Path: "c"}},
		})
		require.NoError(t, err)
		require.Equal(t, []metastore.IndexRunEntries{
			{
				{Path: "a", StartTime: at(time.Hour), EndTime: at(3 * time.Hour), ShardBuckets: buckets, PostingKeys: keys},
				{Path: "b", StartTime: at(time.Hour), EndTime: at(3 * time.Hour), ShardBuckets: buckets},
			},
			{{Path: "c", StartTime: at(2 * time.Hour), EndTime: at(4 * time.Hour), ShardBuckets: buckets}},
		}, runs)
	})

	t.Run("returns an error when a task has no artifacts", func(t *testing.T) {
		_, err := outputRuns(planned[:1], [][]v2.ResultArtifact{{}})
		require.ErrorContains(t, err, "no artifacts")
	})

	t.Run("returns an error when the artifacts are of another number of tasks", func(t *testing.T) {
		_, err := outputRuns(planned, [][]v2.ResultArtifact{{{Path: "a"}}})
		require.ErrorContains(t, err, "for 2 tasks")
	})
}

// buildMixedLayoutIndex writes an index at path whose two stats sections of
// tenant record different layouts.
func buildMixedLayoutIndex(ctx context.Context, t *testing.T, bucket objstore.Bucket, tenant, path string) {
	t.Helper()
	builder := dataobj.NewBuilder(nil)
	for _, schema := range []string{"label:service_name", "label:namespace"} {
		statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 10000), streams.NewLayout(streams.DefaultShardLayout(), []string{schema}))
		statsBuilder.SetTenant(tenant)
		statsBuilder.Append(stats.Stat{ObjectPath: path + "/" + schema, SortSchema: schema, MinTimestamp: 10, MaxTimestamp: 20, UncompressedSize: 100})
		require.NoError(t, builder.Append(statsBuilder))
	}
	obj, closer, err := builder.Flush()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })
	uploadObject(ctx, t, bucket, path, obj)
}

func TestIndexFilterForUnmerged(t *testing.T) {
	keysOf := func(t *testing.T, minColumn, maxColumn string) postings.KeyRange {
		t.Helper()
		keys, err := postings.NewKeyRange(postings.Key{Kind: postings.KindLabel, ColumnName: minColumn}, postings.Key{Kind: postings.KindLabel, ColumnName: maxColumn})
		require.NoError(t, err)
		return keys
	}

	t.Run("filters every index object of the source run and keeps the distinct log objects of the unmerged runs", func(t *testing.T) {
		run := indexRun{entries: []indexpointers.IndexPointer{
			{Path: "indexes/run/a", RunID: 1, PostingKeys: keysOf(t, "app", "app")},
			{Path: "indexes/run/b", RunID: 1, PostingKeys: keysOf(t, "env", "env")},
		}}
		unmerged := []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "logs/b", MinTimestamp: 20, MaxTimestamp: 30}, {ObjectPath: "logs/a", MinTimestamp: 10, MaxTimestamp: 15}}},
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "logs/b", SectionIndex: 1, MinTimestamp: 25, MaxTimestamp: 40}}},
		}

		task, err := indexFilterForUnmerged(run, unmerged)
		require.NoError(t, err)
		require.Equal(t, []string{"indexes/run/a", "indexes/run/b"}, task.sourceIndexPaths)
		require.Equal(t, []string{"logs/a", "logs/b"}, task.objectPaths)
		require.Equal(t, newTimeRange(time.Unix(0, 10), time.Unix(0, 40)), task.inputRange)
	})

	t.Run("lists the index objects of the source run in posting key order when the ToC lists them in another order", func(t *testing.T) {
		run := indexRun{entries: []indexpointers.IndexPointer{
			{Path: "indexes/run/z", RunID: 1, PostingKeys: keysOf(t, "zone", "zone")},
			{Path: "indexes/run/a", RunID: 1, PostingKeys: keysOf(t, "app", "app")},
		}}

		task, err := indexFilterForUnmerged(run, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"indexes/run/a", "indexes/run/z"}, task.sourceIndexPaths)
	})

	t.Run("returns a corrupt index error when the index objects of the source run overlap", func(t *testing.T) {
		run := indexRun{entries: []indexpointers.IndexPointer{
			{Path: "indexes/run/a", RunID: 1, PostingKeys: keysOf(t, "app", "env")},
			{Path: "indexes/run/b", RunID: 1, PostingKeys: keysOf(t, "cat", "zone")},
		}}

		_, err := indexFilterForUnmerged(run, nil)
		require.ErrorIs(t, err, errCorruptIndex)
	})
}

func TestSourcePathsInKeyOrder(t *testing.T) {
	entry := func(t *testing.T, path, minColumn, maxColumn string) indexpointers.IndexPointer {
		t.Helper()
		keys, err := postings.NewKeyRange(postings.Key{Kind: postings.KindLabel, ColumnName: minColumn}, postings.Key{Kind: postings.KindLabel, ColumnName: maxColumn})
		require.NoError(t, err)
		return indexpointers.IndexPointer{Path: path, RunID: 1, PostingKeys: keys}
	}

	t.Run("returns the paths in the order of the posting keys of the index objects", func(t *testing.T) {
		run := indexRun{entries: []indexpointers.IndexPointer{entry(t, "indexes/z", "zone", "zz"), entry(t, "indexes/a", "app", "az"), entry(t, "indexes/e", "env", "ez")}}
		paths, err := sourcePathsInKeyOrder(run)
		require.NoError(t, err)
		require.Equal(t, []string{"indexes/a", "indexes/e", "indexes/z"}, paths)
	})

	t.Run("returns the path of a run of one index object without posting key bounds", func(t *testing.T) {
		paths, err := sourcePathsInKeyOrder(indexRun{entries: []indexpointers.IndexPointer{{Path: "indexes/only"}}})
		require.NoError(t, err)
		require.Equal(t, []string{"indexes/only"}, paths)
	})

	t.Run("returns a corrupt index error when an index object of a run of several has no posting key bounds", func(t *testing.T) {
		run := indexRun{entries: []indexpointers.IndexPointer{entry(t, "indexes/a", "app", "az"), {Path: "indexes/b", RunID: 1}}}
		_, err := sourcePathsInKeyOrder(run)
		require.ErrorIs(t, err, errCorruptIndex)
		require.ErrorContains(t, err, "indexes/b")
	})

	t.Run("returns a corrupt index error when the key ranges of two index objects overlap", func(t *testing.T) {
		run := indexRun{entries: []indexpointers.IndexPointer{entry(t, "indexes/a", "app", "env"), entry(t, "indexes/e", "env", "zone")}}
		_, err := sourcePathsInKeyOrder(run)
		require.ErrorIs(t, err, errCorruptIndex)
		require.ErrorContains(t, err, "overlapping posting key ranges")
	})
}

func TestNewLayoutKey(t *testing.T) {
	sixteen, err := streams.ShardLayoutFromBuckets(16)
	require.NoError(t, err)

	t.Run("gives equal keys to equal layouts", func(t *testing.T) {
		require.Equal(t,
			newLayoutKey(streams.NewLayout(streams.DefaultShardLayout(), []string{"label:app"})),
			newLayoutKey(streams.NewLayout(streams.DefaultShardLayout(), []string{"label:app"})))
	})

	t.Run("gives different keys to layouts that differ only in shard buckets", func(t *testing.T) {
		require.NotEqual(t,
			newLayoutKey(streams.NewLayout(streams.DefaultShardLayout(), []string{"label:app"})),
			newLayoutKey(streams.NewLayout(sixteen, []string{"label:app"})))
	})

	t.Run("gives no real layout the zero key", func(t *testing.T) {
		require.NotEqual(t, layoutKey{}, newLayoutKey(streams.NewLayout(streams.DefaultShardLayout(), nil)))
	})
}
