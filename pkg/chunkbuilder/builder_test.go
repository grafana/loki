package chunkbuilder

import (
	"context"
	"flag"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/logproto"
	logqllog "github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/types"
	"github.com/grafana/loki/v3/pkg/util/constants"

	"github.com/grafana/loki/pkg/push"
)

// base is the timestamp of the first entry of most tests.
var base = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

func TestBuilder_FinalizesFullChunks(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		cfg := testBuilderConfig(t)
		cfg.BlockSize = 1 << 10
		cfg.TargetChunkSize = 4 << 10
		b, m := newTestBuilder(t, cfg, schemaCfg)

		ls := labels.FromStrings("app", "a")
		rng := rand.New(rand.NewPCG(1, 2))
		const n = 500
		for i := range n {
			// Random lines compress badly, so few fit in a chunk.
			pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*time.Second), randomLine(rng, 100)))
		}

		chunks := b.takeFinalized(t)
		require.Greater(t, len(chunks), 1)
		require.Equal(t, float64(len(chunks)), testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeFull)))
		total := 0
		for _, ch := range chunks {
			entries := chunkEntries(t, ch)
			total += len(entries)
			encoded, err := ch.Encoded()
			require.NoError(t, err)
			require.LessOrEqual(t, len(encoded), cfg.TargetChunkSize+1<<10, "a full chunk stays close to the target size")
		}
		require.Equal(t, n, total+int(testutil.ToFloat64(m.openEntries)), "every entry is in a finalized chunk or the open one")
		require.Equal(t, float64(1), testutil.ToFloat64(m.openChunks))
	})
}

func TestBuilder_KeepsOutOfOrderEntriesInTheOpenChunk(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		b, m := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
		ls := labels.FromStrings("app", "a")

		// Every entry is within an hour of the newest one.
		offsets := []time.Duration{0, 50 * time.Minute, 10 * time.Minute, 59 * time.Minute, 5 * time.Minute, 30 * time.Minute}
		for _, o := range offsets {
			pushEntries(t, b, "tenant", ls, base, entry(base.Add(o), fmt.Sprintf("line at %s", o)))
		}
		require.Empty(t, b.takeFinalized(t))
		require.Equal(t, float64(1), testutil.ToFloat64(m.openChunks))
		require.Equal(t, float64(len(offsets)), testutil.ToFloat64(m.openEntries))
		require.Zero(t, testutil.ToFloat64(m.lateEntries))

		ch := finalizeAll(t, b)[0]
		entries := chunkEntries(t, ch)
		require.Len(t, entries, len(offsets))
		for i := 1; i < len(entries); i++ {
			require.True(t, entries[i-1].Timestamp.Before(entries[i].Timestamp), "Close orders the entries")
		}
		require.Equal(t, model.TimeFromUnixNano(base.UnixNano()), ch.From)
		require.Equal(t, model.TimeFromUnixNano(base.Add(59*time.Minute).UnixNano()), ch.Through)
	})
}

func TestBuilder_FinalizesBeforeTheMaxChunkAge(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		b, m := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
		ls := labels.FromStrings("app", "a")

		pushEntries(t, b, "tenant", ls, base, entry(base, "a"), entry(base.Add(time.Hour), "b"))
		// Exactly the max chunk age fits.
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(2*time.Hour), "c"))
		require.Empty(t, b.takeFinalized(t))

		// One nanosecond more does not.
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(2*time.Hour+time.Nanosecond), "d"))
		chunks := b.takeFinalized(t)
		require.Len(t, chunks, 1)
		require.Equal(t, float64(1), testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeMaxAge)))
		require.Equal(t, []string{"a", "b", "c"}, lines(chunkEntries(t, chunks[0])))
		require.Equal(t, float64(1), testutil.ToFloat64(m.openEntries), "the entry that did not fit starts the next chunk")
	})
}

