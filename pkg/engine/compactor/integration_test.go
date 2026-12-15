package compactor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	"github.com/grafana/loki/v3/pkg/dataobj/deletion"
	"github.com/grafana/loki/v3/pkg/dataobj/fixtures"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/sections"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/engine/compactor/internal/compactortest"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/engine/internal/scheduler"
	"github.com/grafana/loki/v3/pkg/engine/internal/scheduler/wire"
	"github.com/grafana/loki/v3/pkg/engine/internal/worker"
	"github.com/grafana/loki/v3/pkg/engine/internal/workflow"
	"github.com/grafana/loki/v3/pkg/scratch"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// compactionScenario owns the durable inputs and scheduler/worker used by one
// test. Steps read the current ToC, so consecutive runs use persisted state.
type compactionScenario struct {
	ctx         context.Context
	t           *testing.T
	stored      *compactortest.Scenario
	coordinator *coordinator
}

type scenarioInput struct {
	window        time.Time
	logs          []compactortest.Source
	logsobjConfig *logsobj.BuilderBaseConfig
}

// newCompactionScenario wraps compactortest.New without needing to export the coordinator.
func newCompactionScenario(ctx context.Context, t *testing.T, input scenarioInput) *compactionScenario {
	t.Helper()
	seeded := compactortest.New(ctx, t, input.window, input.logs)

	s := &compactionScenario{
		ctx:         ctx,
		t:           t,
		stored:      seeded,
		coordinator: newIntegrationCoordinator(ctx, t, seeded.Bucket, input.window.Add(time.Hour), input.logsobjConfig),
	}
	s.coordinator.limits = integrationLimits{}
	return s
}

func TestCoordinator_LogCompactionSortSchemaGroups(t *testing.T) {
	appSchema := []string{"label:app"}
	clusterSchema := []string{"label:cluster"}
	appLayout := streams.NewLayout(streams.DefaultShardLayout(), appSchema)
	clusterLayout := streams.NewLayout(streams.DefaultShardLayout(), clusterSchema)
	defaultShardCount := int64(streams.DefaultShardLayout().Buckets())
	appLayout8 := streams.NewLayout(streams.MustShardLayoutFromBuckets(8), appSchema)
	appLayout256 := streams.NewLayout(streams.MustShardLayoutFromBuckets(256), appSchema)

	tests := []struct {
		name            string
		indexGroups     []sortSchemaIndexGroup
		expectedIndexes int
		expectedLayouts []streams.Layout
	}{
		{
			name: "an index compacts to one index in its sort schema",
			indexGroups: []sortSchemaIndexGroup{{
				schema: appSchema, shardCount: defaultShardCount, layouts: []streams.Layout{appLayout, appLayout},
			}},
			expectedIndexes: 1,
			expectedLayouts: []streams.Layout{appLayout},
		},
		{
			name: "indexes with different sort schemas compact separately and never merge",
			indexGroups: []sortSchemaIndexGroup{
				{schema: appSchema, shardCount: defaultShardCount, layouts: []streams.Layout{appLayout, appLayout}},
				{schema: clusterSchema, shardCount: defaultShardCount, layouts: []streams.Layout{clusterLayout, clusterLayout}},
			},
			expectedIndexes: 2,
			expectedLayouts: []streams.Layout{appLayout, clusterLayout},
		},
		{
			name: "indexes with different shard layouts compact separately and never merge",
			indexGroups: []sortSchemaIndexGroup{
				{schema: appSchema, shardCount: int64(appLayout8.ShardLayout().Buckets()), layouts: []streams.Layout{appLayout8, appLayout8}},
				{schema: appSchema, shardCount: defaultShardCount, layouts: []streams.Layout{appLayout, appLayout}},
				{schema: appSchema, shardCount: int64(appLayout256.ShardLayout().Buckets()), layouts: []streams.Layout{appLayout256, appLayout256}},
			},
			expectedIndexes: 3,
			expectedLayouts: []streams.Layout{appLayout8, appLayout, appLayout256},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testLogCompactionSortSchemaGroup(t, test.indexGroups, test.expectedIndexes, test.expectedLayouts)
		})
	}
}

// sortSchemaIndexGroup is one index over log objects of one sort schema and
// shard layout.
type sortSchemaIndexGroup struct {
	schema     []string
	shardCount int64
	layouts    []streams.Layout
}

// testLogCompactionSortSchemaGroup seeds one index per group, compacts until
// idle, and checks that the window ends with expectedIndexes indexes of
// expectedLayouts.
func testLogCompactionSortSchemaGroup(t *testing.T, indexGroups []sortSchemaIndexGroup, expectedIndexes int, expectedLayouts []streams.Layout) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const tenant = "acme"
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	base := window.Add(time.Hour)

	bucket := compactortest.NewBucket()
	var sourceLines []string
	var tocIndexes []testIndex
	for i, group := range indexGroups {
		groupSources := make([]string, len(group.layouts))
		for j, layout := range group.layouts {
			sourcePath := fmt.Sprintf("objects/group-%d-source-%d", i, j)
			groupSources[j] = sourcePath
			first, second := sourcePath+"/first", sourcePath+"/second"
			sourceLines = append(sourceLines, first, second)

			entries := fixtures.NewLogsFixtureBuilder(t, fixtures.WithLayout(layout))
			entries.ForStream(`{app="api",cluster="prod"}`).
				Entry(int(base.Add(time.Second).Unix()), "{}", second).
				Entry(int(base.Unix()), "{}", first)

			source := newScenarioLogSource(t, sourcePath, tenant, entries, layout)
			reader, err := source.Object.Reader(ctx)
			require.NoError(t, err)
			require.NoError(t, errors.Join(bucket.Upload(ctx, source.Path, reader), reader.Close()))
		}
		indexPath := fmt.Sprintf("indexes/%02d/log-sources", i)
		tocIndexes = append(tocIndexes, seedLogCompactionIndex(ctx, t, bucket, indexPath, tenant, groupSources, group.schema, group.shardCount, base))
	}
	writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{tenant: tocIndexes})
	c := newIntegrationCoordinator(ctx, t, bucket, base, nil)
	c.limits = integrationLimits{}

	before := mustLoadTenantIndexes(ctx, t, bucket, window)[tenant]
	require.Len(t, before, len(indexGroups))

	stored := &compactortest.Scenario{Bucket: bucket, Window: window}
	scenario := &compactionScenario{ctx: ctx, t: t, stored: stored, coordinator: c}
	scenario.compactPairsUntilIdle(tenant)

	after := mustLoadTenantIndexes(ctx, t, bucket, window)[tenant]
	require.Len(t, after, expectedIndexes)
	for _, entry := range after {
		require.NotContains(t, pathsOf(before), entry.Path, "compaction must replace every source index")
	}
	contents := stored.ReadReachableContents(ctx, t, tenant)
	requireLogContents(t, contents, sourceLines, expectedLayouts...)
	var indexLayouts []streams.Layout
	for _, entry := range after {
		require.True(t, entry.StartTs.Equal(base))
		require.True(t, entry.EndTs.Equal(base.Add(time.Second)))
		exists, err := bucket.Exists(ctx, entry.Path)
		require.NoError(t, err)
		require.True(t, exists, "replacement index %q must exist", entry.Path)

		indexLayout, ok, err := indexLayoutAt(ctx, bucket, tenant, entry.Path)
		require.NoError(t, err)
		require.True(t, ok, "replacement index %q must record a layout", entry.Path)
		indexLayouts = append(indexLayouts, indexLayout)
		requireToCShardBuckets(ctx, t, bucket, tenant, window, entry.Path)
	}
	require.ElementsMatch(t, expectedLayouts, indexLayouts)
}

