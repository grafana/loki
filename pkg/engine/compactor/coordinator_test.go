package compactor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/atomic"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/backoff"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	compactionv2pb "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2/proto"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/engine/internal/util/dag"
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

func (f *fakeRunner) assertUniqueObjects(t *testing.T) {
	t.Helper()

	// An object is one run: many sections of the same path may share a run,
	// but that path must not appear in any other run or dispatched task.
	seen := map[string]struct{}{}
	for _, call := range f.calls {
		root, err := call.plan.Root()
		require.NoError(t, err)

		err = call.plan.Graph().Walk(root, func(n physical.Node) error {
			var runs []*compactionv2pb.RunRef
			switch n := n.(type) {
			case *physical.LogMerge:
				runs = n.Runs
			case *physical.IndexMerge:
				runs = n.Runs
			case *physical.IndexFilter:
				for _, path := range n.ObjectPaths {
					runs = append(runs, &compactionv2pb.RunRef{Sections: []*compactionv2pb.SectionRef{{ObjectPath: path}}})
				}
			default:
				return nil
			}
			for _, run := range runs {
				if run == nil {
					continue
				}
				runObjects := map[string]struct{}{}
				for _, sectionRef := range run.Sections {
					if sectionRef == nil {
						continue
					}
					runObjects[sectionRef.ObjectPath] = struct{}{}
				}
				for obj := range runObjects {
					_, exists := seen[obj]
					require.False(t, exists, "object %q appears in more than one task", obj)
					seen[obj] = struct{}{}
				}
			}
			return nil
		}, dag.PreOrderWalk)
		require.NoError(t, err)
	}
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

// newTestCoordinator builds a Coordinator wired to the supplied fakes plus a
// default-configured Config (loop-friendly TTLs, K=2 so two indexes split
// into two single-pile tasks).
func newTestCoordinator(t *testing.T, bucket objstore.Bucket, runner *fakeRunner, replacer *fakeReplacer, clock func() time.Time, limits Limits) *coordinator {
	t.Helper()
	if limits == nil {
		limits = newFakeLimits() // enables nothing by default
	}
	cfg := Config{
		Enabled:              true,
		PollingInterval:      5 * time.Minute,
		MaxRunsPerTask:       2,
		LogMaxRunsPerTask:    2,
		LogMinCompactionSize: 1,
		PlannerVersion:       1,
		Scheduler:            SchedulerConfig{Endpoint: defaultEndpoint},
		TaskRetryMinBackoff:  time.Millisecond,
		TaskRetryMaxBackoff:  time.Millisecond,
	}
	metrics := newCoordinatorMetrics(prometheus.NewRegistry())
	logger := log.NewNopLogger()
	return &coordinator{
		cfg:             cfg,
		logger:          logger,
		pairLogger:      logger,
		indexBucket:     bucket,
		indexDispatcher: newPlanDispatcher(logger, runner.run, 4, cfg.TaskMaxRetries, cfg.taskRetryBackoff(), metrics.taskAttemptsTotal),
		logDispatcher:   newPlanDispatcher(logger, runner.run, 0, cfg.TaskMaxRetries, cfg.taskRetryBackoff(), metrics.taskAttemptsTotal),
		pairDispatcher:  newPlanDispatcher(logger, runner.run, 0, cfg.TaskMaxRetries, cfg.taskRetryBackoff(), metrics.taskAttemptsTotal),
		publisher:       &tocPublisher{writer: replacer, timeout: 30 * time.Second},
		clock:           clock,
		sleep:           sleepUntil,
		metrics:         metrics,
		limits:          limits,

		logMergePlanningStrategy: newTestLogMergePlanningStrategy(t, cfg.LogMaxRunsPerTask),
	}
}

func TestNewCoordinator(t *testing.T) {
	t.Run("passes the task retry settings and the concurrency limits to the dispatchers", func(t *testing.T) {
		cfg := Config{
			MaxRunningCompactionTasks:    5,
			LogMaxRunningCompactionTasks: 7,
			TaskMaxRetries:               2,
			TaskRetryMinBackoff:          3 * time.Second,
			TaskRetryMaxBackoff:          4 * time.Second,
			LogMaxRunsPerTask:            2,
		}

		c, err := newCoordinator(cfg, log.NewNopLogger(), objstore.NewInMemBucket(), nil, nil, nil, prometheus.NewRegistry(), newFakeLimits())
		require.NoError(t, err)
		require.Equal(t, 5, c.indexDispatcher.limit)
		require.Equal(t, 7, c.logDispatcher.limit)
		require.Equal(t, 2, c.indexDispatcher.maxRetries)
		require.Equal(t, 2, c.logDispatcher.maxRetries)
		wantBackoff := backoff.Config{MinBackoff: 3 * time.Second, MaxBackoff: 4 * time.Second}
		require.Equal(t, wantBackoff, c.indexDispatcher.retryBackoff)
		require.Equal(t, wantBackoff, c.logDispatcher.retryBackoff)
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

func sectionRefNames(refs []*compactionv2pb.SectionRef) []string {
	names := make([]string, len(refs))
	for i, ref := range refs {
		names[i] = fmt.Sprintf("%s#%d", ref.ObjectPath, ref.SectionIndex)
	}
	return names
}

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

// planObjectPaths returns the sorted object paths that a LogMerge,
// IndexMerge, or IndexFilter plan reads.
func planObjectPaths(t *testing.T, plan *physical.Plan) []string {
	t.Helper()
	root, err := plan.Root()
	require.NoError(t, err)
	var paths []string
	switch n := root.(type) {
	case *physical.IndexFilter:
		paths = slices.Clone(n.ObjectPaths)
	default:
		for _, run := range mergeNodeRuns(t, plan) {
			for _, section := range run.Sections {
				paths = append(paths, section.ObjectPath)
			}
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// callByActor returns the only call in calls that ran under actor.
func callByActor(t *testing.T, calls []runCall, actor string) runCall {
	t.Helper()
	var found []runCall
	for _, call := range calls {
		if slices.Equal(call.opts.Actor, []string{"compaction", actor}) {
			found = append(found, call)
		}
	}
	require.Len(t, found, 1, "want exactly one %s call", actor)
	return found[0]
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

func TestCompactTenantLogs_DispatchesLogMergePlans(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	convergedPath := "indexes/aa/converged"

	// Two overlapping objects -> 2 runs. Each object's physical sections must
	// stay together and ordered in the dispatched task.
	buildCurrentIndexWithStats(ctx, t, bucket, "acme", convergedPath, []stats.Stat{
		{ObjectPath: "logs/log-0", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 10, MaxTimestamp: 20, RowCount: 1, UncompressedSize: 50},
		{ObjectPath: "logs/log-0", SectionIndex: 1, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 15, MaxTimestamp: 30, RowCount: 1, UncompressedSize: 50},
		{ObjectPath: "logs/log-1", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 20, MaxTimestamp: 30, RowCount: 1, UncompressedSize: 50},
		{ObjectPath: "logs/log-1", SectionIndex: 1, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 25, MaxTimestamp: 40, RowCount: 1, UncompressedSize: 50},
	})

	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)

	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(1*time.Hour)), newFakeLimits("acme"))

	entry := indexpointers.IndexPointer{Path: convergedPath, StartTs: window.Add(1 * time.Hour), EndTs: window.Add(2 * time.Hour)}
	stats, err := c.compactTenantLogs(ctx, "acme", window, runOfEntry(entry))
	require.NoError(t, err)

	// A successful log-compaction reports its index/task deltas so the
	// indexes_added/removed and tasks metrics reflect the work (regression:
	// these were previously dropped, leaving the log-compaction path invisible).
	require.Equal(t, 1, stats.removed, "the single converged index is removed")
	require.Equal(t, 1, stats.added, "one merged index is added")
	require.Equal(t, 1, stats.dispatched, "one log-merge task is dispatched")

	dispatches := runner.snapshot()
	require.Len(t, dispatches, 1, "two runs -> one task -> one LogMerge plan")
	require.Equal(t, []string{"compaction", "log-merge"}, dispatches[0].opts.Actor)

	root, err := dispatches[0].plan.Root()
	require.NoError(t, err)
	node, ok := root.(*physical.LogMerge)
	require.True(t, ok)
	require.Len(t, node.Runs, 2)
	require.Equal(t, []string{"logs/log-0#0", "logs/log-0#1"}, sectionRefNames(node.Runs[0].Sections))
	require.Equal(t, []string{"logs/log-1#0", "logs/log-1#1"}, sectionRefNames(node.Runs[1].Sections))

	swaps := replacer.snapshot()
	require.Len(t, swaps, 1, "log path now swaps the ToC after dispatch")
	require.Equal(t, []string{convergedPath}, swaps[0].oldPaths)
}

// totalLogInputBytes returns the sum of the log input bytes of plan.
func totalLogInputBytes(plan logCompactionPlan) uint64 {
	var total uint64
	for stats := range plan.logTaskStats() {
		total += stats.inputBytes
	}
	return total
}

func TestPlanLogCompaction(t *testing.T) {
	ctx := context.Background()
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	indexPath := "indexes/aa/source"

	stat := func(object string, schema string, labels map[string]string, minTS, maxTS int64) stats.Stat {
		return stats.Stat{ObjectPath: object, SortSchema: schema, Labels: labels,
			MinTimestamp: minTS, MaxTimestamp: maxTS, RowCount: 1, UncompressedSize: 100}
	}
	auth := map[string]string{"service_name": "auth"}

	newPlanner := func(t *testing.T, rows []stats.Stat, tenant string) (*coordinator, *fakeRunner, *fakeReplacer) {
		t.Helper()
		bucket := objstore.NewInMemBucket()
		buildCurrentIndexWithStats(ctx, t, bucket, tenant, indexPath, rows)
		runner := &fakeRunner{}
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
		return c, runner, replacer
	}

	t.Run("plans one LogMerge task for two overlapping objects and dispatches nothing", func(t *testing.T) {
		c, runner, replacer := newPlanner(t, []stats.Stat{
			stat("logs/log-0", "label:service_name", auth, 10, 20),
			stat("logs/log-1", "label:service_name", auth, 15, 30),
		}, "acme")

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)

		require.True(t, plan.hasWork())
		require.Equal(t, indexPath, plan.sourceIndexRun.paths()[0])
		require.Equal(t, window, plan.window)
		require.Len(t, plan.tasks, 1)
		require.IsType(t, logMergeTask{}, plan.tasks[0])
		require.Equal(t, fullKeyRange, plan.tasks[0].(logMergeTask).spec.KeyRange, "an unsplit merge carries the full key range")
		require.Equal(t, uint64(200), totalLogInputBytes(plan))
		require.Empty(t, runner.snapshot())
		require.Empty(t, replacer.snapshot())
	})

	t.Run("excludes unmerged runs from log input bytes because the IndexFilter does not read their log data", func(t *testing.T) {
		c, _, _ := newPlanner(t, []stats.Stat{
			stat("logs/log-0", "label:service_name", auth, 10, 20),
			stat("logs/log-1", "label:service_name", auth, 15, 30),
			stat("logs/log-2", "label:service_name", auth, 12, 25),
		}, "acme")

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)

		require.Len(t, plan.tasks, 2)
		require.IsType(t, logMergeTask{}, plan.tasks[0])
		filter, ok := plan.tasks[1].(indexFilterTask)
		require.True(t, ok)
		require.Equal(t, []string{indexPath}, filter.sourceIndexPaths)
		require.Len(t, filter.objectPaths, 1)
		require.Equal(t, uint64(200), totalLogInputBytes(plan))
	})

	t.Run("plans one LogMerge task for an index with a non-default sort schema", func(t *testing.T) {
		cluster := map[string]string{"cluster": "dev"}
		secondSection := stat("logs/log-0", "label:cluster", cluster, 30, 35)
		secondSection.SectionIndex = 1
		secondSection.UncompressedSize = 50
		c, _, _ := newPlanner(t, []stats.Stat{
			stat("logs/log-0", "label:cluster", cluster, 10, 30),
			secondSection,
			stat("logs/log-1", "label:cluster", cluster, 20, 40),
		}, "acme")

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)

		require.Len(t, plan.tasks, 1)
		require.IsType(t, logMergeTask{}, plan.tasks[0])
		require.Equal(t, uint64(250), totalLogInputBytes(plan))
	})

	t.Run("splits a merge above the maximum task size into one task per key range", func(t *testing.T) {
		billing := map[string]string{"service_name": "billing"}
		c, _, _ := newPlanner(t, []stats.Stat{
			stat("logs/log-0", "label:service_name", auth, 10, 20),
			stat("logs/log-0", "label:service_name", billing, 10, 20),
			stat("logs/log-1", "label:service_name", auth, 15, 30),
			stat("logs/log-1", "label:service_name", billing, 15, 30),
		}, "acme")
		c.cfg.LogMaxTaskSize = 250

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)

		require.Len(t, plan.tasks, 2)
		cut := &compactionv2pb.KeyRangePrefix{ShardBucket: 0, SchemaValues: []string{"billing"}}
		wantRanges := []*compactionv2pb.KeyRange{{Start: sortPrefixOf("auth"), End: cut}, {Start: cut, End: sortPrefixLimitProto}}
		for i, task := range plan.tasks {
			merge, ok := task.(logMergeTask)
			require.True(t, ok)
			require.Equal(t, wantRanges[i], merge.spec.KeyRange)
			require.Equal(t, []string{"logs/log-0", "logs/log-1"}, planObjectPaths(t, merge.physicalPlan("acme", window)))
		}
	})

	t.Run("returns no work and counts the merge when its sort prefix is above the maximum key size", func(t *testing.T) {
		c, _, _ := newPlanner(t, []stats.Stat{
			stat("logs/log-0", "label:service_name", auth, 10, 20),
			stat("logs/log-1", "label:service_name", auth, 15, 30),
		}, "acme")
		c.cfg.LogMaxKeySize = 150

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)
		require.False(t, plan.hasWork())
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.logMergeSkippedMergesTotal.WithLabelValues("acme")))
	})

	t.Run("plans a merge whose sort prefix equals the maximum key size", func(t *testing.T) {
		c, _, _ := newPlanner(t, []stats.Stat{
			stat("logs/log-0", "label:service_name", auth, 10, 20),
			stat("logs/log-1", "label:service_name", auth, 15, 30),
		}, "acme")
		c.cfg.LogMaxKeySize = 200

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)
		require.Len(t, plan.tasks, 1)
		require.IsType(t, logMergeTask{}, plan.tasks[0])
		require.Zero(t, testutil.ToFloat64(c.metrics.logMergeSkippedMergesTotal.WithLabelValues("acme")))
	})

	// largeObject returns the stats of a level 1 object with 10 GiB of auth
	// and 10 GiB of zeta. Every object starts at auth, so each object is its
	// own run.
	zeta := map[string]string{"service_name": "zeta"}
	largeObject := func(object string) []stats.Stat {
		rows := make([]stats.Stat, 0, 2)
		for _, labels := range []map[string]string{auth, zeta} {
			s := stat(object, "label:service_name", labels, 10, 40)
			s.UncompressedSize = 10 << 30
			rows = append(rows, s)
		}
		return rows
	}
	smallObjects := []stats.Stat{
		stat("logs/small-0", "label:service_name", auth, 10, 20),
		stat("logs/small-1", "label:service_name", auth, 15, 30),
	}
	withLargeObjects := func(n int) []stats.Stat {
		rows := slices.Clone(smallObjects)
		for i := range n {
			rows = append(rows, largeObject(fmt.Sprintf("logs/large-%d", i))...)
		}
		return rows
	}
	requireFilterKeepsLargeObjects := func(t *testing.T, c *coordinator, plan logCompactionPlan, n int, skippedMerges float64) {
		t.Helper()
		require.Len(t, plan.tasks, 2)
		merge, ok := plan.tasks[0].(logMergeTask)
		require.True(t, ok)
		require.Equal(t, []string{"logs/small-0", "logs/small-1"}, planObjectPaths(t, merge.physicalPlan("acme", window)))
		filter, ok := plan.tasks[1].(indexFilterTask)
		require.True(t, ok)
		var want []string
		for i := range n {
			want = append(want, fmt.Sprintf("logs/large-%d", i))
		}
		require.Equal(t, want, filter.objectPaths)
		require.Equal(t, uint64(200), totalLogInputBytes(plan))
		require.Equal(t, skippedMerges, testutil.ToFloat64(c.metrics.logMergeSkippedMergesTotal.WithLabelValues("acme")))
	}

	t.Run("keeps the runs of a skipped merge in the IndexFilter and plans the other merges", func(t *testing.T) {
		c, _, _ := newPlanner(t, withLargeObjects(2), "acme")
		c.cfg.LogMaxKeySize = 1 << 30

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)
		requireFilterKeepsLargeObjects(t, c, plan, 2, 1)
	})

	t.Run("keeps the runs of every skipped merge in the IndexFilter when it skips two merges", func(t *testing.T) {
		c, _, _ := newPlanner(t, withLargeObjects(4), "acme")
		c.cfg.LogMaxKeySize = 1 << 30

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)
		requireFilterKeepsLargeObjects(t, c, plan, 4, 2)
	})

	t.Run("keeps both the skipped runs and the leftover runs of a level in the IndexFilter", func(t *testing.T) {
		c, _, _ := newPlanner(t, withLargeObjects(3), "acme")
		c.cfg.LogMaxKeySize = 1 << 30

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)
		requireFilterKeepsLargeObjects(t, c, plan, 3, 1)
	})

	t.Run("plans a merge whose sort prefixes are each below the maximum key size but sum above it", func(t *testing.T) {
		billing := map[string]string{"service_name": "billing"}
		c, _, _ := newPlanner(t, []stats.Stat{
			stat("logs/log-0", "label:service_name", auth, 10, 20),
			stat("logs/log-0", "label:service_name", billing, 10, 20),
			stat("logs/log-1", "label:service_name", auth, 15, 30),
			stat("logs/log-1", "label:service_name", billing, 15, 30),
		}, "acme")
		c.cfg.LogMaxKeySize = 250

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)
		require.Len(t, plan.tasks, 1)
		require.IsType(t, logMergeTask{}, plan.tasks[0])
		require.Equal(t, uint64(400), totalLogInputBytes(plan))
		require.Zero(t, testutil.ToFloat64(c.metrics.logMergeSkippedMergesTotal.WithLabelValues("acme")))
	})

	t.Run("returns no work when the index has no sections for the tenant", func(t *testing.T) {
		c, _, _ := newPlanner(t, []stats.Stat{
			stat("logs/log-0", "label:service_name", auth, 10, 20),
		}, "other")

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)
		require.False(t, plan.hasWork())
	})

	t.Run("returns no work when the runs are below the minimum compaction size", func(t *testing.T) {
		c, _, _ := newPlanner(t, []stats.Stat{
			stat("logs/log-0", "label:service_name", auth, 10, 20),
			stat("logs/log-1", "label:service_name", auth, 15, 30),
		}, "acme")
		c.cfg.LogMinCompactionSize = 1 << 30

		plan, err := c.planLogCompaction(ctx, "acme", window, runOfPath(indexPath))
		require.NoError(t, err)
		require.False(t, plan.hasWork())
	})

	t.Run("returns an error when the index does not exist", func(t *testing.T) {
		c := newTestCoordinator(t, objstore.NewInMemBucket(), &fakeRunner{}, &fakeReplacer{}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		_, err := c.planLogCompaction(ctx, "acme", window, runOfPath("indexes/missing"))
		require.Error(t, err)
	})
}