func TestBuilder_FinalizesAtASchemaBoundary(t *testing.T) {
	schemaCfg := testSchemaConfig("2020-10-24:v13", "2024-01-02:v14")
	b, m := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
	ls := labels.FromStrings("app", "a")
	metadata := push.LabelsAdapter{{Name: "trace_id", Value: "1"}}

	boundary := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	pushEntries(t, b, "tenant", ls, base,
		entryWithMetadata(boundary.Add(-time.Hour), "v13 a", metadata),
		entryWithMetadata(boundary.Add(-time.Minute), "v13 b", metadata),
		entryWithMetadata(boundary.Add(time.Minute), "v14 a", metadata),
	)
	chunks := b.takeFinalized(t)
	require.Len(t, chunks, 1)
	require.Equal(t, float64(1), testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeSchemaPeriod)))
	require.Equal(t, []string{"v13 a", "v13 b"}, lines(chunkEntries(t, chunks[0])))
	require.Equal(t, "v13", schemaFor(t, schemaCfg, chunks[0]))

	chunks = finalizeAll(t, b)
	require.Len(t, chunks, 1)
	require.Equal(t, "v14", schemaFor(t, schemaCfg, chunks[0]))
	for _, ch := range chunks {
		require.Equal(t, chunkenc.ChunkFormatV4, chunkFormat(t, ch))
		entries := chunkEntries(t, ch)
		require.Equal(t, []string{"v14 a"}, lines(entries))
		require.Equal(t, metadata, entries[0].StructuredMetadata, "V4 chunks keep structured metadata")
	}
	require.Zero(t, testutil.ToFloat64(m.structuredMetadataDropped))
}

func TestBuilder_SweepFinalizesIdleChunks(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		cfg := testBuilderConfig(t)
		b, m := newTestBuilder(t, cfg, schemaCfg)
		quiet, busy := labels.FromStrings("app", "quiet"), labels.FromStrings("app", "busy")

		pushEntriesAt(t, b, testNow, "tenant", quiet, base, entry(base, "quiet"))
		pushEntriesAt(t, b, testNow.Add(20*time.Minute), "tenant", busy, base, entry(base, "busy"))

		b.sweep(testNow.Add(cfg.ChunkIdlePeriod))
		require.Empty(t, b.takeFinalized(t), "a chunk exactly the idle period old is not idle yet, as in ingesters")

		b.sweep(testNow.Add(cfg.ChunkIdlePeriod + time.Second))
		chunks := b.takeFinalized(t)
		require.Len(t, chunks, 1)
		require.Equal(t, []string{"quiet"}, lines(chunkEntries(t, chunks[0])))
		require.Equal(t, float64(1), testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeIdle)))
		require.Zero(t, testutil.ToFloat64(m.unflushedChunks))
		require.Len(t, b.tenants["tenant"].streams, 2, "the next sweep removes the flushed stream")

		b.sweep(testNow.Add(cfg.ChunkIdlePeriod + 2*time.Second))
		require.Len(t, b.tenants["tenant"].streams, 1, "a stream without chunks is removed")
		require.True(t, b.tenants["tenant"].labelsForFP(model.Fingerprint(chunks[0].Fingerprint)).IsEmpty(), "nothing keeps the labels of a removed stream, as in ingesters")
		require.Equal(t, float64(1), testutil.ToFloat64(m.openChunks), "the busy stream keeps its open chunk")

		// Without a collision, the removed stream gets the same fingerprint when
		// it comes back: the hash of its labels.
		pushEntriesAt(t, b, testNow.Add(time.Hour), "tenant", quiet, base, entry(base.Add(time.Minute), "quiet again"))
		again := finalizeAll(t, b)
		require.Len(t, again, 2)
		for _, ch := range again {
			if ch.Metric.Get("app") == "quiet" {
				require.Equal(t, chunks[0].Fingerprint, ch.Fingerprint)
			}
		}
	})
}

