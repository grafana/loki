package chunkbuilder

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/config"

	"github.com/grafana/loki/pkg/push"
)

// TestPositions_NoEntryIsLostWhereverTheChunkBuilderCrashes runs a
// chunk-builder through random steps: it consumes records, sweeps, flushes,
// ships heads, commits and crashes, while uploads, files, positions records
// and commits fail at random. A crash keeps only what object storage and
// Kafka hold: the chunks, the files, the positions records and the commit.
// Every start resumes from them, as the service does.
//
// With checkpoints, it also checkpoints and stops at random, and corrupts or
// deletes checkpoints, so a start restores the newest one that the positions
// agree with, if any. A checkpoint survives a crash, as a local disk does.
//
// It checks after every commit that every entry before it is in a shipped
// file, at every start that every entry that the start skips is, or is held
// in what the start restored, and at the end that every entry is in a shipped
// file. With cuts that depend only on the data, it also checks that no entry
// is in two indexed chunks: a start builds each chunk that is not durable
// again from its first entry, or continues it from the checkpoint, so it
// uploads it again under the same key.
func TestPositions_NoEntryIsLostWhereverTheChunkBuilderCrashes(t *testing.T) {
	for _, checkpoints := range []bool{false, true} {
		for _, idle := range []bool{false, true} {
			for seed := range uint64(12) {
				t.Run(fmt.Sprintf("checkpoints=%t/idle=%t/seed=%d", checkpoints, idle, seed), func(t *testing.T) {
					t.Parallel()
					runCrashTest(t, seed, idle, checkpoints)
				})
			}
		}
	}
}

// A crashHarness holds what survives a crash, and the chunk-builder that the
// last start built from it.
type crashHarness struct {
	t         *testing.T
	cfg       Config
	schemaCfg config.SchemaConfig
	rng       *rand.Rand
	now       time.Time

	// What survives a crash.
	records  []partition.Record
	sizes    []int
	streamOf []int
	streams  []labels.Labels
	objects  *flakyObjectClient
	writer   *fakeWriter
	store    *fakePositions
	offsets  *fakeOffsets
	shipped  *shippedIndex
	// dir holds the checkpoints, or is empty without them. With flaky, a
	// start skips its checkpoint at random, and checkpoints are corrupted or
	// removed at random.
	dir   string
	flaky bool
	// fromEnd starts at the end of the partition, as -chunk-builder.start-from-end,
	// and skipped is where the last such start resumed: it skips the
	// entries before it on purpose.
	fromEnd bool
	skipped int64

	// The chunk-builder of the last start.
	runs         int
	pos          int64
	builder      *builder
	flusher      *flusher
	indexer      *indexer
	consumer     *consumer
	committer    *committer
	next         *atomic.Int64
	checkpointer *checkpointer
	// restored is the checkpoint that the last start restored, or nil.
	restored *restoredCheckpoint
	// With checkpoints, blocks is the run's memory-mapped block store, with
	// tiny segments, which a crash closes. Without, poison holds the blocks,
	// and poisons those released.
	blocks *blockStore
	poison *poisonBlockStore
	// ops holds the flushes that the builder queued, which the consumer's
	// workers append to.
	opsMtx sync.Mutex
	ops    []*flushOp
}

// newCrashHarness returns a harness with n records of 5 streams, whose
// chunk-builder has not started yet.
func newCrashHarness(t *testing.T, seed uint64, n int, idle, checkpoints bool) *crashHarness {
	cfg := testBuilderConfig(t)
	cfg.BlockSize = 1 << 10
	cfg.TargetChunkSize = 4 << 10
	if idle {
		cfg.ChunkIdlePeriod = 3 * time.Second
	} else {
		cfg.ChunkIdlePeriod = 1000 * time.Hour
	}
	h := &crashHarness{
		t:         t,
		cfg:       cfg,
		schemaCfg: testSchemaConfig("2020-10-24:v13"),
		rng:       rand.New(rand.NewPCG(seed, 99)),
		now:       testNow,
		objects:   newFlakyObjectClient(),
		writer:    &fakeWriter{},
		store:     &fakePositions{},
	}
	h.shipped = newShippedIndex(h.objects.InMemoryObjectClient, h.writer)
	if checkpoints {
		h.dir = t.TempDir()
	}
	h.generate(n, 5)
	h.offsets = &fakeOffsets{committedOffset: -1, end: int64(len(h.records))}
	return h
}