func TestExecuteLogCompaction(t *testing.T) {
	window := imWindow()
	plan := logCompactionPlan{
		window:         window,
		sourceIndexRun: runOfPath("indexes/source"),
		tasks: []logCompactionTask{
			newLogMergeTask(&compactionv2pb.TaskSpec{Runs: []*compactionv2pb.RunRef{
				{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "logs/a"}}},
			}}),
			newLogMergeTask(&compactionv2pb.TaskSpec{Runs: []*compactionv2pb.RunRef{
				{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "logs/b"}}},
			}}),
		},
	}
	newExecutor := func(t *testing.T) (*coordinator, *fakeRunner, *fakeReplacer) {
		t.Helper()
		runner := &fakeRunner{}
		replacer := &fakeReplacer{swapped: true}
		bucket := objstore.NewInMemBucket()
		writeToCReferencing(t.Context(), t, bucket, "acme", window, plan.sourceIndexRun.paths()[0])
		return newTestCoordinator(t, bucket, runner, replacer, fixedClock(window), newFakeLimits("acme")), runner, replacer
	}

	t.Run("dispatches nothing and returns zero stats for a plan with no work", func(t *testing.T) {
		c, runner, replacer := newExecutor(t)

		stats, err := c.executeLogCompaction(t.Context(), "acme", logCompactionPlan{})
		require.NoError(t, err)
		require.Zero(t, stats)
		require.Empty(t, runner.snapshot())
		require.Empty(t, replacer.snapshot())
	})

	t.Run("dispatches nothing and returns an error when the ToC no longer references the source index", func(t *testing.T) {
		c, runner, replacer := newExecutor(t)
		require.NoError(t, c.indexBucket.Delete(t.Context(), metastore.TableOfContentsPath("acme", window)))
		writeToCReferencing(t.Context(), t, c.indexBucket, "acme", window, "indexes/replacement")

		stats, err := c.executeLogCompaction(t.Context(), "acme", plan)
		require.ErrorIs(t, err, errStalePlan)
		require.Zero(t, stats)
		require.Empty(t, runner.snapshot())
		require.Empty(t, replacer.snapshot())
	})

	t.Run("dispatches nothing and returns an error when the window has no ToC", func(t *testing.T) {
		c, runner, replacer := newExecutor(t)
		require.NoError(t, c.indexBucket.Delete(t.Context(), metastore.TableOfContentsPath("acme", window)))

		stats, err := c.executeLogCompaction(t.Context(), "acme", plan)
		require.ErrorContains(t, err, "exists in ToC:")
		require.Zero(t, stats)
		require.Empty(t, runner.snapshot())
		require.Empty(t, replacer.snapshot())
	})

	t.Run("dispatches nothing and returns an error when the ToC cannot be read", func(t *testing.T) {
		c, runner, replacer := newExecutor(t)
		c.indexBucket = errBucket{c.indexBucket}

		stats, err := c.executeLogCompaction(t.Context(), "acme", plan)
		require.ErrorContains(t, err, "exists in ToC:")
		require.Zero(t, stats)
		require.Empty(t, runner.snapshot())
		require.Empty(t, replacer.snapshot())
	})

	t.Run("swaps the source index for one entry per task with the artifact paths", func(t *testing.T) {
		c, runner, replacer := newExecutor(t)

		stats, err := c.executeLogCompaction(t.Context(), "acme", plan)
		require.NoError(t, err)
		require.Equal(t, compactionStats{removed: 1, added: 2, dispatched: 2}, stats)

		swaps := replacer.snapshot()
		require.Len(t, swaps, 1)
		require.Equal(t, window, swaps[0].window)
		require.Equal(t, []string{"indexes/source"}, swaps[0].oldPaths)
		requireEntriesMatchCalls(t, runner.snapshot(), swaps[0].newEntries)
	})

	// newWriterExecutor returns a coordinator that publishes to a real ToC
	// writer, a plan of two log merge tasks whose sections lie in the window,
	// and the time range of each task.
	newWriterExecutor := func(t *testing.T) (*coordinator, *fakeRunner, logCompactionPlan, []timeRange) {
		t.Helper()
		c, runner, _ := newExecutor(t)
		c.publisher = &tocPublisher{
			writer:  metastore.NewTableOfContentsWriter(c.indexBucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil)),
			timeout: time.Minute,
		}
		section := func(path string, start, end time.Duration) *compactionv2pb.SectionRef {
			return &compactionv2pb.SectionRef{ObjectPath: path, MinTimestamp: window.Add(start).UnixNano(), MaxTimestamp: window.Add(end).UnixNano()}
		}
		timedPlan := logCompactionPlan{
			window:         window,
			sourceIndexRun: plan.sourceIndexRun,
			tasks: []logCompactionTask{
				newLogMergeTask(&compactionv2pb.TaskSpec{Runs: []*compactionv2pb.RunRef{{Sections: []*compactionv2pb.SectionRef{section("logs/a", time.Hour, 2*time.Hour)}}}}),
				newLogMergeTask(&compactionv2pb.TaskSpec{Runs: []*compactionv2pb.RunRef{{Sections: []*compactionv2pb.SectionRef{section("logs/b", 3*time.Hour, 4*time.Hour)}}}}),
			},
		}
		ranges := []timeRange{
			newTimeRange(window.Add(time.Hour), window.Add(2*time.Hour)),
			newTimeRange(window.Add(3*time.Hour), window.Add(4*time.Hour)),
		}
		return c, runner, timedPlan, ranges
	}
	columnKeys := func(t *testing.T, column string) postings.KeyRange {
		t.Helper()
		keys, err := postings.NewKeyRange(postings.Key{Kind: postings.KindLabel, ColumnName: column}, postings.Key{Kind: postings.KindLabel, ColumnName: column})
		require.NoError(t, err)
		return keys
	}

	t.Run("publishes the artifacts of each task as one run in the ToC with the time range of the task and the posting keys of each artifact", func(t *testing.T) {
		c, runner, timedPlan, ranges := newWriterExecutor(t)
		runner.respond = func(_ context.Context, _ workflow.Options, plan *physical.Plan) ([]v2.ResultArtifact, error) {
			object := planObjectPaths(t, plan)[0]
			return []v2.ResultArtifact{
				{Path: object + "/index-1", PostingKeys: columnKeys(t, "app")},
				{Path: object + "/index-2", PostingKeys: columnKeys(t, "env")},
			}, nil
		}

		stats, err := c.executeLogCompaction(t.Context(), "acme", timedPlan)
		require.NoError(t, err)
		require.Equal(t, compactionStats{removed: 1, added: 2, dispatched: 2}, stats)

		pointers := mustLoadTenantIndexes(t.Context(), t, c.indexBucket, window)["acme"]
		require.Len(t, pointers, 4)
		byPath := make(map[string]indexpointers.IndexPointer, len(pointers))
		for _, pointer := range pointers {
			byPath[pointer.Path] = pointer
		}
		for i, object := range []string{"logs/a", "logs/b"} {
			first, second := byPath[object+"/index-1"], byPath[object+"/index-2"]
			require.NotZero(t, first.RunID, "the artifacts of a task form a run")
			require.Equal(t, first.RunID, second.RunID, "the artifacts of a task form one run")
			for _, pointer := range []indexpointers.IndexPointer{first, second} {
				require.Equal(t, int32(2), pointer.RunLength)
				require.Equal(t, newTimeRange(pointer.StartTs, pointer.EndTs), ranges[i], "every entry of a run takes the time range of its task")
			}
			require.Equal(t, columnKeys(t, "app"), first.PostingKeys)
			require.Equal(t, columnKeys(t, "env"), second.PostingKeys)
		}
		require.NotEqual(t, byPath["logs/a/index-1"].RunID, byPath["logs/b/index-1"].RunID, "each task publishes a run of its own")
	})

	t.Run("returns an error and keeps the source index when an artifact of a task with several artifacts has no posting key bounds", func(t *testing.T) {
		c, runner, timedPlan, _ := newWriterExecutor(t)
		runner.respond = func(_ context.Context, _ workflow.Options, plan *physical.Plan) ([]v2.ResultArtifact, error) {
			object := planObjectPaths(t, plan)[0]
			return []v2.ResultArtifact{
				{Path: object + "/index-1", PostingKeys: columnKeys(t, "app")},
				{Path: object + "/index-2"},
			}, nil
		}

		_, err := c.executeLogCompaction(t.Context(), "acme", timedPlan)
		require.ErrorContains(t, err, "has no posting key bounds")
		pointers := mustLoadTenantIndexes(t.Context(), t, c.indexBucket, window)["acme"]
		require.Len(t, pointers, 1)
		require.Equal(t, "indexes/source", pointers[0].Path)
	})

	t.Run("swaps the source index when a task fails once and its retry succeeds", func(t *testing.T) {
		c, runner, replacer := newExecutor(t)
		runner.failOnCall = 1
		c.logDispatcher.maxRetries = 1

		stats, err := c.executeLogCompaction(t.Context(), "acme", plan)
		require.NoError(t, err)
		require.Equal(t, compactionStats{removed: 1, added: 2, dispatched: 2}, stats)
		require.Len(t, runner.snapshot(), 3)
		swaps := replacer.snapshot()
		require.Len(t, swaps, 1)
		for _, entry := range swaps[0].newEntries {
			require.NotEqual(t, "indexes/tenants/test/aa/artifact-01", entry.Path, "the failed attempt must not be published")
		}
	})

	t.Run("returns an error and swaps nothing without a retry when a task fails after shutdown begins", func(t *testing.T) {
		c, runner, replacer := newExecutor(t)
		c.logDispatcher.maxRetries = 1
		ctx, cancel := context.WithCancel(t.Context())
		var failed atomic.Bool
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			if failed.CompareAndSwap(false, true) {
				cancel()
				return nil, errors.New("task failed")
			}
			return []v2.ResultArtifact{{Path: "indexes/out"}}, nil
		}

		_, err := c.executeLogCompaction(ctx, "acme", plan)
		require.ErrorContains(t, err, "(attempts: 1, retries stopped: context canceled)")
		require.NotErrorIs(t, err, context.Canceled)
		require.LessOrEqual(t, len(runner.snapshot()), len(plan.tasks))
		require.Empty(t, replacer.snapshot())
	})

	t.Run("builds new physical plans with new node IDs on every execution", func(t *testing.T) {
		c, runner, _ := newExecutor(t)

		for range 2 {
			_, err := c.executeLogCompaction(t.Context(), "acme", plan)
			require.NoError(t, err)
		}

		ids := map[ulid.ULID]struct{}{}
		for _, call := range runner.snapshot() {
			root, err := call.plan.Root()
			require.NoError(t, err)
			ids[root.ID()] = struct{}{}
		}
		require.Len(t, ids, 4)
	})
}

func TestCompactTenant_DispatchesIndexMergePlans(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)

	// Two overlapping indexes, each with two physical sections. Sections of
	// the same index must stay together and ordered in the dispatched task.
	buildIndexWithPostingsSections(ctx, t, bucket, "acme", "indexes/a",
		[]postings.Row{{Kind: postings.KindLabel, ObjectPath: "logs/a-0", ColumnName: "service", LabelValue: "a", MinTimestamp: 10, MaxTimestamp: 20}},
		[]postings.Row{{Kind: postings.KindLabel, ObjectPath: "logs/a-1", ColumnName: "service", LabelValue: "z", MinTimestamp: 30, MaxTimestamp: 40}},
	)
	buildIndexWithPostingsSections(ctx, t, bucket, "acme", "indexes/b",
		[]postings.Row{{Kind: postings.KindLabel, ObjectPath: "logs/b-0", ColumnName: "service", LabelValue: "a", MinTimestamp: 15, MaxTimestamp: 25}},
		[]postings.Row{{Kind: postings.KindLabel, ObjectPath: "logs/b-1", ColumnName: "service", LabelValue: "z", MinTimestamp: 35, MaxTimestamp: 45}},
	)

	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)
	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

	stats, err := c.compactTenantIndexes(ctx, "acme", window, []indexpointers.IndexPointer{
		{Path: "indexes/a", StartTs: window.Add(time.Hour), EndTs: window.Add(2 * time.Hour)},
		{Path: "indexes/b", StartTs: window.Add(time.Hour), EndTs: window.Add(2 * time.Hour)},
	})
	require.NoError(t, err)
	require.Equal(t, compactionStats{removed: 2, added: 1, dispatched: 1}, stats)

	dispatches := runner.snapshot()
	require.Len(t, dispatches, 1)
	require.Equal(t, []string{"compaction", "index-merge"}, dispatches[0].opts.Actor)

	runs := mergeNodeRuns(t, dispatches[0].plan)
	require.Len(t, runs, 2)
	require.Equal(t, []string{"indexes/a#0", "indexes/a#1"}, sectionRefNames(runs[0].Sections))
	require.Equal(t, []string{"indexes/b#0", "indexes/b#1"}, sectionRefNames(runs[1].Sections))

	swaps := replacer.snapshot()
	require.Len(t, swaps, 1)
	require.ElementsMatch(t, []string{"indexes/a", "indexes/b"}, swaps[0].oldPaths)
	requireEntriesMatchCalls(t, dispatches, swaps[0].newEntries)
}

// requireEntriesMatchCalls requires one published entry for each dispatched
// task output.
func requireEntriesMatchCalls(t *testing.T, calls []runCall, entries []metastore.TableOfContentsEntry) {
	t.Helper()
	callPaths := make([]string, len(calls))
	for i, call := range calls {
		callPaths[i] = call.path
	}
	entryPaths := make([]string, len(entries))
	for i, entry := range entries {
		entryPaths[i] = entry.Path
	}
	require.ElementsMatch(t, callPaths, entryPaths)
}

// seedTwoSchemaIndexes writes two overlapping indexes for each of the sort
// schemas label:service_name and label:cluster. Each index path contains its
// schema. The indexes form two layout groups that plan one IndexMerge task
// each.
func seedTwoSchemaIndexes(ctx context.Context, t *testing.T, bucket objstore.Bucket, window time.Time) []indexpointers.IndexPointer {
	t.Helper()
	var entries []indexpointers.IndexPointer
	for _, schema := range []string{"label:service_name", "label:cluster"} {
		for i := range 2 {
			path := fmt.Sprintf("indexes/%s/%d", schema, i)
			buildIndex(ctx, t, bucket, testIndexObject{
				tenant:       "acme",
				path:         path,
				sectionSize:  1 << 20,
				shardBuckets: streams.DefaultShardBuckets,
				stats: []stats.Stat{{
					ObjectPath:       path + "/logs",
					SectionIndex:     0,
					SortSchema:       schema,
					Labels:           map[string]string{},
					MinTimestamp:     10,
					MaxTimestamp:     20,
					RowCount:         1,
					UncompressedSize: 100,
				}},
				postings: []postings.Row{
					{
						Kind:           postings.KindLabel,
						ObjectPath:     path + "/logs",
						SectionIndex:   0,
						ColumnName:     "common",
						LabelValue:     "a",
						MinTimestamp:   10,
						MaxTimestamp:   20,
						ShardBuckets:   int64(streams.DefaultShardLayout().Buckets()),
						MinShardBucket: 0,
						MaxShardBucket: streams.DefaultShardLayout().Buckets() - 1,
					},
					{
						Kind:           postings.KindLabel,
						ObjectPath:     path + "/logs",
						SectionIndex:   0,
						ColumnName:     "common",
						LabelValue:     "z",
						MinTimestamp:   30,
						MaxTimestamp:   40,
						ShardBuckets:   int64(streams.DefaultShardLayout().Buckets()),
						MinShardBucket: 0,
						MaxShardBucket: streams.DefaultShardLayout().Buckets() - 1,
					},
				},
			})
			entries = append(entries, indexpointers.IndexPointer{Path: path, StartTs: window, EndTs: window.Add(time.Hour)})
		}
	}
	return entries
}

// seedTwoSchemaIndexesInToC is seedTwoSchemaIndexes, plus a ToC for window
// that lists the indexes.
func seedTwoSchemaIndexesInToC(ctx context.Context, t *testing.T, bucket objstore.Bucket, window time.Time) {
	t.Helper()
	entries := seedTwoSchemaIndexes(ctx, t, bucket, window)
	tocEntries := make([]testIndex, len(entries))
	for i, e := range entries {
		tocEntries[i] = testIndex{path: e.Path, start: e.StartTs, end: e.EndTs}
	}
	writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{"acme": tocEntries})
}

