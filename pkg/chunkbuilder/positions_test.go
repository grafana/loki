package chunkbuilder

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/testutils"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"

	"github.com/grafana/loki/pkg/push"
)

// testKey returns the stream key of ls for tenant "tenant", as lockStream sets
// it.
func testKey(ls labels.Labels) uint64 {
	raw, _ := ls.HashWithoutLabels(nil)
	return streamKey("tenant", raw)
}

// newPositionsTestBuilder returns a test builder whose flushes index into the
// head of generation *gen, and whose heads up to *shipped shipped.
func newPositionsTestBuilder(t *testing.T, cfg Config) (b *testBuilder, gen, shipped *uint64) {
	t.Helper()
	b, _ = newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	gen, shipped = new(uint64), new(uint64)
	*gen = 1
	b.flusher.index = func(string, labels.Labels, model.Fingerprint, index.ChunkMeta) uint64 { return *gen }
	b.shipped = func() uint64 { return *shipped }
	return b, gen, shipped
}

func TestPosition_Before(t *testing.T) {
	require.True(t, position{offset: 1, index: 9}.before(position{offset: 2}))
	require.True(t, position{offset: 2, index: 1}.before(position{offset: 2, index: 2}))
	require.False(t, position{offset: 2, index: 2}.before(position{offset: 2, index: 2}))
	require.False(t, position{offset: 3}.before(position{offset: 2, index: 5}))
}

func TestStreamKey_NamesATenantsStream(t *testing.T) {
	require.Equal(t, streamKey("a", 1), streamKey("a", 1), "the key is the same in every process")
	require.NotEqual(t, streamKey("a", 1), streamKey("b", 1))
	require.NotEqual(t, streamKey("a", 1), streamKey("a", 2))
}

func TestAddPosition_KeepsTheLowerPositionOfAKey(t *testing.T) {
	positions := map[uint64]position{}
	addPosition(positions, 1, position{offset: 5, index: 2})
	addPosition(positions, 1, position{offset: 7})
	addPosition(positions, 1, position{offset: 5, index: 1})
	addPosition(positions, 2, position{offset: 9})
	require.Equal(t, map[uint64]position{1: {offset: 5, index: 1}, 2: {offset: 9}}, positions,
		"two streams with one key keep the lower position, which only builds more again")
}

func TestBuilder_RecordsWhereEachChunkStarts(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize = 1 << 10
	cfg.TargetChunkSize = 4 << 10
	b, _ := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	rng := rand.New(rand.NewPCG(1, 2))
	ls := labels.FromStrings("app", "a")

	b.offset = 7
	var entries []push.Entry
	for i := range 40 {
		entries = append(entries, entry(base.Add(time.Duration(i)*time.Second), randomLine(rng, 512)))
	}
	pushEntries(t, b, "tenant", ls, base.Add(time.Minute), entries...)

	require.Len(t, b.tenants["tenant"].streams, 1)
	var s *stream
	for _, st := range b.tenants["tenant"].streams {
		s = st
	}
	require.Greater(t, len(s.chunks), 1, "the full rule cuts chunks within the record")
	require.Equal(t, position{offset: 7}, s.chunks[0].start)
	require.Equal(t, base.Add(time.Minute), s.chunks[0].startRecord)
	want := s.chunks[0].entries
	for _, c := range s.chunks[1:] {
		require.Equal(t, position{offset: 7, index: want}, c.start, "a chunk starts at the index of its first entry in the record")
		want += c.entries
	}
	require.Equal(t, recordEnd(7, 40), s.next)
}

