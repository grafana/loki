package chunkbuilder

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/modules"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/logproto"
	logql_log "github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"

	"github.com/grafana/loki/pkg/push"
)

// readTestCheckpoint returns the streams of the newest checkpoint in dir, by
// labels, and its header.
func readTestCheckpoint(t *testing.T, dir string) (checkpointHeader, map[string]checkpointStream) {
	t.Helper()
	seqs, err := checkpointFiles(dir)
	require.NoError(t, err)
	require.NotEmpty(t, seqs)
	streams := map[string]checkpointStream{}
	h, err := readCheckpoint(filepath.Join(dir, checkpointName(seqs[0])), checkpointVisitor{
		stream: func(s checkpointStream) error { streams[s.labels] = s; return nil },
	})
	require.NoError(t, err)
	return h, streams
}

// chunkLines returns the lines that c holds, decoded from its checkpoint form.
func chunkLines(t *testing.T, c checkpointChunk, cfg Config) []string {
	t.Helper()
	period := testSchemaConfig("2020-10-24:v13").Configs[0]
	_, headFmt, err := period.ChunkFormat()
	require.NoError(t, err)
	mc, err := memchunkFromCheckpoint(cfg, c, headFmt)
	require.NoError(t, err)
	return memChunkLines(t, mc)
}

// memChunkLines returns the lines that mc holds, in order.
func memChunkLines(t *testing.T, mc *chunkenc.MemChunk) []string {
	t.Helper()
	it, err := mc.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, 0).Add(1<<62), logproto.FORWARD, logql_log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
	require.NoError(t, err)
	defer it.Close()
	var lines []string
	for it.Next() {
		lines = append(lines, it.At().Line)
	}
	require.NoError(t, it.Err())
	return lines
}

// A checkpoint holds every stream with its open and unflushed chunks, its
// uploaded chunks whose head has not shipped, and its positions.
func TestCheckpoint_HoldsTheBuilderState(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, m := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	// The flushed chunks go into head 1, which never ships.
	b.flusher.index = func(string, labels.Labels, model.Fingerprint, index.ChunkMeta) uint64 { return 1 }
	b.shipped = func() uint64 { return 0 }
	a, sb, c := labels.FromStrings("app", "a"), labels.FromStrings("app", "b"), labels.FromStrings("app", "c")

	// a1 is uploaded, but its head has not shipped.
	pushEntries(t, b, "tenant", a, base, entry(base, "a1"))
	b.sweep(testNow.Add(time.Hour))
	uploaded := b.takeFinalized(t)
	require.Len(t, uploaded, 1)
	// c1 is finalized, but not flushed.
	pushEntries(t, b, "tenant", c, base, entry(base, "c1"))
	b.sweep(testNow.Add(time.Hour))
	// a2 and b1 are open.
	pushEntries(t, b, "tenant", a, base, entry(base.Add(time.Second), "a2"), entry(base.Add(2*time.Second), "a3"))
	pushEntries(t, b, "tenant", sb, base, entry(base, "b1"))

	// The start skipped entries of a and of a stream that this run has not
	// seen. As the walk, the checkpoint carries only the second.
	raw, _ := a.HashWithoutLabels(nil)
	const unseen = 42
	b.skips.Store(&skipMap{positions: map[uint64]position{streamKey("tenant", raw): {offset: 9}, unseen: {offset: 9}}, max: 9})

	dir := t.TempDir()
	next := atomic.NewInt64(b.offset)
	header := checkpointHeader{topic: testTopic, partition: 0, run: "run", settings: newCheckpointSettings(cfg, testSchemaConfig("2020-10-24:v13"))}
	ckpt, err := newCheckpointer(dir, header, b.builder, next, b.shipped, m, log.NewNopLogger())
	require.NoError(t, err)
	require.NoError(t, ckpt.checkpoint(testNow))
	skips := map[uint64]position{}
	_, err = readCheckpoint(filepath.Join(dir, checkpointName(1)), checkpointVisitor{skip: func(key uint64, p position) { skips[key] = p }})
	require.NoError(t, err)
	require.Equal(t, map[uint64]position{unseen: {offset: 9}}, skips)
	require.Positive(t, testutil.ToFloat64(m.checkpointBytes))
	require.Equal(t, 3.0, testutil.ToFloat64(m.checkpointChunks))
	// No chunk cut a block, so every entry is in a head: a2 and a3, b1, and
	// c1, which no flush closed yet.
	require.Positive(t, testutil.ToFloat64(m.checkpointDataBytes))
	require.Positive(t, testutil.ToFloat64(m.checkpointHeadBytes))
	require.Equal(t, 4.0, testutil.ToFloat64(m.checkpointHeadEntries))

	h, streams := readTestCheckpoint(t, dir)
	require.Equal(t, b.offset, h.next)
	require.Equal(t, "run", h.run)
	require.Len(t, streams, 3)

	sa := streams[a.String()]
	require.Len(t, sa.pending, 1)
	require.Equal(t, chunkMeta(&uploaded[0]), sa.pending[0].meta)
	require.Equal(t, position{offset: 0}, sa.pending[0].start)
	require.Equal(t, position{offset: 0}, sa.durable, "the unshipped chunk holds back the stream")
	require.Len(t, sa.chunks, 1)
	require.False(t, sa.chunks[0].closed)
	require.Equal(t, position{offset: 2}, sa.chunks[0].start)
	require.Equal(t, position{offset: 2, index: 2}, sa.next)
	require.Equal(t, "a3", sa.last.line)
	require.Equal(t, []string{"a2", "a3"}, chunkLines(t, sa.chunks[0], cfg))

	sc := streams[c.String()]
	require.Empty(t, sc.pending)
	require.Len(t, sc.chunks, 1)
	require.True(t, sc.chunks[0].closed)
	require.Equal(t, finalizeIdle, sc.chunks[0].reason)
	require.Equal(t, position{offset: 1}, sc.durable)
	require.Equal(t, []string{"c1"}, chunkLines(t, sc.chunks[0], cfg))

	sbs := streams[sb.String()]
	require.Equal(t, []string{"b1"}, chunkLines(t, sbs.chunks[0], cfg))
	require.Equal(t, uint64(b.streamFor("tenant", model.Fingerprint(sbs.fp)).fp), sbs.fp)
}