func TestCompactTenantIndexes(t *testing.T) {
	ctx := context.Background()
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	newTwoGroupCoordinator := func(t *testing.T, runner *fakeRunner) (*coordinator, *fakeReplacer, []indexpointers.IndexPointer) {
		t.Helper()
		bucket := objstore.NewInMemBucket()
		entries := seedTwoSchemaIndexes(ctx, t, bucket, window)
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
		return c, replacer, entries
	}

	t.Run("compacts the other layout groups and returns an error when one group fails", func(t *testing.T) {
		runner := &fakeRunner{failOnCall: 1}
		c, replacer, entries := newTwoGroupCoordinator(t, runner)

		stats, err := c.compactTenantIndexes(ctx, "acme", window, entries)
		require.ErrorContains(t, err, "fakeRunner: forced failure on call")
		require.ErrorContains(t, err, "layout group {schema=")
		require.Equal(t, compactionStats{removed: 2, added: 1, dispatched: 1}, stats)
		require.Len(t, runner.snapshot(), 2)
		swaps := replacer.snapshot()
		require.Len(t, swaps, 1)
		require.Len(t, swaps[0].oldPaths, 2)
		schema := path.Dir(swaps[0].oldPaths[0])
		require.Equal(t, schema, path.Dir(swaps[0].oldPaths[1]), "one swap replaces the indexes of one layout group")
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.indexMergeFailedGroupsTotal.WithLabelValues("acme")))
	})

	t.Run("does not compact the next layout group and returns the context error when the context is cancelled", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(ctx)
		runner := &fakeRunner{respond: func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return nil, context.Canceled
		}}
		c, replacer, entries := newTwoGroupCoordinator(t, runner)

		stats, err := c.compactTenantIndexes(cancelCtx, "acme", window, entries)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, stats)
		require.Len(t, runner.snapshot(), 1)
		require.Empty(t, replacer.snapshot())
		require.Zero(t, testutil.ToFloat64(c.metrics.indexMergeFailedGroupsTotal.WithLabelValues("acme")))
	})

	t.Run("returns the group error instead of the context error when a group fails after shutdown begins", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(ctx)
		taskErr := errors.New("task failed")
		runner := &fakeRunner{respond: func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return nil, taskErr
		}}
		c, replacer, entries := newTwoGroupCoordinator(t, runner)
		c.indexDispatcher.maxRetries = 0

		_, err := c.compactTenantIndexes(cancelCtx, "acme", window, entries)
		require.ErrorIs(t, err, taskErr)
		require.NotErrorIs(t, err, context.Canceled)
		require.Len(t, runner.snapshot(), 1)
		require.Empty(t, replacer.snapshot())
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.indexMergeFailedGroupsTotal.WithLabelValues("acme")))
	})

	t.Run("counts a failed group and returns its error when shutdown stops the retries of its task", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(ctx)
		runner := &fakeRunner{respond: func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return nil, errors.New("task failed")
		}}
		c, replacer, entries := newTwoGroupCoordinator(t, runner)
		c.indexDispatcher.maxRetries = 1

		_, err := c.compactTenantIndexes(cancelCtx, "acme", window, entries)
		require.ErrorContains(t, err, "task failed (attempts: 1, retries stopped: context canceled)")
		require.NotErrorIs(t, err, context.Canceled)
		require.Len(t, runner.snapshot(), 1)
		require.Empty(t, replacer.snapshot())
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.indexMergeFailedGroupsTotal.WithLabelValues("acme")))
	})

	t.Run("returns only the group error when shutdown cancels a later group", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(ctx)
		taskErr := errors.New("task failed")
		var calls atomic.Int32
		runner := &fakeRunner{respond: func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			if calls.Inc() == 1 {
				return nil, taskErr
			}
			cancel()
			return nil, context.Canceled
		}}
		c, replacer, entries := newTwoGroupCoordinator(t, runner)

		_, err := c.compactTenantIndexes(cancelCtx, "acme", window, entries)
		require.ErrorIs(t, err, taskErr)
		require.NotErrorIs(t, err, context.Canceled)
		require.Len(t, runner.snapshot(), 2)
		require.Empty(t, replacer.snapshot())
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.indexMergeFailedGroupsTotal.WithLabelValues("acme")))
	})

	t.Run("dispatches nothing in any layout group and counts no failed group when one run cannot be read", func(t *testing.T) {
		runner := &fakeRunner{}
		c, replacer, entries := newTwoGroupCoordinator(t, runner)
		entries = append(entries, indexpointers.IndexPointer{Path: "indexes/missing"})

		stats, err := c.compactTenantIndexes(ctx, "acme", window, entries)
		require.ErrorContains(t, err, "index=indexes/missing")
		require.Zero(t, stats)
		require.Empty(t, runner.snapshot())
		require.Empty(t, replacer.snapshot())
		require.Zero(t, testutil.ToFloat64(c.metrics.indexMergeFailedGroupsTotal.WithLabelValues("acme")))
		require.Zero(t, testutil.CollectAndCount(c.metrics.corruptIndexesTotal))
	})

	t.Run("plans every layout group before it runs the first merge", func(t *testing.T) {
		var c *coordinator
		var calls atomic.Int32
		var firstMerge dto.Metric
		var firstMergeErr error
		runner := &fakeRunner{}
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			n := calls.Inc()
			if n == 1 {
				firstMergeErr = c.metrics.indexInputRuns.Write(&firstMerge)
			}
			return []v2.ResultArtifact{{Path: fmt.Sprintf("artifact-%d", n)}}, nil
		}
		c, _, entries := newTwoGroupCoordinator(t, runner)

		_, err := c.compactTenantIndexes(ctx, "acme", window, entries)
		require.NoError(t, err)
		require.NoError(t, firstMergeErr)
		require.Equal(t, uint64(2), firstMerge.GetHistogram().GetSampleCount(), "both groups planned before the first merge")
	})

	t.Run("returns an error and publishes nothing when a task of a split merge returns keys outside its key span", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		start, end := window.Add(time.Hour), window.Add(2*time.Hour)
		for path, value := range map[string]string{"indexes/a": "a", "indexes/b": "b"} {
			var rows []postings.Row
			for _, column := range []string{"app", "env"} {
				rows = append(rows, postings.Row{Kind: postings.KindLabel, ObjectPath: "logs/" + value, ColumnName: column, LabelValue: value, MinTimestamp: start.UnixNano(), MaxTimestamp: start.UnixNano() + 10})
			}
			buildIndex(ctx, t, bucket, testIndexObject{tenant: "acme", path: path, sectionSize: 1 << 20, shardBuckets: 8, postings: rows})
		}
		writeToCWithPointers(ctx, t, bucket, "acme", window,
			indexpointers.IndexPointer{Path: "indexes/a", StartTs: start, EndTs: end},
			indexpointers.IndexPointer{Path: "indexes/b", StartTs: start, EndTs: end})
		everyKey, err := postings.NewKeyRange(
			postings.Key{Kind: postings.KindLabel, ColumnName: "app", LabelValue: "a"},
			postings.Key{Kind: postings.KindLabel, ColumnName: "env", LabelValue: "b"},
		)
		require.NoError(t, err)
		runner := &fakeRunner{respond: func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			return []v2.ResultArtifact{{Path: "indexes/out", PostingKeys: everyKey}}, nil
		}}
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(start), newFakeLimits("acme"))
		c.cfg.MaxTaskSize = 1

		_, err = c.compactTenantIndexes(ctx, "acme", window, mustLoadTenantIndexes(ctx, t, bucket, window)["acme"])
		require.ErrorContains(t, err, "outside the key span [open, {1 app b}) of its task")
		require.Len(t, runner.snapshot(), 2)
		require.Empty(t, replacer.snapshot())
	})

	t.Run("publishes the merged index when a task fails once and its retry succeeds", func(t *testing.T) {
		bucket := overlappingIndexesBucket(ctx, t, window, "acme", "indexes/a", "indexes/b")
		indexes, err := loadTenantIndexes(ctx, bucket, window, "acme")
		require.NoError(t, err)
		runner := &fakeRunner{failOnCall: 1}
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
		c.indexDispatcher.maxRetries = 1

		stats, err := c.compactTenantIndexes(ctx, "acme", window, indexes)
		require.NoError(t, err)
		require.Equal(t, compactionStats{removed: 2, added: 1, dispatched: 1}, stats)
		require.Len(t, runner.snapshot(), 2)
		swaps := replacer.snapshot()
		require.Len(t, swaps, 1)
		require.Equal(t, "indexes/tenants/test/aa/artifact-02", swaps[0].newEntries[0].Path)
	})

	t.Run("does not merge indexes across sort schemas", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		entries := seedTwoSchemaIndexes(ctx, t, bucket, window)

		runner := &fakeRunner{}
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
		result, err := c.compactTenantIndexes(ctx, "acme", window, entries)
		require.NoError(t, err)
		require.Equal(t, compactionStats{removed: 4, added: 2, dispatched: 2}, result)

		calls := runner.snapshot()
		require.Len(t, calls, 2)
		for _, call := range calls {
			root, err := call.plan.Root()
			require.NoError(t, err)
			node, ok := root.(*physical.IndexMerge)
			require.True(t, ok)
			var schemas = make(map[string]bool)
			for _, run := range node.Runs {
				for _, section := range run.Sections {
					if strings.Contains(section.ObjectPath, "label:service_name") {
						schemas["label:service_name"] = true
					}
					if strings.Contains(section.ObjectPath, "label:cluster") {
						schemas["label:cluster"] = true
					}
				}
			}
			require.Len(t, schemas, 1, "one IndexMerge task must contain only one sort schema")
		}
		require.Len(t, replacer.snapshot(), 2, "each schema group is swapped independently")
	})

	type layoutGroup struct {
		name         string
		shardBuckets uint32
		hasStats     bool
	}
	buckets8 := layoutGroup{name: "buckets-8", shardBuckets: 8, hasStats: true}
	buckets32 := layoutGroup{name: "buckets-32", shardBuckets: streams.DefaultShardBuckets, hasStats: true}
	noStats := layoutGroup{name: "no-stats", shardBuckets: streams.DefaultShardBuckets, hasStats: false}

	tests := []struct {
		name   string
		groups []layoutGroup
	}{
		{name: "merges two groups of indexes with different shard bucket counts separately", groups: []layoutGroup{buckets8, buckets32}},
		{name: "merges a group of indexes without stats separately from a group with stats", groups: []layoutGroup{buckets32, noStats}},
		{name: "merges three groups of indexes with different layouts separately", groups: []layoutGroup{buckets8, buckets32, noStats}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bucket := objstore.NewInMemBucket()
			var entries []indexpointers.IndexPointer
			for _, group := range test.groups {
				for i := range 2 {
					indexPath := fmt.Sprintf("indexes/%s/%d", group.name, i)
					object := testIndexObject{
						tenant:       "acme",
						path:         indexPath,
						sectionSize:  1 << 20,
						shardBuckets: group.shardBuckets,
						postings: []postings.Row{
							{
								Kind: postings.KindLabel, ObjectPath: indexPath + "/logs", ColumnName: "common", LabelValue: "a",
								MinTimestamp: 10, MaxTimestamp: 20,
								ShardBuckets: int64(group.shardBuckets), MinShardBucket: 0, MaxShardBucket: group.shardBuckets - 1,
							},
							{
								Kind: postings.KindLabel, ObjectPath: indexPath + "/logs", ColumnName: "common", LabelValue: "z",
								MinTimestamp: 30, MaxTimestamp: 40,
								ShardBuckets: int64(group.shardBuckets), MinShardBucket: 0, MaxShardBucket: group.shardBuckets - 1,
							},
						},
					}
					if group.hasStats {
						object.stats = []stats.Stat{{
							ObjectPath: indexPath + "/logs", SortSchema: "label:service_name", Labels: map[string]string{},
							MinTimestamp: 10, MaxTimestamp: 20, RowCount: 1, UncompressedSize: 100,
						}}
					}
					buildIndex(t.Context(), t, bucket, object)
					entries = append(entries, indexpointers.IndexPointer{Path: indexPath, StartTs: window, EndTs: window.Add(time.Hour)})
				}
			}

			runner := &fakeRunner{}
			replacer := &fakeReplacer{swapped: true}
			c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
			result, err := c.compactTenantIndexes(t.Context(), "acme", window, entries)
			require.NoError(t, err)
			require.Equal(t, compactionStats{removed: len(entries), added: len(test.groups), dispatched: len(test.groups)}, result)

			calls := runner.snapshot()
			require.Len(t, calls, len(test.groups))
			for _, call := range calls {
				root, err := call.plan.Root()
				require.NoError(t, err)
				node, ok := root.(*physical.IndexMerge)
				require.True(t, ok)
				mergedGroups := make(map[string]bool)
				for _, run := range node.Runs {
					for _, section := range run.Sections {
						mergedGroups[section.ObjectPath[:strings.LastIndex(section.ObjectPath, "/")]] = true
					}
				}
				require.Len(t, mergedGroups, 1, "one IndexMerge task must contain only one layout group")
			}
			swaps := replacer.snapshot()
			require.Len(t, swaps, len(test.groups), "each layout group is swapped independently")
			for _, swap := range swaps {
				swappedGroups := make(map[string]bool)
				for _, oldPath := range swap.oldPaths {
					swappedGroups[oldPath[:strings.LastIndex(oldPath, "/")]] = true
				}
				require.Len(t, swappedGroups, 1, "one swap must replace the indexes of only one layout group")
			}
		})
	}
}

func TestCompactTenantLogs_NoStatsRowsForTenantIsConverged(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	convergedPath := "indexes/aa/other-tenant"

	// Index has a stats section (so it flushes) but for a DIFFERENT tenant;
	// "acme" gets zero refs -> no tasks -> converged.
	buildCurrentIndexWithStats(ctx, t, bucket, "other", convergedPath, []stats.Stat{
		{ObjectPath: "logs/log-0", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 10, MaxTimestamp: 20, RowCount: 1, UncompressedSize: 100},
	})

	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)
	replacer := &fakeReplacer{}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(1*time.Hour)), newFakeLimits("acme"))

	entry := indexpointers.IndexPointer{Path: convergedPath, StartTs: window.Add(1 * time.Hour), EndTs: window.Add(2 * time.Hour)}
	_, err := c.compactTenantLogs(ctx, "acme", window, runOfEntry(entry))
	require.NoError(t, err)
	require.Empty(t, runner.snapshot())
}

func TestCompactTenantLogs_InternalObjectOverlapIsConverged(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	convergedPath := "indexes/aa/converged"

	// Overlapping physical sections in one object are one planning unit and do
	// not trigger a rewrite by themselves.
	buildCurrentIndexWithStats(ctx, t, bucket, "acme", convergedPath, []stats.Stat{
		{ObjectPath: "logs/log-0", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 10, MaxTimestamp: 30, RowCount: 1, UncompressedSize: 100},
		{ObjectPath: "logs/log-0", SectionIndex: 1, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 20, MaxTimestamp: 40, RowCount: 1, UncompressedSize: 100},
	})

	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)
	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(1*time.Hour)), newFakeLimits("acme"))

	entry := indexpointers.IndexPointer{Path: convergedPath, StartTs: window.Add(1 * time.Hour), EndTs: window.Add(2 * time.Hour)}
	stats, err := c.compactTenantLogs(ctx, "acme", window, runOfEntry(entry))

	require.NoError(t, err)
	require.Zero(t, stats.added)
	require.Empty(t, runner.snapshot(), "terminal window dispatches no plans")
	require.Empty(t, replacer.snapshot(), "terminal window performs no swap")
}

func TestCompactTenantLogs_SamePrefixMergesRegardlessOfTimestamp(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	indexPath := "indexes/aa/converged"

	buildCurrentIndexWithStats(ctx, t, bucket, "acme", indexPath, []stats.Stat{
		{ObjectPath: "logs/log-0", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 10, MaxTimestamp: 20, UncompressedSize: 100},
		{ObjectPath: "logs/log-1", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 20, MaxTimestamp: 30, UncompressedSize: 100},
	})

	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)
	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

	stats, err := c.compactTenantLogs(ctx, "acme", window, runOfPath(indexPath))
	require.NoError(t, err)
	require.Equal(t, compactionStats{removed: 1, added: 1, dispatched: 1}, stats)
	require.Len(t, runner.snapshot(), 1)
	require.Len(t, replacer.snapshot(), 1)
}

func TestCompactTenantLogs_TerminalBelowFloorSkips(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	convergedPath := "indexes/aa/converged"

	// Two overlapping same-tuple rows -> P=2, total size 30, below the 1GiB floor.
	buildCurrentIndexWithStats(ctx, t, bucket, "acme", convergedPath, []stats.Stat{
		{ObjectPath: "logs/log-0", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 10, MaxTimestamp: 30, RowCount: 1, UncompressedSize: 10},
		{ObjectPath: "logs/log-1", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 20, MaxTimestamp: 40, RowCount: 1, UncompressedSize: 20},
	})

	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)
	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(1*time.Hour)), newFakeLimits("acme"))
	c.cfg.LogMinCompactionSize = 1 << 30 // 1GiB floor; 30 bytes is below it

	entry := indexpointers.IndexPointer{Path: convergedPath, StartTs: window.Add(1 * time.Hour), EndTs: window.Add(2 * time.Hour)}
	stats, err := c.compactTenantLogs(ctx, "acme", window, runOfEntry(entry))

	require.NoError(t, err)
	require.Zero(t, stats.added)
	require.Empty(t, runner.snapshot())
	require.Empty(t, replacer.snapshot())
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

func twoRunConvergedBucket(ctx context.Context, t *testing.T, tenant, path string) objstore.Bucket {
	t.Helper()
	bucket := objstore.NewInMemBucket()
	buildCurrentIndexWithStats(ctx, t, bucket, tenant, path, []stats.Stat{
		{ObjectPath: "logs/log-0", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 10, MaxTimestamp: 30, RowCount: 1, UncompressedSize: 100},
		{ObjectPath: "logs/log-1", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 20, MaxTimestamp: 40, RowCount: 1, UncompressedSize: 100},
	})
	return bucket
}

func overlappingIndexesBucket(ctx context.Context, t *testing.T, window time.Time, tenant string, paths ...string) objstore.Bucket {
	t.Helper()
	if len(paths) == 0 {
		paths = []string{"indexes/aa/src-0", "indexes/bb/src-1"}
	}
	bucket := objstore.NewInMemBucket()
	entries := make([]testIndex, 0, len(paths))
	for i, path := range paths {
		buildOverlappingPostingsIndex(ctx, t, bucket, tenant, path)
		entries = append(entries, testIndex{
			path:  path,
			start: window.Add(time.Duration(i+1) * time.Hour),
			end:   window.Add(time.Duration(i+2) * time.Hour),
		})
	}
	writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{tenant: entries})
	return bucket
}

