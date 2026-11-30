package chunkbuilder

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/chunkbuilder/checkpointpb"
	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	logqllog "github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/storage/config"

	"github.com/grafana/loki/pkg/push"
)

// fillForSnapshot gives b, at the start of the snapshot tests, every kind of
// state that a snapshot holds: two tenants; a stream with only an open chunk;
// one with finalized chunks, one of them encoded by a flush that failed, then
// an open chunk; one whose chunks are all flushed; structured metadata.
func fillForSnapshot(t *testing.T, b *testBuilder) {
	t.Helper()
	md := push.LabelsAdapter{{Name: "trace_id", Value: "abc"}}
	pushEntries(t, b, "tenant-a", labels.FromStrings("app", "open"), testNow, entryWithMetadata(base, "open 1", md), entry(base.Add(time.Second), "open 2"))

	// Late entries cut chunks of their own, so the stream gets several.
	finalized := labels.FromStrings("app", "finalized")
	pushEntries(t, b, "tenant-a", finalized, testNow.Add(-time.Hour), entry(base.Add(3*time.Hour), "f 1"))
	pushEntries(t, b, "tenant-a", finalized, testNow, entry(base, "f late"))
	pushEntries(t, b, "tenant-a", finalized, testNow, entryWithMetadata(base.Add(3*time.Hour+time.Second), "f 2", md))
	// A flush that fails leaves the oldest chunk encoded but not uploaded,
	// and the next one not encoded.
	require.Len(t, b.ops, 2)
	b.writer.failNext(1)
	require.Error(t, b.flusher.flushStream(context.Background(), b.ops[0]))
	b.ops = nil

	// Only this stream is idle at the sweep.
	flushed := labels.FromStrings("app", "flushed")
	pushEntriesAt(t, b, testNow.Add(-time.Hour), "tenant-b", flushed, testNow, entry(base, "gone"))
	b.sweep(testNow)
	for _, op := range b.ops {
		if op.tenant == "tenant-b" {
			require.NoError(t, b.flusher.flushStream(context.Background(), op))
		}
	}
	b.ops = nil
}

// snapshotOf writes the snapshot of b, as a checkpoint at nextOffset does,
// in parts of partSize, and returns the checkpoint.
func snapshotOf(t *testing.T, b *builder, store *checkpointStore, nextOffset int64) *checkpoint {
	t.Helper()
	c, err := b.cut()
	require.NoError(t, err)
	ref, err := writeSnapshot(context.Background(), store, store.snapshotDir(1, "attempt"), testTopic, 0, nextOffset, c)
	require.NoError(t, err)
	return &checkpoint{Version: checkpointVersion, Topic: testTopic, Partition: 0, Seq: 1, NextOffset: nextOffset, Snapshot: ref}
}

// restoredBuilder returns a builder like b, restored from the snapshot of cp.
func restoredBuilder(t *testing.T, b *testBuilder, store *checkpointStore, cp *checkpoint) (*testBuilder, restoreStats) {
	t.Helper()
	r, _ := newTestBuilder(t, b.cfg, b.schemaCfg)
	r.hash = b.hash
	stats, err := r.restore(store.openSnapshot(context.Background(), cp.Snapshot), cp, testNow)
	require.NoError(t, err)
	return r, stats
}

// A streamState is what a snapshot keeps of a stream, for comparisons.
type streamState struct {
	Tenant  string
	FP      model.Fingerprint
	Labels  string
	Last    string
	Highest time.Time
	Chunks  []chunkState
}

type chunkState struct {
	From, Through, NewestRecord time.Time
	Entries, Bytes              int
	Closed                      bool
	Reason                      string
	Lines                       []string
}

