package ingester

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/kafka/testkafka"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// checkpointFilesOf returns the checkpoints of the replica, oldest first.
func checkpointFilesOf(t *testing.T, cfg ReadReplicaConfig) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(cfg.checkpointsDir(), checkpointFilePrefix+"*"))
	require.NoError(t, err)
	return files
}

// restoredReplica returns a replica that restored the directory of cfg, and
// the offset its checkpoint resumes from.
func restoredReplica(t *testing.T, cfg ReadReplicaConfig) (*ReadReplica, int64, bool) {
	t.Helper()
	r := newSpillTestReplica(t, cfg)
	offset, ok, err := r.restoreCheckpoint()
	require.NoError(t, err)
	return r, offset, ok
}

// A checkpoint restores the chunks in memory and where each stream resumes,
// and the chunk files restore the others.
func TestReadReplica_CheckpointRestore(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	r1 := newSpillTestReplica(t, cfg)
	now := time.Now()
	pushToReplica(t, r1, 1, now.Add(-2*time.Hour), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-2 * time.Hour), Line: "a1"})
	r1.sweep(now)
	pushToReplica(t, r1, 2, now.Add(-time.Minute), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "a2"})
	pushToReplica(t, r1, 3, now.Add(-time.Minute), `{app="b"}`,
		logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "b1"},
		logproto.Entry{Timestamp: now.Add(-time.Minute + time.Second), Line: "b2"},
	)
	r1.nextOffset.Store(4)
	require.NoError(t, r1.checkpoint())
	require.Len(t, checkpointFilesOf(t, cfg), 1)
	require.Positive(t, testutil.ToFloat64(r1.replicaMetrics.checkpointSize))

	r2, offset, ok := restoredReplica(t, cfg)
	require.True(t, ok)
	require.Equal(t, int64(4), offset)
	require.Equal(t, []string{"a1", "a2"}, queryLines(t, r2, `{app="a"}`))
	require.Equal(t, []string{"b1", "b2"}, queryLines(t, r2, `{app="b"}`))
	require.Equal(t, 2.0, testutil.ToFloat64(r2.metrics.memoryChunks))

	a := replicaStream(t, r2, `{app="a"}`)
	require.Len(t, a.chunks, 2)
	require.False(t, a.chunks[0].inMemory())
	require.True(t, a.chunks[1].inMemory())
	require.False(t, a.chunks[1].closed)
	require.Equal(t, position{offset: 2, index: 0}, a.chunks[1].start)
	require.Equal(t, now.Add(-time.Minute).UnixNano(), a.chunks[1].ingestedAt.UnixNano())
	require.Equal(t, position{offset: 2, index: 1}, a.resume)
	require.Equal(t, position{offset: 3, index: 2}, replicaStream(t, r2, `{app="b"}`).resume)

	// The restored chunks take new entries, and close as they would have.
	pushToReplica(t, r2, 4, now, `{app="b"}`, logproto.Entry{Timestamp: now, Line: "b3"})
	require.Equal(t, []string{"b1", "b2", "b3"}, queryLines(t, r2, `{app="b"}`))
	r2.sweep(now.Add(90 * time.Minute))
	require.Len(t, chunkFiles(t, cfg), 3)
}

// The chunks of a checkpoint that moved to a file after it are restored from
// the file only.
func TestReadReplica_CheckpointChunksInFiles(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	r1 := newSpillTestReplica(t, cfg)
	now := time.Now()
	pushToReplica(t, r1, 1, now.Add(-2*time.Hour), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-2 * time.Hour), Line: "a1"})
	require.NoError(t, r1.checkpoint())
	r1.sweep(now)
	require.Len(t, chunkFiles(t, cfg), 1)

	r2, _, ok := restoredReplica(t, cfg)
	require.True(t, ok)
	a := replicaStream(t, r2, `{app="a"}`)
	require.Len(t, a.chunks, 1)
	require.False(t, a.chunks[0].inMemory())
	require.Equal(t, []string{"a1"}, queryLines(t, r2, `{app="a"}`))
	require.Equal(t, 0.0, testutil.ToFloat64(r2.metrics.memoryChunks))
}