// TestCompactJobToCEdgeCases covers the shared post-plan contract of compactTenant
// and compactTenantLogs: dispatch jobs, then swap / skip / fail the ToC.
func TestCompactJobToCEdgeCases(t *testing.T) {
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)

	type compactKind struct {
		name string
		seed func(ctx context.Context, t *testing.T, window time.Time) (objstore.Bucket, func(*coordinator) (compactionStats, error))
	}
	kinds := []compactKind{
		{
			name: "logs",
			seed: func(ctx context.Context, t *testing.T, window time.Time) (objstore.Bucket, func(*coordinator) (compactionStats, error)) {
				path := "indexes/aa/converged"
				bucket := twoRunConvergedBucket(ctx, t, "acme", path)
				entry := indexpointers.IndexPointer{Path: path, StartTs: window.Add(time.Hour), EndTs: window.Add(2 * time.Hour)}
				return bucket, func(c *coordinator) (compactionStats, error) {
					return c.compactTenantLogs(ctx, "acme", window, runOfEntry(entry))
				}
			},
		},
		{
			name: "index",
			seed: func(ctx context.Context, t *testing.T, window time.Time) (objstore.Bucket, func(*coordinator) (compactionStats, error)) {
				bucket := overlappingIndexesBucket(ctx, t, window, "acme")
				return bucket, func(c *coordinator) (compactionStats, error) {
					indexes, err := loadTenantIndexes(ctx, bucket, window, "acme")
					require.NoError(t, err)
					return c.compactTenantIndexes(ctx, "acme", window, indexes)
				}
			},
		},
	}

	edges := []struct {
		name       string
		failOnCall int
		swapped    bool
		swapErr    error
		wantErr    bool
		wantSwap   bool
		wantAdded  int
	}{
		{name: "swap_ok", swapped: true, wantSwap: true, wantAdded: 1},
		{name: "swap_error", swapErr: errors.New("boom"), wantErr: true, wantSwap: true},
		{name: "race_loss", swapped: false, wantSwap: true, wantAdded: 0},
		{name: "job_failure", failOnCall: 1, swapped: true, wantErr: true},
	}

	for _, kind := range kinds {
		for _, edge := range edges {
			t.Run(kind.name+"/"+edge.name, func(t *testing.T) {
				ctx := context.Background()
				bucket, run := kind.seed(ctx, t, window)
				runner := &fakeRunner{failOnCall: edge.failOnCall}
				defer runner.assertUniqueObjects(t)
				replacer := &fakeReplacer{swapped: edge.swapped, err: edge.swapErr}
				c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

				stats, err := run(c)
				if edge.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				require.NotEmpty(t, runner.snapshot(), "jobs must be dispatched")

				swaps := replacer.snapshot()
				if edge.wantSwap {
					require.Len(t, swaps, 1)
					require.NotEmpty(t, swaps[0].newEntries)
				} else {
					require.Empty(t, swaps)
				}
				if !edge.wantErr {
					require.Equal(t, edge.wantAdded, stats.added)
				}
			})
		}
	}
}

// TestCompact_SplitsWhenRunsExceedK checks that multiple tasks are dispatched when the planning steps detect more Runs than allowed Runs per task (2)
func TestCompact_SplitsWhenRunsExceedK(t *testing.T) {
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)

	t.Run("logs", func(t *testing.T) {
		ctx := context.Background()
		path := "indexes/aa/converged"
		bucket := objstore.NewInMemBucket()
		buildCurrentIndexWithStats(ctx, t, bucket, "acme", path, []stats.Stat{
			{ObjectPath: "logs/log-0", SectionIndex: 0, SortSchema: "label:service_name",
				Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 10, MaxTimestamp: 30, RowCount: 1, UncompressedSize: 100},
			{ObjectPath: "logs/log-1", SectionIndex: 0, SortSchema: "label:service_name",
				Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 20, MaxTimestamp: 40, RowCount: 1, UncompressedSize: 100},
			{ObjectPath: "logs/log-2", SectionIndex: 0, SortSchema: "label:service_name",
				Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 25, MaxTimestamp: 50, RowCount: 1, UncompressedSize: 100},
		})

		runner := &fakeRunner{}
		defer runner.assertUniqueObjects(t)
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		stats, err := c.compactTenantLogs(ctx, "acme", window, runOfEntry(indexpointers.IndexPointer{
			Path: path, StartTs: window.Add(time.Hour), EndTs: window.Add(2 * time.Hour),
		}))
		require.NoError(t, err)
		require.Equal(t, 2, stats.dispatched, "3 overlapping runs with K=2 must split into 2 tasks")
		require.Equal(t, 2, stats.added)

		dispatches := runner.snapshot()
		require.Len(t, dispatches, 2)
		require.Equal(t, 3, countPlannedObjects(t, dispatches))
	})

	t.Run("index", func(t *testing.T) {
		ctx := context.Background()
		bucket := overlappingIndexesBucket(ctx, t, window, "acme",
			"indexes/aa/src-0", "indexes/bb/src-1", "indexes/cc/src-2")

		runner := &fakeRunner{}
		defer runner.assertUniqueObjects(t)
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		indexes, err := loadTenantIndexes(ctx, bucket, window, "acme")
		require.NoError(t, err)
		stats, err := c.compactTenantIndexes(ctx, "acme", window, indexes)
		require.NoError(t, err)
		require.Equal(t, 2, stats.dispatched, "3 overlapping runs with K=2 must split into 2 tasks")
		require.Equal(t, 2, stats.added)

		dispatches := runner.snapshot()
		require.Len(t, dispatches, 2)
		require.Equal(t, 3, countPlannedObjects(t, dispatches))
	})
}

func TestCompactTenantLogs_SizeLevelTrigger(t *testing.T) {
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	const sourcePath = "indexes/aa/levels"
	stat := func(path string, section, minTS, maxTS, size int64) stats.Stat {
		return stats.Stat{ObjectPath: path, SectionIndex: section, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: minTS, MaxTimestamp: maxTS, RowCount: 1, UncompressedSize: size}
	}

	tests := []struct {
		name                        string
		k                           int
		maxLogsRunUncompressedBytes uint64
		rows                        []stats.Stat
		wantMerges                  [][]string
		wantFiltered                []string
		// wantFilterRange is the ToC time range of the filtered index, in
		// Unix nanoseconds.
		wantFilterRange [2]int64
	}{
		{
			name: "skips overlapping runs when no size level holds k runs",
			k:    2,
			rows: []stats.Stat{stat("logs/small", 0, 10, 30, 100), stat("logs/large", 0, 10, 30, 20<<30)},
		},
		{
			name: "merges the full level and filters the source index for a lone run",
			k:    2,
			rows: []stats.Stat{
				stat("logs/small-a", 0, 10, 30, 100), stat("logs/small-b", 0, 10, 30, 100),
				stat("logs/large", 0, 20, 50, 20<<30),
			},
			wantMerges:      [][]string{{"logs/small-a", "logs/small-b"}},
			wantFiltered:    []string{"logs/large"},
			wantFilterRange: [2]int64{20, 50},
		},
		{
			name: "filters a lone object once and spans all its sections",
			k:    2,
			rows: []stats.Stat{
				stat("logs/small-a", 0, 10, 30, 100), stat("logs/small-b", 0, 10, 30, 100),
				stat("logs/large", 0, 20, 30, 10<<30), stat("logs/large", 1, 25, 60, 10<<30),
			},
			wantMerges:      [][]string{{"logs/small-a", "logs/small-b"}},
			wantFiltered:    []string{"logs/large"},
			wantFilterRange: [2]int64{20, 60},
		},
		{
			name: "keeps the unmerged runs of every level in one index filter",
			k:    2,
			rows: []stats.Stat{
				stat("logs/small-a", 0, 10, 30, 100), stat("logs/small-b", 0, 10, 30, 100),
				stat("logs/small-c", 0, 5, 15, 100), stat("logs/large", 0, 40, 70, 20<<30),
			},
			wantMerges:      [][]string{{"logs/small-a", "logs/small-b"}},
			wantFiltered:    []string{"logs/large", "logs/small-c"},
			wantFilterRange: [2]int64{5, 70},
		},
		{
			name: "merges only the full level and filters a level with fewer than k runs",
			k:    3,
			rows: []stats.Stat{
				stat("logs/small-a", 0, 10, 30, 100), stat("logs/small-b", 0, 10, 30, 100),
				stat("logs/small-c", 0, 10, 30, 100),
				stat("logs/large-a", 0, 40, 70, 20<<30), stat("logs/large-b", 0, 45, 80, 20<<30),
			},
			wantMerges:      [][]string{{"logs/small-a", "logs/small-b", "logs/small-c"}},
			wantFiltered:    []string{"logs/large-a", "logs/large-b"},
			wantFilterRange: [2]int64{40, 80},
		},
		{
			name:                        "skips the window when every full level sums to the maximum run size",
			k:                           2,
			maxLogsRunUncompressedBytes: 200,
			rows:                        []stats.Stat{stat("logs/small-a", 0, 10, 30, 100), stat("logs/small-b", 0, 10, 30, 100)},
		},
		{
			name:                        "merges a full level below the maximum run size and filters a full level above it",
			k:                           2,
			maxLogsRunUncompressedBytes: 1 << 30,
			rows: []stats.Stat{
				stat("logs/small-a", 0, 10, 30, 100), stat("logs/small-b", 0, 10, 30, 100),
				stat("logs/large-a", 0, 40, 70, 20<<30), stat("logs/large-b", 0, 45, 80, 20<<30),
			},
			wantMerges:      [][]string{{"logs/small-a", "logs/small-b"}},
			wantFiltered:    []string{"logs/large-a", "logs/large-b"},
			wantFilterRange: [2]int64{40, 80},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			bucket := objstore.NewInMemBucket()
			buildCurrentIndexWithStats(ctx, t, bucket, "acme", sourcePath, test.rows)
			runner := &fakeRunner{}
			defer runner.assertUniqueObjects(t)
			replacer := &fakeReplacer{swapped: true}
			limits := newFakeLimits("acme")
			limits.setMaxLogsRunUncompressedBytes("acme", test.maxLogsRunUncompressedBytes)
			c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), limits)
			c.logMergePlanningStrategy = newTestLogMergePlanningStrategy(t, test.k)

			got, err := c.compactTenantLogs(ctx, "acme", window, runOfPath(sourcePath))
			require.NoError(t, err)

			var merges [][]string
			var filtered []string
			entryRanges := make(map[string][2]int64)
			for _, call := range runner.snapshot() {
				switch call.opts.Actor[len(call.opts.Actor)-1] {
				case "log-merge":
					merges = append(merges, planObjectPaths(t, call.plan))
				case "index-filter":
					root, err := call.plan.Root()
					require.NoError(t, err)
					require.Equal(t, []string{sourcePath}, root.(*physical.IndexFilter).SourceIndexPaths)
					filtered = planObjectPaths(t, call.plan)
				}
			}
			require.ElementsMatch(t, test.wantMerges, merges)
			require.Equal(t, test.wantFiltered, filtered)

			calls := runner.snapshot()
			if len(calls) == 0 {
				require.Equal(t, compactionStats{}, got)
				require.Empty(t, replacer.snapshot())
				return
			}
			require.Equal(t, compactionStats{removed: 1, added: len(calls), dispatched: len(calls)}, got)
			swaps := replacer.snapshot()
			require.Len(t, swaps, 1)
			for _, entry := range swaps[0].newEntries {
				entryRanges[entry.Path] = [2]int64{entry.StartTime.UnixNano(), entry.EndTime.UnixNano()}
			}
			callPaths := make([]string, len(calls))
			for i, call := range calls {
				callPaths[i] = call.path
			}
			require.ElementsMatch(t, callPaths, slices.Collect(maps.Keys(entryRanges)))
			if test.wantFiltered != nil {
				require.Equal(t, test.wantFilterRange, entryRanges[callByActor(t, calls, "index-filter").path])
			}
		})
	}
}

func TestCompactionPublicationRequiresCompleteResults(t *testing.T) {
	window := imWindow()
	ctx := context.Background()
	taskErr := errors.New("task failed")
	failActor := func(actor string) func(workflow.Options, *physical.Plan) bool {
		return func(opts workflow.Options, _ *physical.Plan) bool {
			return slices.Equal(opts.Actor, []string{"compaction", actor})
		}
	}
	// failObject must not call require, because the runner calls it from
	// dispatcher goroutines.
	failObject := func(path string) func(workflow.Options, *physical.Plan) bool {
		return func(_ workflow.Options, plan *physical.Plan) bool {
			root, err := plan.Root()
			if err != nil {
				return false
			}
			merge, ok := root.(*physical.IndexMerge)
			if !ok {
				return false
			}
			for _, run := range merge.Runs {
				for _, section := range run.Sections {
					if section.ObjectPath == path {
						return true
					}
				}
			}
			return false
		}
	}

	indexMerge := func(t *testing.T) (objstore.Bucket, func(*coordinator) (compactionStats, error)) {
		bucket := overlappingIndexesBucket(ctx, t, window, "acme", "indexes/a", "indexes/b", "indexes/c")
		indexes, err := loadTenantIndexes(ctx, bucket, window, "acme")
		require.NoError(t, err)
		return bucket, func(c *coordinator) (compactionStats, error) {
			return c.compactTenantIndexes(ctx, "acme", window, indexes)
		}
	}
	equalRuns := func(t *testing.T) (objstore.Bucket, func(*coordinator) (compactionStats, error)) {
		bucket := objstore.NewInMemBucket()
		rows := make([]stats.Stat, 3)
		for i := range rows {
			rows[i] = stats.Stat{ObjectPath: fmt.Sprintf("logs/%d", i), SortSchema: "label:service_name", Labels: map[string]string{"service_name": "auth"},
				MinTimestamp: 10, MaxTimestamp: 30, RowCount: 1, UncompressedSize: 100}
		}
		buildCurrentIndexWithStats(ctx, t, bucket, "acme", "indexes/source", rows)
		return bucket, func(c *coordinator) (compactionStats, error) {
			return c.compactTenantLogs(ctx, "acme", window, runOfPath("indexes/source"))
		}
	}

	tests := []struct {
		name          string
		seed          func(t *testing.T) (objstore.Bucket, func(*coordinator) (compactionStats, error))
		fail          func(workflow.Options, *physical.Plan) bool
		plannedActors []string
	}{
		{name: "index merge publishes nothing when one task fails", seed: indexMerge, fail: failObject("indexes/c"),
			plannedActors: []string{"index-merge", "index-merge"}},
		{name: "log compaction publishes nothing when the index filter fails", seed: equalRuns, fail: failActor("index-filter"),
			plannedActors: []string{"log-merge", "index-filter"}},
		{name: "log compaction publishes nothing when a merge fails in the same batch as the index filter", seed: equalRuns, fail: failActor("log-merge"),
			plannedActors: []string{"log-merge", "index-filter"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bucket, run := test.seed(t)
			var failed atomic.Bool
			runner := &fakeRunner{}
			runner.respond = func(_ context.Context, opts workflow.Options, plan *physical.Plan) ([]v2.ResultArtifact, error) {
				if test.fail(opts, plan) {
					failed.Store(true)
					return nil, taskErr
				}
				return []v2.ResultArtifact{{Path: "indexes/out"}}, nil
			}
			replacer := &fakeReplacer{swapped: true}
			c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window), newFakeLimits("acme"))

			got, err := run(c)
			require.True(t, failed.Load(), "fail predicate matched no dispatched task")
			var actors []string
			for _, call := range runner.snapshot() {
				actors = append(actors, call.opts.Actor[len(call.opts.Actor)-1])
			}
			// A task can skip its attempt when a sibling task already failed,
			// so the calls are a subset of the planned tasks.
			require.NotEmpty(t, actors)
			require.Subset(t, test.plannedActors, actors)
			require.LessOrEqual(t, len(actors), len(test.plannedActors))
			require.ErrorIs(t, err, taskErr)
			require.Equal(t, compactionStats{}, got)
			require.Empty(t, replacer.snapshot())
		})
	}
}

func TestReplaceLogIndex(t *testing.T) {
	t.Run("fail when there are no replacement entries", func(t *testing.T) {
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, objstore.NewInMemBucket(), &fakeRunner{}, replacer, time.Now, nil)
		_, err := c.replaceLogIndex(context.Background(), "acme", time.Now(), runOfPath("indexes/source"), nil)
		require.Error(t, err)
		require.Empty(t, replacer.snapshot())
	})
}

func countPlannedObjects(t *testing.T, calls []runCall) int {
	t.Helper()
	objects := map[string]struct{}{}
	for _, call := range calls {
		for _, path := range planObjectPaths(t, call.plan) {
			objects[path] = struct{}{}
		}
	}
	return len(objects)
}

func TestCompactTenantLogs_DeterministicOutputPaths(t *testing.T) {
	ctx := context.Background()
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	convergedPath := "indexes/aa/converged"
	entry := indexpointers.IndexPointer{Path: convergedPath, StartTs: window.Add(1 * time.Hour), EndTs: window.Add(2 * time.Hour)}

	run := func() []metastore.TableOfContentsEntry {
		bucket := twoRunConvergedBucket(ctx, t, "acme", convergedPath)
		runner := &fakeRunner{}
		defer runner.assertUniqueObjects(t)
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(1*time.Hour)), newFakeLimits("acme"))
		_, err := c.compactTenantLogs(ctx, "acme", window, runOfEntry(entry))
		require.NoError(t, err)
		calls := replacer.snapshot()
		require.Len(t, calls, 1)
		return calls[0].newEntries
	}

	first := run()
	second := run()

	require.Equal(t, len(first), len(second))
	for i := range first {
		require.Equal(t, first[i].Path, second[i].Path, "output index paths must be deterministic across cycles")
	}
}

func TestPhaseFlip(t *testing.T) {
	require.Equal(t, phaseLogMerge, phaseIndexMerge.flip())
	require.Equal(t, phaseIndexMerge, phaseLogMerge.flip())
}

func imWindow() time.Time {
	return time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
}

func TestRunIndexMergePhase_SingleIndexIsNoWork(t *testing.T) {
	ctx := context.Background()
	window := imWindow()
	bucket := objstore.NewInMemBucket()
	buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/a")
	writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{
		"acme": {{path: "indexes/a", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)}},
	})
	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)
	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

	require.Equal(t, phaseOutcomeNoWork, c.runIndexMergePhase(ctx, "acme", window, 0))
	require.Empty(t, replacer.snapshot(), "no swap for a single-index window")
}

