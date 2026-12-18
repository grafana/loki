package chunkbuilder

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/dskit/services"
)

func TestCheckpointLoader_Unusable(t *testing.T) {
	settings := checkpointSettings{blockSize: 1, targetSize: 2, maxChunkAge: time.Hour, codec: "gzip", schema: 3}
	loader := &checkpointLoader{want: checkpointHeader{topic: testTopic, topicID: [16]byte{1}, partition: 2, settings: settings}}
	usable := checkpointHeader{topic: testTopic, topicID: [16]byte{1}, partition: 2, run: "run", next: 10, settings: settings}
	rec := &positionsRecord{run: "run", low: 8}

	for name, tc := range map[string]struct {
		header    checkpointHeader
		rec       *positionsRecord
		committed int64
		want      string
	}{
		"usable":                    {header: usable, rec: rec},
		"another topic":             {header: func() checkpointHeader { h := usable; h.topic = "other"; return h }(), rec: rec, want: checkpointIgnoredTopic},
		"a recreated topic":         {header: func() checkpointHeader { h := usable; h.topicID = [16]byte{2}; return h }(), rec: rec, want: checkpointIgnoredTopic},
		"another partition":         {header: func() checkpointHeader { h := usable; h.partition = 3; return h }(), rec: rec, want: checkpointIgnoredTopic},
		"other settings":            {header: func() checkpointHeader { h := usable; h.settings.blockSize++; return h }(), rec: rec, want: checkpointIgnoredSettings},
		"no record":                 {header: usable, want: checkpointIgnoredRun},
		"a record of another run":   {header: usable, rec: &positionsRecord{run: "other"}, want: checkpointIgnoredRun},
		"past the end of partition": {header: func() checkpointHeader { h := usable; h.next = 21; return h }(), rec: rec, want: checkpointIgnoredPastEnd},
		"committed up to the W":     {header: usable, rec: rec, committed: 7},
		"committed past the W":      {header: usable, rec: rec, committed: 15, want: checkpointIgnoredCommitted},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, loader.unusable(tc.header, tc.rec, tc.committed, 20))
		})
	}
}

// builderState returns, for each stream of b, its next position and the lines
// of its chunks, with whether each is finalized.
func builderState(t *testing.T, b *builder) map[string][]string {
	t.Helper()
	state := map[string][]string{}
	for _, tn := range b.tenantList() {
		for _, s := range tn.streamList() {
			got := []string{fmt.Sprintf("next %v", s.next)}
			for _, c := range s.chunks {
				got = append(got, fmt.Sprintf("closed=%t start=%v %v", c.closed, c.start, memChunkLines(t, c.mc)))
			}
			for _, p := range s.pending {
				got = append(got, fmt.Sprintf("pending start=%v checksum=%d", p.start, p.meta.Checksum))
			}
			state[s.labels.String()] = got
		}
	}
	return state
}

