package chunkbuilder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/backoff"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/grafana/loki/v3/pkg/storage/chunk"

	"github.com/grafana/loki/pkg/push"
)

func TestFlusher_RetriesThenLeavesTheChunksToTheSweep(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.FlushOpBackoff = backoff.Config{MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond, MaxRetries: 2}
	b, _, w, m := newTestFlusher(t, cfg)
	w.failNext(2)

	pushEntries(t, b, "tenant", labels.FromStrings("app", "a"), base, entry(base, "a"))
	b.sweep(testNow.Add(time.Hour))
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.flushOpsDropped) == 1
	}, 10*time.Second, time.Millisecond, "the op fails twice, which uses up its retries")
	require.Equal(t, float64(2), testutil.ToFloat64(m.flushFailures))
	require.Equal(t, float64(1), testutil.ToFloat64(m.flushRetries))
	require.Equal(t, float64(1), testutil.ToFloat64(m.unflushedChunks), "the chunk waits for the next sweep")
	require.Empty(t, w.uploaded())

	b.sweep(testNow.Add(time.Hour))
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.chunksUploaded) == 1
	}, 10*time.Second, time.Millisecond)
	require.Zero(t, testutil.ToFloat64(m.unflushedChunks))
	uploaded := w.uploaded()
	require.Len(t, uploaded, 1)
	require.Equal(t, []string{"a"}, lines(chunkEntries(t, uploaded[0])))
	encoded, err := uploaded[0].Encoded()
	require.NoError(t, err)
	require.Equal(t, float64(len(encoded)), testutil.ToFloat64(m.uploadedBytes))
}

func TestFlusher_StopEndsTheFlushesInProgress(t *testing.T) {
	b, stop, w, m := newTestFlusher(t, testBuilderConfig(t))
	w.blockUntilDone()

	pushEntries(t, b, "tenant", labels.FromStrings("app", "a"), base, entry(base, "a"))
	b.sweep(testNow.Add(time.Hour))
	require.Eventually(t, w.blocked, 10*time.Second, time.Millisecond)

	stop()
	require.Zero(t, testutil.ToFloat64(m.flushFailures), "a flush that stops with the flusher does not fail")
	require.Zero(t, testutil.ToFloat64(m.flushOpsDropped), "a flush that stops with the flusher is not dropped")
	require.Zero(t, testutil.ToFloat64(m.flushQueueLength))
	require.Equal(t, float64(1), testutil.ToFloat64(m.unflushedChunks))
}

func TestFlushRate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queued int
		period time.Duration
		want   rate.Limit
	}{
		{name: "spreads the queued flushes over the period, finishing a little early", queued: 600, period: time.Minute, want: 10.5},
		{name: "keeps the floor of the ingester for tiny queues", queued: 10, period: 30 * time.Second, want: rate.Limit(100.0 / 30)},
		{name: "keeps the floor for an empty queue", queued: 0, period: 10 * time.Second, want: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.InDelta(t, float64(tc.want), float64(flushRate(tc.queued, tc.period)), 1e-9)
		})
	}
}

func TestFlusher_SetsTheFlushRateFromTheQueues(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.FlushCheckPeriod = time.Minute
	m := newMetrics(prometheus.NewRegistry())
	f := newFlusher(cfg, newBuilder(cfg, testSchemaConfig("2020-10-24:v13"), m, log.NewNopLogger()), &fakeWriter{}, m, log.NewNopLogger())
	require.Equal(t, rate.Inf, f.limiter.Limit(), "unlimited until the first sweep, as in ingesters")

	// The workers are not started, so the flushes stay queued.
	for fp := range 600 {
		f.enqueue("tenant", model.Fingerprint(fp), 0)
	}
	f.setFlushRate()
	require.InDelta(t, 10.5, float64(f.limiter.Limit()), 1e-9, "all the queues count")
}

func TestFlusher_EnqueueRaisesTheFlushRate(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.FlushCheckPeriod = time.Minute
	m := newMetrics(prometheus.NewRegistry())
	f := newFlusher(cfg, newBuilder(cfg, testSchemaConfig("2020-10-24:v13"), m, log.NewNopLogger()), &fakeWriter{}, m, log.NewNopLogger())
	f.setFlushRate()
	floor := rate.Limit(minFlushes / time.Minute.Seconds())
	require.Equal(t, floor, f.limiter.Limit(), "a sweep with empty queues sets the floor")

	// The workers are not started, so the flushes stay queued.
	for fp := range 600 {
		f.enqueue("tenant", model.Fingerprint(fp), 0)
		f.enqueue("tenant", model.Fingerprint(fp), 0) // Already queued, so not counted.
	}
	require.InDelta(t, 10.5, float64(f.limiter.Limit()), 1e-9, "a burst flushes over one period, not at the rate of the last sweep")

	// Only a sweep lowers the rate.
	f.limiter.SetLimit(1000)
	f.enqueue("tenant", model.Fingerprint(600), 0)
	require.Equal(t, rate.Limit(1000), f.limiter.Limit())
}