// seedLogCompactionRunIndex writes one index object of a run over the log
// objects at sourcePaths. It holds the column=value postings of every source,
// and the stats rows of statSources only, so the run spreads both its postings
// and its stats across its index objects. Every index object records the
// layout in a stats section.
func seedLogCompactionRunIndex(ctx context.Context, t *testing.T, bucket objstore.Bucket, path, tenant, column, value string, sourcePaths, statSources, sortSchema []string, ts time.Time) {
	t.Helper()
	streamLabels := labels.FromStrings("app", "api", "cluster", "prod")
	shardLayout := streams.DefaultShardLayout()
	postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
	postingsBuilder.SetTenant(tenant)
	statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), streams.NewLayout(shardLayout, sortSchema))
	statsBuilder.SetTenant(tenant)
	schemaLabels := make(map[string]string, len(sortSchema))
	for _, key := range sortSchema {
		_, name, _ := strings.Cut(key, ":")
		schemaLabels[name] = streamLabels.Get(name)
	}
	for _, sourcePath := range sourcePaths {
		postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
			ObjectPath: sourcePath, ShardBuckets: int64(shardLayout.Buckets()), SectionIndex: 0,
			ColumnName: column, LabelValue: value, StreamID: 0,
			Time: postings.At(ts), UncompressedSize: 100,
		})
	}
	for _, sourcePath := range statSources {
		obj, err := dataobj.FromBucket(ctx, bucket, sourcePath, 0, rangeio.DefaultRangesReader())
		require.NoError(t, err)
		var uncompressedSize int64
		for _, record := range fixtures.ReadTenantLogs(t, obj, tenant) {
			uncompressedSize += record.UncompressedSize()
		}
		statsBuilder.Append(stats.Stat{
			ObjectPath: sourcePath, SectionIndex: 0, SortSchema: strings.Join(sortSchema, ","),
			Labels: schemaLabels, MinTimestamp: ts.UnixNano(), MaxTimestamp: ts.Add(time.Second).UnixNano(),
			RowCount: 2, UncompressedSize: uncompressedSize, ShardBucket: shardLayout.BucketFromLabels(streamLabels),
		})
	}
	storeIntegrationObject(ctx, t, bucket, path, postingsBuilder, statsBuilder)
}

func TestCoordinator_LogCompactionRuns(t *testing.T) {
	t.Run("compacts the log objects of an index run until idle, keeps every log line and replaces the whole run", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		const tenant = "acme"
		window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
		base := window.Add(time.Hour)
		schema := []string{"label:app"}
		layout := streams.NewLayout(streams.DefaultShardLayout(), schema)

		bucket := objstore.NewInMemBucket()
		var sources, sourceLines []string
		for i := range 2 {
			sourcePath := fmt.Sprintf("objects/source-%d", i)
			sources = append(sources, sourcePath)
			first, second := sourcePath+"/first", sourcePath+"/second"
			sourceLines = append(sourceLines, first, second)

			entries := fixtures.NewLogsFixtureBuilder(t, fixtures.WithLayout(layout))
			entries.ForStream(`{app="api",cluster="prod"}`).
				Entry(int(base.Add(time.Second).Unix()), "{}", second).
				Entry(int(base.Unix()), "{}", first)
			source := newScenarioLogSource(t, sourcePath, tenant, entries, layout)
			reader, err := source.Object.Reader(ctx)
			require.NoError(t, err)
			require.NoError(t, errors.Join(bucket.Upload(ctx, source.Path, reader), reader.Close()))
		}
		seedLogCompactionRunIndex(ctx, t, bucket, "indexes/run/app", tenant, "app", "api", sources, sources[:1], schema, base)
		seedLogCompactionRunIndex(ctx, t, bucket, "indexes/run/cluster", tenant, "cluster", "prod", sources, sources[1:], schema, base)
		writeToCWithPointers(ctx, t, bucket, tenant, window,
			indexpointers.IndexPointer{Path: "indexes/run/app", StartTs: base, EndTs: base.Add(time.Second), RunID: 1, PostingKeys: singleKeyRange(t, "app", "api")},
			indexpointers.IndexPointer{Path: "indexes/run/cluster", StartTs: base, EndTs: base.Add(time.Second), RunID: 1, PostingKeys: singleKeyRange(t, "cluster", "prod")},
		)

		c := newIntegrationCoordinator(ctx, t, bucket, base, nil)
		c.limits = integrationLimits{}
		stored := &compactortest.Scenario{Bucket: bucket, Window: window}
		scenario := &compactionScenario{ctx: ctx, t: t, stored: stored, coordinator: c}
		scenario.compactPairsUntilIdle(tenant)

		after := mustLoadTenantIndexes(ctx, t, bucket, window)[tenant]
		require.Len(t, after, 1)
		require.NotContains(t, []string{"indexes/run/app", "indexes/run/cluster"}, after[0].Path)
		requireLogContents(t, stored.ReadReachableContents(ctx, t, tenant), sourceLines, layout)
	})

	t.Run("splits an index run that the ToC lists out of key order into pairs, and keeps every log line", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		const tenant = "acme"
		window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
		base := window.Add(time.Hour)
		schema := []string{"label:app"}
		layout := streams.NewLayout(streams.DefaultShardLayout(), schema)

		bucket := objstore.NewInMemBucket()
		var sources, sourceLines []string
		for i := range 3 {
			sourcePath := fmt.Sprintf("objects/source-%d", i)
			sources = append(sources, sourcePath)
			first, second := sourcePath+"/first", sourcePath+"/second"
			sourceLines = append(sourceLines, first, second)

			entries := fixtures.NewLogsFixtureBuilder(t, fixtures.WithLayout(layout))
			entries.ForStream(`{app="api",cluster="prod"}`).
				Entry(int(base.Add(time.Second).Unix()), "{}", second).
				Entry(int(base.Unix()), "{}", first)
			source := newScenarioLogSource(t, sourcePath, tenant, entries, layout)
			reader, err := source.Object.Reader(ctx)
			require.NoError(t, err)
			require.NoError(t, errors.Join(bucket.Upload(ctx, source.Path, reader), reader.Close()))
		}
		seedLogCompactionRunIndex(ctx, t, bucket, "indexes/run/app", tenant, "app", "api", sources, sources[:1], schema, base)
		seedLogCompactionRunIndex(ctx, t, bucket, "indexes/run/cluster", tenant, "cluster", "prod", sources, sources[1:], schema, base)
		writeToCWithPointers(ctx, t, bucket, tenant, window,
			indexpointers.IndexPointer{Path: "indexes/run/cluster", StartTs: base, EndTs: base.Add(time.Second), RunID: 1, PostingKeys: singleKeyRange(t, "cluster", "prod")},
			indexpointers.IndexPointer{Path: "indexes/run/app", StartTs: base, EndTs: base.Add(time.Second), RunID: 1, PostingKeys: singleKeyRange(t, "app", "api")},
		)

		c := newIntegrationCoordinator(ctx, t, bucket, base, nil)
		c.limits = integrationLimits{}
		stored := &compactortest.Scenario{Bucket: bucket, Window: window}
		scenario := &compactionScenario{ctx: ctx, t: t, stored: stored, coordinator: c}
		scenario.compactPairsUntilIdle(tenant)
		require.NotZero(t, testutil.ToFloat64(c.metrics.pairJobsTotal.WithLabelValues(tenant, pairJobKindSplit, pairJobOutcomeCommitted)))
		requireLogContents(t, stored.ReadReachableContents(ctx, t, tenant), sourceLines, layout)
	})
}

