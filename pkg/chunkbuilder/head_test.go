package chunkbuilder

import (
	"context"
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
	b.flusher.index = func(tenant string, ls labels.Labels, fp model.Fingerprint, meta index.ChunkMeta) uint64 {
		calls = append(calls, indexCall{tenant: tenant, labels: ls.String(), fp: fp, meta: meta})
		return 0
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

// TestIndexer_ShippedFilesHoldTheUploadedChunks builds chunks of two tenants
// across a v13 and a v14 period, and checks that the shipped files, read with
// the TSDB reader, hold exactly their series and chunk refs, in the format of
// each period.
func TestIndexer_ShippedFilesHoldTheUploadedChunks(t *testing.T) {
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
	want := map[string][]shippedSeries{}
	for _, ch := range uploaded {
		for _, table := range ix.head.ranges.IndexTablesFor(ch.From, ch.Through) {
			key := shippedObjectKey(table.Name, headStart, "chunk-builder-3")
			want[key] = addShippedChunk(want[key], ch)
		}
	}
	for _, series := range want {
		sort.Slice(series, func(i, j int) bool { return series[i].labels < series[j].labels })
	}
	got, formats := readShippedFiles(t, objects)
	require.Equal(t, want, got)
	require.Equal(t, map[string]int{
		shippedObjectKey(table0, headStart, "chunk-builder-3"): index.FormatV3,
		shippedObjectKey(table1, headStart, "chunk-builder-3"): index.FormatV4,
		shippedObjectKey(table2, headStart, "chunk-builder-3"): index.FormatV4,
	}, formats)
}

// addShippedChunk adds the ref of ch to its series in series, as a TSDB reader
// returns it.
func addShippedChunk(series []shippedSeries, ch chunk.Chunk) []shippedSeries {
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
	return append(series, shippedSeries{labels: ls, fp: model.Fingerprint(ch.Fingerprint), chunks: []index.ChunkMeta{meta}})
}

func TestService_DiscardsTheTSDBHeadOnStop(t *testing.T) {
	s, _ := newTestService(t, newFakeReader(), nil)
	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))

	var buf []byte
	s.builder.push("tenant", []push.Entry{entry(base, "a")}, labels.FromStrings("app", "a"), 0, base, testNow, &buf)
	s.builder.sweep(testNow.Add(time.Hour))
	m := s.builder.metrics
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.tsdbHeadChunks) == 1
	}, 10*time.Second, time.Millisecond, "the uploaded chunk is in the head")

	require.NoError(t, services.StopAndAwaitTerminated(ctx, s))
	require.Zero(t, testutil.ToFloat64(m.tsdbHeadChunks))
	require.Zero(t, testutil.ToFloat64(m.tsdbHeadRotations))
	require.Zero(t, testutil.ToFloat64(m.tsdbShippedFiles), "stopping ships nothing")
}