func runCrashTest(t *testing.T, seed uint64, idle, checkpoints bool) {
	h := newCrashHarness(t, seed, 160, idle, checkpoints)
	h.flaky = true
	h.start()

	for step := 0; step < 600 && h.pos < int64(len(h.records)); step++ {
		h.now = h.now.Add(time.Second)
		switch n := h.rng.IntN(100); {
		case n < 40:
			h.consume(1 + h.rng.IntN(4))
		case n < 53:
			h.builder.sweep(h.now)
		case n < 67:
			if h.rng.IntN(4) == 0 {
				h.writer.failNext(1)
			}
			h.flush()
		case n < 77:
			if h.rng.IntN(3) == 0 {
				// A file of the head fails, so the head waits, half shipped.
				h.objects.failKeysWith(fmt.Sprintf("index_%d", 19723+h.rng.IntN(3)))
			}
			_, _ = h.indexer.rotate(context.Background(), h.now, true)
			h.objects.failKeysWith("")
		case n < 91:
			h.commit()
		case n < 96:
			h.checkpoint()
		case n < 98:
			h.stop()
			h.start()
		default:
			h.start() // A crash.
		}
	}

	h.drain()
	h.requireEveryEntryShipped()
	if !idle {
		h.requireNoEntryInTwoChunks()
	}
	// Every chunk was flushed, so every block was released.
	if h.blocks != nil {
		require.Zero(t, testutil.ToFloat64(h.builder.metrics.blockStoreLiveBytes))
		require.Positive(t, testutil.ToFloat64(h.builder.metrics.blockStoreSegments), "the runs stored blocks")
		require.Zero(t, testutil.ToFloat64(h.builder.metrics.blockStoreBadReleases))
	} else {
		require.Zero(t, h.poison.live())
	}
}

// drain consumes the rest of the records, then finalizes, flushes, ships and
// commits everything, as a prepared stop does.
func (h *crashHarness) drain() {
	t := h.t
	for h.pos < int64(len(h.records)) {
		h.consume(4)
	}
	h.writer.failNext(0)
	h.builder.finalizeAll(h.builder.enqueue)
	h.flush()
	_, err := h.indexer.rotate(context.Background(), h.now, true)
	require.NoError(t, err)
	h.store.putErr, h.offsets.commitErr = nil, nil
	require.NoError(t, h.committer.commit(context.Background(), h.now))
	require.Equal(t, int64(len(h.records)), h.store.newestRecord(t).low, "once everything is durable, W is the end")
}

// requireEveryEntryShipped checks that every entry is in a shipped file.
func (h *crashHarness) requireEveryEntryShipped() {
	durable := h.shipped.update(h.t)
	for o, n := range h.sizes {
		for i := range n {
			_, ok := durable[position{offset: int64(o), index: i}]
			require.True(h.t, ok, "the entry at %d/%d is in no shipped file", o, i)
		}
	}
}