// A checkpointer keeps the newest checkpoints only, and continues after the
// newest one in its directory.
func TestCheckpointer_KeepsTheNewest(t *testing.T) {
	cfg := testBuilderConfig(t)
	b, m := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	pushEntries(t, b, "tenant", labels.FromStrings("app", "a"), base, entry(base, "a1"))
	dir := t.TempDir()
	next := atomic.NewInt64(1)
	newCkpt := func() *checkpointer {
		c, err := newCheckpointer(dir, checkpointHeader{topic: testTopic}, b.builder, next, b.shipped, m, log.NewNopLogger())
		require.NoError(t, err)
		return c
	}
	c := newCkpt()
	for range 3 {
		require.NoError(t, c.checkpoint(testNow))
	}
	seqs, err := checkpointFiles(dir)
	require.NoError(t, err)
	require.Equal(t, []uint64{3, 2}, seqs)

	c = newCkpt()
	require.NoError(t, c.checkpoint(testNow))
	seqs, err = checkpointFiles(dir)
	require.NoError(t, err)
	require.Equal(t, []uint64{4, 3}, seqs)

	c.remove()
	seqs, err = checkpointFiles(dir)
	require.NoError(t, err)
	require.Empty(t, seqs)

	t.Run("keeps the restored checkpoint until the run produced a record", func(t *testing.T) {
		dir := t.TempDir()
		writeTestCheckpoint(t, dir, 1)
		// A newer checkpoint that the start ignored.
		require.NoError(t, os.WriteFile(filepath.Join(dir, checkpointName(2)), []byte("corrupt"), 0o600))
		c, err := newCheckpointer(dir, checkpointHeader{topic: testTopic}, b.builder, next, b.shipped, m, log.NewNopLogger())
		require.NoError(t, err)
		recorded := atomic.NewBool(false)
		c.keepRestored(1, recorded.Load)
		for _, want := range [][]uint64{{3, 2, 1}, {4, 3, 1}} {
			require.NoError(t, c.checkpoint(testNow))
			seqs, err := checkpointFiles(dir)
			require.NoError(t, err)
			require.Equal(t, want, seqs, "no checkpoint of this run can be restored yet")
		}
		recorded.Store(true)
		require.NoError(t, c.checkpoint(testNow))
		seqs, err := checkpointFiles(dir)
		require.NoError(t, err)
		require.Equal(t, []uint64{5, 4}, seqs)
	})

	t.Run("nothing to checkpoint before the start resolved", func(t *testing.T) {
		c, err := newCheckpointer(t.TempDir(), checkpointHeader{}, b.builder, atomic.NewInt64(-1), b.shipped, m, log.NewNopLogger())
		require.NoError(t, err)
		require.NoError(t, c.checkpoint(testNow))
		seqs, err := checkpointFiles(c.dir)
		require.NoError(t, err)
		require.Empty(t, seqs)
	})
}

// A chunk-builder whose checkpoint directory another one uses fails to start,
// since they would read and remove each other's checkpoints and chunk files,
// and one starts once the other stopped.
func TestService_OneChunkBuilderPerCheckpointDirectory(t *testing.T) {
	cfg := testConfig(t, 0)
	cfg.CheckpointDirectory = t.TempDir()
	cfg.BlockStoreEnabled = true
	first, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
	require.NoError(t, services.StartAndAwaitRunning(testContext(t), first))

	second, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
	err := services.StartAndAwaitRunning(testContext(t), second)
	require.ErrorContains(t, err, "another chunk-builder uses the checkpoint directory")

	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), first))
	third, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
	require.NoError(t, services.StartAndAwaitRunning(testContext(t), third))
	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), third))
}