func TestWatermark_FollowsTheOldestEntryThatIsNotDurable(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, _, shipped := newPositionsTestBuilder(t, cfg)
	a, c := labels.FromStrings("app", "a"), labels.FromStrings("app", "c")

	pushEntriesAt(t, b, testNow, "tenant", a, base, entry(base, "a1"))                                           // offset 0
	pushEntriesAt(t, b, testNow.Add(cfg.ChunkIdlePeriod), "tenant", c, base.Add(time.Second), entry(base, "c1")) // offset 1

	wm := b.watermark(2, *shipped)
	require.Equal(t, int64(2), wm.next)
	require.Equal(t, int64(0), wm.offset, "the open chunk of a holds back W")
	require.Equal(t, pinOpen, wm.pin)
	require.Equal(t, base, wm.recordTime)
	require.Equal(t, map[uint64]position{testKey(c): {offset: 1}}, wm.positions, "a restart at W skips the entries of c before its open chunk")

	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + time.Second))
	wm = b.watermark(2, *shipped)
	require.Equal(t, int64(0), wm.offset)
	require.Equal(t, pinUnflushed, wm.pin, "an idle chunk that is not uploaded is not durable")

	require.Len(t, b.takeFinalized(t), 1)
	wm = b.watermark(2, *shipped)
	require.Equal(t, int64(0), wm.offset)
	require.Equal(t, pinUnshipped, wm.pin, "an uploaded chunk is not durable until its TSDB head ships")

	*shipped = 1
	wm = b.watermark(2, *shipped)
	require.Equal(t, int64(1), wm.offset, "the open chunk of c holds back W now")
	require.Equal(t, pinOpen, wm.pin)
	require.Equal(t, base.Add(time.Second), wm.recordTime)
	require.Empty(t, wm.positions, "a restart at W skips nothing: a is durable before W, and c starts at W")
}

func TestWatermark_KeepsThePositionOfAStreamWithinARecord(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize = 1 << 10
	cfg.TargetChunkSize = 4 << 10
	b, _, shipped := newPositionsTestBuilder(t, cfg)
	rng := rand.New(rand.NewPCG(3, 4))
	ls := labels.FromStrings("app", "a")

	var entries []push.Entry
	for i := range 20 {
		entries = append(entries, entry(base.Add(time.Duration(i)*time.Second), randomLine(rng, 512)))
	}
	pushEntries(t, b, "tenant", ls, base, entries...) // offset 0
	finalized := b.takeFinalized(t)
	require.NotEmpty(t, finalized, "the full rule cut chunks within the record")
	*shipped = 1

	var flushed int
	for _, ch := range finalized {
		flushed += ch.Data.Entries()
	}
	wm := b.watermark(1, *shipped)
	require.Equal(t, int64(0), wm.offset, "the record still holds entries of the open chunk")
	require.Equal(t, pinOpen, wm.pin)
	require.Equal(t, map[uint64]position{testKey(ls): {offset: 0, index: flushed}}, wm.positions,
		"a restart at W skips the entries of the record that are durable")
}

func TestWatermark_IsNextWithoutEntriesThatAreNotDurable(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, _, shipped := newPositionsTestBuilder(t, cfg)
	pushEntriesAt(t, b, testNow, "tenant", labels.FromStrings("app", "a"), base, entry(base, "a1"))
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + time.Second))
	b.takeFinalized(t)
	*shipped = 1

	wm := b.watermark(5, *shipped)
	require.Equal(t, int64(5), wm.offset)
	require.Empty(t, wm.pin)
	require.True(t, wm.recordTime.IsZero())
	require.Empty(t, wm.positions)
}

