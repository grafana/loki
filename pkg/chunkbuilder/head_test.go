package chunkbuilder

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sort"
	"testing"
	"testing/synctest"
	"time"

	"github.com/grafana/dskit/modules"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/testutils"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"

	"github.com/grafana/loki/pkg/push"
)

// An indexCall is a call of an indexFunc.
type indexCall struct {
	tenant string
	labels string
	fp     model.Fingerprint
	meta   index.ChunkMeta
}

func TestFlusher_IndexesAChunkOnlyOnceItIsUploaded(t *testing.T) {
	b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v13"))
	var calls []indexCall
	b.flusher.index = func(tenant string, ls labels.Labels, fp model.Fingerprint, meta index.ChunkMeta) {
		calls = append(calls, indexCall{tenant: tenant, labels: ls.String(), fp: fp, meta: meta})
	}

	pushEntries(t, b, "tenant", labels.FromStrings("app", "a"), base, entry(base, "a"), entry(base.Add(time.Second), "b"))
	b.sweep(testNow.Add(time.Hour))
	require.Len(t, b.ops, 1)
	op := b.ops[0]

	b.writer.failNext(1)
	require.Error(t, b.flusher.flushStream(context.Background(), op))
	require.Empty(t, calls, "a chunk that failed to upload is not indexed")

	require.NoError(t, b.flusher.flushStream(context.Background(), op))
	uploaded := b.writer.uploaded()
	require.Len(t, uploaded, 1)
	ch := uploaded[0]
	// TSDB does not need __name__, so the labels are the stream's.
	require.Equal(t, []indexCall{{
		tenant: "tenant",
		labels: `{app="a"}`,
		fp:     model.Fingerprint(ch.Fingerprint),
		meta: index.ChunkMeta{
			Checksum: ch.Checksum,
			MinTime:  int64(ch.From),
			MaxTime:  int64(ch.Through),
			KB:       uint32(math.Round(float64(ch.Data.UncompressedSize()) / 1024)),
			Entries:  2,
		},
	}}, calls)

	require.NoError(t, b.flusher.flushStream(context.Background(), op))
	require.Len(t, calls, 1, "a flushed chunk is not indexed again")
}

func TestChunkMeta(t *testing.T) {
	b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v14"))
	pushEntries(t, b, "tenant", labels.FromStrings("app", "a", "__backfill__", "true"), testNow, entry(base, "a"), entry(base.Add(time.Minute), "b"))
	chunks := finalizeAll(t, b)
	require.Len(t, chunks, 1)
	ch := chunks[0]
	require.NotZero(t, ch.IngestedAt)

	// As the TSDB index store's IndexChunk.
	require.Equal(t, index.ChunkMeta{
		Checksum:   ch.Checksum,
		MinTime:    base.UnixMilli(),
		MaxTime:    base.Add(time.Minute).UnixMilli(),
		IngestedAt: testNow.UnixMilli(),
		KB:         uint32(math.Round(float64(ch.Data.UncompressedSize()) / 1024)),
		Entries:    2,
	}, chunkMeta(&ch))
}

// TestIndexer_StagedFilesHoldTheUploadedChunks builds chunks of two tenants
// across a v13 and a v14 period, and checks that the staged files, read with
// the TSDB reader, hold exactly their series and chunk refs, in the format of
// each period.
func TestIndexer_StagedFilesHoldTheUploadedChunks(t *testing.T) {
	// 2024-01-01 is in v13, and 2024-01-02 and later in v14.
	schemaCfg := testSchemaConfig("2020-10-24:v13", "2024-01-02:v14")
	b, _ := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
	ix, objects, _ := newTestIndexer(t, schemaCfg)
	ix.head.reset(headStart)
	b.flusher.index = ix.head.append

	a := labels.FromStrings("app", "a")
	backfill := labels.FromStrings("app", "backfill", "__backfill__", "true")
	c := labels.FromStrings("app", "c")
	pushEntries(t, b, "tenant-a", a, testNow, entry(base.Add(time.Hour), "a1"), entry(base.Add(2*time.Hour), "a2"))
	pushEntries(t, b, "tenant-b", a, testNow, entry(base.Add(3*time.Hour), "b1"))
	pushEntries(t, b, "tenant-a", a, testNow, entry(base.Add(25*time.Hour), "a3"))
	// IngestedAt is stored from v14 only.
	pushEntries(t, b, "tenant-b", backfill, testNow, entry(base.Add(26*time.Hour), "backfill"))
	// A chunk across midnight, in two v14 tables.
	pushEntries(t, b, "tenant-b", c, testNow, entry(base.Add(47*time.Hour+30*time.Minute), "c1"), entry(base.Add(48*time.Hour+30*time.Minute), "c2"))
	uploaded := finalizeAll(t, b)
	require.Len(t, uploaded, 5)

	keys, err := ix.rotate(context.Background(), headStart.Add(time.Minute), true)
	require.NoError(t, err)
	require.Len(t, keys, 3)

	// What the files must hold: every uploaded chunk, in each table it spans,
	// under its stream labels with the tenant label and its own fingerprint.
	want := map[string][]stagedSeries{}
	for _, ch := range uploaded {
		for _, table := range ix.head.ranges.IndexTablesFor(ch.From, ch.Through) {
			key := stagedObjectKey(table.Name, headStart, "chunk-builder-3")
			want[key] = addStagedChunk(want[key], ch)
		}
	}
	for _, series := range want {
		sort.Slice(series, func(i, j int) bool { return series[i].labels < series[j].labels })
	}
	got, formats := readStagedFiles(t, objects)
	require.Equal(t, want, got)
	require.Equal(t, map[string]int{
		stagedObjectKey(table0, headStart, "chunk-builder-3"): index.FormatV3,
		stagedObjectKey(table1, headStart, "chunk-builder-3"): index.FormatV4,
		stagedObjectKey(table2, headStart, "chunk-builder-3"): index.FormatV4,
	}, formats)
}