// A start restores the newest checkpoint as it was: the open chunks, the
// finalized ones, the uploaded ones whose head did not ship, and each stream's
// position. It resumes after the checkpoint, but commits only what the record
// says.
func TestCheckpoint_RestoresWhereTheRunStopped(t *testing.T) {
	h := newCrashHarness(t, 1, 60, false, true)
	h.start()
	h.consume(40)
	// Every chunk is finalized and uploaded, and their head does not ship,
	// but one upload fails, so its stream keeps finalized chunks, the first
	// with its encoded form. Then the streams open new chunks.
	h.builder.finalizeAll(h.builder.enqueue)
	h.writer.failNext(1)
	h.flush()
	h.consume(10)
	require.NoError(t, h.committer.commit(context.Background(), h.now))
	h.checkpoint()
	want := builderState(t, h.builder)
	pending, finalized := 0, 0
	for _, tn := range h.builder.tenantList() {
		for _, s := range tn.streamList() {
			pending += len(s.pending)
			if s.hasUnflushed() {
				finalized++
			}
		}
	}
	require.Positive(t, pending, "the test needs uploaded chunks whose head did not ship")
	require.Positive(t, finalized, "the test needs finalized chunks that are not uploaded")
	// The run consumes and commits after the checkpoint, without making more
	// durable.
	h.consume(5)
	h.now = h.now.Add(time.Second)
	require.NoError(t, h.committer.commit(context.Background(), h.now))
	committed := h.offsets.committedOffset

	h.start() // A crash.
	require.NotNil(t, h.restored)
	require.Equal(t, int64(50), h.pos, "the start resumes after the checkpoint")
	require.Equal(t, committed, h.offsets.committedOffset, "the start commits only what the record says")
	m := h.builder.metrics
	require.Equal(t, 1.0, testutil.ToFloat64(m.restartStarts.WithLabelValues(startFromCheckpoint)))
	require.Equal(t, 5.0, testutil.ToFloat64(m.restartReplayedOffsets), "the run consumed 5 records after the checkpoint")
	require.Equal(t, want, builderState(t, h.builder))
	require.Equal(t, float64(pending), testutil.ToFloat64(m.tsdbHeadChunks), "the new head indexes the pending refs")
	require.Positive(t, testutil.ToFloat64(m.blockStoreLiveBytes), "the restored blocks move to the block store")
	h.opsMtx.Lock()
	queued := len(h.ops)
	h.opsMtx.Unlock()
	require.Equal(t, finalized, queued, "the streams with finalized chunks are queued for flushing")

	h.drain()
	h.requireEveryEntryShipped()
	h.requireNoEntryInTwoChunks()
	require.Zero(t, testutil.ToFloat64(m.blockStoreBadReleases), "every restored block was retained")
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
}

// A start that restores a checkpoint after retention deleted records from the
// record's W commits only before W, since the restored chunks hold the
// entries of the deleted records. So a later start without the checkpoint
// counts the deleted records as lost, instead of skipping their entries.
func TestCheckpoint_RestoreAfterRetentionCommitsOnlyBeforeW(t *testing.T) {
	h := newCrashHarness(t, 2, 60, false, true)
	h.start()
	h.consume(40)
	require.NoError(t, h.committer.commit(context.Background(), h.now))
	h.checkpoint()
	rec := h.store.newestRecord(t)
	require.Less(t, rec.low, int64(35), "the open chunks hold W back")
	committed := h.offsets.committedOffset
	h.offsets.mtx.Lock()
	h.offsets.start = rec.low + 5 // Retention deleted 5 records from W.
	h.offsets.mtx.Unlock()

	h.start() // A crash.
	require.NotNil(t, h.restored)
	require.Equal(t, committed, h.offsets.committedOffset, "the start commits nothing past W")
	require.Zero(t, testutil.ToFloat64(h.builder.metrics.lostOffsets), "the checkpoint holds what retention deleted")

	// A crash before the restored chunks are durable, which loses the
	// checkpoints.
	require.NoError(t, removeCheckpoints(h.dir, 0, 0))
	h.skipped = rec.low + 5 // The entries that retention deleted are lost.
	h.start()
	require.Nil(t, h.restored)
	require.Equal(t, 5.0, testutil.ToFloat64(h.builder.metrics.lostOffsets), "the start counts the deleted records")
}

// A start ignores a checkpoint that references a block of a block store
// instead of holding it.
func TestCheckpoint_IgnoresBlocksByRef(t *testing.T) {
	cfg := testBuilderConfig(t)
	cc := checkpointChunk{blocks: []checkpointBlock{{ref: 1, n: 10}}}
	period := testSchemaConfig("2020-10-24:v13").Configs[0]
	_, headFmt, err := period.ChunkFormat()
	require.NoError(t, err)
	_, err = memchunkFromCheckpoint(cfg, cc, headFmt)
	require.ErrorIs(t, err, errBadBlock)
}

// A record of the checkpoint's run that is newer than the checkpoint wins:
// the chunks that it made durable are dropped, and the start resumes at its W.
func TestCheckpoint_DropsWhatTheRecordMadeDurable(t *testing.T) {
	h := newCrashHarness(t, 2, 60, false, true)
	h.start()
	h.consume(20)
	h.checkpoint()
	h.consume(10)
	h.builder.finalizeAll(h.builder.enqueue)
	h.flush()
	_, err := h.indexer.rotate(context.Background(), h.now, true)
	require.NoError(t, err)
	require.NoError(t, h.committer.commit(context.Background(), h.now))
	require.Equal(t, int64(30), h.store.newestRecord(t).low)

	h.start() // A crash.
	require.NotNil(t, h.restored)
	require.Equal(t, int64(30), h.pos)
	require.Empty(t, h.restored.streams, "every stream of the checkpoint is durable")
	require.Positive(t, h.restored.dropped)

	h.drain()
	h.requireEveryEntryShipped()
	h.requireNoEntryInTwoChunks()
}