// A walk never records a position after the start of the record at next,
// live or retired: a stream that it visits late may have seen records consumed
// after it read next, while a stream that it missed, created by one of them,
// may share its key.
func TestWatermark_NeverRecordsAPositionPastNext(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, _, shipped := newPositionsTestBuilder(t, cfg)
	a, c := labels.FromStrings("app", "a"), labels.FromStrings("app", "c")
	// c keeps a chunk open at offset 0, which holds W there.
	pushEntriesAt(t, b, testNow.Add(cfg.ChunkIdlePeriod), "tenant", c, base, entry(base, "c1"))
	for i := range 3 {
		pushEntriesAt(t, b, testNow, "tenant", a, base, entry(base.Add(time.Duration(i)*time.Second), fmt.Sprintf("a%d", i))) // offsets 1 to 3
	}
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + time.Second))
	b.takeFinalized(t)
	*shipped = 1

	// The walk read next 2, then records 2 and 3 were consumed.
	wm := b.watermark(2, *shipped)
	require.Equal(t, int64(0), wm.offset)
	require.Equal(t, map[uint64]position{testKey(a): {offset: 2}}, wm.positions, "a's position is (3, 1), past the record at next")
	wm = b.watermark(4, *shipped)
	require.Equal(t, map[uint64]position{testKey(a): recordEnd(3, 1)}, wm.positions)

	// The same once a is removed.
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + 2*time.Second))
	require.Equal(t, map[uint64]position{testKey(a): recordEnd(3, 1)}, b.retired)
	wm = b.watermark(2, *shipped)
	require.Equal(t, map[uint64]position{testKey(a): {offset: 2}}, wm.positions)
	wm = b.watermark(4, *shipped)
	require.Equal(t, map[uint64]position{testKey(a): recordEnd(3, 1)}, wm.positions)
}

func TestBuilder_KeepsAStreamUntilItsHeadShips(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, _, shipped := newPositionsTestBuilder(t, cfg)
	pushEntriesAt(t, b, testNow, "tenant", labels.FromStrings("app", "a"), base, entry(base, "a1"))
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + time.Second))
	b.takeFinalized(t)

	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + 2*time.Second))
	require.Len(t, b.tenants["tenant"].streams, 1, "a stream whose chunk is in a head that has not shipped still holds back W")

	*shipped = 1
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + 3*time.Second))
	require.Empty(t, b.tenants["tenant"].streams)
}

func TestBuilder_RetiresRemovedStreamsUntilWPassesThem(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, gen, shipped := newPositionsTestBuilder(t, cfg)
	a, c := labels.FromStrings("app", "a"), labels.FromStrings("app", "c")

	pushEntriesAt(t, b, testNow.Add(cfg.ChunkIdlePeriod), "tenant", c, base, entry(base, "c1")) // offset 0
	pushEntriesAt(t, b, testNow, "tenant", a, base, entry(base, "a1"))                          // offset 1
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + time.Second))
	b.takeFinalized(t)
	*shipped = 1
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + 2*time.Second))
	require.Len(t, b.tenants["tenant"].streams, 1, "a is removed, c is not")
	require.Equal(t, map[uint64]position{testKey(a): recordEnd(1, 1)}, b.retired)

	wm := b.watermark(2, *shipped)
	require.Equal(t, int64(0), wm.offset)
	require.Equal(t, map[uint64]position{testKey(a): recordEnd(1, 1)}, wm.positions, "a restart at W skips the records of the removed stream")
	require.Equal(t, 1.0, testutil.ToFloat64(b.metrics.retiredStreams))

	// a comes back: its own positions replace the retired one.
	pushEntriesAt(t, b, testNow.Add(cfg.ChunkIdlePeriod), "tenant", a, base, entry(base.Add(time.Second), "a2")) // offset 2
	require.Empty(t, b.retired)
	wm = b.watermark(3, *shipped)
	require.Equal(t, position{offset: 2}, wm.positions[testKey(a)])

	// Once everything is durable, W passes the removed streams.
	b.sweep(testNow.Add(2*cfg.ChunkIdlePeriod + time.Second))
	b.takeFinalized(t)
	*gen, *shipped = 2, 2
	b.sweep(testNow.Add(2*cfg.ChunkIdlePeriod + 2*time.Second))
	require.Len(t, b.retired, 2)
	wm = b.watermark(3, *shipped)
	require.Equal(t, int64(3), wm.offset)
	require.Empty(t, wm.positions)
	require.Empty(t, b.retired, "the walk prunes the retired streams that W passed")
	require.Zero(t, testutil.ToFloat64(b.metrics.retiredStreams))
}