// singleKeyRange returns the posting key range of the one label key
// column=value.
func singleKeyRange(t *testing.T, column, value string) postings.KeyRange {
	t.Helper()
	key := postings.Key{Kind: postings.KindLabel, ColumnName: column, LabelValue: value}
	keys, err := postings.NewKeyRange(key, key)
	require.NoError(t, err)
	return keys
}

func seedLogCompactionIndex(ctx context.Context, t *testing.T, bucket objstore.Bucket, path, tenant string, sourcePaths, sortSchema []string, shardCount int64, ts time.Time) testIndex {
	t.Helper()
	streamLabels := labels.FromStrings("app", "api", "cluster", "prod")
	postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
	postingsBuilder.SetTenant(tenant)
	shardLayout, err := streams.ShardLayoutFromBuckets(uint32(shardCount))
	require.NoError(t, err)
	statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), streams.NewLayout(shardLayout, sortSchema))
	statsBuilder.SetTenant(tenant)
	schemaLabels := make(map[string]string, len(sortSchema))
	for _, key := range sortSchema {
		_, name, _ := strings.Cut(key, ":")
		schemaLabels[name] = streamLabels.Get(name)
	}
	for _, sourcePath := range sourcePaths {
		// LogMerge checks its input bytes against the stats, so they must hold
		// the real size of the source records.
		obj, err := dataobj.FromBucket(ctx, bucket, sourcePath, 0, rangeio.DefaultRangesReader())
		require.NoError(t, err)
		var uncompressedSize int64
		for _, record := range fixtures.ReadTenantLogs(t, obj, tenant) {
			uncompressedSize += record.UncompressedSize()
		}
		statsBuilder.Append(stats.Stat{
			ObjectPath: sourcePath, SectionIndex: 0, SortSchema: strings.Join(sortSchema, ","),
			Labels: schemaLabels, MinTimestamp: ts.UnixNano(), MaxTimestamp: ts.Add(time.Second).UnixNano(),
			RowCount: 2, UncompressedSize: uncompressedSize, ShardBucket: shardLayout.BucketFromLabels(streamLabels),
		})
		postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
			ObjectPath: sourcePath, ShardBuckets: shardCount, SectionIndex: 0,
			ColumnName: "app", LabelValue: "api", StreamID: 0,
			Time: postings.At(ts), UncompressedSize: 100,
		})
	}
	storeIntegrationObject(ctx, t, bucket, path, postingsBuilder, statsBuilder)
	return testIndex{path: path, start: ts, end: ts.Add(time.Second)}
}

func TestE2ECompactionConvergence(t *testing.T) {
	fiveSourceLayouts := func(shardLayout streams.ShardLayout) []streams.Layout {
		layout := streams.NewLayout(shardLayout, []string{"label:app"})
		return []streams.Layout{layout, layout, layout, layout, layout}
	}
	// Five level 1 pairs give two merges. The two level 2 outputs then merge
	// into level 3, and the lone level 1 pair stays as it is.
	levelTasks := map[string]int{"log-merge": 3}
	// The planner merges five pairs in four merges. Each merge runs as
	// several LogMerge tasks, so each also runs one IndexMerge.
	splitTasks := map[string]int{"log-merge": 12, "index-merge": 4}

	t.Run("equal sort layouts converge to one sorted run", func(t *testing.T) {
		runConvergenceTest(t, convergenceCase{layouts: fiveSourceLayouts(streams.DefaultShardLayout())})
	})

	t.Run("runs spread across size levels converge with fewer than k runs in every level", func(t *testing.T) {
		// A fresh source run holds about 80KB. A 100KB base with a ratio of
		// 2 puts fresh runs in level 1, a merge of two in level 2, and a
		// merge of two level 2 runs in level 3.
		runConvergenceTest(t, convergenceCase{
			layouts:     fiveSourceLayouts(streams.DefaultShardLayout()),
			levelBase:   100_000,
			levelRatio:  2,
			wantRunsEnd: 2,
			wantTasks:   levelTasks,
		})
	})

	t.Run("a merge above the maximum task size splits into key range tasks that keep every record once", func(t *testing.T) {
		// A 100KB maximum splits the merges into many tasks. Their disjoint
		// outputs still converge to one sorted run.
		runConvergenceTest(t, convergenceCase{
			layouts:     fiveSourceLayouts(streams.DefaultShardLayout()),
			maxTaskSize: 100_000,
			wantTasks:   splitTasks,
		})
	})

	for _, buckets := range []uint32{8, 256} {
		shardLayout := streams.MustShardLayoutFromBuckets(buckets)

		t.Run(fmt.Sprintf("equal sort layouts with %d shard buckets converge to one sorted run", buckets), func(t *testing.T) {
			runConvergenceTest(t, convergenceCase{layouts: fiveSourceLayouts(shardLayout)})
		})

		t.Run(fmt.Sprintf("runs spread across size levels converge with %d shard buckets", buckets), func(t *testing.T) {
			runConvergenceTest(t, convergenceCase{
				layouts:     fiveSourceLayouts(shardLayout),
				levelBase:   100_000,
				levelRatio:  2,
				wantRunsEnd: 2,
				wantTasks:   levelTasks,
			})
		})

		t.Run(fmt.Sprintf("a merge above the maximum task size splits into key range tasks that keep every record once with %d shard buckets", buckets), func(t *testing.T) {
			runConvergenceTest(t, convergenceCase{
				layouts:     fiveSourceLayouts(shardLayout),
				maxTaskSize: 100_000,
				wantTasks:   splitTasks,
			})
		})
	}
}

