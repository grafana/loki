package chunkbuilder

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/storage/config"
)

func TestConsumer(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		now := base.Add(time.Hour)

		t.Run("observes a batch", func(t *testing.T) {
			c, _, m := newTestConsumerAt(t, 1, schemaCfg, 6)
			first := toRecord(flatRecord(t, 0, "tenant-a", `{app="test"}`, base, "a"))
			last := toRecord(flatRecord(t, 0, "tenant-a", `{app="test"}`, base.Add(time.Second), "b"))
			first.Offset, last.Offset = 6, 7
			last.Timestamp = now.Add(-90 * time.Second)

			c.consume(context.Background(), []partition.Record{first, last}, now)

			require.Equal(t, float64(2), testutil.ToFloat64(m.records))
			require.Equal(t, float64(len(first.Content)+len(last.Content)), testutil.ToFloat64(m.receivedBytes))
			require.Equal(t, float64(7), testutil.ToFloat64(m.lastOffset))
			require.Equal(t, int64(8), c.pos.next.Load(), "the offset lag is measured from the offset after the last record")
			require.Equal(t, int64(len(first.Content)+len(last.Content)), c.pos.consumed.Load())
			require.Equal(t, float64(90), testutil.ToFloat64(m.consumptionLag))
			require.Zero(t, testutil.ToFloat64(m.decodeFailures))
			require.Equal(t, float64(2), testutil.ToFloat64(m.openEntries))
		})

		t.Run("decodes records in both encodings", func(t *testing.T) {
			c, _, m := newTestConsumer(t, 2, schemaCfg)

			c.consume(context.Background(), numbered(0,
				toRecord(flatRecord(t, 0, "tenant-a", `{app="flat"}`, base, "line")),
				toRecord(nestedRecord(t, 0, "tenant-a", `{app="nested"}`, base, "line")),
			), now)

			require.Equal(t, float64(2), testutil.ToFloat64(m.records))
			require.Zero(t, testutil.ToFloat64(m.decodeFailures))
			require.Equal(t, float64(2), testutil.ToFloat64(m.openChunks))
		})

		for _, tc := range []struct {
			name string
			rec  func(t *testing.T) partition.Record
		}{
			{
				name: "data in neither encoding",
				rec: func(_ *testing.T) partition.Record {
					return partition.Record{TenantID: "tenant-a", Content: []byte("invalid data")}
				},
			},
			{
				name: "no data",
				rec: func(_ *testing.T) partition.Record {
					return partition.Record{TenantID: "tenant-a"}
				},
			},
			{
				name: "a stream without labels",
				rec: func(t *testing.T) partition.Record {
					return toRecord(flatRecord(t, 0, "tenant-a", `{}`, base, "line"))
				},
			},
			{
				name: "labels that do not parse",
				rec: func(t *testing.T) partition.Record {
					return toRecord(flatRecord(t, 0, "tenant-a", `{app=`, base, "line"))
				},
			},
			{
				name: "no tenant",
				rec: func(t *testing.T) partition.Record {
					return toRecord(flatRecord(t, 0, "", `{app="test"}`, base, "line"))
				},
			},
		} {
			t.Run("counts a decode failure for a record with "+tc.name, func(t *testing.T) {
				c, _, m := newTestConsumerAt(t, 1, schemaCfg, 3)
				rec := tc.rec(t)
				rec.Offset = 3

				c.consume(context.Background(), []partition.Record{rec}, now)

				require.Equal(t, float64(1), testutil.ToFloat64(m.decodeFailures))
				require.Equal(t, float64(1), testutil.ToFloat64(m.records), "a record that fails to decode is still consumed")
				require.Equal(t, float64(3), testutil.ToFloat64(m.lastOffset))
				require.Zero(t, testutil.ToFloat64(m.openEntries))
			})
		}
	})
}