func TestBuilder_HasOneOpenChunkPerStream(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		cfg := testBuilderConfig(t)
		cfg.BlockSize = 1 << 10
		cfg.TargetChunkSize = 4 << 10
		b, m := newTestBuilder(t, cfg, schemaCfg)

		rng := rand.New(rand.NewPCG(3, 4))
		for i := range 2000 {
			ls := labels.FromStrings("app", fmt.Sprintf("app-%d", rng.IntN(5)))
			// Out of order by up to 3h, so some entries are late and cut chunks.
			ts := base.Add(time.Duration(i)*time.Second - time.Duration(rng.IntN(3*3600))*time.Second)
			pushEntries(t, b, "tenant", ls, base, entry(ts, randomLine(rng, 50)))
			if i%100 == 0 {
				b.takeFinalized(t)
			}

			heads := 0
			for _, s := range b.tenants["tenant"].streams {
				for j, c := range s.chunks {
					if !c.closed {
						require.Equal(t, len(s.chunks)-1, j, "the open chunk comes after the finalized ones")
						heads++
					}
				}
			}
			require.Equal(t, float64(heads), testutil.ToFloat64(m.openChunks))
			require.Equal(t, len(b.tenants["tenant"].streams), heads, "every stream has its open chunk")
		}
		require.Positive(t, testutil.ToFloat64(m.lateEntries))
	})
}

func TestBuilder_KeepsLateEntries(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		b, m := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
		ls := labels.FromStrings("app", "a")

		pushEntries(t, b, "tenant", ls, base, entry(base.Add(90*time.Minute), "newest"))
		// More than half of the max chunk age behind the newest entry.
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(29*time.Minute), "late"))
		require.Equal(t, float64(1), testutil.ToFloat64(m.lateEntries))

		chunks := finalizeAll(t, b)
		require.Len(t, chunks, 1)
		require.Equal(t, []string{"late", "newest"}, lines(chunkEntries(t, chunks[0])))
	})
}

func TestBuilder_CountsLateEntriesOnlyWhenStored(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		b, m := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
		ls := labels.FromStrings("app", "a")

		late := entry(base.Add(29*time.Minute), "late")
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(90*time.Minute), "newest"), late, entry(base.Add(91*time.Minute), "newer"))
		// The stream's last entry is not the late one, so only the head block
		// recognizes this copy as a duplicate.
		pushEntries(t, b, "tenant", ls, base, late)

		require.Equal(t, float64(1), testutil.ToFloat64(m.lateEntries), "the discarded copy is not late")
		require.Equal(t, float64(1), testutil.ToFloat64(m.discardedEntries.WithLabelValues(discardDuplicate)))
		require.Equal(t, float64(3), testutil.ToFloat64(m.openEntries))
	})
}

func TestBuilder_SkipsEntriesThatFailToAppend(t *testing.T) {
	// The schema version does not parse, so no chunk can be created for it.
	b, m := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v13", "2024-01-02:vX"))
	ls := labels.FromStrings("app", "a")

	pushEntries(t, b, "tenant", ls, base, entry(base, "kept"), entry(base.Add(24*time.Hour), "skipped"), entry(base.Add(time.Second), "kept too"))
	require.Equal(t, float64(1), testutil.ToFloat64(m.appendFailures))

	var got [][]string
	for _, ch := range finalizeAll(t, b) {
		got = append(got, lines(chunkEntries(t, ch)))
	}
	// The skipped entry still finalized the chunk before it, since it belongs
	// to another schema period.
	require.Equal(t, [][]string{{"kept"}, {"kept too"}}, got, "the entries before and after the failure are kept")
}

func TestBuilder_ReleasesFlushedChunks(t *testing.T) {
	b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v14"))
	ls := labels.FromStrings("app", "a")

	// The max chunk age finalizes two chunks, which wait for their flush.
	for i := range 3 {
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*3*time.Hour), "line"))
	}
	var s *stream
	for _, st := range b.tenants["tenant"].streams {
		s = st
	}
	require.Len(t, s.chunks, 3)
	require.Len(t, b.takeFinalized(t), 2)

	require.Len(t, s.chunks, 1, "the open chunk")
	for i, c := range s.chunks[len(s.chunks):cap(s.chunks)] {
		require.Nil(t, c, "slot %d past the end still holds a flushed chunk", len(s.chunks)+i)
	}
}