// TestService_ShipsTheTSDBHeadOnAPreparedShutdown checks that a stop after
// prepare-shutdown ships the refs of the chunks it flushes, as the ingester
// builds and ships its head on stop, since the chunk-builder is not expected
// to run again.
func TestService_ShipsTheTSDBHeadOnAPreparedShutdown(t *testing.T) {
	cfg := testConfig(t, 0)
	cfg.ShutdownMarkerPath = t.TempDir()
	s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
	w := s.flusher.writer.(*fakeWriter)
	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))

	// A flushed chunk of stream a, and an open chunk of a and one of b.
	var buf []byte
	m := s.builder.metrics
	s.builder.push("tenant", []push.Entry{entry(base, "a1")}, labels.FromStrings("app", "a"), 0, base, testNow, &buf)
	s.builder.sweep(testNow.Add(time.Hour))
	require.Eventually(t, func() bool { return testutil.ToFloat64(m.tsdbHeadChunks) == 1 }, 10*time.Second, time.Millisecond)
	s.builder.push("tenant", []push.Entry{entry(base.Add(time.Second), "a2")}, labels.FromStrings("app", "a"), 0, base, testNow, &buf)
	s.builder.push("tenant", []push.Entry{entry(base, "b1")}, labels.FromStrings("app", "b"), 0, base, testNow, &buf)

	code, _ := request(s.PrepareShutdownHandler, http.MethodPost)
	require.Equal(t, http.StatusNoContent, code)
	s.StopAsync()
	require.ErrorIs(t, s.AwaitTerminated(context.Background()), modules.ErrStopProcess)

	// Every uploaded chunk is in the one shipped file of their table.
	uploaded := w.uploaded()
	require.Len(t, uploaded, 3)
	var want []shippedSeries
	for _, ch := range uploaded {
		want = addShippedChunk(want, ch)
	}
	sort.Slice(want, func(i, j int) bool { return want[i].labels < want[j].labels })
	got := readShipped(t, shippedObjects(t, s))
	require.Len(t, got, 1)
	for _, series := range got {
		require.Equal(t, want, series)
	}
	require.Equal(t, 1.0, testutil.ToFloat64(m.tsdbShippedFiles))
	require.Zero(t, testutil.ToFloat64(m.tsdbHeadChunks))
	require.Zero(t, testutil.ToFloat64(m.tsdbPendingChunks))
}

func TestIndexer_RotateUntilShippedTriesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		objects := newFlakyObjectClient()
		ix, m := newTestIndexerWithClient(t, testSchemaConfig("2020-10-24:v13"), objects)
		ix.head.reset(time.Now())
		ix.head.append("tenant", labels.FromStrings("app", "a"), 1, testMeta(1, base, base))

		objects.failKeysWith(table0)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ix.rotateUntilShipped()
		}()
		synctest.Wait()
		require.Equal(t, 1.0, testutil.ToFloat64(m.tsdbShipFailures))
		select {
		case <-done:
			t.Fatal("rotateUntilShipped returned before the head was shipped")
		default:
		}

		objects.failKeysWith("")
		time.Sleep(shutdownShippingRetryPeriod)
		<-done
		require.Len(t, readShipped(t, objects.InMemoryObjectClient), 1)
		// The second attempt ships the rotated head, then rotates the head
		// that started meanwhile, which holds nothing.
		require.Equal(t, 2.0, testutil.ToFloat64(m.tsdbHeadRotations))
		require.Zero(t, testutil.ToFloat64(m.tsdbPendingChunks))
	})
}

// TestIndexer_RotateUntilShippedTriesAgainAfterAStall checks that a stop after
// prepare-shutdown does not wait forever for an upload that stalls: the
// upload fails once the flush op timeout passes, and the next attempt ships
// the head.
func TestIndexer_RotateUntilShippedTriesAgainAfterAStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		objects := newFlakyObjectClient()
		ix, m := newTestIndexerWithClient(t, testSchemaConfig("2020-10-24:v13"), objects)
		ix.head.reset(time.Now())
		ix.head.append("tenant", labels.FromStrings("app", "a"), 1, testMeta(1, base, base))

		objects.stallNext(1)
		ix.rotateUntilShipped()
		require.Len(t, readShipped(t, objects.InMemoryObjectClient), 1)
		require.Equal(t, 1.0, testutil.ToFloat64(m.tsdbShipFailures))
		require.Zero(t, testutil.ToFloat64(m.tsdbPendingChunks))
	})
}

// shippedObjects returns the in-memory object store that the indexer of s
// ships to, below its prefixed client.
func shippedObjects(t *testing.T, s *Service) *testutils.InMemoryObjectClient {
	t.Helper()
	for _, c := range s.indexer.shipper.clients {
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
	require.Equal(t, map[string][]shippedSeries{
		shippedObjectKey(table0, headStart, "chunk-builder-3"): {{labels: `{__loki_tenant__="tenant", app="a"}`, fp: 1, chunks: []index.ChunkMeta{testMeta(1, base, base)}}},
	}, readShipped(t, objects))
}