// generate generates n records of streams streams, each with up to 6 entries,
// whose lines name their positions.
func (h *crashHarness) generate(n, streams int) {
	for i := range streams {
		h.streams = append(h.streams, testStreamLabels(i))
	}
	for o := range n {
		st := h.rng.IntN(streams)
		ls := h.streams[st]
		entries := make([]push.Entry, 1+h.rng.IntN(6))
		for i := range entries {
			// 20m apart, so chunks cross days and reach the max chunk age.
			ts := base.Add(time.Duration(o)*20*time.Minute + time.Duration(i)*time.Second)
			entries[i] = entry(ts, fmt.Sprintf("o%d-i%d-%s", o, i, randomLine(h.rng, 150)))
		}
		recs, err := kafka.EncodeWithTopic(testTopic, 0, "tenant", logproto.Stream{Labels: ls.String(), Entries: entries}, 1<<20)
		require.NoError(h.t, err)
		require.Len(h.t, recs, 1)
		recs[0].Offset = int64(o)
		h.records = append(h.records, toRecord(recs[0]))
		h.sizes = append(h.sizes, len(entries))
		h.streamOf = append(h.streamOf, st)
	}
}

// start drops the chunk-builder of the last start, as a crash does, and builds
// another one from what survives. It checks that every entry that it skips is
// durable.
func (h *crashHarness) start() {
	t := h.t
	h.runs++
	m := newMetrics(prometheus.NewRegistry())
	logger := log.NewNopLogger()
	clients := map[config.DayTime]client.ObjectClient{}
	for _, p := range h.schemaCfg.Configs {
		clients[p.From] = h.objects
	}
	// Each run names its files after itself, as the service does.
	ix, err := newIndexer(h.cfg, h.schemaCfg, clients, fmt.Sprintf("chunk-builder-0-run%d", h.runs), m, logger)
	require.NoError(t, err)
	b := newBuilder(h.cfg, h.schemaCfg, m, logger)
	if h.blocks != nil {
		h.blocks.close() // The process ended, and its mappings with it.
	}
	if h.dir != "" {
		// The segments survive the crash, as the checkpoints that reference
		// them do, unless the disk damages them.
		if h.flaky && h.rng.IntN(6) == 0 {
			damageSegment(t, h.rng, filepath.Join(h.dir, blockStoreDir))
		}
		seqs, err := checkpointFiles(h.dir)
		require.NoError(t, err)
		var newest uint64
		if len(seqs) > 0 {
			newest = seqs[0]
		}
		h.blocks = newBlockStore(filepath.Join(h.dir, blockStoreDir), 8<<10, 0, m, logger)
		require.NoError(t, h.blocks.start(newest))
		t.Cleanup(h.blocks.close)
		b.blockStore = h.blocks
	} else {
		h.poison = newPoisonBlockStore(t)
		b.blockStore = h.poison
	}
	f := newFlusher(h.cfg, b, h.writer, m, logger)
	h.opsMtx.Lock()
	h.ops = nil
	h.opsMtx.Unlock()
	b.enqueue = func(tenant string, fp model.Fingerprint, from model.Time) {
		h.opsMtx.Lock()
		defer h.opsMtx.Unlock()
		h.ops = append(h.ops, &flushOp{from: from, tenant: tenant, fp: fp})
	}
	b.shipped, f.index = ix.shipped.Load, ix.head.append
	ix.head.reset(h.now)
	next := atomic.NewInt64(-1)
	c, err := newConsumerFactory(b, 2, next, m, logger)(nil, logger)
	require.NoError(t, err)
	run := fmt.Sprint(h.runs)
	settings := newCheckpointSettings(h.cfg, h.schemaCfg)
	var loader *checkpointLoader
	if h.dir != "" {
		loader = &checkpointLoader{dir: h.dir, want: checkpointHeader{topic: testTopic, partition: 0, settings: settings}, now: func() time.Time { return h.now }}
	}
	committer, restored, err := resolveRestore(context.Background(), h.offsets, h.store, positionsRecord{topic: testTopic, partition: 0, run: run}, b, ix, next, defaultPositionsMaxBytes, h.fromEnd, loader, logger)
	require.NoError(t, err)
	h.builder, h.flusher, h.indexer, h.consumer, h.committer, h.next, h.restored = b, f, ix, c.(*consumer), committer, next, restored
	h.pos = next.Load()
	// Every entry that the start skips is durable, or held in what it
	// restored: before the start, and before a stream's position. A start
	// from the end skips entries on purpose.
	if h.fromEnd {
		h.skipped = h.pos
	} else {
		durable := h.shipped.update(t)
		held := h.held()
		skips := b.skips.Load()
		for o, n := range h.sizes {
			if int64(o) < h.skipped {
				continue
			}
			skipped := n
			if int64(o) >= h.pos {
				raw, _ := h.streams[h.streamOf[o]].HashWithoutLabels(nil)
				skipped = skips.skip(streamKey("tenant", raw), int64(o), n)
			}
			for i := range skipped {
				p := position{offset: int64(o), index: i}
				_, isDurable := durable[p]
				_, isHeld := held[p]
				require.True(t, isDurable || isHeld, "start %d at %d skips the entry at %d/%d, which is in no shipped file and not restored", h.runs, h.pos, o, i)
			}
		}
	}

	if h.dir != "" {
		h.checkpointer, err = newCheckpointer(h.dir, checkpointHeader{topic: testTopic, partition: 0, run: run, settings: settings}, b, next, ix.shipped.Load, m, logger)
		require.NoError(t, err)
		h.checkpointer.blocks = h.blocks
		if restored != nil && (!h.flaky || h.rng.IntN(4) != 0) {
			// As the service, so the newest checkpoint is of this run.
			require.NoError(t, h.checkpointer.checkpoint(h.now))
		}
	}
}