// addStagedChunk adds the ref of ch to its series in series, as a TSDB reader
// returns it.
func addStagedChunk(series []stagedSeries, ch chunk.Chunk) []stagedSeries {
	lb := labels.NewBuilder(ch.Metric)
	lb.Del(model.MetricNameLabel)
	lb.Set(index.TenantLabel, ch.UserID)
	ls := lb.Labels().String()

	meta := chunkMeta(&ch)
	// FormatV4 stores IngestedAt rounded up to the next day, so retention never
	// expires a chunk early.
	if meta.IngestedAt != 0 {
		const day = int64(24 * time.Hour / time.Millisecond)
		meta.IngestedAt = (meta.IngestedAt + day - 1) / day * day
	}
	for i := range series {
		if series[i].labels == ls {
			series[i].chunks = append(series[i].chunks, meta)
			sort.Slice(series[i].chunks, func(a, b int) bool { return series[i].chunks[a].MinTime < series[i].chunks[b].MinTime })
			return series
		}
	}
	return append(series, stagedSeries{labels: ls, fp: model.Fingerprint(ch.Fingerprint), chunks: []index.ChunkMeta{meta}})
}

func TestService_StagesTheTSDBHeadInTheCheckpointOfAStop(t *testing.T) {
	s, _ := newTestService(t, newFakeReader(), nil)
	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))

	consumeEntries(s, "tenant", labels.FromStrings("app", "a"), entry(base, "a"))
	s.builder.sweep(testNow.Add(time.Hour))
	m := s.builder.metrics
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.tsdbHeadChunks) == 1
	}, 10*time.Second, time.Millisecond, "the uploaded chunk is in the head")

	require.NoError(t, services.StopAndAwaitTerminated(ctx, s))
	require.Zero(t, testutil.ToFloat64(m.tsdbHeadChunks))
	require.Equal(t, 1.0, testutil.ToFloat64(m.tsdbHeadRotations))
	require.Equal(t, 1.0, testutil.ToFloat64(m.tsdbStagedFiles))
	latest, err := s.checkpointer.store.latest(ctx)
	require.NoError(t, err)
	require.Equal(t, sortedKeys(readStaged(t, stagedObjects(t, s))), stagedKeys(latest.Staged), "the checkpoint of the stop lists the staged file")
	require.Zero(t, latest.Snapshot.Chunks, "the chunk is flushed")
}

// TestService_StagesTheTSDBHeadOnAPreparedShutdown checks that a stop after
// prepare-shutdown stages the refs of the chunks it flushes, as the ingester
// builds and ships its head on stop, since the chunk-builder is not expected
// to run again.
func TestService_StagesTheTSDBHeadOnAPreparedShutdown(t *testing.T) {
	cfg := testConfig(t, 0)
	cfg.ShutdownMarkerPath = t.TempDir()
	s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
	w := s.flusher.writer.(*fakeWriter)
	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))

	// A flushed chunk of stream a, and an open chunk of a and one of b.
	var buf []byte
	m := s.builder.metrics
	s.builder.push("tenant", []push.Entry{entry(base, "a1")}, labels.FromStrings("app", "a"), base, testNow, &buf)
	s.builder.sweep(testNow.Add(time.Hour))
	require.Eventually(t, func() bool { return testutil.ToFloat64(m.tsdbHeadChunks) == 1 }, 10*time.Second, time.Millisecond)
	s.builder.push("tenant", []push.Entry{entry(base.Add(time.Second), "a2")}, labels.FromStrings("app", "a"), base, testNow, &buf)
	s.builder.push("tenant", []push.Entry{entry(base, "b1")}, labels.FromStrings("app", "b"), base, testNow, &buf)

	code, _ := request(s.PrepareShutdownHandler, http.MethodPost)
	require.Equal(t, http.StatusNoContent, code)
	s.StopAsync()
	require.ErrorIs(t, s.AwaitTerminated(context.Background()), modules.ErrStopProcess)

	// Every uploaded chunk is in the one staged file of their table, which the
	// checkpoint of the stop lists.
	uploaded := w.uploaded()
	require.Len(t, uploaded, 3)
	var want []stagedSeries
	for _, ch := range uploaded {
		want = addStagedChunk(want, ch)
	}
	sort.Slice(want, func(i, j int) bool { return want[i].labels < want[j].labels })
	got := readStaged(t, stagedObjects(t, s))
	require.Len(t, got, 1)
	for _, series := range got {
		require.Equal(t, want, series)
	}
	require.Equal(t, 1.0, testutil.ToFloat64(m.tsdbStagedFiles))
	require.Zero(t, testutil.ToFloat64(m.tsdbHeadChunks))
	require.Zero(t, testutil.ToFloat64(m.tsdbPendingChunks))
	latest, err := s.checkpointer.store.latest(ctx)
	require.NoError(t, err)
	require.Equal(t, sortedKeys(got), stagedKeys(latest.Staged))
	require.Zero(t, latest.Snapshot.Chunks, "every chunk is flushed")
}