// convergenceCase configures runConvergenceTest.
type convergenceCase struct {
	layouts []streams.Layout

	// levelBase and levelRatio replace the default size levels when
	// levelBase is non-zero. With the defaults, every fixture run is in level
	// 0, so compaction ends with one sorted run.
	levelBase, levelRatio uint64

	// wantRunsEnd is the number of runs left when compaction stops, for a
	// case with custom size levels.
	wantRunsEnd int

	// wantTasks, when set, is the number of log tasks run for each actor.
	wantTasks map[string]int

	// maxTaskSize is the maximum input size of one LogMerge task. 0 disables
	// the split.
	maxTaskSize uint64
}

// runConvergenceTest creates one overlapping object for every layout and
// compacts until a cycle does no work. Every source record must stay
// reachable.
func runConvergenceTest(t *testing.T, test convergenceCase) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const tenant = "acme"

	const streamCount = 26
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	base := window.Add(time.Hour)
	// Small outputs and moderately sized lines exercise rollover across objects.
	outputConfig := logsobj.BuilderBaseConfig{
		TargetPageSize: 2048, TargetSectionSize: 8 * 1024,
		TargetObjectSize:          16 * 1024,
		EstimatedCompressionRatio: 1,
	}
	input := scenarioInput{window: window, logsobjConfig: &outputConfig}
	payload := strings.Repeat("A", 1024)
	for file, layout := range test.layouts {
		entries := fixtures.NewLogsFixtureBuilder(t, fixtures.WithLayout(layout))
		for app := 'a'; app <= 'z'; app++ {
			stream := entries.ForStream(fmt.Sprintf(`{app=%q}`, string(app)))
			for record := range 3 {
				stream.Entry(int(base.Unix())+record, "{}", fmt.Sprintf("file-%d/app-%c/record-%d:%s", file, app, record, payload))
			}
		}

		input.logs = append(input.logs, newScenarioLogSource(t, fmt.Sprintf("objects/source-%d", file), tenant, entries, layout))
	}

	scenario := newCompactionScenario(ctx, t, input)
	if test.levelBase != 0 {
		strategy, err := v2.NewSizeLeveledStrategy(test.levelBase, test.levelRatio, scenario.coordinator.cfg.MaxRunsPerTask)
		require.NoError(t, err)
		scenario.coordinator.logMergePlanningStrategy = strategy
	}
	scenario.coordinator.cfg.MaxLogTaskSize = flagext.Bytes(test.maxTaskSize)
	actors := recordActors(scenario.coordinator.pairDispatcher)
	indexes := scenario.stored.Indexes(ctx, t, tenant)
	require.Len(t, indexes, len(test.layouts))
	var sourceLines []string
	for fileIdx, source := range input.logs {
		indexPath := compactortest.IndexPath(fileIdx)
		require.True(t, slices.ContainsFunc(indexes, func(index indexpointers.IndexPointer) bool {
			return index.Path == indexPath
		}), "index for source %q must be in the ToC", source.Path)

		// Check the file pointed to by this index is the correct shape according to the index
		read, err := readLogSections(ctx, scenario.stored.Bucket, tenant, runOfPath(indexPath), rangeio.DefaultRangesReader())
		require.NoError(t, err)
		require.NotEmpty(t, read.sections)
		require.Equal(t, source.Path, read.sections[0].Ref.ObjectPath)
		indexedLayout, ok, err := indexLayoutAt(ctx, scenario.stored.Bucket, tenant, indexPath)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, test.layouts[fileIdx], indexedLayout)

		// Check the actual logs section is the correct shape too
		obj, err := dataobj.FromBucket(ctx, scenario.stored.Bucket, source.Path, 0, rangeio.DefaultRangesReader())
		require.NoError(t, err)
		tenantSections, err := sections.ForTenant(obj.Sections(), tenant)
		require.NoError(t, err)
		require.NotEmpty(t, tenantSections.Logs, "source %q must contain tenant logs", source.Path)
		streamsSection, err := streams.Open(ctx, tenantSections.Streams)
		require.NoError(t, err)
		gotLayout, ok, err := streamsSection.Layout()
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, test.layouts[fileIdx].Equal(gotLayout), "source %q must record its stream layout", source.Path)
		for _, record := range fixtures.ReadTenantLogs(t, obj, tenant) {
			sourceLines = append(sourceLines, string(record.Line))
		}
	}
	require.Len(t, sourceLines, len(test.layouts)*streamCount*3, "seeded source objects must contain all records")

	scenario.compactPairsUntilIdle(tenant)
	if test.wantTasks != nil {
		tasks := make(map[string]int)
		for _, actor := range actors() {
			tasks[actor]++
		}
		require.Equal(t, test.wantTasks, tasks)
	}

	finalContents := scenario.stored.ReadReachableContents(ctx, t, tenant)
	requireLogContents(t, finalContents, sourceLines, test.layouts[0])
	finalIndexes := scenario.stored.Indexes(ctx, t, tenant)
	if test.levelBase == 0 {
		requireSingleSortedRun(t, scenario, finalIndexes, tenant, test.layouts[0], len(sourceLines))
		return
	}
	logRuns := scenario.requirePairs(tenant)
	require.Len(t, logRuns, test.wantRunsEnd)
	require.False(t, scenario.coordinator.logMergePlanningStrategy.NeedsCompaction(logRuns), "every size level must hold fewer than k pairs")
}

func newScenarioLogSource(t *testing.T, path, tenant string, entries *fixtures.LogFixtureBuilder, layout streams.Layout) compactortest.Source {
	t.Helper()
	options := logs.BuilderOptions{
		PageSizeHint: 2048, PageMaxRowCount: 10000,
		SortOrder: logs.SortSchemaASC,
	}
	obj, closer := fixtures.DataObject(t,
		fixtures.StreamsSection(t, tenant, entries.Streams(), fixtures.WithStreamsLayout(layout)),
		fixtures.LogsSection(t, tenant, entries.Logs(), fixtures.WithBuilderOptions(&options)),
	)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })
	return compactortest.Source{Path: path, Object: obj}
}

