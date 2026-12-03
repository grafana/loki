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
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/config"

	"github.com/grafana/loki/pkg/push"
)

func TestConsumer(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		now := base.Add(time.Hour)

		t.Run("observes a batch", func(t *testing.T) {
			c, _, m := newTestConsumer(t, 1, schemaCfg)
			first := toRecord(flatRecord(t, 0, "tenant-a", `{app="test"}`, base, "a"))
			last := toRecord(flatRecord(t, 0, "tenant-a", `{app="test"}`, base.Add(time.Second), "b"))
			first.Offset, last.Offset = 6, 7
			last.Timestamp = now.Add(-90 * time.Second)

			c.consume(context.Background(), []partition.Record{first, last}, now)

			require.Equal(t, float64(2), testutil.ToFloat64(m.records))
			require.Equal(t, float64(len(first.Content)+len(last.Content)), testutil.ToFloat64(m.receivedBytes))
			require.Equal(t, float64(7), testutil.ToFloat64(m.lastOffset))
			require.Equal(t, int64(8), c.next.Load(), "the offset lag is measured from the offset after the last record")
			require.Equal(t, float64(90), testutil.ToFloat64(m.consumptionLag))
			require.Zero(t, testutil.ToFloat64(m.decodeFailures))
			require.Equal(t, float64(2), testutil.ToFloat64(m.openEntries))
		})

		t.Run("decodes records in both encodings", func(t *testing.T) {
			c, _, m := newTestConsumer(t, 2, schemaCfg)

			c.consume(context.Background(), []partition.Record{
				toRecord(flatRecord(t, 0, "tenant-a", `{app="flat"}`, base, "line")),
				toRecord(nestedRecord(t, 0, "tenant-a", `{app="nested"}`, base, "line")),
			}, now)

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
				c, _, m := newTestConsumer(t, 1, schemaCfg)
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
		for range 20 {
			var batch []partition.Record
			for range 50 {
				app := rng.IntN(10)
				// Out of order by up to 3h, so the max chunk age cuts chunks.
				ts := base.Add(time.Duration(rng.IntN(6*3600)) * time.Second)
				batch = append(batch, toRecord(flatRecord(t, 0, "tenant", fmt.Sprintf(`{app="app-%d"}`, app), ts, randomLine(rng, 60))))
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
	c, err := newConsumerFactory(b.builder, 2, newNext(), m, log.NewNopLogger())(committer, log.NewNopLogger())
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
// builder with schemaCfg.
func newTestConsumer(t *testing.T, workers int, schemaCfg config.SchemaConfig) (*consumer, *testBuilder, *metrics) {
	t.Helper()
	b, m := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
	c, err := newConsumerFactory(b.builder, workers, newNext(), m, log.NewNopLogger())(nil, log.NewNopLogger())
	require.NoError(t, err)
	return c.(*consumer), b, m
}

// newNext returns the next offset to consume before the first record.
func newNext() *atomic.Int64 {
	next := atomic.NewInt64(-1)
	return next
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

// TestConsumer_SkipsTheDurableEntriesOfAStart checks that after a start the
// consumer skips each stream's entries before its position, before it creates
// the stream, so the stream's open chunk starts where it started before, and
// that it drops the records before the next offset.
func TestConsumer_SkipsTheDurableEntriesOfAStart(t *testing.T) {
	c, b, m := newTestConsumer(t, 2, testSchemaConfig("2020-10-24:v13"))
	a, d := labels.FromStrings("app", "a"), labels.FromStrings("app", "d")
	b.skips.Store(newSkipMap(map[uint64]position{
		testKey(a): {offset: 11, index: 1},
		testKey(d): {offset: 12},
	}, 10))
	c.next.Store(10)

	record := func(offset int64, ls labels.Labels, lines ...string) partition.Record {
		entries := make([]push.Entry, len(lines))
		for i, line := range lines {
			entries[i] = entry(base.Add(time.Duration(offset)*time.Minute+time.Duration(i)*time.Second), line)
		}
		recs, err := kafka.EncodeWithTopic(testTopic, 0, "tenant", logproto.Stream{Labels: ls.String(), Entries: entries}, 1<<20)
		require.NoError(t, err)
		require.Len(t, recs, 1)
		recs[0].Offset = offset
		return toRecord(recs[0])
	}
	c.consume(context.Background(), []partition.Record{
		record(9, a, "a9"), // Before the next offset.
		record(10, a, "a10"),
		record(11, a, "a11-0", "a11-1", "a11-2"),
		record(11, d, "d11"),
		record(12, d, "d12"),
	}, testNow)

	require.Equal(t, 2.0, testutil.ToFloat64(m.replaySkippedRecords), "a's record at 10 and d's at 11 are durable")
	require.Equal(t, 3.0, testutil.ToFloat64(m.replaySkippedEntries), "a10, a11-0 and d11")
	require.Equal(t, int64(13), c.next.Load())
	var got []string
	for _, ch := range finalizeAll(t, b) {
		got = append(got, lines(chunkEntries(t, ch))...)
	}
	require.ElementsMatch(t, []string{"a11-1", "a11-2", "d12"}, got)
	s := b.tenants["tenant"].streams
	for _, st := range s {
		if labels.Equal(st.labels, a) {
			require.Equal(t, recordEnd(11, 3), st.next)
		}
	}
}