// A start ignores a corrupt checkpoint, and restores the one before it.
func TestCheckpoint_UsesThePreviousIfTheNewestIsCorrupt(t *testing.T) {
	h := newCrashHarness(t, 3, 60, false, true)
	h.start()
	h.consume(20)
	require.NoError(t, h.checkpointer.checkpoint(h.now))
	h.consume(10)
	require.NoError(t, h.checkpointer.checkpoint(h.now))
	corruptNewestCheckpoint(t, h.dir)
	require.NoError(t, h.committer.commit(context.Background(), h.now))

	h.start()
	require.NotNil(t, h.restored)
	require.Equal(t, int64(20), h.pos)
	require.Equal(t, 1.0, testutil.ToFloat64(h.builder.metrics.checkpointsIgnored.WithLabelValues(checkpointIgnoredCorrupt)))

	h.drain()
	h.requireEveryEntryShipped()
	h.requireNoEntryInTwoChunks()
}

// Once another run wrote a positions record, a start ignores the checkpoints
// of the runs before it: that run may have consumed less than their C, and
// cut its chunks elsewhere.
func TestCheckpoint_IgnoredAfterARecordOfAnotherRun(t *testing.T) {
	h := newCrashHarness(t, 4, 60, false, true)
	h.start()
	h.consume(30)
	h.checkpoint() // C is 30, and no record of its run exists.

	// The next run restores nothing, so it checkpoints nothing at start. It
	// consumes less, makes some of it durable, and writes a record.
	h.start()
	require.Nil(t, h.restored)
	h.consume(15)
	h.builder.finalizeAll(h.builder.enqueue)
	h.flush()
	_, err := h.indexer.rotate(context.Background(), h.now, true)
	require.NoError(t, err)
	h.consume(2)
	require.NoError(t, h.committer.commit(context.Background(), h.now))
	require.Equal(t, int64(15), h.store.newestRecord(t).low)

	h.start()
	require.Nil(t, h.restored, "the checkpoint is of a run before the record's")
	m := h.builder.metrics
	require.Equal(t, 1.0, testutil.ToFloat64(m.checkpointsIgnored.WithLabelValues(checkpointIgnoredRun)))
	require.Equal(t, 1.0, testutil.ToFloat64(m.restartStarts.WithLabelValues(startFromRecord)))
	require.Equal(t, int64(15), h.pos)

	h.drain()
	h.requireEveryEntryShipped()
	h.requireNoEntryInTwoChunks()
}

// A checkpoint reads C before it visits the streams, so a stream may hold
// entries of records at or after C, which the start consumes again. The
// restored stream skips them, so its chunks do not hold them twice.
func TestCheckpoint_SkipsWhatARestoredStreamHolds(t *testing.T) {
	h := newCrashHarness(t, 5, 60, false, true)
	h.start()
	h.consume(30)
	require.NoError(t, h.committer.commit(context.Background(), h.now))
	// The checkpoint read C before the consumers applied the last records.
	h.next.Store(20)
	h.checkpoint()
	h.next.Store(30)

	h.start()
	require.NotNil(t, h.restored)
	require.Equal(t, int64(20), h.pos)
	require.Positive(t, h.restored.chunks)

	h.drain()
	h.requireEveryEntryShipped()
	h.requireNoEntryInTwoChunks()
}