// stateOf returns the streams and the labels by fingerprint of b, sorted.
func stateOf(t *testing.T, b *builder) ([]streamState, map[string]map[model.Fingerprint]string) {
	t.Helper()
	var streams []streamState
	byFP := map[string]map[model.Fingerprint]string{}
	for _, tn := range b.tenantList() {
		byFP[tn.id] = map[model.Fingerprint]string{}
		for fp, ls := range tn.labelsByFP {
			byFP[tn.id][fp] = ls.String()
		}
		for _, s := range tn.streamList() {
			st := streamState{
				Tenant:  tn.id,
				FP:      s.fp,
				Labels:  s.labels.String(),
				Last:    fmt.Sprintf("%d %s %v", s.last.ts.UnixNano(), s.last.line, s.last.metadata),
				Highest: s.highest.UTC(),
			}
			for _, c := range s.chunks {
				st.Chunks = append(st.Chunks, chunkState{
					From:         c.from.UTC(),
					Through:      c.through.UTC(),
					NewestRecord: c.newestRecord.UTC(),
					Entries:      c.entries,
					Bytes:        c.bytes,
					Closed:       c.closed,
					Reason:       c.reason,
					Lines:        memChunkLines(t, c.mc),
				})
			}
			streams = append(streams, st)
		}
	}
	slices.SortFunc(streams, func(a, b streamState) int {
		if a.Tenant != b.Tenant {
			return cmpString(a.Tenant, b.Tenant)
		}
		return cmpFP(a.FP, b.FP)
	})
	return streams, byFP
}

func memChunkLines(t *testing.T, mc *chunkenc.MemChunk) []string {
	t.Helper()
	it, err := mc.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, 1<<62), logproto.FORWARD, logqllog.NewNoopPipeline().ForStream(labels.EmptyLabels()))
	require.NoError(t, err)
	defer it.Close()
	var out []string
	for it.Next() {
		e := it.At()
		out = append(out, fmt.Sprintf("%d %s %v", e.Timestamp.UnixNano(), e.Line, e.StructuredMetadata))
	}
	require.NoError(t, it.Err())
	return out
}

// encodedChunks finalizes and flushes every chunk of b, and returns the
// uploaded chunks by key.
func encodedChunks(t *testing.T, b *testBuilder) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, ch := range finalizeAll(t, b) {
		encoded, err := ch.Encoded()
		require.NoError(t, err)
		out[b.schemaCfg.ExternalKey(ch.ChunkRef)] = encoded
	}
	return out
}

func TestSnapshot_RestoresTheBuilder(t *testing.T) {
	forEachSchema(t, func(t *testing.T, schemaCfg config.SchemaConfig) {
		// Small parts, so the snapshot spans several.
		defer func(size int) { snapshotPartSize = size }(snapshotPartSize)
		snapshotPartSize = 256

		b, _ := newTestBuilder(t, testBuilderConfig(t), schemaCfg)
		fillForSnapshot(t, b)
		store := newCheckpointStore(objstore.NewInMemBucket(), DefaultCheckpointPathPrefix, testTopic, 0)
		cp := snapshotOf(t, b.builder, store, 42)
		require.Greater(t, len(cp.Snapshot.Parts), 1)
		require.Equal(t, int64(3), cp.Snapshot.Series)
		require.Equal(t, int64(3), cp.Snapshot.Streams, "the stream without chunks too, which keeps its last entry")

		r, stats := restoredBuilder(t, b, store, cp)
		require.Equal(t, restoreStats{series: 3, streams: 3, open: 2, unflushed: 2}, stats)
		wantStreams, wantByFP := stateOf(t, b.builder)
		gotStreams, gotByFP := stateOf(t, r.builder)
		require.Equal(t, wantByFP, gotByFP)
		require.Equal(t, wantStreams, gotStreams)

		// Both keep building the same chunks under the same keys, the
		// restored encoded chunk included.
		for _, bb := range []*testBuilder{b, r} {
			pushEntries(t, bb, "tenant-a", labels.FromStrings("app", "open"), testNow, entry(base.Add(2*time.Second), "open 3"))
			pushEntries(t, bb, "tenant-a", labels.FromStrings("app", "open"), testNow, entry(base.Add(time.Second), "open 2"), entry(base.Add(4*time.Second), "open 4"))
			pushEntries(t, bb, "tenant-b", labels.FromStrings("app", "flushed"), testNow, entry(base, "gone"), entry(base.Add(time.Second), "back"))
		}
		// The three chunks of the finalized stream, and one of each other.
		want, got := encodedChunks(t, b), encodedChunks(t, r)
		require.Len(t, want, 5)
		require.ElementsMatch(t, sortedKeys(want), sortedKeys(got))
		for key := range want {
			require.True(t, bytes.Equal(want[key], got[key]), "chunk %s differs after the restore", key)
		}
	})
}