// requireLogContents checks the reachable contents of a compaction.
//
// The contents must hold exactly sourceLines. The index stats must hold exactly
// the sort schemas of wantLayouts. The streams sections must record exactly the
// layouts in wantLayouts.
func requireLogContents(t *testing.T, contents compactortest.Contents, sourceLines []string, wantLayouts ...streams.Layout) {
	t.Helper()
	require.ElementsMatch(t, sourceLines, contents.Lines, "all source records must be reachable exactly once")
	require.Equal(t, int64(len(sourceLines)), contents.StatsRowCount, "index stats must account for every reachable log row")
	require.Equal(t, contents.StatsObjectPaths, contents.PostingsObjectPaths, "stats and postings must reference the same log objects")

	wantSchemas := make(map[string]bool, len(wantLayouts))
	for _, layout := range wantLayouts {
		wantSchemas[strings.Join(layout.SchemaLabels(), ",")] = true
	}
	require.Equal(t, wantSchemas, contents.SortSchemas)
	require.NotEmpty(t, contents.StreamLayouts)
	for _, layout := range contents.StreamLayouts {
		require.True(t, slices.ContainsFunc(wantLayouts, layout.Equal),
			"stream layout %+v must match one of the expected layouts", layout)
	}
	for _, want := range wantLayouts {
		require.True(t, slices.ContainsFunc(contents.StreamLayouts, want.Equal),
			"no streams section records the expected layout %+v", want)
	}
}

func requireSingleSortedRun(t *testing.T, scenario *compactionScenario, indexes []indexpointers.IndexPointer, tenant string, layout streams.Layout, wantRows int) {
	t.Helper()
	require.Len(t, indexes, 1, "all overlapping indexes should consolidate")
	schema := layout.SchemaLabels()

	read, err := readLogSections(t.Context(), scenario.stored.Bucket, tenant, runOfPath(indexes[0].Path), rangeio.DefaultRangesReader())
	require.NoError(t, err)
	sections := read.sections
	indexedLayout, ok, err := indexLayoutAt(t.Context(), scenario.stored.Bucket, tenant, indexes[0].Path)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, layout, indexedLayout)
	require.NotEmpty(t, sections)

	runs := v2.CalculateRuns(sections, compareLogSortPrefix)
	require.Len(t, runs, 1, "reachable log objects must form one globally ordered schema run")

	outputPaths := make(map[string]struct{})
	var orderedKeys []logSortPrefix
	for _, sectionRef := range runs[0].Sections() {
		outputPaths[sectionRef.ObjectPath] = struct{}{}
		obj, err := dataobj.FromBucket(t.Context(), scenario.stored.Bucket, sectionRef.ObjectPath, 0, rangeio.DefaultRangesReader())
		require.NoError(t, err)
		streamKeys := make(map[int64]logSortPrefix)
		for _, stream := range fixtures.ReadTenantStreams(t, obj, tenant) {
			streamKeys[stream.ID] = scenarioStreamSortKey(t, stream, schema)
		}
		require.GreaterOrEqual(t, sectionRef.SectionIndex, int64(0))
		for _, record := range fixtures.ReadTenantLogSection(t, obj, tenant, int(sectionRef.SectionIndex)) {
			require.Contains(t, streamKeys, record.StreamID, "log stream must be present in %q", sectionRef.ObjectPath)
			orderedKeys = append(orderedKeys, streamKeys[record.StreamID])
		}
	}
	require.Greater(t, len(outputPaths), 1, "compaction should produce more than one reachable log file")
	require.Len(t, orderedKeys, wantRows)
	require.True(t, slices.IsSortedFunc(orderedKeys, compareLogSortPrefix),
		"log sort keys must be nondecreasing across object and section boundaries: %v", orderedKeys)
}

func scenarioStreamSortKey(t *testing.T, stream streams.Stream, schema []string) logSortPrefix {
	t.Helper()
	values := make([]string, len(schema))
	for i, label := range schema {
		kind, name, ok := strings.Cut(label, ":")
		require.True(t, ok, "schema key %q must be qualified", label)
		require.Equal(t, "label", kind, "schema key %q must reference a stream label", label)
		require.NotEmpty(t, name, "schema key %q must name a label", label)
		values[i] = stream.Labels.Get(name)
	}
	return newLogSortPrefix(uint32(stream.ShardBucket), values)
}

// newIntegrationCoordinator owns an in-process scheduler and worker sharing the
// supplied bucket. Cleanup hooks stop the worker before the scheduler.
func newIntegrationCoordinator(ctx context.Context, t *testing.T, bucket objstore.Bucket, now time.Time, logsobjConfig *logsobj.BuilderBaseConfig) *coordinator {
	t.Helper()
	return newIntegrationCoordinatorWithIndexConfig(ctx, t, bucket, now, logsobjConfig, nil)
}

// newIntegrationCoordinatorWithIndexConfig is newIntegrationCoordinator with
// the index object config of its workers. A nil config keeps the default.
func newIntegrationCoordinatorWithIndexConfig(ctx context.Context, t *testing.T, bucket objstore.Bucket, now time.Time, logsobjConfig, indexobjConfig *logsobj.BuilderBaseConfig) *coordinator {
	t.Helper()

	schedulerListener := &wire.Local{Address: wire.LocalScheduler}
	workerListener := &wire.Local{Address: wire.LocalWorker}
	dialer := wire.NewLocalDialer(schedulerListener, workerListener)

	sched, err := scheduler.New(scheduler.Config{
		Logger:   log.NewNopLogger(),
		Listener: schedulerListener,
	})
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(ctx, sched.Service()))
	activeServices := []services.Service{sched.Service()}
	t.Cleanup(func() {
		for _, service := range slices.Backward(activeServices) {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = services.StopAndAwaitTerminated(stopCtx, service)
			cancel()
		}
	})

	var compactionCfg Config
	flagext.DefaultValues(&compactionCfg)
	if logsobjConfig != nil {
		compactionCfg.LogsobjBuilder = *logsobjConfig
	}
	if indexobjConfig != nil {
		compactionCfg.IndexobjBuilder = *indexobjConfig
	}
	// The fixtures seed fewer runs than the default K, so they would never
	// fill a size level and trigger a merge.
	compactionCfg.MaxRunsPerTask = 2
	compactionCfg.ToCConsolidateTimeout = 10 * time.Second
	compactionCfg.TaskRetryMinBackoff = time.Millisecond
	compactionCfg.TaskRetryMaxBackoff = time.Millisecond
	require.NoError(t, compactionCfg.Validate())

	w, err := worker.New(worker.Config{
		TenantOverrides:  fakeTenantOverrides{},
		Logger:           log.NewNopLogger(),
		IndexBucket:      bucket,
		DataBucket:       bucket,
		Dialer:           dialer,
		Listener:         workerListener,
		SchedulerAddress: wire.LocalScheduler,
		NumThreads:       2,
		ScratchStore:     scratch.NewMemory(),
		IndexobjCfg:      compactionCfg.IndexobjBuilder,
		LogsobjCfg:       compactionCfg.LogsobjBuilder,
		NewRangeIOConfig: defaultRangeIOConfig,
	})
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(ctx, w.Service()))
	activeServices = append(activeServices, w.Service())

	run := func(runCtx context.Context, opts workflow.Options, plan *physical.Plan) ([]v2.ResultArtifact, error) {
		return runPlan(runCtx, log.NewNopLogger(), sched, opts, plan)
	}
	metrics := newCoordinatorMetrics(prometheus.NewRegistry())
	c := &coordinator{
		cfg:            compactionCfg,
		logger:         log.NewNopLogger(),
		pairLogger:     log.NewNopLogger(),
		indexBucket:    bucket,
		pairDispatcher: newPlanDispatcher(log.NewNopLogger(), run, 0, compactionCfg.TaskMaxRetries, compactionCfg.taskRetryBackoff(), metrics.taskAttemptsTotal),
		publisher: &tocPublisher{
			writer:  metastore.NewTableOfContentsWriter(bucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(nil), indexobj.NewBuilderMetrics(nil)),
			timeout: compactionCfg.ToCConsolidateTimeout,
			dryRun:  compactionCfg.DryRun,
		},
		clock:   func() time.Time { return now },
		metrics: metrics,

		logMergePlanningStrategy: newTestLogMergePlanningStrategy(t, compactionCfg.MaxRunsPerTask),
		newRangeIOConfig:         defaultRangeIOConfig,
	}
	c.sweeps = newSweepScheduler(DeletionSweepConfig{MaxConcurrentSweeps: 1, DryRun: true}, log.NewNopLogger(), bucket, integrationLimits{}, run, metrics.taskAttemptsTotal)
	c.retention = newRetentionScheduler(RetentionConfig{MaxConcurrentTasks: 1, DryRun: true}, log.NewNopLogger(), bucket, bucket, integrationLimits{}, run, metrics.taskAttemptsTotal)
	return c
}