func TestBuilder_DiscardsOpenAndUnflushedChunks(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		b, m := newTestBuilder(t, testBuilderConfig(t), schemaCfg)

		pushEntries(t, b, "tenant", labels.FromStrings("app", "a"), base, entry(base, "a"))
		pushEntries(t, b, "tenant", labels.FromStrings("app", "b"), base, entry(base, "b"), entry(base.Add(3*time.Hour), "b"))
		open, unflushed := b.discard()
		require.Equal(t, 2, open)
		require.Equal(t, 1, unflushed, "max_age finalized the first chunk of b")
		for _, g := range []prometheus.Gauge{m.openChunks, m.openEntries, m.openBytes, m.unflushedChunks, m.unflushedBytes} {
			require.Zero(t, testutil.ToFloat64(g))
		}
		require.Empty(t, b.tenants)
	})
}

func TestBuilder_DiscardsEntries(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		t.Run("before the first schema period", func(t *testing.T) {
			b, m := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
			ls := labels.FromStrings("app", "a")

			pushEntries(t, b, "tenant", ls, base, entry(time.Date(2020, 10, 23, 23, 0, 0, 0, time.UTC), "too old"))
			require.Equal(t, float64(1), testutil.ToFloat64(m.discardedEntries.WithLabelValues(discardBeforeFirstPeriod)))
			require.Empty(t, b.tenants["tenant"].streams, "no stream without an entry")
			require.Zero(t, testutil.ToFloat64(m.openChunks))
		})

		t.Run("equal to the entry before it", func(t *testing.T) {
			b, m := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
			ls := labels.FromStrings("app", "a")

			e := entry(base, "same")
			pushEntries(t, b, "tenant", ls, base, e, e)
			pushEntries(t, b, "tenant", ls, base, e)
			require.Equal(t, float64(2), testutil.ToFloat64(m.discardedEntries.WithLabelValues(discardDuplicate)))
			require.Equal(t, float64(1), testutil.ToFloat64(m.openEntries))
		})
	})
}

func TestBuilder_ChunkContents(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		b, _ := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
		ls := labels.FromStrings("app", "a", "env", "prod")

		pushEntries(t, b, "tenant", ls, base, entry(base, "line"))
		ch := finalizeAll(t, b)[0]

		require.Equal(t, "tenant", ch.UserID)
		require.Equal(t, "logs", ch.Metric.Get(model.MetricNameLabel))
		require.True(t, labels.Equal(ls, labels.NewBuilder(ch.Metric).Del(model.MetricNameLabel).Labels()), "the stream labels plus the metric name")
		fp, _ := ls.HashWithoutLabels(nil)
		require.Equal(t, fp, ch.Fingerprint, "no collision, so the fingerprint is the hash of the labels, as in ingesters")
		require.Zero(t, ch.IngestedAt)
	})
}

func TestBuilder_IngestedAt(t *testing.T) {
	recordTime := base.Add(48 * time.Hour)
	backfill := labels.FromStrings("app", "a", constants.BackfillLabel, "true")
	live := labels.FromStrings("app", "a")

	for _, tc := range []struct {
		name     string
		schema   string
		ls       labels.Labels
		expected model.Time
	}{
		{name: "a backfill stream on v14", schema: "2020-10-24:v14", ls: backfill, expected: model.TimeFromUnixNano(recordTime.UnixNano())},
		{name: "a live stream on v14", schema: "2020-10-24:v14", ls: live},
		{name: "a backfill stream on v13", schema: "2020-10-24:v13", ls: backfill},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig(tc.schema))
			pushEntries(t, b, "tenant", tc.ls, recordTime.Add(-time.Hour), entry(base, "a"))
			pushEntries(t, b, "tenant", tc.ls, recordTime, entry(base.Add(time.Second), "b"))
			require.Equal(t, tc.expected, finalizeAll(t, b)[0].IngestedAt, "the newest record timestamp of the chunk")
		})
	}
}