// TestCheckpointer_StopAfterPrepareShutdownTriesAgainAfterAStall checks that
// a stop after prepare-shutdown does not wait forever for a staging upload
// that stalls: the upload fails once the flush op timeout passes, and the
// next attempt stages the head and commits.
func TestCheckpointer_StopAfterPrepareShutdownTriesAgainAfterAStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := crashConfig(t)
		cfg.lifecyclerPollingInterval = time.Minute
		storage := newTestStorage(testSchemaConfig("2020-10-24:v13"))
		staging := newFlakyObjectClient()
		for from := range storage.indexClients {
			storage.indexClients[from] = staging
		}
		records := testRecords(t, 480)
		kafka := newFakeOffsets(nil)
		kafka.end = int64(len(records))
		n := newTestNode(t, cfg, storage, kafka)
		require.NoError(t, services.StartAndAwaitRunning(context.Background(), n.s))
		n.s.stopCheckpoints()
		n.feed(records, len(records), 16, func() {})
		synctest.Wait()
		require.Positive(t, n.s.indexer.head.chunkCount(), "full chunks are uploaded and indexed")

		staging.stallNext(1)
		start := time.Now()
		require.NoError(t, n.s.checkpointer.checkpointUntilCommitted())
		require.GreaterOrEqual(t, time.Since(start), cfg.FlushOpTimeout, "the stalled upload fails once the flush op timeout passes")
		m := n.s.builder.metrics
		require.Equal(t, 1.0, testutil.ToFloat64(m.tsdbStagingFailures))
		require.Zero(t, testutil.ToFloat64(m.tsdbPendingChunks))
		require.Equal(t, int64(len(records)), n.s.checkpointer.last.NextOffset)
		require.NotEmpty(t, n.s.checkpointer.last.Staged)
		require.NoError(t, services.StopAndAwaitTerminated(context.Background(), n.s))
	})
}

// stagedObjects returns the in-memory object store that the indexer of s
// stages to, below its prefixed client.
func stagedObjects(t *testing.T, s *Service) *testutils.InMemoryObjectClient {
	t.Helper()
	for _, c := range s.indexer.stager.clients {
		objects, ok := c.(client.PrefixedObjectClient).GetDownstream().(*testutils.InMemoryObjectClient)
		require.True(t, ok)
		return objects
	}
	t.Fatal("the indexer has no clients")
	return nil
}

func TestHead_DropsTheMetricName(t *testing.T) {
	ix, objects, _ := newTestIndexer(t, testSchemaConfig("2020-10-24:v13"))
	ix.head.reset(headStart)
	// A stream may carry __name__, which ingesters drop from the index.
	ix.head.append("tenant", labels.FromStrings("__name__", "foo", "app", "a"), 1, testMeta(1, base, base))

	_, err := ix.rotate(context.Background(), headStart.Add(time.Minute), true)
	require.NoError(t, err)
	require.Equal(t, map[string][]stagedSeries{
		stagedObjectKey(table0, headStart, "chunk-builder-3"): {{labels: `{__loki_tenant__="tenant", app="a"}`, fp: 1, chunks: []index.ChunkMeta{testMeta(1, base, base)}}},
	}, readStaged(t, objects))
}

// stagedKeys returns the keys of files.
func stagedKeys(files []stagedFile) []string {
	keys := make([]string, 0, len(files))
	for _, f := range files {
		keys = append(keys, f.Key)
	}
	return keys
}

// rotate rotates the head and stages its files, as a checkpoint does without
// its snapshot, if force or once a checkpoint is due. It first stages the
// files of an earlier rotation whose staging failed, and does not rotate while
// they fail, as the ingester's HeadManager.rotateAndBuild. It returns the keys
// of the files it staged.
func (ix *indexer) rotate(ctx context.Context, now time.Time, force bool) ([]string, error) {
	staged, err := ix.stagePending(ctx)
	keys := stagedKeys(staged)
	if err != nil {
		return keys, fmt.Errorf("failed to stage the head of an earlier rotation: %w", err)
	}
	if !force && !ix.due(now) {
		return keys, nil
	}
	ix.swap(now)
	staged, err = ix.stagePending(ctx)
	keys = append(keys, stagedKeys(staged)...)
	if err != nil {
		return keys, fmt.Errorf("failed to stage the rotated head: %w", err)
	}
	return keys, nil
}