func TestRunIndexMergePhase_SingleIndexWithOverlappingSectionsIsNoWork(t *testing.T) {
	ctx := context.Background()
	window := imWindow()
	bucket := objstore.NewInMemBucket()
	path := "indexes/a"
	buildIndexWithPostingsSections(ctx, t, bucket, "acme", path,
		[]postings.Row{
			{Kind: postings.KindLabel, ObjectPath: "logs/a", ColumnName: "service", LabelValue: "a", MinTimestamp: 10, MaxTimestamp: 20},
			{Kind: postings.KindLabel, ObjectPath: "logs/b", ColumnName: "service", LabelValue: "z", MinTimestamp: 30, MaxTimestamp: 40},
		},
		[]postings.Row{
			{Kind: postings.KindLabel, ObjectPath: "logs/c", ColumnName: "service", LabelValue: "b", MinTimestamp: 15, MaxTimestamp: 25},
			{Kind: postings.KindLabel, ObjectPath: "logs/d", ColumnName: "service", LabelValue: "y", MinTimestamp: 25, MaxTimestamp: 35},
		},
	)
	writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{
		"acme": {{path: path, start: window.Add(time.Hour), end: window.Add(2 * time.Hour)}},
	})

	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, &fakeRunner{}, replacer, fixedClock(window.Add(3*time.Hour)), newFakeLimits("acme"))

	require.Equal(t, phaseOutcomeNoWork, c.runIndexMergePhase(ctx, "acme", window, 0))
	require.Empty(t, replacer.snapshot(), "sections from one physical object are already converged")
	require.Zero(t, testutil.ToFloat64(c.metrics.unconsolidatedBacklog.WithLabelValues("acme")))
	require.Zero(t, testutil.ToFloat64(c.metrics.oldestBacklogLogAgeSeconds.WithLabelValues("acme")))
}

func TestCompactTenant_TouchingSectionsAreConverged(t *testing.T) {
	ctx := context.Background()
	window := imWindow()
	bucket := objstore.NewInMemBucket()
	for _, path := range []string{"indexes/a", "indexes/b"} {
		buildIndexWithPostings(ctx, t, bucket, "acme", path, 1<<20, []postings.Row{{
			Kind: postings.KindLabel, ObjectPath: path + ".log", ColumnName: "service", LabelValue: "api", MinTimestamp: 10, MaxTimestamp: 20,
		}})
	}

	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)
	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
	stats, err := c.compactTenantIndexes(ctx, "acme", window, []indexpointers.IndexPointer{{Path: "indexes/a"}, {Path: "indexes/b"}})

	require.NoError(t, err)
	require.Equal(t, compactionStats{}, stats)
	require.Empty(t, runner.snapshot())
	require.Empty(t, replacer.snapshot())
	require.Zero(t, testutil.ToFloat64(c.metrics.unconsolidatedBacklog.WithLabelValues("acme")))
}

func TestCompactTenant_PostingTimestampsDetectOverlap(t *testing.T) {
	ctx := context.Background()
	window := imWindow()
	bucket := objstore.NewInMemBucket()
	rowsByPath := map[string][]postings.Row{
		"indexes/a": {
			{Kind: postings.KindLabel, ObjectPath: "logs/a-0", ColumnName: "service", LabelValue: "api", MinTimestamp: 10, MaxTimestamp: 10},
			{Kind: postings.KindLabel, ObjectPath: "logs/a-1", ColumnName: "service", LabelValue: "api", MinTimestamp: 30, MaxTimestamp: 30},
		},
		"indexes/b": {
			{Kind: postings.KindLabel, ObjectPath: "logs/b-0", ColumnName: "service", LabelValue: "api", MinTimestamp: 20, MaxTimestamp: 20},
			{Kind: postings.KindLabel, ObjectPath: "logs/b-1", ColumnName: "service", LabelValue: "api", MinTimestamp: 40, MaxTimestamp: 40},
		},
	}
	for path, rows := range rowsByPath {
		buildIndexWithPostings(ctx, t, bucket, "acme", path, 1<<20, rows)
	}

	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)
	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
	_, err := c.compactTenantIndexes(ctx, "acme", window, []indexpointers.IndexPointer{
		{Path: "indexes/a", StartTs: window, EndTs: window.Add(time.Hour)},
		{Path: "indexes/b", StartTs: window, EndTs: window.Add(time.Hour)},
	})

	require.NoError(t, err)
	require.Len(t, runner.snapshot(), 1)
	require.Len(t, replacer.snapshot(), 1)
	require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.unconsolidatedBacklog.WithLabelValues("acme")))
}

func TestRunIndexMergePhase_MissingToCIsNoWork(t *testing.T) {
	ctx := context.Background()
	window := imWindow()
	bucket := objstore.NewInMemBucket() // no ToC written
	c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

	require.Equal(t, phaseOutcomeNoWork, c.runIndexMergePhase(ctx, "acme", window, 0))
}

func TestRunIndexMergePhase_MultiIndexSwaps(t *testing.T) {
	ctx := context.Background()
	window := imWindow()
	bucket := objstore.NewInMemBucket()
	buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/a")
	buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/b")
	writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{
		"acme": {
			{path: "indexes/a", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
			{path: "indexes/b", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
		},
	})
	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)
	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

	require.Equal(t, phaseOutcomeSwapped, c.runIndexMergePhase(ctx, "acme", window, 0))
	require.Len(t, replacer.snapshot(), 1)
}

func TestRunIndexMergePhase(t *testing.T) {
	t.Run("returns an error and records a failed cycle when shutdown stops the retries of a failing task", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		window := imWindow()
		bucket := objstore.NewInMemBucket()
		seedTwoSchemaIndexesInToC(ctx, t, bucket, window)
		runner := &fakeRunner{respond: func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return nil, errors.New("task failed")
		}}
		c := newTestCoordinator(t, bucket, runner, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
		c.indexDispatcher.maxRetries = 1

		require.Equal(t, phaseOutcomeError, c.runIndexMergePhase(ctx, "acme", window, 0))
		require.Len(t, runner.snapshot(), 1)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantCyclesTotal.WithLabelValues("failed", "acme")))
	})

	t.Run("returns an error and records a failed cycle when a group fails before shutdown cancels a later group", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		window := imWindow()
		bucket := objstore.NewInMemBucket()
		seedTwoSchemaIndexesInToC(ctx, t, bucket, window)
		var calls atomic.Int32
		runner := &fakeRunner{respond: func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			if calls.Inc() == 1 {
				return nil, errors.New("task failed")
			}
			cancel()
			return nil, context.Canceled
		}}
		c := newTestCoordinator(t, bucket, runner, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeError, c.runIndexMergePhase(ctx, "acme", window, 0))
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantCyclesTotal.WithLabelValues("failed", "acme")))
	})

	t.Run("returns an error and records a compacted cycle when one layout group fails and another swaps", func(t *testing.T) {
		ctx := context.Background()
		window := imWindow()
		bucket := objstore.NewInMemBucket()
		seedTwoSchemaIndexesInToC(ctx, t, bucket, window)
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, &fakeRunner{failOnCall: 1}, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeError, c.runIndexMergePhase(ctx, "acme", window, 0))
		require.Len(t, replacer.snapshot(), 1)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantCyclesTotal.WithLabelValues("compacted", "acme")))
		require.Zero(t, testutil.ToFloat64(c.metrics.tenantCyclesTotal.WithLabelValues("failed", "acme")))
	})

	t.Run("returns an error, records a failed cycle and leaves the ToC without the merged index when another writer removed one of the source indexes first", func(t *testing.T) {
		ctx := context.Background()
		window := imWindow()
		bucket := objstore.NewInMemBucket()
		buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/a")
		buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/b")
		writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{
			"acme": {
				{path: "indexes/a", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
				{path: "indexes/b", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
			},
		})
		runner := &fakeRunner{}
		defer runner.assertUniqueObjects(t)
		c := newTestCoordinator(t, bucket, runner, &fakeReplacer{}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
		writer := metastore.NewTableOfContentsWriter(bucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil))
		c.publisher = &tocPublisher{writer: &concurrentRemovalReplacer{t: t, writer: writer, removed: "indexes/a"}, timeout: 30 * time.Second}

		require.Equal(t, phaseOutcomeError, c.runIndexMergePhase(ctx, "acme", window, 0))
		require.Len(t, runner.snapshot(), 1)
		entries, err := loadTenantIndexes(ctx, bucket, window, "acme")
		require.NoError(t, err)
		requireIndexPaths(t, entries, "indexes/b", "indexes/concurrent")
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantCyclesTotal.WithLabelValues("failed", "acme")))
		require.Zero(t, testutil.ToFloat64(c.metrics.tenantCyclesTotal.WithLabelValues("compacted", "acme")))
	})

	t.Run("finishes the dispatched tasks through the swap when cancelled during a task", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		window := imWindow()
		bucket := objstore.NewInMemBucket()
		buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/a")
		buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/b")
		writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{
			"acme": {
				{path: "indexes/a", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
				{path: "indexes/b", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
			},
		})
		runner := &fakeRunner{}
		runner.respond = func(taskCtx context.Context, _ workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			if err := taskCtx.Err(); err != nil {
				return nil, err
			}
			return []v2.ResultArtifact{{Path: "indexes/merged"}}, nil
		}
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeSwapped, c.runIndexMergePhase(ctx, "acme", window, 0))
		require.Len(t, replacer.snapshot(), 1)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantCyclesTotal.WithLabelValues("compacted", "acme")))
	})

	t.Run("starts no other layout group and records the finished swap as compacted when cancelled during a group's task", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		window := imWindow()
		bucket := logMergeBucket(ctx, t, window, "acme", []string{"indexes/stats-a", "indexes/stats-b"})
		buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/plain-a")
		buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/plain-b")
		writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{
			"acme": {
				{path: "indexes/stats-a", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
				{path: "indexes/stats-b", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
				{path: "indexes/plain-a", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
				{path: "indexes/plain-b", start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
			},
		})
		runner := &fakeRunner{}
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return []v2.ResultArtifact{{Path: "indexes/merged"}}, nil
		}
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeInterrupted, c.runIndexMergePhase(ctx, "acme", window, 0))
		require.Len(t, runner.snapshot(), 1)
		require.Len(t, replacer.snapshot(), 1)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantCyclesTotal.WithLabelValues("compacted", "acme")))
		require.Zero(t, testutil.ToFloat64(c.metrics.tenantCyclesTotal.WithLabelValues("failed", "acme")))
	})

	t.Run("records a failed cycle when the swap fails after a cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		window := imWindow()
		bucket := logMergeBucket(ctx, t, window, "acme", []string{"indexes/a", "indexes/b"})
		runner := &fakeRunner{}
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return []v2.ResultArtifact{{Path: "indexes/merged"}}, nil
		}
		c := newTestCoordinator(t, bucket, runner, &fakeReplacer{err: errors.New("swap failed")}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeError, c.runIndexMergePhase(ctx, "acme", window, 0))
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantCyclesTotal.WithLabelValues("failed", "acme")))
	})

	t.Run("records no cycle when the task returns a cancellation after a cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		window := imWindow()
		bucket := logMergeBucket(ctx, t, window, "acme", []string{"indexes/a", "indexes/b"})
		runner := &fakeRunner{}
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return nil, context.Canceled
		}
		replacer := &fakeReplacer{swapped: true}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeInterrupted, c.runIndexMergePhase(ctx, "acme", window, 0))
		require.Empty(t, replacer.snapshot())
		require.Zero(t, testutil.CollectAndCount(c.metrics.tenantCyclesTotal))
	})

	t.Run("returns interrupted and records no cycle and no corrupt index when shutdown cancels the index reads", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		window := imWindow()
		bucket := indexReadBucket{
			Bucket: logMergeBucket(ctx, t, window, "acme", []string{"indexes/a", "indexes/b"}),
			onRead: func(ctx context.Context, _ string) error {
				cancel()
				return ctx.Err()
			},
		}
		runner := &fakeRunner{}
		c := newTestCoordinator(t, bucket, runner, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeInterrupted, c.runIndexMergePhase(ctx, "acme", window, 0))
		require.Empty(t, runner.snapshot())
		require.Zero(t, testutil.CollectAndCount(c.metrics.tenantCyclesTotal))
		require.Zero(t, testutil.CollectAndCount(c.metrics.corruptIndexesTotal))
	})

	t.Run("returns an error when the ToC cannot be read", func(t *testing.T) {
		window := imWindow()
		c := newTestCoordinator(t, errBucket{objstore.NewInMemBucket()}, &fakeRunner{}, &fakeReplacer{}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeError, c.runIndexMergePhase(t.Context(), "acme", window, 0))
	})

	t.Run("returns interrupted and records no cycle when the ToC read fails after a cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		window := imWindow()
		runner := &fakeRunner{}
		c := newTestCoordinator(t, errBucket{objstore.NewInMemBucket()}, runner, &fakeReplacer{}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeInterrupted, c.runIndexMergePhase(ctx, "acme", window, 0))
		require.Empty(t, runner.snapshot())
		require.Zero(t, testutil.CollectAndCount(c.metrics.tenantCyclesTotal))
	})
}

// concurrentRemovalReplacer acts as another writer that wins the race for one
// source index. Before it forwards a call to writer, it replaces the removed
// path with indexes/concurrent.
type concurrentRemovalReplacer struct {
	t       *testing.T
	writer  *metastore.TableOfContentsWriter
	removed string
}

func (r *concurrentRemovalReplacer) ReplaceIndexPointers(
	ctx context.Context,
	window time.Time,
	tenant string,
	oldPaths []string,
	newRuns []metastore.IndexRunEntries,
) (bool, error) {
	require.Contains(r.t, oldPaths, r.removed)
	require.NotEmpty(r.t, newRuns)
	require.NotEmpty(r.t, newRuns[0])
	first := newRuns[0][0]
	swapped, err := r.writer.ReplaceIndexPointers(ctx, window, tenant, []string{r.removed}, []metastore.IndexRunEntries{{{
		Path:      "indexes/concurrent",
		StartTime: first.StartTime,
		EndTime:   first.EndTime,
	}}})
	require.NoError(r.t, err)
	require.True(r.t, swapped)
	return r.writer.ReplaceIndexPointers(ctx, window, tenant, oldPaths, newRuns)
}

func logMergeBucket(ctx context.Context, t *testing.T, window time.Time, tenant string, paths []string) objstore.Bucket {
	t.Helper()
	bucket := objstore.NewInMemBucket()
	seedLogMergeIndexes(ctx, t, bucket, window, tenant, paths)
	return bucket
}

// seedLogMergeIndexes writes one index per path into the ToC of window. Each
// index plans one LogMerge task over two 100-byte sections, so it has 200
// pending log bytes.
func seedLogMergeIndexes(ctx context.Context, t *testing.T, bucket objstore.Bucket, window time.Time, tenant string, paths []string) {
	t.Helper()
	seedLogMergeIndexesAt(ctx, t, bucket, window, tenant, paths, time.Unix(0, 10))
}

// seedLogMergeIndexesAt is seedLogMergeIndexes with the oldest log timestamp
// of each index at oldest.
func seedLogMergeIndexesAt(ctx context.Context, t *testing.T, bucket objstore.Bucket, window time.Time, tenant string, paths []string, oldest time.Time) {
	t.Helper()
	ts := func(offset int64) int64 { return oldest.UnixNano() + offset }
	entries := make([]testIndex, 0, len(paths))
	for _, p := range paths {
		buildIndex(ctx, t, bucket, testIndexObject{
			tenant:       tenant,
			path:         p,
			sectionSize:  1 << 20,
			shardBuckets: streams.DefaultShardBuckets,
			stats: []stats.Stat{
				{ObjectPath: p + ".log-0", SectionIndex: 0, SortSchema: "label:service_name",
					Labels: map[string]string{"service_name": "auth"}, MinTimestamp: ts(0), MaxTimestamp: ts(20), RowCount: 1, UncompressedSize: 100},
				{ObjectPath: p + ".log-1", SectionIndex: 0, SortSchema: "label:service_name",
					Labels: map[string]string{"service_name": "auth"}, MinTimestamp: ts(10), MaxTimestamp: ts(30), RowCount: 1, UncompressedSize: 100},
			},
			postings: []postings.Row{
				{Kind: postings.KindLabel, ObjectPath: p + ".log-0", ColumnName: "service_name", LabelValue: "a", MinTimestamp: ts(0), MaxTimestamp: ts(10), ShardBuckets: int64(streams.DefaultShardLayout().Buckets())},
				{Kind: postings.KindLabel, ObjectPath: p + ".log-1", ColumnName: "service_name", LabelValue: "z", MinTimestamp: ts(20), MaxTimestamp: ts(30), ShardBuckets: int64(streams.DefaultShardLayout().Buckets())},
			},
		})
		entries = append(entries, testIndex{path: p, start: window.Add(time.Hour), end: window.Add(2 * time.Hour)})
	}
	writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{tenant: entries})
}

// newTwoWindowCoordinator returns a coordinator with a lookback of one window.
// Each of the two windows has one index with 200 pending log bytes, which
// plans one LogMerge task.
func newTwoWindowCoordinator(t *testing.T, runner *fakeRunner, replacer *fakeReplacer) *coordinator {
	t.Helper()
	return newTwoWindowCoordinatorAt(t, runner, replacer, time.Unix(0, 10), time.Unix(0, 10))
}

// newTwoWindowCoordinatorAt is newTwoWindowCoordinator with the oldest log
// timestamp of each window's index at currentOldest and previousOldest.
func newTwoWindowCoordinatorAt(t *testing.T, runner *fakeRunner, replacer *fakeReplacer, currentOldest, previousOldest time.Time) *coordinator {
	t.Helper()
	current := imWindow()
	bucket := objstore.NewInMemBucket()
	seedLogMergeIndexesAt(t.Context(), t, bucket, current, "acme", []string{"indexes/current/a"}, currentOldest)
	seedLogMergeIndexesAt(t.Context(), t, bucket, current.Add(-metastore.MetastoreWindowSize), "acme", []string{"indexes/previous/a"}, previousOldest)
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(current.Add(time.Hour)), newFakeLimits("acme"))
	c.cfg.Lookback = 1 * metastore.MetastoreWindowSize
	return c
}

// bytesByAge returns the pending log bytes of acme for every age label.
func bytesByAge(c *coordinator) map[string]float64 {
	bytes := map[string]float64{}
	for _, age := range newLogAgeBuckets(c.cfg.lookbackWindows()).labels() {
		bytes[age] = testutil.ToFloat64(c.metrics.pendingLogBytes.WithLabelValues("acme", age))
	}
	return bytes
}