// A stream that a start restored holds the entries before held, so the sweep
// keeps it, even once it is all durable, until the consumers passed the
// records that the reader reads again: back without held, it would append
// them again.
func TestBuilder_KeepsARestoredStreamUntilTheConsumersPassWhatItHolds(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, _, shipped := newPositionsTestBuilder(t, cfg)
	consumed := int64(1)
	b.consumed = func() int64 { return consumed }
	a := labels.FromStrings("app", "a")
	pushEntriesAt(t, b, testNow, "tenant", a, base, entry(base, "a1"))
	b.tenants["tenant"].streamList()[0].held = position{offset: 5, index: 2}
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + time.Second))
	b.takeFinalized(t)
	*shipped = 1

	for _, consumed = range []int64{3, 5} {
		b.sweep(testNow.Add(cfg.ChunkIdlePeriod + 2*time.Second))
		require.Len(t, b.tenants["tenant"].streams, 1, "the reader has not read record 5 again yet")
	}
	consumed = 6
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + 3*time.Second))
	require.Empty(t, b.tenants["tenant"].streams)
}

func TestService_SetsTheLowWatermarkMetrics(t *testing.T) {
	s, _ := newTestService(t, newFakeReader(), nil)
	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	defer func() { require.NoError(t, services.StopAndAwaitTerminated(ctx, s)) }()
	m := s.builder.metrics
	_, ok := s.walk(testNow)
	require.False(t, ok, "nothing was consumed yet")

	var buf []byte
	s.builder.push("tenant", []push.Entry{entry(base, "a")}, labels.FromStrings("app", "a"), 3, base, testNow, &buf)
	s.builder.push("tenant", []push.Entry{entry(base, "b")}, labels.FromStrings("app", "b"), 4, base, testNow, &buf)
	s.next.Store(5)
	now := base.Add(time.Minute)
	wm, ok := s.walk(now)
	require.True(t, ok)
	require.Equal(t, int64(3), wm.offset)
	require.Equal(t, 3.0, testutil.ToFloat64(m.lowWatermark))
	require.Equal(t, 2.0, testutil.ToFloat64(m.lowWatermarkLagOffsets))
	require.Equal(t, 60.0, testutil.ToFloat64(m.lowWatermarkLagSeconds))
	require.Equal(t, 1.0, testutil.ToFloat64(m.lowWatermarkPinnedBy.WithLabelValues(pinOpen)))
	require.Zero(t, testutil.ToFloat64(m.lowWatermarkPinnedBy.WithLabelValues(pinUnshipped)))
	require.Equal(t, 1.0, testutil.ToFloat64(m.positionStreams), "b's entries before its open chunk at 4 are skipped")
}