// TestSnapshot_GivesEachChunkARecordOfItsOwn checks that a stream's backlog of
// chunks that wait to be flushed, as when its uploads keep failing, never
// makes a record that a restore refuses: each chunk has a record of its own.
func TestSnapshot_GivesEachChunkARecordOfItsOwn(t *testing.T) {
	defer func(limit uint64) { maxSnapshotRecord = limit }(maxSnapshotRecord)
	b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v14"))
	// Entries 3h apart cut a chunk each at the max chunk age, and nothing
	// flushes them.
	ls := labels.FromStrings("app", "backlog")
	for i := range 200 {
		pushEntries(t, b, "tenant", ls, testNow, entry(base.Add(time.Duration(i)*3*time.Hour), fmt.Sprintf("line %d %s", i, strings.Repeat("x", 200))))
	}
	store := newCheckpointStore(objstore.NewInMemBucket(), DefaultCheckpointPathPrefix, testTopic, 0)
	cp := snapshotOf(t, b.builder, store, 200)
	require.Equal(t, int64(200), cp.Snapshot.Chunks)

	// The chunks of the stream hold far more than a record may now, but each
	// of them fits.
	maxSnapshotRecord = 4 << 10
	var size int
	for _, s := range b.tenantList()[0].streamList() {
		for _, c := range s.chunks {
			size += c.bytes
		}
	}
	require.Greater(t, size, 10*int(maxSnapshotRecord))
	r, stats := restoredBuilder(t, b, store, cp)
	require.Equal(t, restoreStats{series: 1, streams: 1, open: 1, unflushed: 199}, stats)
	wantStreams, _ := stateOf(t, b.builder)
	gotStreams, _ := stateOf(t, r.builder)
	require.Equal(t, wantStreams, gotStreams)
}

func TestSnapshot_RestoresAnEmptyBuilder(t *testing.T) {
	b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v14"))
	store := newCheckpointStore(objstore.NewInMemBucket(), DefaultCheckpointPathPrefix, testTopic, 0)
	cp := snapshotOf(t, b.builder, store, 0)
	_, stats := restoredBuilder(t, b, store, cp)
	require.Equal(t, restoreStats{}, stats)
}

func TestSnapshot_RestoresCollidingFingerprints(t *testing.T) {
	b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v14"))
	// a and b collide, c and d hash into the mapper's reserved range, so the
	// mapper maps all of them but a, which comes first.
	raws := map[string]uint64{"a": 1 << 40, "b": 1 << 40, "c": 7, "d": maxMappedFP, "e": 1 << 41}
	b.hash = func(ls labels.Labels, buf []byte) (uint64, []byte) { return raws[ls.Get("app")], buf }
	for _, app := range []string{"a", "c", "b", "e", "d"} {
		pushEntries(t, b, "tenant", labels.FromStrings("app", app), testNow, entry(base, app))
	}
	_, byFP := stateOf(t, b.builder)
	require.Equal(t, map[model.Fingerprint]string{
		1 << 40: `{app="a"}`,
		1:       `{app="c"}`,
		2:       `{app="b"}`,
		1 << 41: `{app="e"}`,
		3:       `{app="d"}`,
	}, byFP["tenant"])

	store := newCheckpointStore(objstore.NewInMemBucket(), DefaultCheckpointPathPrefix, testTopic, 0)
	cp := snapshotOf(t, b.builder, store, 5)
	r, _ := restoredBuilder(t, b, store, cp)
	_, got := stateOf(t, r.builder)
	require.Equal(t, byFP, got)

	// The restored mapper keeps every stream's fingerprint, and maps a new
	// colliding stream after the others.
	raws["f"] = 1 << 40
	for _, bb := range []*testBuilder{b, r} {
		for _, app := range []string{"b", "d", "f"} {
			pushEntries(t, bb, "tenant", labels.FromStrings("app", app), testNow, entry(base.Add(time.Second), app))
		}
	}
	_, want := stateOf(t, b.builder)
	_, got = stateOf(t, r.builder)
	require.Equal(t, want, got)
	require.Equal(t, `{app="f"}`, got["tenant"][4])
}