func TestDeletionSweepDispatch(t *testing.T) {
	t.Run("worker runs a dispatched DeletionSweep task and stores the file list of the tenant", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		bucket := objstore.NewInMemBucket()
		c := newIntegrationCoordinator(ctx, t, bucket, time.Now(), nil)

		c.sweeps.sweep(ctx, "acme")

		r, err := deletion.OpenFileList(ctx, bucket, "acme")
		require.NoError(t, err)
		require.NoError(t, r.Close())
		require.Equal(t, "acme", r.Tenant())
	})
}

func TestRetentionDispatch(t *testing.T) {
	t.Run("worker runs a dispatched Retention task and deletes the expired ToCs of the tenant", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		bucket := objstore.NewInMemBucket()
		expired := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		retained := expired.Add(metastore.MetastoreWindowSize)
		for _, window := range []time.Time{expired, retained} {
			require.NoError(t, bucket.Upload(ctx, metastore.TableOfContentsPath("acme", window), bytes.NewReader([]byte("toc"))))
		}
		c := newIntegrationCoordinator(ctx, t, bucket, time.Now(), nil)

		_, err := c.retention.dispatcher.RunCancellable(ctx, "acme", []*physical.Plan{buildRetentionPlan("acme", retained, true)})
		require.NoError(t, err)

		ok, err := bucket.Exists(ctx, metastore.TableOfContentsPath("acme", expired))
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = bucket.Exists(ctx, metastore.TableOfContentsPath("acme", retained))
		require.NoError(t, err)
		require.True(t, ok)
	})

	t.Run("worker runs a dispatched dry-run Retention task and keeps every ToC of the tenant", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		bucket := objstore.NewInMemBucket()
		expired := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		require.NoError(t, bucket.Upload(ctx, metastore.TableOfContentsPath("acme", expired), bytes.NewReader([]byte("toc"))))
		c := newIntegrationCoordinator(ctx, t, bucket, time.Now(), nil)

		cutoff := expired.Add(metastore.MetastoreWindowSize)
		_, err := c.retention.dispatcher.RunCancellable(ctx, "acme", []*physical.Plan{buildRetentionPlan("acme", cutoff, false)})
		require.NoError(t, err)

		ok, err := bucket.Exists(ctx, metastore.TableOfContentsPath("acme", expired))
		require.NoError(t, err)
		require.True(t, ok)
	})
}

func TestRunPlan(t *testing.T) {
	t.Run("runs the same plan twice on the scheduler and worker with the same artifact", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		bucket := objstore.NewInMemBucket()
		window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
		writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{"acme": {
			{path: "indexes/aa/src-0", start: window.Add(time.Hour), end: window.Add(5 * time.Hour)},
			{path: "indexes/bb/src-1", start: window.Add(2 * time.Hour), end: window.Add(6 * time.Hour)},
		}})
		seedSourceIndexObject(ctx, t, bucket, "indexes/aa/src-0", window.Add(time.Hour), "acme")
		seedSourceIndexObject(ctx, t, bucket, "indexes/bb/src-1", window.Add(2*time.Hour), "acme")
		c := newIntegrationCoordinator(ctx, t, bucket, window.Add(time.Hour), nil)
		entries := mustLoadTenantIndexes(ctx, t, bucket, window)["acme"]
		var sections []v2.Section[indexSortKey]
		for _, run := range groupIndexRuns(entries) {
			read, err := readIndexRun(ctx, bucket, "acme", run, rangeio.DefaultRangesReader())
			require.NoError(t, err)
			sections = append(sections, read.sections...)
		}
		specs := v2.Plan(v2.CalculateRuns(sections, compareIndexSortKey), "acme", c.cfg.MaxRunsPerTask)
		require.Len(t, specs, 1)
		plan := buildIndexMergePlan("acme", window, indexMergeTask{spec: specs[0]})
		opts := workflow.Options{Tenant: "acme", Actor: []string{"compaction", "index-merge"}}

		first, err := c.pairDispatcher.runPlan(ctx, opts, plan)
		require.NoError(t, err)
		second, err := c.pairDispatcher.runPlan(ctx, opts, plan)
		require.NoError(t, err)

		require.Equal(t, first, second)
		require.Len(t, second, 1)
		_, err = bucket.Attributes(ctx, second[0].Path)
		require.NoError(t, err)
	})
}

// recordActors wraps dispatcher and returns a function that reports the
// actors of every task it ran so far.
func recordActors(dispatcher *planDispatcher) func() []string {
	var (
		mu     sync.Mutex
		actors []string
	)
	inner := dispatcher.runPlan
	dispatcher.runPlan = func(ctx context.Context, opts workflow.Options, plan *physical.Plan) ([]v2.ResultArtifact, error) {
		mu.Lock()
		actors = append(actors, opts.Actor[len(opts.Actor)-1])
		mu.Unlock()
		return inner(ctx, opts, plan)
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(actors)
	}
}