// TestWatermark_EveryEntryBeforeItIsShipped pushes records while chunks fill,
// go idle, upload and ship, and while the walks run, and checks at every walk
// that every entry that a restart at W would skip is in a shipped file: every
// entry before W, and every entry of a stream before its position.
func TestWatermark_EveryEntryBeforeItIsShipped(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize = 1 << 10
	cfg.TargetChunkSize = 4 << 10
	cfg.ChunkIdlePeriod = 20 * time.Millisecond
	cfg.ConcurrentFlushes = 4
	schemaCfg := testSchemaConfig("2020-10-24:v13")
	m := newMetrics(prometheus.NewRegistry())
	objects := testutils.NewInMemoryObjectClient()
	ix, err := newIndexer(cfg, schemaCfg, map[config.DayTime]client.ObjectClient{schemaCfg.Configs[0].From: objects}, "chunk-builder-0", m, log.NewNopLogger())
	require.NoError(t, err)
	w := &fakeWriter{}
	b := newBuilder(cfg, schemaCfg, m, log.NewNopLogger())
	b.blockStores = newPoisonBlockStore(t)
	f := newFlusher(cfg, b, w, m, log.NewNopLogger())
	b.enqueue, b.shipped, f.index = f.enqueue, ix.shipped.Load, ix.head.append
	ix.head.reset(time.Now())
	f.start()

	const (
		records = 1500
		streams = 6
	)
	// sizes holds the number of entries of each record, and streamOf its
	// stream, both written before next passes the record.
	sizes, streamOf := make([]int, records), make([]int, records)
	next := atomic.NewInt64(0)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	every := func(period time.Duration, fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				fn()
				time.Sleep(period)
			}
		}()
	}
	every(3*time.Millisecond, func() { b.sweep(time.Now()) })
	every(5*time.Millisecond, func() { _, _ = ix.rotate(ctx, time.Now(), true) })

	pushed := make(chan struct{})
	go func() {
		defer close(pushed)
		rng := rand.New(rand.NewPCG(5, 6))
		var buf []byte
		for o := range records {
			st := rng.IntN(streams)
			n := 1 + rng.IntN(8)
			entries := make([]push.Entry, n)
			for i := range entries {
				ts := base.Add(time.Duration(o)*time.Millisecond + time.Duration(i)*time.Microsecond)
				entries[i] = entry(ts, fmt.Sprintf("o%d-i%d-%s", o, i, randomLine(rng, 200)))
			}
			sizes[o], streamOf[o] = n, st
			b.push("tenant", entries, testStreamLabels(st), int64(o), base, time.Now(), &buf)
			next.Store(int64(o + 1))
			if o%200 == 199 {
				// A pause long enough for chunks to go idle.
				time.Sleep(3 * cfg.ChunkIdlePeriod)
			}
		}
	}()

	shippedFiles := newShippedIndex(objects, w)
	check := func() (watermark, bool) {
		n := next.Load()
		wm := b.watermark(n, ix.shipped.Load())
		// The files that shipped after the walk started are included: a sweep
		// can drop pending refs at a newer generation than the walk's, and the
		// walk then counts their chunks as durable, as they are.
		durable := shippedFiles.update(t)
		for o := int64(0); o < n; o++ {
			key := testKey(testStreamLabels(streamOf[o]))
			skipTo, ok := wm.positions[key]
			for i := range sizes[o] {
				p := position{offset: o, index: i}
				skipped := o < wm.offset || (ok && p.before(skipTo))
				if _, ok := durable[p]; skipped && !ok {
					require.Failf(t, "a restart would skip an entry that is not durable", "W is %d, and the entry at %v is in no shipped file", wm.offset, p)
				}
			}
		}
		return wm, n == records
	}
	for done := false; !done; {
		select {
		case <-pushed:
			done = true
		default:
		}
		check()
		time.Sleep(5 * time.Millisecond)
	}

	// Once everything goes idle, uploads and ships, W reaches the end. The
	// checks run on the test's goroutine, since they fail the test.
	deadline := time.Now().Add(10 * time.Second)
	for {
		wm, all := check()
		if all && wm.offset == records {
			break
		}
		require.True(t, time.Now().Before(deadline), "W stayed at %d, pinned by an %s chunk", wm.offset, wm.pin)
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	wg.Wait()
	f.stop()
}

// testStreamLabels returns the labels of stream i.
func testStreamLabels(i int) labels.Labels {
	return labels.FromStrings("app", "app-"+strconv.Itoa(i))
}

// A shippedIndex holds the positions of the entries in the chunks that the
// shipped files reference, from the lines that
// TestWatermark_EveryEntryBeforeItIsShipped writes. Shipped files never
// change, so it reads each one once.
type shippedIndex struct {
	objects *testutils.InMemoryObjectClient
	writer  *fakeWriter
	files   map[string]struct{}
	durable map[position]struct{}
}

func newShippedIndex(objects *testutils.InMemoryObjectClient, w *fakeWriter) *shippedIndex {
	return &shippedIndex{objects: objects, writer: w, files: map[string]struct{}{}, durable: map[position]struct{}{}}
}

