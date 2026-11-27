package chunkbuilder

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/backoff"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/storage/chunk"
)

func TestProcessor(t *testing.T) {
	now := base.Add(time.Hour)

	t.Run("observes a record that decodes", func(t *testing.T) {
		p, _ := newTestProcessor(t, testBuilderConfig(t))
		rec := flatRecord(t, 0, "tenant-a", `{app="test"}`, base, "line")
		rec.Offset = 7
		rec.Timestamp = now.Add(-90 * time.Second)

		require.NoError(t, p.process(context.Background(), rec, now))

		require.Equal(t, float64(1), testutil.ToFloat64(p.metrics.records))
		require.Equal(t, float64(len(rec.Value)), testutil.ToFloat64(p.metrics.receivedBytes))
		require.Equal(t, float64(7), testutil.ToFloat64(p.metrics.lastOffset))
		require.Equal(t, float64(90), testutil.ToFloat64(p.metrics.consumptionLag))
		require.Zero(t, testutil.ToFloat64(p.metrics.decodeFailures))
		require.Equal(t, float64(1), testutil.ToFloat64(p.metrics.openEntries))
	})

	t.Run("decodes records in both encodings", func(t *testing.T) {
		p, _ := newTestProcessor(t, testBuilderConfig(t))

		require.NoError(t, p.process(context.Background(), flatRecord(t, 0, "tenant-a", `{app="flat"}`, base, "line"), now))
		require.NoError(t, p.process(context.Background(), nestedRecord(t, 0, "tenant-a", `{app="nested"}`, base, "line"), now))

		require.Equal(t, float64(2), testutil.ToFloat64(p.metrics.records))
		require.Zero(t, testutil.ToFloat64(p.metrics.decodeFailures))
		require.Equal(t, float64(2), testutil.ToFloat64(p.metrics.openChunks))
	})

	t.Run("uploads the chunks it finalizes", func(t *testing.T) {
		cfg := testBuilderConfig(t)
		cfg.IdleBytes = 1
		p, w := newTestProcessor(t, cfg)

		// Each record makes the stream before it idle.
		first := flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "a")
		require.NoError(t, p.process(context.Background(), first, now))
		require.Empty(t, w.uploaded())
		require.NoError(t, p.process(context.Background(), flatRecord(t, 0, "tenant-a", `{app="b"}`, base, "b"), now))

		uploaded := w.uploaded()
		require.Len(t, uploaded, 1)
		require.Equal(t, []string{"a"}, lines(chunkEntries(t, uploaded[0])))
		require.Equal(t, float64(1), testutil.ToFloat64(p.metrics.chunksUploaded))
		encoded, err := uploaded[0].Encoded()
		require.NoError(t, err)
		require.Equal(t, float64(len(encoded)), testutil.ToFloat64(p.metrics.uploadedBytes))
	})

	t.Run("counts idleness for records that fail to decode", func(t *testing.T) {
		cfg := testBuilderConfig(t)
		cfg.IdleBytes = 1
		p, w := newTestProcessor(t, cfg)

		require.NoError(t, p.process(context.Background(), flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "a"), now))
		require.NoError(t, p.process(context.Background(), &kgo.Record{Key: []byte("tenant-a"), Value: []byte("invalid data")}, now))
		require.Len(t, w.uploaded(), 1)
	})

	t.Run("retries a failed upload", func(t *testing.T) {
		cfg := testBuilderConfig(t)
		cfg.IdleBytes = 1
		p, w := newTestProcessor(t, cfg)
		w.failNext(2)

		require.NoError(t, p.process(context.Background(), flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "a"), now))
		require.NoError(t, p.process(context.Background(), flatRecord(t, 0, "tenant-a", `{app="b"}`, base, "b"), now))
		require.Len(t, w.uploaded(), 1)
		require.Equal(t, float64(2), testutil.ToFloat64(p.metrics.uploadFailures))
		require.Equal(t, float64(2), testutil.ToFloat64(p.metrics.uploadRetries))
	})

	t.Run("returns an error when the context ends during an upload", func(t *testing.T) {
		cfg := testBuilderConfig(t)
		cfg.IdleBytes = 1
		p, w := newTestProcessor(t, cfg)
		w.failNext(1 << 30)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		require.NoError(t, p.process(ctx, flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "a"), now))
		require.ErrorIs(t, p.process(ctx, flatRecord(t, 0, "tenant-a", `{app="b"}`, base, "b"), now), context.DeadlineExceeded)
		require.Empty(t, w.uploaded())
	})

	for _, tc := range []struct {
		name string
		rec  func(t *testing.T) *kgo.Record
	}{
		{
			name: "data in neither encoding",
			rec: func(_ *testing.T) *kgo.Record {
				return &kgo.Record{Key: []byte("tenant-a"), Value: []byte("invalid data")}
			},
		},
		{
			name: "no data",
			rec: func(_ *testing.T) *kgo.Record {
				return &kgo.Record{Key: []byte("tenant-a")}
			},
		},
		{
			name: "a stream without labels",
			rec: func(t *testing.T) *kgo.Record {
				return flatRecord(t, 0, "tenant-a", `{}`, base, "line")
			},
		},
		{
			name: "labels that do not parse",
			rec: func(t *testing.T) *kgo.Record {
				return flatRecord(t, 0, "tenant-a", `{app=`, base, "line")
			},
		},
		{
			name: "no tenant",
			rec: func(t *testing.T) *kgo.Record {
				return flatRecord(t, 0, "", `{app="test"}`, base, "line")
			},
		},
	} {
		t.Run("counts a decode failure for a record with "+tc.name, func(t *testing.T) {
			p, _ := newTestProcessor(t, testBuilderConfig(t))
			rec := tc.rec(t)
			rec.Offset = 3

			require.NoError(t, p.process(context.Background(), rec, now))

			require.Equal(t, float64(1), testutil.ToFloat64(p.metrics.decodeFailures))
			require.Equal(t, float64(1), testutil.ToFloat64(p.metrics.records), "a record that fails to decode is still consumed")
			require.Equal(t, float64(3), testutil.ToFloat64(p.metrics.lastOffset))
			require.Zero(t, testutil.ToFloat64(p.metrics.openEntries))
		})
	}
}

// newTestProcessor returns a processor that builds chunks with a v13 schema
// and uploads them to a fakeWriter, with no wait between upload attempts.
func newTestProcessor(t *testing.T, cfg Config) (*processor, *fakeWriter) {
	t.Helper()
	m := newMetrics(prometheus.NewRegistry())
	w := &fakeWriter{}
	u := newUploader(w, m, log.NewNopLogger())
	u.backoff = backoff.Config{MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond}
	return newProcessor(newBuilder(cfg, testSchemaConfig("2020-10-24:v13"), m, log.NewNopLogger()), u, m, log.NewNopLogger()), w
}

// A fakeWriter keeps the chunks it uploads, and fails the number of uploads
// that failNext sets.
type fakeWriter struct {
	mtx    sync.Mutex
	chunks []chunk.Chunk
	fails  int
}

func (w *fakeWriter) PutChunks(_ context.Context, chunks []chunk.Chunk) error {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	if w.fails > 0 {
		w.fails--
		return errors.New("injected upload failure")
	}
	w.chunks = append(w.chunks, chunks...)
	return nil
}

func (w *fakeWriter) failNext(n int) {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	w.fails = n
}

func (w *fakeWriter) uploaded() []chunk.Chunk {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	return append([]chunk.Chunk(nil), w.chunks...)
}