// A start skips the durable positions of the newer of the record and the
// checkpoint. Here the checkpoint is newer: its run made every stream durable
// and retired it after the record, while it read C before the last records
// were applied.
func TestCheckpoint_SkipsThePositionsOfTheNewerOne(t *testing.T) {
	h := newCrashHarness(t, 6, 60, false, true)
	h.start()
	h.consume(15)
	require.NoError(t, h.committer.commit(context.Background(), h.now))
	h.consume(5)
	h.builder.finalizeAll(h.builder.enqueue)
	h.flush()
	_, err := h.indexer.rotate(context.Background(), h.now, true)
	require.NoError(t, err)
	h.builder.sweep(h.now)
	require.Empty(t, builderState(t, h.builder), "the sweep retires every stream, since all are durable")
	h.now = h.now.Add(time.Second)
	h.next.Store(15)
	h.checkpoint()
	h.next.Store(20)

	h.start()
	require.NotNil(t, h.restored)
	require.Empty(t, h.restored.streams)
	require.Equal(t, int64(15), h.pos)

	h.drain()
	h.requireEveryEntryShipped()
	h.requireNoEntryInTwoChunks()
}

// A start from the end of the partition restores no checkpoint, and moves
// the commit to the end. Until a run writes a record after it, a start
// without it ignores the checkpoints too: they would miss the records that the
// start from the end skipped.
func TestCheckpoint_IgnoredByAStartFromTheEnd(t *testing.T) {
	h := newCrashHarness(t, 7, 60, false, true)
	h.offsets.end = 20
	h.start()
	h.consume(20)
	require.NoError(t, h.committer.commit(context.Background(), h.now))
	h.checkpoint()

	h.offsets.end = 40
	h.fromEnd = true
	h.start()
	require.Nil(t, h.restored)
	require.Equal(t, int64(40), h.pos)
	require.Equal(t, int64(39), h.offsets.committedOffset, "the start commits the end")
	require.Equal(t, 1.0, testutil.ToFloat64(h.builder.metrics.restartStarts.WithLabelValues(startFromPartitionEnd)))

	h.fromEnd = false
	h.start()
	require.Nil(t, h.restored)
	require.Equal(t, int64(40), h.pos)
	require.Equal(t, 1.0, testutil.ToFloat64(h.builder.metrics.checkpointsIgnored.WithLabelValues(checkpointIgnoredCommitted)))
}

// With cuts that depend only on the data, a run that restarts from a
// checkpoint uploads the same chunks, under the same keys, as a run that never
// restarts: restored chunks continue as if nothing happened.
func TestCheckpoint_BuildsTheSameChunksAsARunWithoutRestarts(t *testing.T) {
	keys := func(h *crashHarness) []string {
		var keys []string
		for _, ch := range h.writer.uploaded() {
			keys = append(keys, fmt.Sprintf("%d/%d/%d/%d", ch.Fingerprint, ch.From, ch.Through, ch.Checksum))
		}
		slices.Sort(keys)
		return slices.Compact(keys)
	}
	for seed := range uint64(4) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			once := newCrashHarness(t, seed, 120, false, true)
			once.start()
			once.consume(120)
			once.drain()

			restarted := newCrashHarness(t, seed, 120, false, true)
			restarted.start()
			for _, n := range []int{30, 25, 40} {
				restarted.consume(n)
				// One upload fails, so a finalized chunk is checkpointed with
				// its encoded form.
				restarted.writer.failNext(1)
				restarted.flush()
				_, _ = restarted.indexer.rotate(context.Background(), restarted.now, true)
				require.NoError(t, restarted.committer.commit(context.Background(), restarted.now))
				restarted.consume(1)
				restarted.checkpoint()
				restarted.start()
				require.NotNil(t, restarted.restored)
			}
			restarted.consume(120)
			restarted.drain()

			require.Equal(t, keys(once), keys(restarted))
			restarted.requireNoEntryInTwoChunks()
		})
	}
}

// A restart with checkpoints resumes after the checkpoint of its stop, so it
// consumes nothing again, while one without them consumes again from the low
// watermark.
// A start on a positions topic that another created, which accepts smaller
// messages than the max record, caps its records below them, so its commits
// fit.
func TestService_CapsRecordsAtThePositionsTopicsMaxMessage(t *testing.T) {
	ctx := testContext(t)
	kafkaCfg := testKafkaConfig(t, 1)
	cfg := testConfig(t, 0)
	cfg.PositionsTopicCreate = false
	positionsCfg := kafkaCfg
	positionsCfg.Topic = cfg.positionsTopic()
	resp, err := kadm.NewClient(newTestProducer(t, positionsCfg)).CreateTopic(ctx, 1, -1, map[string]*string{"max.message.bytes": kadm.StringPtr("1048588")}, positionsCfg.Topic)
	require.NoError(t, err)
	require.NoError(t, resp.Err)

	s, err := newTestKafkaService(kafkaCfg, cfg, prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s)) })
	require.Equal(t, 1048588-positionsRecordSlack, s.committer.maxBytes)
}