// TestBuilder_IsDeterministic checks that the same entries build the same
// chunks: a restart that consumes the same records again must upload the same
// objects under the same keys.
func TestBuilder_IsDeterministic(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize = 2 << 10
	cfg.TargetChunkSize = 8 << 10
	schemaCfg := testSchemaConfig("2020-10-24:v13", "2024-01-01T01:30:00Z:v14")

	// Several streams, out of order, with structured metadata, crossing a
	// schema boundary and the max chunk age, with a few late entries.
	rng := rand.New(rand.NewPCG(5, 6))
	type input struct {
		ls      labels.Labels
		entries []push.Entry
	}
	var inputs []input
	for s := range 4 {
		in := input{ls: labels.FromStrings("app", fmt.Sprintf("app-%d", s))}
		for i := range 600 {
			ts := base.Add(time.Duration(i)*20*time.Second - time.Duration(rng.IntN(5400))*time.Second)
			in.entries = append(in.entries, entryWithMetadata(ts, randomLine(rng, 80), push.LabelsAdapter{{Name: "i", Value: fmt.Sprint(i)}}))
		}
		inputs = append(inputs, in)
	}

	build := func(t *testing.T, perRecord int) map[string][]byte {
		b, _ := newTestBuilder(t, cfg, schemaCfg)
		for start := 0; start < 600; start += perRecord {
			for _, in := range inputs {
				pushEntries(t, b, "tenant", in.ls, base, in.entries[start:min(start+perRecord, 600)]...)
			}
		}
		out := map[string][]byte{}
		for _, ch := range append(b.takeFinalized(t), finalizeAll(t, b)...) {
			encoded, err := ch.Encoded()
			require.NoError(t, err)
			key := schemaCfg.ExternalKey(ch.ChunkRef)
			require.NotContains(t, out, key)
			out[key] = encoded
		}
		return out
	}

	first := build(t, 50)
	require.Greater(t, len(first), 8)
	require.Equal(t, first, build(t, 50), "the same records")
	require.Equal(t, first, build(t, 7), "the same entries in other records")
}

// testSchemas are the schema versions that the chunk-builders run with.
var testSchemas = []string{"v13", "v14"}

// forEachSchema runs test as a subtest for each of testSchemas, with a schema
// config of one period of that version.
func forEachSchema(t *testing.T, test func(t *testing.T, schemaCfg config.SchemaConfig)) {
	t.Helper()
	for _, version := range testSchemas {
		t.Run(version, func(t *testing.T) {
			test(t, testSchemaConfig("2020-10-24:"+version))
		})
	}
}

// testBuilderConfig returns a valid config with the default chunk settings.
func testBuilderConfig(t *testing.T) Config {
	t.Helper()
	var cfg Config
	cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
	cfg.Topic = testTopic
	require.NoError(t, cfg.Validate())
	return cfg
}

// testNow is the wall-clock time at which the tests push entries.
var testNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// A testBuilder is a builder whose flushes run synchronously in
// takeFinalized, and upload to a fakeWriter.
type testBuilder struct {
	*builder
	flusher *flusher
	writer  *fakeWriter

	mtx sync.Mutex
	ops []*flushOp
	// offset is the offset of the next record that pushEntries pushes.
	offset int64
}

func newTestBuilder(t *testing.T, cfg Config, schemaCfg config.SchemaConfig) (*testBuilder, *metrics) {
	t.Helper()
	m := newMetrics(prometheus.NewRegistry())
	b := &testBuilder{builder: newBuilder(cfg, schemaCfg, m, log.NewNopLogger()), writer: &fakeWriter{}}
	// Every test reads blocks through a store that poisons the released
	// ones, so a read after a release shows.
	b.blockStores = newPoisonBlockStore(t)
	b.flusher = newFlusher(cfg, b.builder, b.writer, m, log.NewNopLogger())
	b.enqueue = func(tenant string, fp model.Fingerprint, from model.Time) {
		b.mtx.Lock()
		defer b.mtx.Unlock()
		b.ops = append(b.ops, &flushOp{from: from, tenant: tenant, fp: fp})
	}
	return b, m
}

// takeFinalized flushes the streams queued since the last call, and returns
// the chunks that they upload.
func (b *testBuilder) takeFinalized(t *testing.T) []chunk.Chunk {
	t.Helper()
	b.mtx.Lock()
	ops := b.ops
	b.ops = nil
	b.mtx.Unlock()
	before := len(b.writer.uploaded())
	for _, op := range ops {
		require.NoError(t, b.flusher.flushStream(context.Background(), op))
	}
	return b.writer.uploaded()[before:]
}