// held returns the positions of the entries that the builder holds: in its
// chunks, and in the uploaded chunks of its pending refs.
func (h *crashHarness) held() map[position]struct{} {
	t := h.t
	uploaded := map[string][]push.Entry{}
	for _, ch := range h.writer.uploaded() {
		key := fmt.Sprintf("%d/%d", ch.Fingerprint, ch.Checksum)
		if _, ok := uploaded[key]; !ok {
			uploaded[key] = chunkEntries(t, ch)
		}
	}
	held := map[position]struct{}{}
	for _, tn := range h.builder.tenantList() {
		for _, s := range tn.streamList() {
			for _, c := range s.chunks {
				for _, line := range memChunkLines(t, c.mc) {
					held[linePosition(t, line)] = struct{}{}
				}
			}
			for _, p := range s.pending {
				entries, ok := uploaded[fmt.Sprintf("%d/%d", s.fp, p.meta.Checksum)]
				require.True(t, ok, "a pending ref of %s is not uploaded", s.labels)
				for _, e := range entries {
					held[linePosition(t, e.Line)] = struct{}{}
				}
			}
		}
	}
	return held
}

// checkpoint checkpoints, then corrupts or removes the checkpoints at random,
// as a disk may.
func (h *crashHarness) checkpoint() {
	if h.checkpointer == nil {
		return
	}
	require.NoError(h.t, h.checkpointer.checkpoint(h.now))
	if !h.flaky {
		return
	}
	switch h.rng.IntN(8) {
	case 0:
		corruptNewestCheckpoint(h.t, h.dir)
	case 1:
		require.NoError(h.t, removeCheckpoints(h.dir, 0))
	}
}

// stop stops the chunk-builder without prepare-shutdown, as the service does:
// it ships the head, makes the last commit and checkpoints. The open and
// unflushed chunks are dropped, as a crash drops them.
func (h *crashHarness) stop() {
	_, _ = h.indexer.rotate(context.Background(), h.now, true)
	_ = h.committer.commit(context.Background(), h.now)
	if h.checkpointer != nil {
		require.NoError(h.t, h.checkpointer.checkpoint(h.now))
	}
}

// consume applies the next n records, as the reader's batches.
func (h *crashHarness) consume(n int) {
	end := min(h.pos+int64(n), int64(len(h.records)))
	h.consumer.consume(context.Background(), h.records[h.pos:end], h.now)
	h.pos = end
}