// The replica keeps its last two checkpoints, and restores the previous one
// if the latest is corrupt.
func TestReadReplica_CheckpointFallback(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	r1 := newSpillTestReplica(t, cfg)
	now := time.Now()
	for i := range 3 {
		offset := int64(i + 1)
		pushToReplica(t, r1, offset, now, `{app="a"}`, logproto.Entry{Timestamp: now.Add(time.Duration(i) * time.Second), Line: fmt.Sprintf("a%d", offset)})
		r1.nextOffset.Store(offset + 1)
		require.NoError(t, r1.checkpoint())
	}
	files := checkpointFilesOf(t, cfg)
	require.Equal(t, []string{
		filepath.Join(cfg.checkpointsDir(), checkpointName(2)),
		filepath.Join(cfg.checkpointsDir(), checkpointName(3)),
	}, files)

	r2, offset, ok := restoredReplica(t, cfg)
	require.True(t, ok)
	require.Equal(t, int64(4), offset)
	require.Equal(t, []string{"a1", "a2", "a3"}, queryLines(t, r2, `{app="a"}`))

	// A crash while writing the latest checkpoint truncates it.
	info, err := os.Stat(files[1])
	require.NoError(t, err)
	require.NoError(t, os.Truncate(files[1], info.Size()-3))
	// And leaves another half written.
	tmp := filepath.Join(cfg.checkpointsDir(), checkpointName(4)+".tmp")
	require.NoError(t, os.WriteFile(tmp, []byte("half"), 0o600))

	r3, offset, ok := restoredReplica(t, cfg)
	require.True(t, ok)
	require.Equal(t, int64(3), offset)
	require.Equal(t, []string{"a1", "a2"}, queryLines(t, r3, `{app="a"}`))
	require.Equal(t, position{offset: 2, index: 1}, replicaStream(t, r3, `{app="a"}`).resume)
	require.Equal(t, 1.0, testutil.ToFloat64(r3.replicaMetrics.checkpointReadFailures))
	require.NoFileExists(t, tmp)

	// The next checkpoint doesn't reuse the name of the corrupt one.
	require.NoError(t, r3.checkpoint())
	require.FileExists(t, filepath.Join(cfg.checkpointsDir(), checkpointName(4)))

	t.Run("no checkpoint", func(t *testing.T) {
		_, _, ok := restoredReplica(t, readReplicaTestConfig(t))
		require.False(t, ok)
	})
}

func TestReadCheckpoint_Corrupt(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	r := newSpillTestReplica(t, cfg)
	now := time.Now()
	pushToReplica(t, r, 1, now, `{app="a"}`, logproto.Entry{Timestamp: now, Line: "a1"})
	require.NoError(t, r.checkpoint())
	path := checkpointFilesOf(t, cfg)[0]
	valid, err := os.ReadFile(path)
	require.NoError(t, err)

	for name, corrupt := range map[string]func([]byte) []byte{
		"empty":            func([]byte) []byte { return nil },
		"wrong magic":      func(b []byte) []byte { b[0]++; return b },
		"unknown version":  func(b []byte) []byte { b[4]++; return b },
		"truncated":        func(b []byte) []byte { return b[:len(b)-1] },
		"no trailer":       func(b []byte) []byte { return b[:len(b)-8] },
		"flipped byte":     func(b []byte) []byte { b[len(b)/2]++; return b },
		"after trailer":    func(b []byte) []byte { return append(b, 0) },
		"huge record size": func(b []byte) []byte { return append(b[:5], 0xff, 0xff, 0xff, 0xff, 0x0f) },
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), checkpointName(1))
			require.NoError(t, os.WriteFile(p, corrupt(append([]byte(nil), valid...)), 0o600))
			_, err := readCheckpoint(p, nil)
			require.ErrorIs(t, err, errCorruptCheckpoint)
		})
	}
}

func TestPickStartOffset(t *testing.T) {
	for _, tc := range []struct {
		name             string
		checkpointOffset int64
		hasCheckpoint    bool
		wantOffset       int64
		wantSource       string
	}{
		{name: "no checkpoint", wantOffset: 10, wantSource: startOffsetFromTime},
		{name: "a checkpoint in the retain period", checkpointOffset: 15, hasCheckpoint: true, wantOffset: 15, wantSource: startOffsetFromCheckpoint},
		{name: "a checkpoint at the start of the retain period", checkpointOffset: 10, hasCheckpoint: true, wantOffset: 10, wantSource: startOffsetFromCheckpoint},
		{name: "a checkpoint before the retain period", checkpointOffset: 5, hasCheckpoint: true, wantOffset: 10, wantSource: startOffsetFromTime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offset, source := pickStartOffset(tc.checkpointOffset, tc.hasCheckpoint, 10)
			require.Equal(t, tc.wantOffset, offset)
			require.Equal(t, tc.wantSource, source)
		})
	}
}