func TestRunLogMergePhase(t *testing.T) {
	now := imWindow().Add(time.Hour)
	pendingBytes := func(c *coordinator) float64 {
		var total float64
		for _, bytes := range bytesByAge(c) {
			total += bytes
		}
		return total
	}
	lastPlan := func(c *coordinator) float64 {
		return testutil.ToFloat64(c.metrics.lastPlanTimestampSeconds.WithLabelValues("acme"))
	}

	t.Run("returns no work when the tenant has no indexes", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{}, fixedClock(now), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeNoWork, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 1, testutil.CollectAndCount(c.metrics.singleObjectLogRuns))
		require.Zero(t, testutil.ToFloat64(c.metrics.singleObjectLogRuns.WithLabelValues("acme")))
	})

	t.Run("swaps every index in every window and reaches zero pending bytes", func(t *testing.T) {
		runner := &fakeRunner{}
		defer runner.assertUniqueObjects(t)
		replacer := &fakeReplacer{swapped: true}
		c := newTwoWindowCoordinator(t, runner, replacer)

		require.Equal(t, phaseOutcomeSwapped, c.runLogMergePhase(t.Context(), "acme"))
		require.Len(t, replacer.snapshot(), 2)
		require.Equal(t, 2.0, testutil.ToFloat64(c.metrics.indexesAddedTotal.WithLabelValues("acme")))
		require.Equal(t, 2.0, testutil.ToFloat64(c.metrics.tasksTotal.WithLabelValues("acme")))
		require.Zero(t, pendingBytes(c))
		require.Equal(t, float64(now.Unix()), lastPlan(c))
	})

	t.Run("plans every window before the first task runs", func(t *testing.T) {
		runner := &fakeRunner{}
		c := newTwoWindowCoordinator(t, runner, &fakeReplacer{swapped: true})
		var pendingAtFirstTask float64
		var once sync.Once
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			once.Do(func() { pendingAtFirstTask = pendingBytes(c) })
			return []v2.ResultArtifact{{Path: "artifact"}}, nil
		}

		require.Equal(t, phaseOutcomeSwapped, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 400.0, pendingAtFirstTask)
	})

	t.Run("returns an error and records the phase as compacted when one index fails and another swaps", func(t *testing.T) {
		runner := &fakeRunner{failOnCall: 1}
		replacer := &fakeReplacer{swapped: true}
		c := newTwoWindowCoordinator(t, runner, replacer)

		require.Equal(t, phaseOutcomeError, c.runLogMergePhase(t.Context(), "acme"))
		require.Len(t, runner.snapshot(), 2)
		require.Len(t, replacer.snapshot(), 1)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantLogCyclesTotal.WithLabelValues("compacted", "acme")))
		require.Zero(t, testutil.ToFloat64(c.metrics.tenantLogCyclesTotal.WithLabelValues("failed", "acme")))
		require.Equal(t, 200.0, pendingBytes(c), "the failed index keeps its bytes")
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.logMergeFailedIndexesTotal.WithLabelValues("acme", failReasonExecute)))
	})

	t.Run("resets pending bytes to the new plan total on the next phase", func(t *testing.T) {
		runner := &fakeRunner{err: errors.New("dispatch failed")}
		c := newTwoWindowCoordinator(t, runner, &fakeReplacer{swapped: true})

		require.Equal(t, phaseOutcomeError, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 400.0, pendingBytes(c))
		require.Equal(t, phaseOutcomeError, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 400.0, pendingBytes(c))
	})

	t.Run("removes the bytes of a no-op swap and records the phase as converged", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: false})

		require.Equal(t, phaseOutcomeNoWork, c.runLogMergePhase(t.Context(), "acme"))
		require.Zero(t, pendingBytes(c))
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantLogCyclesTotal.WithLabelValues("converged", "acme")))
	})

	t.Run("sets zero pending bytes when no window needs compaction", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: true})
		c.cfg.LogMinCompactionSize = 1 << 30

		require.Equal(t, phaseOutcomeNoWork, c.runLogMergePhase(t.Context(), "acme"))
		require.Zero(t, pendingBytes(c))
		require.Equal(t, float64(now.Unix()), lastPlan(c))
	})

	t.Run("returns an error, counts the failure, and keeps only the pending bytes of an index replaced after planning", func(t *testing.T) {
		runner := &fakeRunner{}
		replacer := &fakeReplacer{swapped: true}
		c := newTwoWindowCoordinator(t, runner, replacer)
		previous := imWindow().Add(-metastore.MetastoreWindowSize)
		var pendingAtFirstTask float64
		var once sync.Once
		runner.respond = func(ctx context.Context, _ workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
			once.Do(func() {
				pendingAtFirstTask = pendingBytes(c)
				require.NoError(t, c.indexBucket.Delete(ctx, metastore.TableOfContentsPath("acme", previous)))
				writeToCReferencing(ctx, t, c.indexBucket, "acme", previous, "indexes/previous/replacement")
			})
			return []v2.ResultArtifact{{Path: "artifact"}}, nil
		}

		require.Equal(t, phaseOutcomeError, c.runLogMergePhase(t.Context(), "acme"))
		require.Len(t, runner.snapshot(), 1)
		swaps := replacer.snapshot()
		require.Len(t, swaps, 1)
		require.Equal(t, []string{"indexes/current/a"}, swaps[0].oldPaths, "the newest window runs first, so its index swaps and the previous one is stale")
		bytesPerIndex := pendingAtFirstTask / 2
		require.Equal(t, bytesPerIndex, pendingBytes(c))
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.logMergeFailedIndexesTotal.WithLabelValues("acme", failReasonStalePlan)))
		require.Zero(t, testutil.ToFloat64(c.metrics.logMergeFailedIndexesTotal.WithLabelValues("acme", failReasonExecute)))
	})

	t.Run("runs the remaining indexes and does not set the plan timestamp when one index fails to load", func(t *testing.T) {
		runner := &fakeRunner{}
		c := newTwoWindowCoordinator(t, runner, &fakeReplacer{swapped: true})
		require.NoError(t, c.indexBucket.Delete(t.Context(), "indexes/previous/a"))

		require.Equal(t, phaseOutcomeError, c.runLogMergePhase(t.Context(), "acme"))
		require.Len(t, runner.snapshot(), 1)
		require.Zero(t, pendingBytes(c), "the index that failed to plan is not counted")
		require.Zero(t, lastPlan(c))
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.logMergeFailedIndexesTotal.WithLabelValues("acme", failReasonPlan)))
	})

	t.Run("puts the bytes of each window under the age of its oldest data", func(t *testing.T) {
		runner := &fakeRunner{}
		c := newTwoWindowCoordinatorAt(t, runner, &fakeReplacer{swapped: true}, now.Add(-30*time.Minute), now.Add(-12*time.Hour))
		var atFirstTask map[string]float64
		var once sync.Once
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			once.Do(func() { atFirstTask = bytesByAge(c) })
			return []v2.ResultArtifact{{Path: "artifact"}}, nil
		}

		require.Equal(t, phaseOutcomeSwapped, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, map[string]float64{"1h": 200, "2h": 0, "4h": 0, "8h": 0, "16h": 200, "24h": 0, "+Inf": 0}, atFirstTask)
	})

	t.Run("removes a completed plan from the bucket it joined when the clock moves during the phase", func(t *testing.T) {
		runner := &fakeRunner{}
		c := newTwoWindowCoordinatorAt(t, runner, &fakeReplacer{swapped: true}, now.Add(-30*time.Minute), now.Add(-12*time.Hour))
		var clock atomic.Time
		clock.Store(now)
		c.clock = clock.Load
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			clock.Store(clock.Load().Add(3 * time.Hour))
			return []v2.ResultArtifact{{Path: "artifact"}}, nil
		}

		require.Equal(t, phaseOutcomeSwapped, c.runLogMergePhase(t.Context(), "acme"))
		for age, bytes := range bytesByAge(c) {
			require.Zero(t, bytes, "age %s", age)
		}
	})

	t.Run("sets a bucket to zero in the next phase when its bytes move to an older bucket", func(t *testing.T) {
		c := newTwoWindowCoordinatorAt(t, &fakeRunner{err: errors.New("dispatch failed")}, &fakeReplacer{swapped: true}, now.Add(-30*time.Minute), now.Add(-12*time.Hour))
		var clock atomic.Time
		clock.Store(now)
		c.clock = clock.Load

		require.Equal(t, phaseOutcomeError, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 200.0, bytesByAge(c)["1h"])

		clock.Store(now.Add(3 * time.Hour))
		require.Equal(t, phaseOutcomeError, c.runLogMergePhase(t.Context(), "acme"))
		require.Zero(t, bytesByAge(c)["1h"])
		require.Equal(t, 200.0, bytesByAge(c)["4h"])
	})

	t.Run("swaps nothing when the context is cancelled", func(t *testing.T) {
		replacer := &fakeReplacer{swapped: true}
		c := newTwoWindowCoordinator(t, &fakeRunner{}, replacer)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.Equal(t, phaseOutcomeInterrupted, c.runLogMergePhase(ctx, "acme"))
		require.Empty(t, replacer.snapshot())
	})

	t.Run("finishes the running index through its swap and starts no other index when cancelled during a task", func(t *testing.T) {
		runner := &fakeRunner{}
		replacer := &fakeReplacer{swapped: true}
		c := newTwoWindowCoordinator(t, runner, replacer)
		ctx, cancel := context.WithCancel(t.Context())
		runner.respond = func(taskCtx context.Context, _ workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			if err := taskCtx.Err(); err != nil {
				return nil, err
			}
			return []v2.ResultArtifact{{Path: "artifact"}}, nil
		}

		require.Equal(t, phaseOutcomeInterrupted, c.runLogMergePhase(ctx, "acme"))
		require.Len(t, runner.snapshot(), 1)
		swaps := replacer.snapshot()
		require.Len(t, swaps, 1)
		require.Equal(t, []string{"indexes/current/a"}, swaps[0].oldPaths)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantLogCyclesTotal.WithLabelValues("compacted", "acme")))
		require.Equal(t, 200.0, pendingBytes(c), "only the index that never ran keeps its bytes")
	})

	t.Run("records an index failure and starts no other index when the swap fails after a cancel", func(t *testing.T) {
		runner := &fakeRunner{}
		c := newTwoWindowCoordinator(t, runner, &fakeReplacer{err: errors.New("swap failed")})
		ctx, cancel := context.WithCancel(t.Context())
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return []v2.ResultArtifact{{Path: "artifact"}}, nil
		}

		require.Equal(t, phaseOutcomeError, c.runLogMergePhase(ctx, "acme"))
		require.Len(t, runner.snapshot(), 1)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.logMergeFailedIndexesTotal.WithLabelValues("acme", failReasonExecute)))
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.tenantLogCyclesTotal.WithLabelValues("failed", "acme")))
	})

	t.Run("records no failure when the task returns a cancellation after a cancel", func(t *testing.T) {
		runner := &fakeRunner{}
		replacer := &fakeReplacer{swapped: true}
		c := newTwoWindowCoordinator(t, runner, replacer)
		ctx, cancel := context.WithCancel(t.Context())
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return nil, context.Canceled
		}

		require.Equal(t, phaseOutcomeInterrupted, c.runLogMergePhase(ctx, "acme"))
		require.Empty(t, replacer.snapshot())
		require.Zero(t, testutil.CollectAndCount(c.metrics.logMergeFailedIndexesTotal))
		require.Zero(t, testutil.CollectAndCount(c.metrics.tenantLogCyclesTotal))
	})

	t.Run("counts the single-object log runs of every index in every window", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: true})

		require.Equal(t, phaseOutcomeSwapped, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 4.0, testutil.ToFloat64(c.metrics.singleObjectLogRuns.WithLabelValues("acme")))
	})

	t.Run("counts the single-object log runs of indexes that need no compaction", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: true})
		c.cfg.LogMinCompactionSize = 1 << 30

		require.Equal(t, phaseOutcomeNoWork, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 4.0, testutil.ToFloat64(c.metrics.singleObjectLogRuns.WithLabelValues("acme")))
	})

	t.Run("keeps the previous single-object log runs when an index fails to load", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: false})
		require.Equal(t, phaseOutcomeNoWork, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 4.0, testutil.ToFloat64(c.metrics.singleObjectLogRuns.WithLabelValues("acme")))

		require.NoError(t, c.indexBucket.Delete(t.Context(), "indexes/previous/a"))
		require.Equal(t, phaseOutcomeError, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 4.0, testutil.ToFloat64(c.metrics.singleObjectLogRuns.WithLabelValues("acme")))
	})

	t.Run("does not set the single-object log runs when the first phase fails to load an index", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: true})
		require.NoError(t, c.indexBucket.Delete(t.Context(), "indexes/previous/a"))

		require.Equal(t, phaseOutcomeError, c.runLogMergePhase(t.Context(), "acme"))
		require.Zero(t, testutil.CollectAndCount(c.metrics.singleObjectLogRuns))
	})

	t.Run("lowers the single-object log runs on the next phase when an index leaves the ToC", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: false})
		require.Equal(t, phaseOutcomeNoWork, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 4.0, testutil.ToFloat64(c.metrics.singleObjectLogRuns.WithLabelValues("acme")))

		previous := imWindow().Add(-metastore.MetastoreWindowSize)
		require.NoError(t, c.indexBucket.Delete(t.Context(), metastore.TableOfContentsPath("acme", previous)))
		require.Equal(t, phaseOutcomeNoWork, c.runLogMergePhase(t.Context(), "acme"))
		require.Equal(t, 2.0, testutil.ToFloat64(c.metrics.singleObjectLogRuns.WithLabelValues("acme")))
	})
}

func TestCountSingleObjectRuns(t *testing.T) {
	section := func(path string, index int64, minKey, maxKey string) v2.Section[string] {
		return v2.Section[string]{
			Ref:          &compactionv2pb.SectionRef{ObjectPath: path, SectionIndex: index},
			Min:          minKey,
			Max:          maxKey,
			PlanningUnit: path,
		}
	}

	t.Run("returns zero when there are no runs", func(t *testing.T) {
		require.Zero(t, countSingleObjectRuns(nil))
	})

	t.Run("counts a run of one object with many sections as one", func(t *testing.T) {
		runs := v2.CalculateRuns([]v2.Section[string]{
			section("a", 0, "a", "b"),
			section("a", 1, "c", "d"),
		}, strings.Compare)

		require.Equal(t, 1, countSingleObjectRuns(runs))
	})

	t.Run("does not count a run of many disjoint objects", func(t *testing.T) {
		runs := v2.CalculateRuns([]v2.Section[string]{
			section("a", 0, "a", "b"),
			section("b", 0, "c", "d"),
		}, strings.Compare)

		require.Len(t, runs, 1)
		require.Zero(t, countSingleObjectRuns(runs))
	})

	t.Run("counts only the run with one object when overlapping objects split into two runs", func(t *testing.T) {
		runs := v2.CalculateRuns([]v2.Section[string]{
			section("a", 0, "a", "c"),
			section("b", 0, "b", "d"),
			section("c", 0, "e", "f"),
		}, strings.Compare)

		require.Len(t, runs, 2)
		require.Equal(t, 1, countSingleObjectRuns(runs))
	})
}

// totalCycles returns the number of phase cycles that c recorded, over all
// outcomes.
func totalCycles(c *coordinator) float64 {
	var total float64
	for _, outcome := range []string{"compacted", "converged", "failed"} {
		total += testutil.ToFloat64(c.metrics.cyclesTotal.WithLabelValues(outcome))
	}
	return total
}

func TestRunPhase(t *testing.T) {
	t.Run("records one cycle for a LogMerge phase across all windows", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: true})

		require.Equal(t, phaseOutcomeSwapped, c.runPhase(t.Context(), "acme", phaseLogMerge))
		require.Equal(t, 1.0, totalCycles(c))
	})

	t.Run("records one cycle per window for an IndexMerge phase", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: true})

		c.runPhase(t.Context(), "acme", phaseIndexMerge)
		require.Equal(t, 2.0, totalCycles(c))
	})

	t.Run("reports the index count of each window under its own window lookback", func(t *testing.T) {
		current := imWindow()
		bucket := objstore.NewInMemBucket()
		seedLogMergeIndexesAt(t.Context(), t, bucket, current, "acme", []string{"indexes/current/a"}, time.Unix(0, 10))
		seedLogMergeIndexesAt(t.Context(), t, bucket, current.Add(-metastore.MetastoreWindowSize), "acme", []string{"indexes/previous/a", "indexes/previous/b"}, time.Unix(0, 10))
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{swapped: true}, fixedClock(current.Add(time.Hour)), newFakeLimits("acme"))
		c.cfg.Lookback = 1 * metastore.MetastoreWindowSize

		c.runPhase(t.Context(), "acme", phaseIndexMerge)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.indexesPerTenantWindow.WithLabelValues("acme", "0")))
		require.Equal(t, 2.0, testutil.ToFloat64(c.metrics.indexesPerTenantWindow.WithLabelValues("acme", "1")))
	})

	t.Run("records no cycle for a LogMerge phase that shutdown interrupts", func(t *testing.T) {
		runner := &fakeRunner{}
		c := newTwoWindowCoordinator(t, runner, &fakeReplacer{swapped: true})
		ctx, cancel := context.WithCancel(t.Context())
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return []v2.ResultArtifact{{Path: "artifact"}}, nil
		}

		require.Equal(t, phaseOutcomeInterrupted, c.runPhase(ctx, "acme", phaseLogMerge))
		require.Zero(t, totalCycles(c))
	})

	t.Run("records no cycle for an IndexMerge window that shutdown interrupts", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		window := imWindow()
		bucket := logMergeBucket(ctx, t, window, "acme", []string{"indexes/a", "indexes/b"})
		runner := &fakeRunner{}
		runner.respond = func(context.Context, workflow.Options, *physical.Plan) ([]v2.ResultArtifact, error) {
			cancel()
			return nil, context.Canceled
		}
		c := newTestCoordinator(t, bucket, runner, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		require.Equal(t, phaseOutcomeInterrupted, c.runPhase(ctx, "acme", phaseIndexMerge))
		require.Zero(t, totalCycles(c))
	})
}

func TestRunMultiplePhases(t *testing.T) {
	t.Run("runs the phase once per iteration", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: true})

		c.runMultiplePhases(t.Context(), "acme", phaseIndexMerge, 3)
		require.Equal(t, 6.0, totalCycles(c), "two windows per iteration")
	})

	t.Run("returns swapped when any iteration swaps", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: true})

		require.Equal(t, phaseOutcomeSwapped, c.runMultiplePhases(t.Context(), "acme", phaseLogMerge, 2))
	})

	t.Run("runs no iteration when the context is cancelled", func(t *testing.T) {
		c := newTwoWindowCoordinator(t, &fakeRunner{}, &fakeReplacer{swapped: true})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.Equal(t, phaseOutcomeNoWork, c.runMultiplePhases(ctx, "acme", phaseLogMerge, 3))
		require.Zero(t, totalCycles(c))
	})
}