// integrationLimits enables compaction, the deletion sweep, and the retention
// task for every tenant, with no maximum run size and a retention period of
// one week.
type integrationLimits struct{}

func (integrationLimits) MaxLogsRunSizeUncompressedBytes(string) uint64 {
	return 0
}

func (integrationLimits) CompactionEnabled(string) bool {
	return true
}

func (integrationLimits) DeletionSweepEnabled(string) bool {
	return true
}

func (integrationLimits) DataObjRetentionEnabled(string) bool {
	return true
}

func (integrationLimits) RetentionPeriod(string) time.Duration {
	return 7 * 24 * time.Hour
}

// mustLoadTenantIndexes loads the ToC of every tenant in the window, keyed by tenant.
func mustLoadTenantIndexes(ctx context.Context, t *testing.T, b objstore.Bucket, window time.Time) map[string][]indexpointers.IndexPointer {
	t.Helper()
	tenants, err := metastore.ListTableOfContentsTenants(ctx, b, window)
	require.NoError(t, err)
	out := make(map[string][]indexpointers.IndexPointer, len(tenants))
	for _, tenant := range tenants {
		got, err := loadTenantIndexes(ctx, b, window, tenant)
		require.NoError(t, err)
		out[tenant] = got
	}
	return out
}

// requireToCShardBuckets asserts that the ToC row of the index at path holds
// the shard layout that a reader of the index object finds, and that the
// layout is known.
func requireToCShardBuckets(ctx context.Context, t *testing.T, bucket objstore.Bucket, tenant string, window time.Time, path string) {
	t.Helper()
	toc, err := metastore.OpenTableOfContents(ctx, bucket, metastore.TableOfContentsPath(tenant, window))
	require.NoError(t, err)

	var (
		got   indexpointers.ShardBuckets
		found bool
	)
	for res := range indexpointers.Iter(ctx, toc) {
		pointer, err := res.Value()
		require.NoError(t, err)
		if pointer.Path == path {
			got, found = pointer.ShardBuckets, true
		}
	}
	require.True(t, found, "ToC must hold %q", path)

	obj, err := dataobj.FromBucket(ctx, bucket, path, prefetchBytes, rangeio.DefaultRangesReader())
	require.NoError(t, err)
	want, err := indexobj.TenantShardBuckets(ctx, obj, tenant)
	require.NoError(t, err)
	_, known := want.Layout()
	require.True(t, known, "index %q must record a layout", path)
	require.Equal(t, want, got, "ToC row of %q", path)
}

func pathsOf(entries []indexpointers.IndexPointer) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Path
	}
	return out
}

// seedSourceIndexObject builds and uploads tenant-tagged postings and stats
// sections with the default shard layout.
func seedSourceIndexObject(ctx context.Context, t *testing.T, bucket objstore.Bucket, path string, ts time.Time, tenants ...string) {
	t.Helper()
	seedSourceIndexObjectWithShardLayout(ctx, t, bucket, path, ts, streams.DefaultShardLayout(), tenants...)
}

// seedSourceIndexObjectWithShardLayout is seedSourceIndexObject with the
// given shard layout.
func seedSourceIndexObjectWithShardLayout(ctx context.Context, t *testing.T, bucket objstore.Bucket, path string, ts time.Time, shardLayout streams.ShardLayout, tenants ...string) {
	t.Helper()

	sections := make([]dataobj.SectionBuilder, 0, 2*len(tenants))
	for _, tenant := range tenants {
		postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
		postingsBuilder.SetTenant(tenant)
		for streamID, value := range []string{"a", "z"} {
			postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
				ObjectPath:       path,
				SectionIndex:     0,
				ColumnName:       "service",
				LabelValue:       value,
				StreamID:         int64(streamID),
				Time:             postings.At(ts),
				UncompressedSize: 100,
			})
		}
		sections = append(sections, postingsBuilder)

		statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), streams.NewLayout(shardLayout, []string{"label:service"}))
		statsBuilder.SetTenant(tenant)
		statsBuilder.Append(stats.Stat{
			ObjectPath:       path,
			SectionIndex:     0,
			SortSchema:       "label:service",
			Labels:           map[string]string{"service": "api"},
			MinTimestamp:     ts.UnixNano(),
			MaxTimestamp:     ts.UnixNano() + 1000,
			RowCount:         10,
			UncompressedSize: 1000,
		})
		sections = append(sections, statsBuilder)
	}

	storeIntegrationObject(ctx, t, bucket, path, sections...)
}

func storeIntegrationObject(ctx context.Context, t *testing.T, bucket objstore.Bucket, path string, sections ...dataobj.SectionBuilder) {
	t.Helper()
	obj, closer := fixtures.DataObject(t, sections...)
	defer closer.Close()

	reader, err := obj.Reader(ctx)
	require.NoError(t, err)
	defer reader.Close()
	require.NoError(t, bucket.Upload(ctx, path, reader))
}

func TestE2ECompactionLegacyObjects(t *testing.T) {
	t.Run("compacts legacy objects with a new object of the same layout until idle", func(t *testing.T) {
		testCompactLegacyObjects(t)
	})
}

func testCompactLegacyObjects(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const tenant = "T"
	schema := []string{"label:cluster"}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	window := base.Truncate(metastore.MetastoreWindowSize)
	bucket := compactortest.NewBucket()

	var (
		sourcePaths []string
		sourceLines []string
	)
	upload := func(path string, obj *dataobj.Object) {
		reader, err := obj.Reader(ctx)
		require.NoError(t, err)
		require.NoError(t, errors.Join(bucket.Upload(ctx, path, reader), reader.Close()))
		for _, record := range fixtures.ReadTenantLogs(t, obj, tenant) {
			sourceLines = append(sourceLines, string(record.Line))
		}
		sourcePaths = append(sourcePaths, path)
	}
	for _, name := range []string{"legacy-cluster-a", "legacy-cluster-b"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "dataobj", "testdata", "legacy", name+".dataobj"))
		require.NoError(t, err)
		obj, err := dataobj.FromReaderAt(bytes.NewReader(data), int64(len(data)), rangeio.DefaultRangesReader())
		require.NoError(t, err)
		upload("objects/"+name, obj)
	}
	entries := fixtures.NewLogsFixtureBuilder(t, fixtures.WithSchemaLabels(schema...))
	entries.ForStream(`{app="z",cluster="c-z"}`).
		Entry(int(base.Unix()), "{}", "new/z/0").
		Entry(int(base.Unix())+1, "{}", "new/z/1")
	upload("objects/new", newScenarioLogSource(t, "objects/new", tenant, entries, streams.NewLayout(streams.DefaultShardLayout(), schema)).Object)
	require.Len(t, sourceLines, 10)

	// The legacy objects were indexed by the writer that built them, so the
	// index is seeded by hand rather than with the current calculator.
	index := seedLogCompactionIndex(ctx, t, bucket, "indexes/00/sources", tenant, sourcePaths, schema, int64(streams.DefaultShardLayout().Buckets()), base)
	writeToCWithIndexes(ctx, t, bucket, map[string][]testIndex{tenant: {index}})
	c := newIntegrationCoordinator(ctx, t, bucket, window.Add(time.Hour), nil)
	c.limits = integrationLimits{}
	stored := &compactortest.Scenario{Bucket: bucket, Window: window}
	scenario := &compactionScenario{ctx: ctx, t: t, stored: stored, coordinator: c}
	scenario.compactPairsUntilIdle(tenant)

	contents := stored.ReadReachableContents(ctx, t, tenant)
	requireLogContents(t, contents, sourceLines, streams.NewLayout(streams.DefaultShardLayout(), schema))
	require.NotContains(t, contents.StatsObjectPaths, "objects/legacy-cluster-a", "compaction must rewrite the legacy objects")
	require.NotContains(t, contents.StatsObjectPaths, "objects/legacy-cluster-b", "compaction must rewrite the legacy objects")
}

