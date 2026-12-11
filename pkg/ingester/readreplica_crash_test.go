package ingester

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/testkafka"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
)

// TestReadReplica_NoEntryIsLostOrDuplicatedWhereverItCrashes runs a read
// replica through random steps: it consumes records in batches, sweeps all or
// some of its streams, closes chunks without moving them to files, as when
// the moves fail, checkpoints and crashes, while time passes. A crash keeps
// only the replica's directory. It may leave half-written chunk files and
// checkpoints behind, the files of chunks a sweep evicted, and a torn latest
// checkpoint. Every start restores the directory and picks the offset to
// consume from as the service does, so a crash can also happen while the
// replica replays what it lost.
//
// After every step, it checks that the replica serves every entry it applied
// within the retain period exactly once, and no entry twice; that no query
// misses a chunk file; and that the chunks in memory match the gauge. After
// every sweep, it checks that the chunk files are exactly those of the
// replica's chunks.
func TestReadReplica_NoEntryIsLostOrDuplicatedWhereverItCrashes(t *testing.T) {
	for seed := range uint64(16) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			runReadReplicaCrashTest(t, seed)
		})
	}
}

// crashStreams are the streams the partition's records are of.
var crashStreams = []string{`{app="a"}`, `{app="b"}`, `{app="c"}`, `{app="d"}`}

// A replicaCrashHarness holds what survives a crash, and the replica the last
// start built from it.
type replicaCrashHarness struct {
	t        *testing.T
	rng      *rand.Rand
	cfg      ReadReplicaConfig
	kafkaCfg kafka.Config
	now      time.Time
	history  []string

	// What survives a crash: the partition, and the replica's directory.
	records []crashRecord
	entries int

	// The replica of the last start. It applied the records before next, and
	// is applying the batch that ends at batchEnd.
	r        *ReadReplica
	next     int64
	batchEnd int64

	// What the run went through.
	starts, checkpointStarts, maxFiles int
}

type crashRecord struct {
	ingestedAt time.Time
	labels     string
	entries    []logproto.Entry
}

func runReadReplicaCrashTest(t *testing.T, seed uint64) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	h := &replicaCrashHarness{
		t:        t,
		rng:      rand.New(rand.NewPCG(seed, 99)),
		cfg:      readReplicaTestConfig(t),
		kafkaCfg: kafkaCfg,
		// Leave room for the entries before the time queries end.
		now: time.Now().Add(-24 * time.Hour).Truncate(time.Second),
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the last steps:\n%s", strings.Join(h.history[max(0, len(h.history)-60):], "\n"))
		}
	})
	h.start()

	steps := []struct {
		weight int
		run    func()
	}{
		{25, h.produce},
		{35, func() { h.consume(1 + h.rng.IntN(4)) }},
		{12, h.tick},
		{8, h.sweep},
		{3, h.sweepSome},
		{3, h.closeWithoutSpilling},
		{6, h.checkpoint},
		{2, h.crash},
		{2, h.crashWhileEvicting},
	}
	total := 0
	for _, s := range steps {
		total += s.weight
	}
	for range 800 {
		n := h.rng.IntN(total)
		for _, s := range steps {
			if n < s.weight {
				s.run()
				break
			}
			n -= s.weight
		}
		h.check()
	}

	// Whatever happened, the replica serves everything once it catches up,
	// and again after one more crash.
	h.consume(len(h.records))
	h.sweep()
	h.check()
	h.crash()
	h.consume(len(h.records))
	h.check()
	require.Positive(t, h.maxFiles, "the replica moves chunks to files")
	t.Logf("starts: %d, from a checkpoint: %d, most chunk files: %d", h.starts, h.checkpointStarts, h.maxFiles)
}

func (h *replicaCrashHarness) logf(format string, args ...any) {
	h.history = append(h.history, fmt.Sprintf("%s next=%d records=%d: ", h.now.Format(time.TimeOnly), h.next, len(h.records))+fmt.Sprintf(format, args...))
}

// produce appends records at the current time to the partition.
func (h *replicaCrashHarness) produce() {
	n := 1 + h.rng.IntN(3)
	for range n {
		offset := len(h.records)
		rec := crashRecord{ingestedAt: h.now, labels: crashStreams[h.rng.IntN(len(crashStreams))]}
		for i := range 1 + h.rng.IntN(8) {
			h.entries++
			rec.entries = append(rec.entries, logproto.Entry{
				Timestamp: h.now.Add(time.Duration(h.entries) * time.Microsecond),
				// About eight entries fill a block, so chunks fill up too,
				// sometimes in the middle of a record.
				Line: fmt.Sprintf("%06d-%d %s", offset, i, strings.Repeat("x", 48)),
			})
		}
		h.records = append(h.records, rec)
	}
	h.logf("produced %d records", n)
}