// update reads the files that shipped since the last call, and returns the
// positions of every entry that a shipped file references.
func (x *shippedIndex) update(t *testing.T) map[position]struct{} {
	t.Helper()
	stored, _, err := x.objects.List(context.Background(), "index/", "")
	require.NoError(t, err)
	var uploaded map[string]chunk.Chunk
	for _, obj := range stored {
		if _, ok := x.files[obj.Key]; ok {
			continue
		}
		x.files[obj.Key] = struct{}{}
		if uploaded == nil {
			// A ref is indexed after its upload, so its chunk is here.
			uploaded = map[string]chunk.Chunk{}
			for _, ch := range x.writer.uploaded() {
				uploaded[fmt.Sprintf("%d/%d", ch.Fingerprint, ch.Checksum)] = ch
			}
		}
		series, _ := readShippedFile(t, x.objects, obj.Key)
		for _, s := range series {
			for _, meta := range s.chunks {
				ch, found := uploaded[fmt.Sprintf("%d/%d", s.fp, meta.Checksum)]
				require.True(t, found, "a shipped ref points at an uploaded chunk")
				for _, e := range chunkEntries(t, ch) {
					x.durable[linePosition(t, e.Line)] = struct{}{}
				}
			}
		}
	}
	return x.durable
}

// linePosition returns the position that a line of the positions tests names:
// o<offset>-i<index>-<padding>.
func linePosition(t *testing.T, line string) position {
	t.Helper()
	parts := strings.SplitN(line, "-", 3)
	require.Len(t, parts, 3)
	o, err := strconv.ParseInt(strings.TrimPrefix(parts[0], "o"), 10, 64)
	require.NoError(t, err)
	i, err := strconv.Atoi(strings.TrimPrefix(parts[1], "i"))
	require.NoError(t, err)
	return position{offset: o, index: i}
}

func TestWatermark_CarriesTheStartsPositionsOfStreamsThisRunDidNotSee(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, _, shipped := newPositionsTestBuilder(t, cfg)
	a, c, d := labels.FromStrings("app", "a"), labels.FromStrings("app", "c"), labels.FromStrings("app", "d")
	// The start at 10 resumed with positions for a, c and d.
	b.skips.Store(newSkipMap(map[uint64]position{
		testKey(a): {offset: 11},
		testKey(c): {offset: 12, index: 2},
		testKey(d): {offset: 30},
	}, 10))

	// c's open chunk at 10 holds back W. a got entries after its position, and
	// its chunk is durable, so its own position, after its last record, is
	// past the start's.
	b.offset = 10
	pushEntriesAt(t, b, testNow.Add(cfg.ChunkIdlePeriod), "tenant", c, base, entry(base, "c10")) // offset 10
	b.offset = 20
	pushEntriesAt(t, b, testNow, "tenant", a, base, entry(base, "a20")) // offset 20
	b.sweep(testNow.Add(cfg.ChunkIdlePeriod + time.Second))
	b.takeFinalized(t)
	*shipped = 1

	wm := b.watermark(25, *shipped)
	require.Equal(t, int64(10), wm.offset)
	require.Len(t, wm.positions, 2)
	require.Equal(t, recordEnd(20, 1), wm.positions[testKey(a)], "a's own position, not the start's lower one, which W will pass")
	require.Equal(t, position{offset: 30}, wm.positions[testKey(d)], "the start's, since this run has not seen d yet")
	_, ok := wm.positions[testKey(c)]
	require.False(t, ok, "c's own position is at W, so a restart needs none")

	// Once W passes the start's positions, the walk drops them.
	require.NotNil(t, b.skips.Load())
	b.sweep(testNow.Add(2*cfg.ChunkIdlePeriod + time.Second))
	b.takeFinalized(t)
	wm = b.watermark(31, *shipped)
	require.Equal(t, int64(31), wm.offset)
	require.Nil(t, b.skips.Load())
}