// TestConsumer_BuildsTheSameChunksWithAnyNumberOfWorkers checks that workers
// keep each stream's records in offset order: the cuts of a stream's chunks
// depend on the order of its entries.
func TestConsumer_BuildsTheSameChunksWithAnyNumberOfWorkers(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		rng := rand.New(rand.NewPCG(7, 8))
		var batches [][]partition.Record
		var offset int64
		for range 20 {
			var batch []partition.Record
			for range 50 {
				app := rng.IntN(10)
				// Out of order by up to 3h, so the max chunk age cuts chunks.
				ts := base.Add(time.Duration(rng.IntN(6*3600)) * time.Second)
				rec := toRecord(flatRecord(t, 0, "tenant", fmt.Sprintf(`{app="app-%d"}`, app), ts, randomLine(rng, 60)))
				rec.Offset = offset
				offset++
				batch = append(batch, rec)
			}
			batches = append(batches, batch)
		}

		build := func(workers int) map[string][]byte {
			c, b, _ := newTestConsumer(t, workers, schemaCfg)
			for _, batch := range batches {
				c.consume(context.Background(), batch, testNow)
			}
			schemaCfg := b.schemaCfg
			out := map[string][]byte{}
			for _, ch := range append(b.takeFinalized(t), finalizeAll(t, b)...) {
				encoded, err := ch.Encoded()
				require.NoError(t, err)
				out[schemaCfg.ExternalKey(ch.ChunkRef)] = encoded
			}
			return out
		}

		one := build(1)
		require.Greater(t, len(one), 10)
		require.Equal(t, one, build(8))
	})
}

func TestConsumer_NeverCommits(t *testing.T) {
	b, m := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v14"))
	committer := &failingCommitter{t: t}
	c, err := newConsumerFactory(b.builder, 2, newPosition(0), failTest(t), m, log.NewNopLogger())(committer, log.NewNopLogger())
	require.NoError(t, err)

	records := make(chan []partition.Record)
	wait := c.Start(context.Background(), records)
	records <- []partition.Record{toRecord(flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "a"))}
	close(records)
	wait()
	require.Equal(t, float64(1), testutil.ToFloat64(m.openEntries))
}

func TestConsumer_DropsBatchesOnceStopping(t *testing.T) {
	c, _, m := newTestConsumer(t, 1, testSchemaConfig("2020-10-24:v14"))
	ctx, cancel := context.WithCancel(context.Background())
	records := make(chan []partition.Record)
	wait := c.Start(ctx, records)
	cancel()

	// The reader may still send the batch it fetched before it saw ctx end.
	records <- []partition.Record{toRecord(flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "a"))}
	close(records)
	wait()
	require.Zero(t, testutil.ToFloat64(m.records))
}

// newTestConsumer returns a consumer with workers that pushes to a test
// builder with schemaCfg, from offset 0.
func newTestConsumer(t *testing.T, workers int, schemaCfg config.SchemaConfig) (*consumer, *testBuilder, *metrics) {
	t.Helper()
	return newTestConsumerAt(t, workers, schemaCfg, 0)
}

// newTestConsumerAt returns newTestConsumer from offset next. A gap in the
// offsets fails the test.
func newTestConsumerAt(t *testing.T, workers int, schemaCfg config.SchemaConfig, next int64) (*consumer, *testBuilder, *metrics) {
	t.Helper()
	b, m := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
	c, err := newConsumerFactory(b.builder, workers, newPosition(next), failTest(t), m, log.NewNopLogger())(nil, log.NewNopLogger())
	require.NoError(t, err)
	return c.(*consumer), b, m
}

// failTest returns a consumer's fail function that fails the test.
func failTest(t *testing.T) func(error) {
	return func(err error) {
		t.Errorf("the consumer failed: %v", err)
	}
}

// numbered returns recs with the offsets from from on, as one fetch of the
// partition holds them.
func numbered(from int64, recs ...partition.Record) []partition.Record {
	for i := range recs {
		recs[i].Offset = from + int64(i)
	}
	return recs
}

// toRecord returns rec as the reader service passes it to consumers.
func toRecord(rec *kgo.Record) partition.Record {
	return partition.Record{
		Ctx:       context.Background(),
		TenantID:  string(rec.Key),
		Content:   rec.Value,
		Offset:    rec.Offset,
		Timestamp: rec.Timestamp,
	}
}