// A running chunk-builder checkpoints every interval and when it stops, and
// removes its checkpoints on a prepared stop, once everything is durable.
func TestService_Checkpoints(t *testing.T) {
	newService := func(t *testing.T) (*Service, Config) {
		cfg := testConfig(t, 0)
		cfg.CheckpointDirectory = t.TempDir()
		cfg.CheckpointInterval = 10 * time.Millisecond
		cfg.ShutdownMarkerPath = t.TempDir()
		s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
		require.NoError(t, services.StartAndAwaitRunning(testContext(t), s))
		s.next.Store(1)
		var buf []byte
		s.builder.push("tenant", []push.Entry{entry(base, "a1")}, labels.FromStrings("app", "a"), 0, base, testNow, &buf)
		return s, cfg
	}

	t.Run("while running and on stop", func(t *testing.T) {
		s, cfg := newService(t)
		m := s.builder.metrics
		require.Eventually(t, func() bool {
			return testutil.ToFloat64(m.lastCheckpoint) > 0
		}, 10*time.Second, 10*time.Millisecond)
		require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))

		// The stop's checkpoint holds the open chunk that the stop discarded.
		h, streams := readTestCheckpoint(t, cfg.CheckpointDirectory)
		require.Equal(t, int64(1), h.next)
		require.Len(t, streams, 1)
		require.Equal(t, []string{"a1"}, chunkLines(t, streams[`{app="a"}`].chunks[0], cfg))
		seqs, err := checkpointFiles(cfg.CheckpointDirectory)
		require.NoError(t, err)
		require.LessOrEqual(t, len(seqs), checkpointsKept)
	})

	t.Run("a prepared stop removes them", func(t *testing.T) {
		s, cfg := newService(t)
		require.Eventually(t, func() bool {
			seqs, err := checkpointFiles(cfg.CheckpointDirectory)
			return err == nil && len(seqs) > 0
		}, 10*time.Second, 10*time.Millisecond)
		code, _ := request(s.PrepareShutdownHandler, http.MethodPost)
		require.Equal(t, http.StatusNoContent, code)
		s.StopAsync()
		require.ErrorIs(t, s.AwaitTerminated(context.Background()), modules.ErrStopProcess)
		seqs, err := checkpointFiles(cfg.CheckpointDirectory)
		require.NoError(t, err)
		require.Empty(t, seqs)
	})
}

// Checkpoints read finalized chunks while the flush workers encode them, and
// open chunks while pushes append to them.
func TestCheckpoint_WhilePushingAndFlushing(t *testing.T) {
	for _, blockStore := range []bool{false, true} {
		t.Run(fmt.Sprintf("block_store=%t", blockStore), func(t *testing.T) {
			cfg := testConfig(t, 0)
			cfg.CheckpointDirectory = t.TempDir()
			cfg.CheckpointInterval = time.Hour
			// Small blocks, so chunks cut them into the block store.
			cfg.BlockSize, cfg.TargetChunkSize = 1<<10, 16<<10
			cfg.BlockStoreEnabled = blockStore
			s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
			require.NoError(t, services.StartAndAwaitRunning(testContext(t), s))
			t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s)) })
			s.next.Store(1)

			var wg sync.WaitGroup
			done := make(chan struct{})
			wg.Add(1)
			go func() {
				defer wg.Done()
				var buf []byte
				for i := 0; ; i++ {
					select {
					case <-done:
						return
					default:
					}
					ls := labels.FromStrings("app", fmt.Sprint(i%8))
					line := fmt.Sprintf("%08d with some padding so that the blocks fill up", i)
					s.builder.push("tenant", []push.Entry{entry(base.Add(time.Duration(i)*time.Millisecond), line)}, ls, int64(i), base, testNow, &buf)
					if i%500 == 0 {
						// Finalize every open chunk, so the flush workers
						// encode them, and the streams' next chunks reuse
						// their files.
						s.builder.sweep(testNow.Add(time.Hour))
					}
				}
			}()
			for range 20 {
				require.NoError(t, s.checkpointer.checkpoint(testNow))
				// Every chunk of the checkpoint holds the entries it says,
				// within its bounds, even if its stream's file was reused.
				_, streams := readTestCheckpoint(t, cfg.CheckpointDirectory)
				period := testSchemaConfig("2020-10-24:v13").Configs[0]
				_, headFmt, err := period.ChunkFormat()
				require.NoError(t, err)
				for _, st := range streams {
					for _, cc := range st.chunks {
						mc, err := memchunkFromCheckpoint(cfg, cc, headFmt)
						require.NoError(t, err)
						it, err := mc.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, 0).Add(1<<62), logproto.FORWARD, logql_log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
						require.NoError(t, err)
						n := 0
						for it.Next() {
							e := it.At()
							require.False(t, e.Timestamp.Before(cc.from) || e.Timestamp.After(cc.through), "an entry outside its chunk's bounds")
							n++
						}
						require.NoError(t, it.Close())
						require.Equal(t, mc.Size(), n)
					}
				}
			}
			close(done)
			wg.Wait()
			if blockStore {
				require.Positive(t, testutil.ToFloat64(s.builder.metrics.blockStoreFiles), "the store held blocks")
			}
		})
	}
}