// TestReadLogSections_KeysMatchWorkerSortPrefixes pins the planner side of
// the key range contract to the worker side. The planner cuts by the sort
// prefixes of the stats rows that the index calculator writes. The worker
// derives each stream's prefix with logsobj.StreamSortPrefix. If they
// disagree, a split task can miss records, and nothing at run time detects
// it.
func TestReadLogSections_KeysMatchWorkerSortPrefixes(t *testing.T) {
	const tenant = "acme"
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC).Truncate(metastore.MetastoreWindowSize)
	base := window.Add(time.Hour)

	tests := []struct {
		name         string
		shardBuckets uint32
		schema       []string
		streams      []string
	}{
		{
			name:         "agree for a one-label schema",
			shardBuckets: streams.DefaultShardBuckets,
			schema:       []string{"label:app"},
			streams:      []string{`{app="api"}`, `{app="web"}`, `{app="db"}`},
		},
		{
			name:         "agree for a multi-label schema",
			shardBuckets: streams.DefaultShardBuckets,
			schema:       []string{"label:app", "label:cluster"},
			streams:      []string{`{app="api",cluster="prod"}`, `{app="api",cluster="dev"}`, `{app="web",cluster="prod"}`},
		},
		{
			name:         "agree when a stream has no value for a schema label",
			shardBuckets: streams.DefaultShardBuckets,
			schema:       []string{"label:app", "label:cluster"},
			streams:      []string{`{app="api"}`, `{cluster="prod"}`, `{app="api",cluster="prod"}`},
		},
		{
			name:         "agree for a layout of 8 shard buckets",
			shardBuckets: 8,
			schema:       []string{"label:app", "label:cluster"},
			streams:      []string{`{app="api",cluster="prod"}`, `{app="api",cluster="dev"}`, `{app="web",cluster="prod"}`, `{app="db",cluster="dev"}`, `{app="queue",cluster="prod"}`},
		},
		{
			name:         "agree for a layout of 256 shard buckets",
			shardBuckets: 256,
			schema:       []string{"label:app", "label:cluster"},
			streams:      []string{`{app="api",cluster="prod"}`, `{app="api",cluster="dev"}`, `{app="web",cluster="prod"}`, `{app="db",cluster="dev"}`, `{app="queue",cluster="prod"}`},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			layout := streams.NewLayout(streams.MustShardLayoutFromBuckets(tc.shardBuckets), tc.schema)
			entries := fixtures.NewLogsFixtureBuilder(t, fixtures.WithLayout(layout))
			for i, ls := range tc.streams {
				entries.ForStream(ls).Entry(int(base.Unix())+i, "{}", fmt.Sprintf("line-%d", i))
			}
			source := newScenarioLogSource(t, "objects/source-0", tenant, entries, layout)
			scenario := compactortest.New(ctx, t, window, []compactortest.Source{source})

			read, err := readLogSections(ctx, scenario.Bucket, tenant, runOfPath(compactortest.IndexPath(0)), rangeio.DefaultRangesReader())
			require.NoError(t, err)

			obj, err := dataobj.FromBucket(ctx, scenario.Bucket, source.Path, 0, rangeio.DefaultRangesReader())
			require.NoError(t, err)
			tenantSections, err := sections.ForTenant(obj.Sections(), tenant)
			require.NoError(t, err)
			streamsSection, err := streams.Open(ctx, tenantSections.Streams)
			require.NoError(t, err)
			labelsByID := make(map[int64]labels.Labels)
			for res := range streams.IterSection(ctx, streamsSection) {
				stream, err := res.Value()
				require.NoError(t, err)
				labelsByID[stream.ID] = stream.Labels.Copy()
			}

			for i, section := range obj.Sections().Filter(logs.CheckSection) {
				if section.Tenant != tenant {
					continue
				}
				logsSection, err := logs.Open(ctx, section)
				require.NoError(t, err)
				workerPrefixes := make(map[streams.SortPrefix]bool)
				for res := range logs.IterSection(ctx, logsSection) {
					record, err := res.Value()
					require.NoError(t, err)
					prefix, err := logsobj.StreamSortPrefix(labelsByID[record.StreamID], layout)
					require.NoError(t, err)
					workerPrefixes[prefix] = true
				}

				plannerPrefixes := make(map[streams.SortPrefix]bool)
				for _, ref := range read.sections {
					if ref.Ref.ObjectPath == source.Path && ref.Ref.SectionIndex == int64(i) {
						for _, key := range ref.Keys {
							plannerPrefixes[key.Key.prefix] = true
						}
					}
				}
				require.NotEmpty(t, workerPrefixes, "logs section %d", i)
				require.Equal(t, workerPrefixes, plannerPrefixes, "logs section %d", i)
			}
		})
	}
}

// writeToCWithPointers writes the ToC of tenant and window with pointers. Unlike
// writeToCWithIndexes, it can write pointers of a run.
func writeToCWithPointers(ctx context.Context, t *testing.T, bucket objstore.Bucket, tenant string, window time.Time, pointers ...indexpointers.IndexPointer) {
	t.Helper()
	builder, err := indexobj.NewBuilder(tenant, metastore.DefaultTocBuilderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
	require.NoError(t, err)
	for _, pointer := range pointers {
		require.NoError(t, builder.AppendIndexPointer(pointer))
	}
	obj, closer, err := builder.Flush()
	require.NoError(t, err)
	defer closer.Close()
	reader, err := obj.Reader(ctx)
	require.NoError(t, err)
	defer reader.Close()
	require.NoError(t, bucket.Upload(ctx, metastore.TableOfContentsPath(tenant, window), reader))
}