func TestSnapshot_RejectsASnapshotThatIsNotWhole(t *testing.T) {
	ctx := context.Background()
	b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v14"))
	fillForSnapshot(t, b)
	bkt := objstore.NewInMemBucket()
	store := newCheckpointStore(bkt, DefaultCheckpointPathPrefix, testTopic, 0)
	cp := snapshotOf(t, b.builder, store, 42)
	restore := func(cp *checkpoint, r io.Reader) error {
		rb, _ := newTestBuilder(t, b.cfg, b.schemaCfg)
		_, err := rb.restore(r, cp, testNow)
		return err
	}
	raw, err := io.ReadAll(store.openSnapshot(ctx, cp.Snapshot))
	require.NoError(t, err)

	t.Run("truncated after a record", func(t *testing.T) {
		// A stream that ends after a whole record decodes cleanly, so only
		// the missing trailer tells it from a whole snapshot.
		snapshot := compressedSnapshot(t, cp, seriesRecord("tenant", labels.FromStrings("app", "a")))
		require.ErrorContains(t, restore(cp, bytes.NewReader(snapshot)), "the snapshot ends before its trailer")
	})
	t.Run("with fewer chunk records than its stream record says", func(t *testing.T) {
		ls := labels.FromStrings("app", "a")
		fp, _ := ls.HashWithoutLabels(nil)
		snapshot := compressedSnapshot(t, cp,
			seriesRecord("tenant", ls),
			&checkpointpb.Record{Stream: &checkpointpb.Stream{Tenant: "tenant", Fingerprint: fp, Chunks: 1}},
			&checkpointpb.Record{Trailer: &checkpointpb.Trailer{Series: 1, Streams: 1}},
		)
		require.ErrorContains(t, restore(cp, bytes.NewReader(snapshot)), "has 0 chunk records, but its stream record says 1")
	})
	t.Run("with a chunk record that no stream record announced", func(t *testing.T) {
		snapshot := compressedSnapshot(t, cp, &checkpointpb.Record{Chunk: &checkpointpb.Chunk{}})
		require.ErrorContains(t, restore(cp, bytes.NewReader(snapshot)), "a chunk record that no stream record announced")
	})
	t.Run("of another checkpoint", func(t *testing.T) {
		other := *cp
		other.NextOffset = 43
		require.ErrorContains(t, restore(&other, bytes.NewReader(raw)), "the snapshot is of topic replay, partition 0 at offset 42, but its checkpoint is of topic replay, partition 0 at offset 43")
	})
	t.Run("with other counts than its checkpoint", func(t *testing.T) {
		other := *cp
		other.Snapshot.Chunks++
		require.ErrorContains(t, restore(&other, bytes.NewReader(raw)), "but its checkpoint says")
	})
	t.Run("with a corrupt part", func(t *testing.T) {
		part := cp.Snapshot.Parts[0]
		require.NoError(t, bkt.Upload(ctx, part.Key, bytes.NewReader(append([]byte{0}, raw[1:]...))))
		require.ErrorContains(t, restore(cp, store.openSnapshot(ctx, cp.Snapshot)), "does not match the checksum of its checkpoint")
	})
}

// compressedSnapshot returns a snapshot of cp's header and records, compressed
// as a snapshot is, to make snapshots that are not whole.
func compressedSnapshot(t *testing.T, cp *checkpoint, records ...*checkpointpb.Record) []byte {
	t.Helper()
	var buf bytes.Buffer
	pool := compression.GetWriterPool(compression.Snappy)
	zw := pool.GetWriter(&buf)
	defer pool.PutWriter(zw)
	rw := &recordWriter{w: zw}
	rw.write(&checkpointpb.Record{Header: &checkpointpb.Header{Version: checkpointVersion, Topic: cp.Topic, Partition: cp.Partition, NextOffset: cp.NextOffset}})
	for _, rec := range records {
		rw.write(rec)
	}
	require.NoError(t, rw.err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// seriesRecord returns the series record of a stream with ls, at its raw
// fingerprint.
func seriesRecord(tenant string, ls labels.Labels) *checkpointpb.Record {
	fp, _ := ls.HashWithoutLabels(nil)
	return &checkpointpb.Record{Series: &checkpointpb.Series{Tenant: tenant, Fingerprint: fp, Labels: labelPairs(ls)}}
}