// testSchemaConfig returns a TSDB schema config with a period for each
// "<from>:<schema>", where from is YYYY-MM-DD or RFC3339.
func testSchemaConfig(periods ...string) config.SchemaConfig {
	var cfg config.SchemaConfig
	for _, p := range periods {
		i := strings.LastIndex(p, ":")
		from, err := time.Parse(time.DateOnly, p[:i])
		if err != nil {
			from, err = time.Parse(time.RFC3339, p[:i])
			if err != nil {
				panic(err)
			}
		}
		cfg.Configs = append(cfg.Configs, config.PeriodConfig{
			From:       config.DayTime{Time: model.TimeFromUnixNano(from.UnixNano())},
			IndexType:  types.IndexTypeTSDB,
			ObjectType: types.StorageTypeFileSystem,
			Schema:     p[i+1:],
			IndexTables: config.IndexPeriodicTableConfig{
				// The default index path prefix, which Loki sets when it loads
				// a schema config.
				PathPrefix:          "index/",
				PeriodicTableConfig: config.PeriodicTableConfig{Prefix: "index_", Period: 24 * time.Hour},
			},
		})
	}
	return cfg
}

// pushEntries pushes entries as one record of recordTime at testNow, as the
// consumer does after it decodes a record.
func pushEntries(t *testing.T, b *testBuilder, tenant string, ls labels.Labels, recordTime time.Time, entries ...push.Entry) {
	t.Helper()
	pushEntriesAt(t, b, testNow, tenant, ls, recordTime, entries...)
}

// pushEntriesAt pushes entries as one record of recordTime at now.
func pushEntriesAt(t *testing.T, b *testBuilder, now time.Time, tenant string, ls labels.Labels, recordTime time.Time, entries ...push.Entry) {
	t.Helper()
	var buf []byte
	b.push(tenant, append([]push.Entry(nil), entries...), ls, b.offset, recordTime, now, &buf)
	b.offset++
}

// finalizeAll sweeps once every open chunk is idle, and returns every chunk
// that is not flushed yet.
func finalizeAll(t *testing.T, b *testBuilder) []chunk.Chunk {
	t.Helper()
	b.sweep(testNow.Add(100 * 365 * 24 * time.Hour))
	return b.takeFinalized(t)
}

func entry(ts time.Time, line string) push.Entry {
	return push.Entry{Timestamp: ts, Line: line}
}

func entryWithMetadata(ts time.Time, line string, metadata push.LabelsAdapter) push.Entry {
	return push.Entry{Timestamp: ts, Line: line, StructuredMetadata: metadata}
}

func randomLine(rng *rand.Rand, n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[rng.IntN(len(alphabet))]
	}
	return string(b)
}

// chunkEntries returns the entries of a chunk, in order.
func chunkEntries(t *testing.T, ch chunk.Chunk) []push.Entry {
	t.Helper()
	lc := ch.Data.(*chunkenc.Facade).LokiChunk()
	from, through := lc.Bounds()
	it, err := lc.Iterator(context.Background(), from, through.Add(time.Nanosecond), logproto.FORWARD, logqllog.NewNoopPipeline().ForStream(labels.EmptyLabels()))
	require.NoError(t, err)
	defer it.Close()
	var out []push.Entry
	for it.Next() {
		e := it.At()
		out = append(out, push.Entry{Timestamp: e.Timestamp, Line: e.Line, StructuredMetadata: e.StructuredMetadata})
	}
	require.NoError(t, it.Err())
	return out
}

func lines(entries []push.Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Line)
	}
	return out
}

// schemaFor returns the schema version of the period that holds the chunk.
func schemaFor(t *testing.T, schemaCfg config.SchemaConfig, ch chunk.Chunk) string {
	t.Helper()
	p, err := schemaCfg.SchemaForTime(ch.From)
	require.NoError(t, err)
	return p.Schema
}

// chunkFormat returns the format of a chunk, the byte after its magic number.
func chunkFormat(t *testing.T, ch chunk.Chunk) byte {
	t.Helper()
	b, err := ch.Data.(*chunkenc.Facade).LokiChunk().(*chunkenc.MemChunk).Bytes()
	require.NoError(t, err)
	return b[4]
}