// flush flushes the streams queued since the last flush, as the flush workers
// do, once each. A flush that fails leaves its chunks for the next sweep.
func (h *crashHarness) flush() {
	h.opsMtx.Lock()
	ops := h.ops
	h.ops = nil
	h.opsMtx.Unlock()
	for _, op := range ops {
		_ = h.flusher.flushStream(context.Background(), op)
	}
}

// commit commits the low watermark, while the produce or the commit fails at
// random. After a commit, every entry before it is durable.
func (h *crashHarness) commit() {
	switch h.rng.IntN(6) {
	case 0:
		h.store.putErr = errors.New("injected produce failure")
	case 1:
		h.offsets.commitErr = errors.New("injected commit failure")
	}
	_ = h.committer.commit(context.Background(), h.now)
	h.store.putErr, h.offsets.commitErr = nil, nil

	committed, err := h.offsets.committed(context.Background())
	require.NoError(h.t, err)
	durable := h.shipped.update(h.t)
	for o := int64(0); o <= committed; o++ {
		for i := range h.sizes[o] {
			_, ok := durable[position{offset: o, index: i}]
			require.True(h.t, ok, "the committed offset is %d, but the entry at %d/%d is in no shipped file", committed, o, i)
		}
	}
}

// requireNoEntryInTwoChunks checks that every entry is in one indexed chunk:
// the refs of a chunk that two runs indexed are identical.
func (h *crashHarness) requireNoEntryInTwoChunks() {
	t := h.t
	entriesOf := map[string][]push.Entry{}
	for _, ch := range h.writer.uploaded() {
		key := fmt.Sprintf("%d/%d", ch.Fingerprint, ch.Checksum)
		if _, ok := entriesOf[key]; !ok {
			entriesOf[key] = chunkEntries(t, ch)
		}
	}
	files, _ := readShippedFiles(t, h.objects.InMemoryObjectClient)
	chunksOf := map[position]map[string]struct{}{}
	for _, series := range files {
		for _, s := range series {
			for _, meta := range s.chunks {
				key := fmt.Sprintf("%d/%d", s.fp, meta.Checksum)
				for _, e := range entriesOf[key] {
					p := linePosition(t, e.Line)
					if chunksOf[p] == nil {
						chunksOf[p] = map[string]struct{}{}
					}
					chunksOf[p][key] = struct{}{}
				}
			}
		}
	}
	for p, chunks := range chunksOf {
		require.Len(t, chunks, 1, "the entry at %v is in %d indexed chunks", p, len(chunks))
	}
	// Nor twice in one chunk, as a restored stream would append the entries
	// that it holds again if the start did not skip them.
	for key, entries := range entriesOf {
		seen := map[position]struct{}{}
		for _, e := range entries {
			p := linePosition(t, e.Line)
			_, dup := seen[p]
			require.False(t, dup, "the entry at %v is twice in the chunk %s", p, key)
			seen[p] = struct{}{}
		}
	}
}

// damageSegment flips a byte of a random segment in dir, or removes it.
func damageSegment(t *testing.T, rng *rand.Rand, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return
	}
	path := filepath.Join(dir, entries[rng.IntN(len(entries))].Name())
	if rng.IntN(2) == 0 {
		require.NoError(t, os.Remove(path))
		return
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	// The written part of a segment is at its start.
	i := rng.IntN(min(len(data), 2048))
	data[i]++
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// corruptNewestCheckpoint flips a byte in the middle of the newest checkpoint
// in dir.
func corruptNewestCheckpoint(t *testing.T, dir string) {
	t.Helper()
	seqs, err := checkpointFiles(dir)
	require.NoError(t, err)
	require.NotEmpty(t, seqs)
	path := filepath.Join(dir, checkpointName(seqs[0]))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data[len(data)/2]++
	require.NoError(t, os.WriteFile(path, data, 0o600))
}