// A failingCommitter fails the test on any commit.
type failingCommitter struct {
	t   *testing.T
	mtx sync.Mutex
}

func (c *failingCommitter) Commit(_ context.Context, offset int64) error {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.t.Errorf("the chunk-builder committed offset %d", offset)
	return nil
}

func (c *failingCommitter) EnqueueOffset(offset int64) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.t.Errorf("the chunk-builder enqueued offset %d", offset)
}

func TestConsumer_DropsTheRecordsBeforeTheNextOffset(t *testing.T) {
	c, _, m := newTestConsumerAt(t, 1, testSchemaConfig("2020-10-24:v14"), 5)
	// The consumer group's offset fell behind the checkpoint, so the reader
	// returns records that the checkpoint already holds.
	batch := numbered(3,
		toRecord(flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "held")),
		toRecord(flatRecord(t, 0, "tenant-a", `{app="a"}`, base.Add(time.Second), "held too")),
		toRecord(flatRecord(t, 0, "tenant-a", `{app="a"}`, base.Add(2*time.Second), "new")),
	)
	c.consume(context.Background(), batch, testNow)

	require.Equal(t, float64(1), testutil.ToFloat64(m.records))
	require.Equal(t, float64(1), testutil.ToFloat64(m.openEntries))
	require.Equal(t, int64(6), c.pos.next.Load())
	require.Equal(t, int64(len(batch[2].Content)), c.pos.consumed.Load())

	// A batch that the checkpoint holds whole changes nothing.
	c.consume(context.Background(), batch[:2], testNow)
	require.Equal(t, float64(1), testutil.ToFloat64(m.records))
	require.Equal(t, int64(6), c.pos.next.Load())
}

func TestConsumer_FailsOnAGapInTheOffsets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offsets []int64
		want    string
	}{
		{name: "before the batch", offsets: []int64{7, 8}, want: "the partition reader returned offset 7 where offset 5 was next, so records are missing"},
		{name: "in the batch", offsets: []int64{5, 7}, want: "the partition reader returned offset 7 where offset 6 was next, so records are missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v14"))
			var failures []error
			pos := newPosition(5)
			cs, err := newConsumerFactory(b.builder, 1, pos, func(err error) { failures = append(failures, err) }, m, log.NewNopLogger())(nil, log.NewNopLogger())
			require.NoError(t, err)
			c := cs.(*consumer)

			batch := make([]partition.Record, 0, len(tc.offsets))
			for _, o := range tc.offsets {
				rec := toRecord(flatRecord(t, 0, "tenant-a", `{app="a"}`, base, fmt.Sprintf("line %d", o)))
				rec.Offset = o
				batch = append(batch, rec)
			}
			c.consume(context.Background(), batch, testNow)
			// Once failed, the consumer drops every record, so the builder
			// stays at the next offset that a checkpoint can hold.
			c.consume(context.Background(), numbered(5, toRecord(flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "after"))), testNow)

			require.Len(t, failures, 1)
			require.EqualError(t, failures[0], tc.want)
			require.Zero(t, testutil.ToFloat64(m.records))
			require.Zero(t, testutil.ToFloat64(m.openEntries))
			require.Equal(t, int64(5), pos.next.Load())
		})
	}
}

func TestConsumer_NotifiesAfterEachBatch(t *testing.T) {
	b, m := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v14"))
	pos := newPosition(0)
	var notified int
	pos.notify = func() { notified++ }
	cs, err := newConsumerFactory(b.builder, 1, pos, failTest(t), m, log.NewNopLogger())(nil, log.NewNopLogger())
	require.NoError(t, err)
	c := cs.(*consumer)

	c.consume(context.Background(), numbered(0, toRecord(flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "a"))), testNow)
	c.consume(context.Background(), numbered(1, toRecord(flatRecord(t, 0, "tenant-a", `{app="a"}`, base, "b"))), testNow)
	require.Equal(t, 2, notified)
}