// A replica checkpoints when it stops, and resumes from there.
func TestReadReplica_RestartResumesFromCheckpoint(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	cfg := readReplicaTestConfig(t)
	now := time.Now()
	// Offset 0 is before the retain period, so the replica starts at 1.
	produce(t, kafkaCfg, now.Add(-cfg.RetainPeriod-readReplicaStartMargin-time.Minute), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-4 * time.Hour), Line: "too old"})
	produce(t, kafkaCfg, now.Add(-time.Minute), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "a1"})
	produce(t, kafkaCfg, now.Add(-time.Minute), `{app="b"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "b1"})

	r1 := newTestReadReplica(t, cfg, kafkaCfg)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), r1))
	require.Eventually(t, func() bool {
		return r1.nextOffset.Load() == 3
	}, 10*time.Second, 50*time.Millisecond)
	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), r1))
	require.Equal(t, 1.0, testutil.ToFloat64(r1.replicaMetrics.startOffsetSource.WithLabelValues(startOffsetFromTime)))
	require.Len(t, checkpointFilesOf(t, cfg), 1)

	produce(t, kafkaCfg, now, `{app="a"}`, logproto.Entry{Timestamp: now, Line: "a2"})
	r2 := newTestReadReplica(t, cfg, kafkaCfg)
	startReadReplica(t, r2)
	require.Equal(t, 1.0, testutil.ToFloat64(r2.replicaMetrics.startOffsetSource.WithLabelValues(startOffsetFromCheckpoint)))
	require.Eventually(t, func() bool {
		return len(queryLines(t, r2, `{app="a"}`)) >= 2
	}, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, []string{"a1", "a2"}, queryLines(t, r2, `{app="a"}`))
	require.Equal(t, []string{"b1"}, queryLines(t, r2, `{app="b"}`))
	require.Zero(t, testutil.ToFloat64(r2.metrics.resumeSkippedEntries), "nothing before the checkpoint is consumed again")
}

// With StartFromEnd, a replica without a checkpoint starts at the end of its
// partition, and a restarted one still resumes from its checkpoint.
func TestReadReplica_StartFromEnd(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	cfg := readReplicaTestConfig(t)
	cfg.StartFromEnd = true
	require.NoError(t, cfg.Validate())
	now := time.Now()
	produce(t, kafkaCfg, now.Add(-time.Minute), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "before the start"})

	r1 := newTestReadReplica(t, cfg, kafkaCfg)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), r1))
	require.Equal(t, 1.0, testutil.ToFloat64(r1.replicaMetrics.startOffsetSource.WithLabelValues(startOffsetFromEnd)))
	produce(t, kafkaCfg, now, `{app="a"}`, logproto.Entry{Timestamp: now, Line: "a1"})
	require.Eventually(t, func() bool {
		return r1.nextOffset.Load() == 2
	}, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, []string{"a1"}, queryLines(t, r1, `{app="a"}`))
	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), r1))

	produce(t, kafkaCfg, now.Add(time.Second), `{app="a"}`, logproto.Entry{Timestamp: now.Add(time.Second), Line: "a2"})
	r2 := newTestReadReplica(t, cfg, kafkaCfg)
	startReadReplica(t, r2)
	require.Equal(t, 1.0, testutil.ToFloat64(r2.replicaMetrics.startOffsetSource.WithLabelValues(startOffsetFromCheckpoint)))
	require.Eventually(t, func() bool {
		return len(queryLines(t, r2, `{app="a"}`)) >= 2
	}, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, []string{"a1", "a2"}, queryLines(t, r2, `{app="a"}`))
}

// A checkpoint taken while the replica consumes restores every entry once,
// whatever it caught of each stream: replaying the partition from its offset
// adds only what each stream misses.
func TestReadReplica_CheckpointWhileConsuming(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	r1 := newSpillTestReplica(t, cfg)
	now := time.Now()
	const records = 300
	streams := []string{`{app="a"}`, `{app="b"}`, `{app="c"}`}
	record := func(offset int) (string, []logproto.Entry) {
		lbs := streams[offset%len(streams)]
		entries := make([]logproto.Entry, 1+offset%3)
		for i := range entries {
			entries[i] = logproto.Entry{Timestamp: now.Add(time.Duration(offset*10+i) * time.Millisecond), Line: fmt.Sprintf("%d-%d", offset, i)}
		}
		return lbs, entries
	}
	want := map[string][]string{}
	for offset := range records {
		lbs, entries := record(offset)
		for _, e := range entries {
			want[lbs] = append(want[lbs], e.Line)
		}
	}

	var (
		pushErr            error
		half, resume, done = make(chan struct{}), make(chan struct{}), make(chan struct{})
	)
	go func() {
		defer close(done)
		ctx := user.InjectOrgID(context.Background(), replicaTestTenant)
		for offset := range records {
			if offset == records/2 {
				close(half)
				<-resume
			}
			lbs, entries := record(offset)
			if _, err := r1.PushWithTimestamp(ctx, TimestampedPush{
				PushRequest: &logproto.PushRequest{Streams: []logproto.Stream{{Labels: lbs, Entries: entries}}},
				IngestedAt:  now,
				Offset:      int64(offset),
			}); err != nil {
				pushErr = err
				return
			}
		}
	}()
	// The offset stays at 0: as for a batch, the replica may have applied
	// any of the records. The checkpoints race with the pushes, and the last
	// one, which is restored, holds half of the records.
	for range 3 {
		require.NoError(t, r1.checkpoint())
	}
	select {
	case <-half:
	case <-done:
	}
	require.NoError(t, r1.checkpoint())
	close(resume)
	<-done
	require.NoError(t, pushErr)

	r2, offset, ok := restoredReplica(t, cfg)
	require.True(t, ok)
	require.Zero(t, offset)
	for o := range records {
		lbs, entries := record(o)
		pushToReplica(t, r2, int64(o), now, lbs, entries...)
	}
	for _, lbs := range streams {
		require.Equal(t, want[lbs], queryLines(t, r2, lbs), lbs)
	}
}