func TestRun_CancelWaitsForDispatchedTasksToSwap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	window := imWindow()
	bucket := seededToC(ctx, t, window, "acme")
	runner := &fakeRunner{}
	defer runner.assertUniqueObjects(t)
	replacer := &fakeReplacer{swapped: true}

	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	runner.respond = func(taskCtx context.Context, _ workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		if err := taskCtx.Err(); err != nil {
			return nil, err
		}
		return []v2.ResultArtifact{{Path: "indexes/merged"}}, nil
	}

	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker never started; drain test would be vacuous")
	}

	cancel()

	select {
	case <-done:
		t.Fatal("Run returned before the dispatched task finished")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not drain within 2 seconds; possible goroutine leak")
	}
	require.Len(t, runner.snapshot(), 1, "no task starts after cancel")
	require.Len(t, replacer.snapshot(), 1, "the dispatched task reaches its ToC swap")
}

func TestRun_StartsOneWorkerPerTenant(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	window := imWindow()
	bucket := seededToC(ctx, t, window, "acme", "bravo")

	replacer := &fakeReplacer{swapped: true}
	runner := &fakeRunner{}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme", "bravo"))
	c.indexDispatcher.limit = 1

	var mu sync.Mutex
	starts := map[string]int{}
	release := make(chan struct{})
	runner.respond = func(_ context.Context, opts workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
		mu.Lock()
		starts[opts.Tenant]++
		mu.Unlock()
		<-release
		return nil, context.Canceled
	}

	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return starts["acme"] >= 1 && starts["bravo"] >= 1
	}, 2*time.Second, 5*time.Millisecond, "both enabled tenants must start a worker")

	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	require.Equal(t, map[string]int{"acme": 1, "bravo": 1}, starts,
		"one section per tenant must start exactly one worker per tenant")
	mu.Unlock()

	cancel()
	close(release)
	require.ErrorIs(t, <-done, context.Canceled)
}

func seededToC(ctx context.Context, t *testing.T, window time.Time, tenants ...string) objstore.Bucket {
	t.Helper()
	bucket := objstore.NewInMemBucket()
	entries := map[string][]testIndex{}
	for _, tenant := range tenants {
		paths := []string{"indexes/" + tenant + "/0", "indexes/" + tenant + "/1"}
		for _, path := range paths {
			buildOverlappingPostingsIndex(ctx, t, bucket, tenant, path)
		}
		entries[tenant] = []testIndex{
			{path: paths[0], start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
			{path: paths[1], start: window.Add(time.Hour), end: window.Add(2 * time.Hour)},
		}
	}
	writeToCWithIndexes(ctx, t, bucket, entries)
	return bucket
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
	newLimits := func(index, logs bool) *fakeLimits {
		limits := newFakeLimits()
		if index {
			limits.index["acme"] = true
		}
		limits.setLog("acme", logs)
		return limits
	}
	tests := []struct {
		name           string
		plannerVersion uint
		index, logs    bool
		want           bool
	}{
		{name: "planner version 1 runs a tenant with only index compaction", plannerVersion: plannerVersionPhased, index: true, want: true},
		{name: "planner version 1 skips a tenant with no compaction", plannerVersion: plannerVersionPhased},
		{name: "planner version 2 runs a tenant with log compaction", plannerVersion: plannerVersionCoupled, index: true, logs: true, want: true},
		{name: "planner version 2 skips a tenant with only index compaction", plannerVersion: plannerVersionCoupled, index: true},
		{name: "planner version 2 skips a tenant with no compaction", plannerVersion: plannerVersionCoupled},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := newTestCoordinator(t, objstore.NewInMemBucket(), &fakeRunner{}, &fakeReplacer{}, time.Now, newLimits(test.index, test.logs))
			c.cfg.PlannerVersion = test.plannerVersion
			require.Equal(t, test.want, c.compactionEnabled("acme"))
		})
	}

	t.Run("planner version 2 warns once for a tenant with only index compaction and again after it changes", func(t *testing.T) {
		limits := newLimits(true, false)
		c := newTestCoordinator(t, objstore.NewInMemBucket(), &fakeRunner{}, &fakeReplacer{}, time.Now, limits)
		c.cfg.PlannerVersion = plannerVersionCoupled
		var logs bytes.Buffer
		c.logger = log.NewLogfmtLogger(&logs)

		c.compactionEnabled("acme")
		c.compactionEnabled("acme")
		require.Equal(t, 1, strings.Count(logs.String(), "does not compact it"))

		limits.setLog("acme", true)
		c.compactionEnabled("acme")
		limits.setLog("acme", false)
		c.compactionEnabled("acme")
		require.Equal(t, 2, strings.Count(logs.String(), "does not compact it"))
	})
}

func TestRunTenant(t *testing.T) {
	t.Run("deletes the tenant's metrics when the loop exits", func(t *testing.T) {
		c := newTestCoordinator(t, objstore.NewInMemBucket(), &fakeRunner{}, &fakeReplacer{}, time.Now, newFakeLimits("acme"))
		c.metrics.unconsolidatedBacklog.WithLabelValues("acme").Set(1)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		c.runTenant(ctx, "acme")

		require.Zero(t, testutil.CollectAndCount(c.metrics.unconsolidatedBacklog))
	})

	t.Run("deletes the pending log bytes of the tenant when its worker stops", func(t *testing.T) {
		runner := &fakeRunner{respond: func(_ context.Context, opts workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
			if slices.Equal(opts.Actor, []string{"compaction", "log-merge"}) {
				return nil, errors.New("log merge failed")
			}
			return []v2.ResultArtifact{{Path: "artifact"}}, nil
		}}
		c := newTwoWindowCoordinator(t, runner, &fakeReplacer{swapped: true})
		c.limits.(*fakeLimits).setLog("acme", true)

		ctx, cancel := context.WithCancel(t.Context())
		var pendingBeforeStop float64
		c.sleep = func(context.Context, time.Duration) {
			for _, bytes := range bytesByAge(c) {
				pendingBeforeStop += bytes
			}
			if pendingBeforeStop > 0 {
				cancel()
			}
		}

		c.runTenant(ctx, "acme")

		require.Equal(t, 400.0, pendingBeforeStop, "the failed LogMerge phase leaves its bytes pending")
		require.Zero(t, testutil.CollectAndCount(c.metrics.pendingLogBytes))
		require.Zero(t, testutil.CollectAndCount(c.metrics.lastPlanTimestampSeconds))
		require.Zero(t, testutil.CollectAndCount(c.metrics.singleObjectLogRuns))
	})

	t.Run("runs the coupled planner under planner version 2 and deletes its metrics when it stops", func(t *testing.T) {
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

func TestWorseOutcome(t *testing.T) {
	require.Equal(t, phaseOutcomeError, worstOutcome(phaseOutcomeNoWork, phaseOutcomeError))
	require.Equal(t, phaseOutcomeError, worstOutcome(phaseOutcomeSwapped, phaseOutcomeError))
	require.Equal(t, phaseOutcomeError, worstOutcome(phaseOutcomeInterrupted, phaseOutcomeError))
	require.Equal(t, phaseOutcomeInterrupted, worstOutcome(phaseOutcomeSwapped, phaseOutcomeInterrupted))
	require.Equal(t, phaseOutcomeSwapped, worstOutcome(phaseOutcomeNoWork, phaseOutcomeSwapped))
	require.Equal(t, phaseOutcomeNoWork, worstOutcome(phaseOutcomeNoWork, phaseOutcomeNoWork))
}

// TestRunTenantLoop_ErrorRetries pins the phase transitions. A failing
// IndexMerge phase runs again. A failing LogMerge phase flips to IndexMerge.
// A successful phase flips. The loop starts on IndexMerge.
func TestRunTenantLoop_ErrorRetries(t *testing.T) {
	window := imWindow()

	t.Run("a failing index-merge phase retries and never flips", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		bucket := logMergeBucket(ctx, t, window, "acme", []string{"indexes/a", "indexes/b"})
		replacer := &fakeReplacer{swapped: true}
		runner := &fakeRunner{}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		var mu sync.Mutex
		var phases []string
		runner.respond = func(_ context.Context, opts workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
			mu.Lock()
			phases = append(phases, opts.Actor[1])
			mu.Unlock()
			return nil, errors.New("dispatch boom")
		}

		done := make(chan struct{})
		go func() { c.runTenantLoop(ctx, "acme"); close(done) }()

		// Repeated failed cycles prove the loop keeps retrying the same phase
		// rather than giving up or flipping.
		require.Eventually(t, func() bool {
			return testutil.ToFloat64(c.metrics.cyclesTotal.WithLabelValues("failed")) >= 3
		}, 2*time.Second, 5*time.Millisecond, "a failing phase must retry")
		cancel()
		<-done

		mu.Lock()
		defer mu.Unlock()
		require.NotEmpty(t, phases)
		for _, p := range phases {
			require.Equal(t, "index-merge", p, "a failing index-merge phase must run again, never flip to log-merge")
		}
		require.Empty(t, replacer.snapshot(), "a failing phase never swaps the ToC")
	})

	t.Run("a failing log-merge phase flips to index-merge", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		bucket := logMergeBucket(ctx, t, window, "acme", []string{"indexes/a", "indexes/b"})
		limits := newFakeLimits("acme")
		limits.setLog("acme", true)
		runner := &fakeRunner{}
		c := newTestCoordinator(t, bucket, runner, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), limits)

		var mu sync.Mutex
		var phases []string
		runner.respond = func(_ context.Context, opts workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(phases) == 0 || phases[len(phases)-1] != opts.Actor[1] {
				phases = append(phases, opts.Actor[1])
			}
			if opts.Actor[1] == "log-merge" {
				return nil, errors.New("dispatch boom")
			}
			return []v2.ResultArtifact{{Path: "indexes/tenants/acme/aa/x"}}, nil
		}

		done := make(chan struct{})
		go func() { c.runTenantLoop(ctx, "acme"); close(done) }()

		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(phases) >= 4
		}, 2*time.Second, 5*time.Millisecond)
		cancel()
		<-done

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"index-merge", "log-merge", "index-merge", "log-merge"}, phases[:4])
	})

	t.Run("a successful phase flips index-merge <-> log-merge", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		bucket := logMergeBucket(ctx, t, window, "acme", []string{"indexes/a", "indexes/b"})
		replacer := &fakeReplacer{swapped: true}
		limits := newFakeLimits("acme")
		limits.setLog("acme", true) // both phases enabled so the flip is exercised
		runner := &fakeRunner{}
		c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), limits)

		var mu sync.Mutex
		var phases []string
		// Collapse the dispatches within a cycle to a single entry so the slice
		// records the per-cycle phase order.
		runner.respond = func(_ context.Context, opts workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
			mu.Lock()
			if len(phases) == 0 || phases[len(phases)-1] != opts.Actor[1] {
				phases = append(phases, opts.Actor[1])
			}
			mu.Unlock()
			return []v2.ResultArtifact{{Path: "indexes/tenants/acme/aa/x"}}, nil
		}

		done := make(chan struct{})
		go func() { c.runTenantLoop(ctx, "acme"); close(done) }()

		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(phases) >= 3
		}, 2*time.Second, 5*time.Millisecond)
		cancel()
		<-done

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"index-merge", "log-merge", "index-merge"}, phases[:3],
			"successful phases flip between index-merge and log-merge")
	})
}

// TestNextBackoff pins the backoff policy: productive phases reset to the floor,
// while no-work and error phases apply the current wait and double it toward the
// ceiling.
func TestNextBackoff(t *testing.T) {
	const (
		minB = 1 * time.Second
		maxB = 8 * time.Second
	)

	t.Run("swapped resets to min", func(t *testing.T) {
		wait, next := nextBackoff(phaseOutcomeSwapped, 4*time.Second, minB, maxB)
		require.Equal(t, minB, wait, "a productive phase waits only the floor")
		require.Equal(t, minB, next, "a productive phase resets the carried backoff")
	})

	t.Run("no-work grows exponentially and caps at max", func(t *testing.T) {
		cur := minB
		var waits []time.Duration
		for range 5 {
			var w time.Duration
			w, cur = nextBackoff(phaseOutcomeNoWork, cur, minB, maxB)
			waits = append(waits, w)
		}
		require.Equal(t, []time.Duration{
			1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second,
		}, waits, "consecutive no-work waits double until capped at max")
	})

	t.Run("error grows like no-work", func(t *testing.T) {
		wait, next := nextBackoff(phaseOutcomeError, 2*time.Second, minB, maxB)
		require.Equal(t, 2*time.Second, wait)
		require.Equal(t, 4*time.Second, next)
	})
}

// TestRunTenantLoop_BacksOffWhenIdle proves the loop applies an exponentially
// growing wait to a tenant with nothing to do (empty ToC), so a converged or
// empty tenant stops hammering object storage. The injected sleep records the
// waits without blocking and cancels the loop once enough are captured.
func TestRunTenantLoop_BacksOffWhenIdle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	window := imWindow()
	bucket := objstore.NewInMemBucket() // no ToC: every phase is no-work
	c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
	c.cfg.MinBackoff = 1 * time.Second
	c.cfg.MaxBackoff = 8 * time.Second

	const want = 5
	var mu sync.Mutex
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) {
		mu.Lock()
		waits = append(waits, d)
		enough := len(waits) >= want
		mu.Unlock()
		if enough {
			cancel()
		}
	}

	done := make(chan struct{})
	go func() { c.runTenantLoop(ctx, "acme"); close(done) }()
	<-done

	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, len(waits), want)
	require.Equal(t, []time.Duration{
		1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second,
	}, waits[:want], "an idle tenant backs off exponentially up to the max")
}

// TestCompactTenantLogs_UnknownConvergedRowKeepsReplacementsUnknown guards the
// upgrade path: an index already in storage has a legacy ToC row (unknown, 0)
// but positive internal section stats from the old line-only statsCalculation.
// summing those undercounts would yield a positive total that looks
// exact, laundering the unknown into a falsely-known value. The replacement
// rows must stay 0 so we can still identify and backfill these indexes later.
func TestCompactTenantLogs_UnknownConvergedRowKeepsReplacementsUnknown(t *testing.T) {
	ctx := context.Background()
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	convergedPath := "indexes/aa/converged"
	// Internal section stats are positive (100 + 100), so the size computation would
	// otherwise publish 200.
	bucket := twoRunConvergedBucket(ctx, t, "acme", convergedPath)

	runner := &fakeRunner{}
	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(1*time.Hour)), newFakeLimits("acme"))

	// Converged ToC row is unknown (0), i.e. a legacy pre-upgrade index.
	entry := indexpointers.IndexPointer{Path: convergedPath, StartTs: window.Add(1 * time.Hour), EndTs: window.Add(2 * time.Hour)}
	_, err := c.compactTenantLogs(ctx, "acme", window, runOfEntry(entry))
	require.NoError(t, err)

	calls := replacer.snapshot()
	require.Len(t, calls, 1)
	require.NotEmpty(t, calls[0].newEntries)
}

func TestCompactTenantLogs_PublishesGlobalTimeRange(t *testing.T) {
	ctx := context.Background()
	window := imWindow()
	bucket := objstore.NewInMemBucket()
	indexPath := "indexes/converged"
	buildCurrentIndexWithStats(ctx, t, bucket, "acme", indexPath, []stats.Stat{
		{ObjectPath: "logs/a", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 500, MaxTimestamp: 1000, UncompressedSize: 100},
		{ObjectPath: "logs/a", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "billing"}, MinTimestamp: 100, MaxTimestamp: 900, UncompressedSize: 100},
		{ObjectPath: "logs/b", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "auth"}, MinTimestamp: 550, MaxTimestamp: 950, UncompressedSize: 100},
		{ObjectPath: "logs/b", SectionIndex: 0, SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "billing"}, MinTimestamp: 200, MaxTimestamp: 800, UncompressedSize: 100},
	})

	replacer := &fakeReplacer{swapped: true}
	c := newTestCoordinator(t, bucket, &fakeRunner{}, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
	_, err := c.compactTenantLogs(ctx, "acme", window, runOfPath(indexPath))
	require.NoError(t, err)

	calls := replacer.snapshot()
	require.Len(t, calls, 1)
	require.Equal(t, time.Unix(0, 100).UTC(), calls[0].newEntries[0].StartTime)
	require.Equal(t, time.Unix(0, 1000).UTC(), calls[0].newEntries[0].EndTime)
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

func TestIndexTaskBounds(t *testing.T) {
	window := imWindow()
	inputsByPath := map[string]indexpointers.IndexPointer{
		"indexes/a": {Path: "indexes/a", StartTs: window.Add(time.Hour), EndTs: window.Add(3 * time.Hour)},
		"indexes/b": {Path: "indexes/b", StartTs: window.Add(2 * time.Hour), EndTs: window.Add(4 * time.Hour)},
	}

	t.Run("spans the earliest start and latest end of the merged source indexes", func(t *testing.T) {
		task := &compactionv2pb.TaskSpec{Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{
				{ObjectPath: "indexes/a", SectionIndex: 1},
				{ObjectPath: "indexes/a", SectionIndex: 2},
			}},
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "indexes/b", SectionIndex: 0}}},
		}}

		got, err := indexTaskBounds(task, inputsByPath)
		require.NoError(t, err)
		require.Equal(t, newTimeRange(window.Add(time.Hour), window.Add(4*time.Hour)), got)
	})

	t.Run("fails when the task references an index missing from the inputs", func(t *testing.T) {
		task := &compactionv2pb.TaskSpec{Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "indexes/missing"}}},
		}}

		_, err := indexTaskBounds(task, inputsByPath)
		require.ErrorContains(t, err, `unknown index "indexes/missing"`)
	})

	t.Run("fails when the task has no sections", func(t *testing.T) {
		_, err := indexTaskBounds(&compactionv2pb.TaskSpec{}, inputsByPath)
		require.ErrorContains(t, err, "no source indexes")
	})
}