func TestService_ResumesAfterItsCheckpoint(t *testing.T) {
	for _, tc := range []struct{ checkpoints, blockStore bool }{{false, false}, {true, false}, {true, true}} {
		checkpoints := tc.checkpoints
		t.Run(fmt.Sprintf("checkpoints=%t/block_store=%t", tc.checkpoints, tc.blockStore), func(t *testing.T) {
			ctx := testContext(t)
			kafkaCfg := testKafkaConfig(t, 1)
			producer := newTestProducer(t, kafkaCfg)
			var recs []*kgo.Record
			for i := range 5 {
				recs = append(recs, flatRecord(t, 0, "tenant-a", `{app="test"}`, base.Add(time.Duration(i)*time.Second), fmt.Sprintf("line %d", i)))
			}
			produce(t, producer, recs...)

			cfg := testConfig(t, 0)
			cfg.ConsumerGroup = "test-checkpoints"
			if checkpoints {
				cfg.CheckpointDirectory = t.TempDir()
			}
			cfg.BlockStoreEnabled = tc.blockStore
			start := func() *Service {
				t.Helper()
				s, err := newTestKafkaService(kafkaCfg, cfg, prometheus.NewRegistry())
				require.NoError(t, err)
				require.NoError(t, services.StartAndAwaitRunning(ctx, s))
				return s
			}

			s := start()
			require.Eventually(t, func() bool {
				return testutil.ToFloat64(s.builder.metrics.lastOffset) == float64(recs[4].Offset)
			}, 10*time.Second, 10*time.Millisecond)
			// The stop makes the last commit, whose W is the first record,
			// since one open chunk holds them all, then checkpoints.
			require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))

			after := flatRecord(t, 0, "tenant-a", `{app="test"}`, base.Add(time.Minute), "after")
			produce(t, producer, after)
			s = start()
			t.Cleanup(func() {
				require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))
			})
			m := s.builder.metrics
			require.Eventually(t, func() bool {
				return testutil.ToFloat64(m.lastOffset) == float64(after.Offset)
			}, 10*time.Second, 10*time.Millisecond)
			lines := func() []string {
				t.Helper()
				var lines []string
				for _, tn := range s.builder.tenantList() {
					for _, st := range tn.streamList() {
						st.chunkMtx.Lock()
						for _, c := range st.chunks {
							lines = append(lines, memChunkLines(t, c.mc)...)
						}
						st.chunkMtx.Unlock()
					}
				}
				return lines
			}
			require.Equal(t, []string{"line 0", "line 1", "line 2", "line 3", "line 4", "after"}, lines())

			if !checkpoints {
				require.Equal(t, 1.0, testutil.ToFloat64(m.restartStarts.WithLabelValues(startFromRecord)))
				require.Equal(t, 0.0, testutil.ToFloat64(m.startOffset))
				require.Equal(t, 5.0, testutil.ToFloat64(m.restartReplayedOffsets))
				require.Equal(t, 6.0, testutil.ToFloat64(m.records), "the start consumes the records of the open chunk again")
				return
			}
			require.Equal(t, 1.0, testutil.ToFloat64(m.restartStarts.WithLabelValues(startFromCheckpoint)))
			require.Equal(t, 5.0, testutil.ToFloat64(m.startOffset))
			require.Zero(t, testutil.ToFloat64(m.restartReplayedOffsets))
			require.Equal(t, 1.0, testutil.ToFloat64(m.records), "the start consumes only the record after the checkpoint")
			require.Equal(t, 1.0, testutil.ToFloat64(m.checkpointRestoredChunks))

			// The start checkpointed the restored state under its own run.
			seqs, err := checkpointFiles(cfg.CheckpointDirectory)
			require.NoError(t, err)
			h, err := readCheckpoint(filepath.Join(cfg.CheckpointDirectory, checkpointName(seqs[0])), checkpointVisitor{})
			require.NoError(t, err)
			require.Equal(t, s.run, h.run)
		})
	}
}