// consume applies up to n records, in batches, as the partition reader does:
// the offset a checkpoint resumes from moves past a batch only once the
// replica applied all of it.
func (h *replicaCrashHarness) consume(n int) {
	from := h.next
	for range n {
		if h.next >= int64(len(h.records)) {
			break
		}
		if h.next == h.batchEnd {
			h.batchEnd = min(h.next+1+h.rng.Int64N(5), int64(len(h.records)))
		}
		rec := h.records[h.next]
		pushToReplica(h.t, h.r, h.next, rec.ingestedAt, rec.labels, rec.entries...)
		h.next++
		if h.next == h.batchEnd {
			h.r.nextOffset.Store(h.next)
		}
	}
	h.logf("consumed the records [%d, %d), batch ends at %d", from, h.next, h.batchEnd)
}

func (h *replicaCrashHarness) tick() {
	d := time.Duration(1+h.rng.IntN(10)) * time.Minute
	h.now = h.now.Add(d)
	h.logf("%s passed", d)
}

func (h *replicaCrashHarness) sweep() {
	h.r.sweep(h.now)
	h.logf("swept")
	h.checkFiles()
}

// sweepSome sweeps some of the streams, as a sweep that crashes halfway does,
// and then crashes half of the time.
func (h *replicaCrashHarness) sweepSome() {
	st := &sweepState{now: h.now}
	var swept []string
	for _, inst := range h.r.getInstances() {
		_ = inst.streams.ForEach(func(s *stream) (bool, error) {
			if h.rng.IntN(2) == 0 {
				swept = append(swept, s.labelsString)
				h.r.sweepStream(inst, s, st)
			}
			return true, nil
		})
	}
	h.logf("swept the streams %v", swept)
	h.checkFiles()
	if h.rng.IntN(2) == 0 {
		h.crash()
	}
}

// closeWithoutSpilling closes the chunks a sweep would, but moves none to a
// file, as a sweep does when it fails to write them.
func (h *replicaCrashHarness) closeWithoutSpilling() {
	for _, inst := range h.r.getInstances() {
		_ = inst.streams.ForEach(func(s *stream) (bool, error) {
			idle := h.r.chunkIdlePeriod(inst.instanceID, s)
			s.chunkMtx.Lock()
			closeChunks(s, idle, h.r.ingesterCfg.MaxChunkAge, h.now)
			s.chunkMtx.Unlock()
			return true, nil
		})
	}
	h.logf("closed chunks without moving them to files")
}

func (h *replicaCrashHarness) checkpoint() {
	require.NoError(h.t, h.r.checkpoint())
	h.logf("checkpointed the offset %d as %d", h.r.nextOffset.Load(), h.r.checkpointSeq)
	require.LessOrEqual(h.t, len(checkpointFilesOf(h.t, h.cfg)), checkpointsKept)
}

// crash drops the replica, and may leave behind what a crash in the middle
// of writing a chunk file or a checkpoint leaves, or tear the latest
// checkpoint. Then it starts a new replica.
func (h *replicaCrashHarness) crash() {
	var debris []string
	if h.rng.IntN(2) == 0 {
		path := filepath.Join(h.cfg.chunksDir(), fmt.Sprintf("crash-%d%s", h.starts, chunkFileTmpSuffix))
		require.NoError(h.t, os.WriteFile(path, []byte("half a chunk"), 0o600))
		debris = append(debris, "a half-written chunk file")
	}
	if h.rng.IntN(2) == 0 {
		require.NoError(h.t, os.MkdirAll(h.cfg.checkpointsDir(), 0o750))
		path := filepath.Join(h.cfg.checkpointsDir(), checkpointName(h.r.checkpointSeq+1)+".tmp")
		require.NoError(h.t, os.WriteFile(path, []byte("half a checkpoint"), 0o600))
		debris = append(debris, "a half-written checkpoint")
	}
	if files := checkpointFilesOf(h.t, h.cfg); len(files) > 0 && h.rng.IntN(4) == 0 {
		latest := files[len(files)-1]
		info, err := os.Stat(latest)
		require.NoError(h.t, err)
		require.NoError(h.t, os.Truncate(latest, info.Size()/2))
		debris = append(debris, "a torn checkpoint "+filepath.Base(latest))
	}
	h.logf("crashed, leaving %v", debris)
	h.start()
}

// crashWhileEvicting sweeps and crashes before the sweep removed the files of
// some of the chunks it evicted.
func (h *replicaCrashHarness) crashWhileEvicting() {
	before := map[string][]byte{}
	for _, path := range chunkFiles(h.t, h.cfg) {
		b, err := os.ReadFile(path)
		require.NoError(h.t, err)
		before[path] = b
	}
	h.r.sweep(h.now)
	kept := 0
	for path, b := range before {
		if _, err := os.Stat(path); os.IsNotExist(err) && h.rng.IntN(2) == 0 {
			require.NoError(h.t, os.WriteFile(path, b, 0o600))
			kept++
		}
	}
	h.logf("swept, keeping the files of %d evicted chunks", kept)
	h.crash()
}