// TestRunTenantLoop_IndexOnly verifies that a tenant with only index
// compaction enabled runs IndexMerge cycles and never dispatches a LogMerge
// task, because runTenantLoop skips the LogMerge phase when runLog is false.
func TestRunTenantLoop_IndexOnly(t *testing.T) {
	window := imWindow()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bucket := logMergeBucket(ctx, t, window, "acme", []string{"a", "b"})
	replacer := &fakeReplacer{swapped: true}
	runner := &fakeRunner{}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

	var mu sync.Mutex
	var phases []string
	runner.respond = func(_ context.Context, opts workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
		mu.Lock()
		phases = append(phases, opts.Actor[1])
		mu.Unlock()
		return []v2.ResultArtifact{{Path: "indexes/aa/bb"}}, nil
	}

	done := make(chan struct{})
	go func() { c.runTenantLoop(ctx, "acme"); close(done) }()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(phases) >= 3
	}, 2*time.Second, 5*time.Millisecond)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, phases)
	for _, p := range phases {
		require.Equal(t, "index-merge", p, "index-only tenant must never dispatch a log-merge task")
	}
}

// TestRunTenantLoop_LogEnabledRunsBothPhases verifies that enabling log
// compaction (which implies index) restores the flip-flop: dispatches
// alternate index-merge <-> log-merge.
func TestRunTenantLoop_LogEnabledRunsBothPhases(t *testing.T) {
	window := imWindow()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bucket := logMergeBucket(ctx, t, window, "acme", []string{"a", "b"})
	replacer := &fakeReplacer{swapped: true}
	limits := newFakeLimits("acme")
	limits.setLog("acme", true)
	runner := &fakeRunner{}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), limits)

	var mu sync.Mutex
	var phases []string
	runner.respond = func(_ context.Context, opts workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
		mu.Lock()
		if len(phases) == 0 || phases[len(phases)-1] != opts.Actor[1] {
			phases = append(phases, opts.Actor[1])
		}
		mu.Unlock()
		return []v2.ResultArtifact{{Path: "indexes/aa/bb"}}, nil
	}

	done := make(chan struct{})
	go func() { c.runTenantLoop(ctx, "acme"); close(done) }()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(phases) >= 3
	}, 2*time.Second, 5*time.Millisecond)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	// runPlan reports a swapped artifact (success) on every call, so the loop
	// flips every cycle and the phase order is deterministic; the exact prefix
	// is safe to assert. The loop starts on IndexMerge.
	require.Equal(t, []string{"index-merge", "log-merge", "index-merge"}, phases[:3],
		"log-enabled tenant flips between index-merge and log-merge")
}

func TestRunTenantLoop_RunsMultipleIndexMergesPerLogMerge(t *testing.T) {
	window := imWindow()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bucket := logMergeBucket(ctx, t, window, "acme", []string{"a", "b"})
	replacer := &fakeReplacer{swapped: true}
	limits := newFakeLimits("acme")
	limits.setLog("acme", true)
	runner := &fakeRunner{}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), limits)

	var mu sync.Mutex
	var phases []string
	runner.respond = func(_ context.Context, opts workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
		mu.Lock()
		phases = append(phases, opts.Actor[1])
		if opts.Actor[1] == "log-merge" {
			cancel()
		}
		mu.Unlock()
		return []v2.ResultArtifact{{Path: "indexes/aa/bb"}}, nil
	}

	done := make(chan struct{})
	go func() { c.runTenantLoop(ctx, "acme"); close(done) }()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("tenant loop did not reach log merge")
	}

	mu.Lock()
	defer mu.Unlock()
	expectation := []string{}
	for range indexMergeIterations {
		expectation = append(expectation, "index-merge")
	}
	expectation = append(expectation, "log-merge")

	// expect: index-merge, index-merge, index-merge, log-merge
	require.Equal(t, expectation, phases)
}

// disableObservingLimits wraps a Limits to pin down exactly when runTenantLoop
// saw log compaction get disabled. It captures count() the first time
// CompactionPhases reports runLog=false, from inside that call, before
// runTenantLoop acts on the result. That gives a boundary tied to the loop's
// own observation of the disable, not to when the test called setLog — which
// races with the loop and can be one or more iterations behind.
type disableObservingLimits struct {
	Limits
	count func() int

	mu       sync.Mutex
	observed int
}

func newDisableObservingLimits(limits Limits, count func() int) *disableObservingLimits {
	return &disableObservingLimits{Limits: limits, count: count, observed: -1}
}

func (d *disableObservingLimits) CompactionPhases(userID string) (runIndex, runLog bool) {
	runIndex, runLog = d.Limits.CompactionPhases(userID)
	if !runLog {
		d.mu.Lock()
		if d.observed < 0 {
			d.observed = d.count()
		}
		d.mu.Unlock()
	}
	return runIndex, runLog
}

func (d *disableObservingLimits) observedAt() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.observed
}

// TestRunTenantLoop_DisablingLogMidRunStopsLogMerge verifies that turning off
// log compaction while the loop runs stops further log-merge dispatches on the
// next iteration while index-merge continues, because runTenantLoop re-reads
// CompactionPhases every cycle.
func TestRunTenantLoop_DisablingLogMidRunStopsLogMerge(t *testing.T) {
	window := imWindow()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bucket := logMergeBucket(ctx, t, window, "acme", []string{"a", "b"})
	replacer := &fakeReplacer{swapped: true}
	limits := newFakeLimits("acme")
	limits.setLog("acme", true)
	runner := &fakeRunner{}
	c := newTestCoordinator(t, bucket, runner, replacer, fixedClock(window.Add(time.Hour)), limits)

	var mu sync.Mutex
	var phases []string
	sawLog := make(chan struct{})
	var closeOnce sync.Once
	runner.respond = func(_ context.Context, opts workflow.Options, _ *physical.Plan) ([]v2.ResultArtifact, error) {
		mu.Lock()
		phases = append(phases, opts.Actor[1])
		mu.Unlock()
		if opts.Actor[1] == "log-merge" {
			closeOnce.Do(func() { close(sawLog) })
		}
		return []v2.ResultArtifact{{Path: "indexes/aa/bb"}}, nil
	}

	observingLimits := newDisableObservingLimits(limits, func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(phases)
	})
	c.limits = observingLimits

	done := make(chan struct{})
	go func() { c.runTenantLoop(ctx, "acme"); close(done) }()

	// Wait for at least one log-merge, then disable log compaction.
	select {
	case <-sawLog:
	case <-time.After(2 * time.Second):
		t.Fatal("expected at least one log-merge dispatch before disabling")
	}
	limits.setLog("acme", false)

	// Wait for runTenantLoop to observe the disable and keep dispatching
	// index-merge afterwards, proving the loop doesn't just stall.
	require.Eventually(t, func() bool {
		boundary := observingLimits.observedAt()
		if boundary < 0 {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		return len(phases)-boundary >= 3
	}, 2*time.Second, 5*time.Millisecond, "expected index-merge dispatches to continue after disabling")
	cancel()
	<-done

	boundary := observingLimits.observedAt()
	require.GreaterOrEqual(t, boundary, 0, "expected runTenantLoop to observe log compaction disabled")

	mu.Lock()
	defer mu.Unlock()
	tail := phases[boundary:]
	require.NotEmpty(t, tail, "expected index-merge dispatches to continue after disabling log compaction")
	for _, p := range tail {
		require.Equal(t, "index-merge", p, "no log-merge dispatch after runTenantLoop observed log compaction disabled")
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

func TestReadIndexRuns(t *testing.T) {
	ctx := context.Background()
	window := imWindow()

	t.Run("returns the reads in run order and leaves out and counts corrupt runs when there are more runs than concurrent reads", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		schemas := []string{"label:service_name", "label:namespace"}
		entries := make([]indexpointers.IndexPointer, 3*indexReadConcurrency)
		var wantPaths []string
		for i := range entries {
			entries[i].Path = fmt.Sprintf("indexes/idx-%03d", i)
			if i%3 == 2 {
				buildMixedLayoutIndex(ctx, t, bucket, "acme", entries[i].Path)
				continue
			}
			wantPaths = append(wantPaths, entries[i].Path)
			buildIndex(ctx, t, bucket, testIndexObject{tenant: "acme", path: entries[i].Path, sectionSize: 1 << 21, shardBuckets: streams.DefaultShardBuckets,
				stats:    []stats.Stat{{ObjectPath: "logs/a", SortSchema: schemas[i%3]}},
				postings: []postings.Row{{Kind: postings.KindLabel, ObjectPath: "logs/a", ColumnName: "service_name", LabelValue: "api"}}})
		}
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		reads, err := c.readIndexRuns(ctx, "acme", window, groupIndexRuns(entries))
		require.NoError(t, err)
		require.Len(t, reads, len(wantPaths))
		for i, read := range reads {
			require.Equal(t, wantPaths[i], read.run.planningUnit())
			require.True(t, read.hasLayout, "run %s", wantPaths[i])
			require.Len(t, read.sections, 1, "run %s", wantPaths[i])
		}
		require.Equal(t, float64(len(entries)-len(wantPaths)), testutil.ToFloat64(c.metrics.corruptIndexesTotal.WithLabelValues("acme", phaseLabelIndexMerge)))
	})

	t.Run("reads exactly indexReadConcurrency runs at once when there are more runs", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		entries := make([]indexpointers.IndexPointer, 3*indexReadConcurrency)
		for i := range entries {
			entries[i].Path = fmt.Sprintf("indexes/idx-%03d", i)
			buildOverlappingPostingsIndex(ctx, t, inner, "acme", entries[i].Path)
		}

		// Each run holds one object, so the objects with a read in flight are
		// the runs in flight. One object can have several reads in flight, so
		// the test counts objects and not reads. It holds each read until the
		// limit is reached, so a limit that is too low shows as a lower peak.
		var (
			activeMu  sync.Mutex
			active    = make(map[string]int)
			peak      int
			closeOnce sync.Once
		)
		limitReached := make(chan struct{})
		bucket := indexReadBucket{
			Bucket: inner,
			onRead: func(ctx context.Context, name string) error {
				activeMu.Lock()
				active[name]++
				peak = max(peak, len(active))
				reached := len(active) >= indexReadConcurrency
				activeMu.Unlock()
				if reached {
					closeOnce.Do(func() { close(limitReached) })
				}
				select {
				case <-limitReached:
				case <-time.After(5 * time.Second):
				case <-ctx.Done():
				}
				return nil
			},
			done: func(name string) {
				activeMu.Lock()
				defer activeMu.Unlock()
				if active[name]--; active[name] == 0 {
					delete(active, name)
				}
			},
		}
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		reads, err := c.readIndexRuns(ctx, "acme", window, groupIndexRuns(entries))
		require.NoError(t, err)
		require.Len(t, reads, len(entries))
		activeMu.Lock()
		defer activeMu.Unlock()
		require.Equal(t, indexReadConcurrency, peak)
	})

	t.Run("returns an error and no reads when a run cannot be read", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildOverlappingPostingsIndex(ctx, t, bucket, "acme", "indexes/good")
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		reads, err := c.readIndexRuns(ctx, "acme", window, groupIndexRuns([]indexpointers.IndexPointer{{Path: "indexes/good"}, {Path: "indexes/missing"}}))
		require.Error(t, err)
		require.NotErrorIs(t, err, errCorruptIndex)
		require.Nil(t, reads)
	})
}

func TestCoordinator_SkipsCorruptIndexes(t *testing.T) {
	ctx := context.Background()
	window := imWindow()

	t.Run("IndexMerge skips a corrupt index without an error and counts it", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildMixedLayoutIndex(ctx, t, bucket, "acme", "indexes/corrupt")
		runner := &fakeRunner{}
		c := newTestCoordinator(t, bucket, runner, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		_, err := c.compactTenantIndexes(ctx, "acme", window, []indexpointers.IndexPointer{{Path: "indexes/corrupt"}})
		require.NoError(t, err)
		require.Empty(t, runner.snapshot())
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.corruptIndexesTotal.WithLabelValues("acme", phaseLabelIndexMerge)))
	})

	t.Run("IndexMerge skips an index with an invalid layout and still groups the other indexes", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildIndex(ctx, t, bucket, testIndexObject{tenant: "acme", path: "indexes/healthy", sectionSize: 1 << 21, shardBuckets: streams.DefaultShardBuckets,
			stats:    []stats.Stat{{ObjectPath: "logs/a", SortSchema: "label:service_name"}},
			postings: []postings.Row{{Kind: postings.KindLabel, ObjectPath: "logs/a", ColumnName: "service_name", LabelValue: "api"}}})
		// The zero layout records a shard count but no stream order, which
		// readers reject.
		builder := dataobj.NewBuilder(nil)
		statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 10000), streams.Layout{})
		statsBuilder.SetTenant("acme")
		statsBuilder.Append(stats.Stat{ObjectPath: "logs/b"})
		require.NoError(t, builder.Append(statsBuilder))
		invalid, closer, err := builder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		uploadObject(ctx, t, bucket, "indexes/invalid", invalid)

		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))
		_, err = c.compactTenantIndexes(ctx, "acme", window, []indexpointers.IndexPointer{{Path: "indexes/healthy"}, {Path: "indexes/invalid"}})
		require.NoError(t, err)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.corruptIndexesTotal.WithLabelValues("acme", phaseLabelIndexMerge)))
	})

	t.Run("LogMerge skips a corrupt index, counts it, and reports no planning error", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildMixedLayoutIndex(ctx, t, bucket, "acme", "indexes/corrupt")
		writeToCReferencing(ctx, t, bucket, "acme", window, "indexes/corrupt")
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		plans, singleObjectRuns, anyError := c.planLogCompactions(ctx, "acme")
		require.False(t, anyError)
		require.Empty(t, plans)
		require.Zero(t, singleObjectRuns)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.corruptIndexesTotal.WithLabelValues("acme", phaseLabelLogMerge)))
	})

	t.Run("LogMerge skips an index run with an index object without a layout, counts the run once, and reports no planning error", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildIndexWithStats(ctx, t, bucket, "acme", "indexes/run/a", []stats.Stat{{
			ObjectPath: "logs/log-0", SortSchema: "label:service_name", Labels: map[string]string{"service_name": "auth"},
			MinTimestamp: 10, MaxTimestamp: 20, UncompressedSize: 100,
		}})
		buildIndexWithPostings(ctx, t, bucket, "acme", "indexes/run/b", 1<<20, []postings.Row{{Kind: postings.KindLabel, ObjectPath: "logs/log-0", ColumnName: "app", LabelValue: "api"}})
		writeToCWithPointers(ctx, t, bucket, "acme", window,
			indexpointers.IndexPointer{Path: "indexes/run/a", StartTs: window.Add(time.Hour), EndTs: window.Add(2 * time.Hour), RunID: 1},
			indexpointers.IndexPointer{Path: "indexes/run/b", StartTs: window.Add(time.Hour), EndTs: window.Add(2 * time.Hour), RunID: 1},
		)
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		plans, singleObjectRuns, anyError := c.planLogCompactions(ctx, "acme")
		require.False(t, anyError)
		require.Empty(t, plans)
		require.Zero(t, singleObjectRuns)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.corruptIndexesTotal.WithLabelValues("acme", phaseLabelLogMerge)))
	})

	indexAtPosting := func(logPath, value string) postings.Row {
		return postings.Row{
			Kind: postings.KindLabel, ObjectPath: logPath, ColumnName: "common", LabelValue: value,
			MinTimestamp: 10, MaxTimestamp: 20, ShardBuckets: int64(streams.DefaultShardLayout().Buckets()),
			MaxShardBucket: streams.DefaultShardLayout().Buckets() - 1,
		}
	}
	// indexAt writes an index object at path with the postings and stats rows
	// of one log object, and returns its ToC entry.
	indexAt := func(t *testing.T, bucket objstore.Bucket, path string, runID indexpointers.RunID, runLength int32) indexpointers.IndexPointer {
		t.Helper()
		logPath := "logs/" + path
		buildIndex(ctx, t, bucket, testIndexObject{tenant: "acme", path: path, sectionSize: 1 << 21, shardBuckets: streams.DefaultShardBuckets,
			stats: []stats.Stat{{
				ObjectPath: logPath, SortSchema: "label:service_name", Labels: map[string]string{"service_name": "auth"},
				MinTimestamp: 10, MaxTimestamp: 20, RowCount: 1, UncompressedSize: 100,
			}},
			postings: []postings.Row{
				indexAtPosting(logPath, "a"),
				indexAtPosting(logPath, "z"),
			},
		})
		return indexpointers.IndexPointer{Path: path, StartTs: window.Add(time.Hour), EndTs: window.Add(2 * time.Hour), RunID: runID, RunLength: runLength}
	}
	// shortRun returns the ToC entries of two index objects of a run that
	// records three index objects.
	shortRun := func(t *testing.T, bucket objstore.Bucket) []indexpointers.IndexPointer {
		t.Helper()
		return []indexpointers.IndexPointer{
			indexAt(t, bucket, "indexes/run/a", 1, 3),
			indexAt(t, bucket, "indexes/run/b", 1, 3),
		}
	}

	t.Run("IndexMerge skips an index run that the ToC lists only in part, counts it, and still merges the other indexes", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		pointers := append(shortRun(t, bucket),
			indexAt(t, bucket, "indexes/single-a", 0, 0),
			indexAt(t, bucket, "indexes/single-b", 0, 0),
		)
		runner := &fakeRunner{}
		c := newTestCoordinator(t, bucket, runner, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		_, err := c.compactTenantIndexes(ctx, "acme", window, pointers)
		require.NoError(t, err)
		calls := runner.snapshot()
		require.NotEmpty(t, calls)
		for _, call := range calls {
			require.NotContains(t, planObjectPaths(t, call.plan), "indexes/run/a")
			require.NotContains(t, planObjectPaths(t, call.plan), "indexes/run/b")
		}
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.corruptIndexesTotal.WithLabelValues("acme", phaseLabelIndexMerge)))
	})

	t.Run("LogMerge skips an index run that the ToC lists only in part, counts it, and reports no planning error", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeToCWithPointers(ctx, t, bucket, "acme", window, shortRun(t, bucket)...)
		c := newTestCoordinator(t, bucket, &fakeRunner{}, &fakeReplacer{swapped: true}, fixedClock(window.Add(time.Hour)), newFakeLimits("acme"))

		plans, _, anyError := c.planLogCompactions(ctx, "acme")
		require.False(t, anyError)
		require.Empty(t, plans)
		require.Equal(t, 1.0, testutil.ToFloat64(c.metrics.corruptIndexesTotal.WithLabelValues("acme", phaseLabelLogMerge)))
	})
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