func TestFlusher_WaitsForTheRateLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testBuilderConfig(t)
		cfg.ConcurrentFlushes = 1
		// The floor of the rate is then one flush a minute, so enqueue does not
		// raise the limit below.
		cfg.FlushCheckPeriod = minFlushes * time.Minute
		b, _, w, _ := newTestFlusher(t, cfg)
		b.flusher.limiter.SetLimit(rate.Every(time.Minute))

		pushEntries(t, b, "tenant", labels.FromStrings("app", "a"), base, entry(base, "a"))
		pushEntries(t, b, "tenant", labels.FromStrings("app", "b"), base, entry(base, "b"))
		b.sweep(testNow.Add(time.Hour))
		synctest.Wait()
		require.Len(t, w.uploaded(), 1, "the second flush waits for the limiter")

		time.Sleep(time.Minute - time.Second)
		synctest.Wait()
		require.Len(t, w.uploaded(), 1, "the limiter allows one flush a minute")

		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, w.uploaded(), 2)
	})
}

// TestBuilder_PushesSweepsAndFlushesConcurrently checks, with -race, that
// every entry is uploaded exactly once while pushes, sweeps and flushes of the
// same streams run concurrently.
func TestBuilder_PushesSweepsAndFlushesConcurrently(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize = 1 << 10
	cfg.TargetChunkSize = 4 << 10
	b, _, w, m := newTestFlusher(t, cfg)

	const pushers, entriesPerPusher = 8, 500
	var wg sync.WaitGroup
	for p := range pushers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Two pushers share each stream.
			ls := labels.FromStrings("app", fmt.Sprintf("app-%d", p/2))
			var buf []byte
			for i := range entriesPerPusher {
				e := entry(base.Add(time.Duration(i)*time.Second), fmt.Sprintf("pusher %d entry %d", p, i))
				b.push("tenant", []push.Entry{e}, ls, 0, base, time.Now(), &buf)
			}
		}()
	}
	stopSweeps := make(chan struct{})
	sweeps := make(chan struct{})
	go func() {
		defer close(sweeps)
		for {
			select {
			case <-stopSweeps:
				return
			default:
				// Every open chunk is idle, so each sweep finalizes them all.
				b.sweep(time.Now().Add(cfg.ChunkIdlePeriod + time.Second))
			}
		}
	}()
	wg.Wait()
	close(stopSweeps)
	<-sweeps

	b.sweep(time.Now().Add(cfg.ChunkIdlePeriod + time.Second))
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.unflushedChunks) == 0 && testutil.ToFloat64(m.openChunks) == 0
	}, 10*time.Second, time.Millisecond)

	seen := map[string]int{}
	for _, ch := range w.uploaded() {
		for _, e := range chunkEntries(t, ch) {
			seen[e.Line]++
		}
	}
	require.Len(t, seen, pushers*entriesPerPusher)
	for line, n := range seen {
		require.Equal(t, 1, n, "entry %q is uploaded once", line)
	}
}

// newTestFlusher returns a builder with a v13 schema whose flushes run on
// started flush workers, which upload to a fakeWriter, and a function that
// stops the workers. The test stops them at the latest when it ends.
func newTestFlusher(t *testing.T, cfg Config) (*testBuilder, func(), *fakeWriter, *metrics) {
	t.Helper()
	m := newMetrics(prometheus.NewRegistry())
	b := &testBuilder{builder: newBuilder(cfg, testSchemaConfig("2020-10-24:v13"), m, log.NewNopLogger()), writer: &fakeWriter{}}
	b.blockStores = newPoisonBlockStore(t)
	f := newFlusher(cfg, b.builder, b.writer, m, log.NewNopLogger())
	b.flusher = f
	b.enqueue = f.enqueue
	f.start()
	var once sync.Once
	stop := func() { once.Do(f.stop) }
	t.Cleanup(stop)
	return b, stop, b.writer, m
}

// A fakeWriter keeps the chunks it uploads. It fails the number of uploads
// that failNext sets, and after blockUntilDone it blocks every upload until
// its context ends.
type fakeWriter struct {
	mtx       sync.Mutex
	chunks    []chunk.Chunk
	fails     int
	block     bool
	isBlocked bool
	// onPut, if set, sees every chunk that an upload attempt sends.
	onPut func(chunk.Chunk)
}

func (w *fakeWriter) PutChunks(ctx context.Context, chunks []chunk.Chunk) error {
	w.mtx.Lock()
	if w.block {
		w.isBlocked = true
		w.mtx.Unlock()
		<-ctx.Done()
		return ctx.Err()
	}
	defer w.mtx.Unlock()
	if w.onPut != nil {
		for _, ch := range chunks {
			w.onPut(ch)
		}
	}
	if w.fails > 0 {
		w.fails--
		return errors.New("injected upload failure")
	}
	for _, ch := range chunks {
		// Keep a chunk decoded from the uploaded bytes, as a store holds it,
		// rather than the builder's, whose blocks it releases once flushed.
		encoded, err := ch.Encoded()
		if err != nil {
			return err
		}
		uploaded := chunk.Chunk{ChunkRef: ch.ChunkRef}
		if err := uploaded.Decode(chunk.NewDecodeContext(), bytes.Clone(encoded)); err != nil {
			return err
		}
		w.chunks = append(w.chunks, uploaded)
	}
	return nil
}

func (w *fakeWriter) failNext(n int) {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	w.fails = n
}

func (w *fakeWriter) blockUntilDone() {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	w.block = true
}

func (w *fakeWriter) blocked() bool {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	return w.isBlocked
}

func (w *fakeWriter) uploaded() []chunk.Chunk {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	return append([]chunk.Chunk(nil), w.chunks...)
}