// start builds a replica from the directory, as the service starts.
func (h *replicaCrashHarness) start() {
	h.starts++
	r := newTestReadReplica(h.t, h.cfg, h.kafkaCfg)
	require.NoError(h.t, r.restoreChunkFiles())
	checkpointOffset, ok, err := r.restoreCheckpoint()
	require.NoError(h.t, err)
	r.sweep(h.now)

	timeOffset := h.offsetAfter(h.now.Add(-h.cfg.RetainPeriod - readReplicaStartMargin))
	offset, source := pickStartOffset(checkpointOffset, ok, timeOffset)
	r.nextOffset.Store(offset)
	h.r, h.next, h.batchEnd = r, offset, offset
	h.logf("started from the offset %d of the %s (checkpoint %t at %d)", offset, source, ok, checkpointOffset)
	if source == startOffsetFromCheckpoint {
		h.checkpointStarts++
	}

	tmp, err := filepath.Glob(filepath.Join(h.cfg.chunksDir(), "*"+chunkFileTmpSuffix))
	require.NoError(h.t, err)
	require.Empty(h.t, tmp, "the start removes half-written chunk files")
	h.checkFiles()
}

// offsetAfter returns the offset of the first record at t or later, or the
// partition's end offset.
func (h *replicaCrashHarness) offsetAfter(t time.Time) int64 {
	for offset, rec := range h.records {
		if !rec.ingestedAt.Before(t) {
			return int64(offset)
		}
	}
	return int64(len(h.records))
}

// check checks that the replica serves every entry it applied within the
// retain period exactly once, and no entry twice.
func (h *replicaCrashHarness) check() {
	h.t.Helper()
	served, inMemory := h.served()
	retainedFrom := h.now.Add(-h.cfg.RetainPeriod)
	for offset, rec := range h.records {
		for _, e := range rec.entries {
			n := served[e.Line]
			if n > 1 {
				h.t.Fatalf("the replica serves the entry %q of %s %d times", e.Line, rec.labels, n)
			}
			if n == 0 && int64(offset) < h.next && !rec.ingestedAt.Before(retainedFrom) {
				h.t.Fatalf("the replica lost the entry %q of %s, of the record at offset %d ingested at %s", e.Line, rec.labels, offset, rec.ingestedAt.Format(time.TimeOnly))
			}
		}
	}
	for _, reason := range []string{chunkFileMissing, chunkFileCorrupt, chunkFileMismatch} {
		require.Zero(h.t, testutil.ToFloat64(h.r.metrics.chunkFileReadFailures.WithLabelValues(reason)), reason)
	}
	require.Equal(h.t, float64(inMemory), testutil.ToFloat64(h.r.metrics.memoryChunks), "the chunks in memory")
}

// served returns how many times the replica serves each line, reading each
// chunk on its own so that nothing merges duplicates, and how many chunks it
// has in memory.
func (h *replicaCrashHarness) served() (map[string]int, int) {
	served := map[string]int{}
	inMemory := 0
	ctx := context.Background()
	for _, inst := range h.r.getInstances() {
		_ = inst.streams.ForEach(func(s *stream) (bool, error) {
			pipeline := log.NewNoopPipeline().ForStream(s.labels)
			s.chunkMtx.RLock()
			its := make([]iter.EntryIterator, 0, len(s.chunks))
			for _, c := range s.chunks {
				if c.inMemory() {
					inMemory++
				}
				it, err := s.chunkIterator(ctx, c, time.Unix(0, 0), h.now.Add(time.Hour), logproto.FORWARD, pipeline)
				require.NoError(h.t, err)
				its = append(its, it)
			}
			s.chunkMtx.RUnlock()
			for _, it := range its {
				for it.Next() {
					served[it.At().Line]++
				}
				require.NoError(h.t, it.Err())
				require.NoError(h.t, it.Close())
			}
			return true, nil
		})
	}
	return served, inMemory
}

// checkFiles checks that the chunk files are exactly those of the replica's
// chunks.
func (h *replicaCrashHarness) checkFiles() {
	h.t.Helper()
	want := map[string]bool{}
	for _, inst := range h.r.getInstances() {
		_ = inst.streams.ForEach(func(s *stream) (bool, error) {
			s.chunkMtx.RLock()
			defer s.chunkMtx.RUnlock()
			for _, c := range s.chunks {
				if !c.inMemory() {
					require.False(h.t, want[c.disk.path], "two chunks point to %s", c.disk.path)
					want[c.disk.path] = true
				}
			}
			return true, nil
		})
	}
	got := map[string]bool{}
	for _, path := range chunkFiles(h.t, h.cfg) {
		got[path] = true
	}
	require.Equal(h.t, want, got, "the chunk files")
	h.maxFiles = max(h.maxFiles, len(got))
}
