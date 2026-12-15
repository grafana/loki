package ingester

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/kafka/testkafka"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// newSpillTestReplica returns a read replica that isn't started, with its
// chunks directory.
func newSpillTestReplica(t *testing.T, cfg ReadReplicaConfig) *ReadReplica {
	t.Helper()
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	r := newTestReadReplica(t, cfg, kafkaCfg)
	require.NoError(t, r.restoreChunkFiles())
	return r
}

// pushToReplica pushes the entries as the record at offset of the test tenant,
// whose timestamp is ingestedAt.
func pushToReplica(t *testing.T, r *ReadReplica, offset int64, ingestedAt time.Time, lbs string, entries ...logproto.Entry) {
	t.Helper()
	_, err := r.PushWithTimestamp(user.InjectOrgID(context.Background(), replicaTestTenant), TimestampedPush{
		PushRequest: &logproto.PushRequest{Streams: []logproto.Stream{{Labels: lbs, Entries: entries}}},
		IngestedAt:  ingestedAt,
		Offset:      offset,
	})
	require.NoError(t, err)
}

func replicaStream(t *testing.T, r *ReadReplica, lbs string) *stream {
	t.Helper()
	inst, ok := r.getInstance(replicaTestTenant)
	require.True(t, ok)
	return mustLoadStream(t, inst, lbs)
}

// chunkFiles returns the chunk files of the replica.
func chunkFiles(t *testing.T, cfg ReadReplicaConfig) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(cfg.chunksDir(), "*"+chunkFileSuffix))
	require.NoError(t, err)
	return files
}

func fileSizes(t *testing.T, paths ...string) float64 {
	t.Helper()
	var total int64
	for _, p := range paths {
		info, err := os.Stat(p)
		require.NoError(t, err)
		total += info.Size()
	}
	return float64(total)
}

// A sweep moves closed chunks to files, which the replica serves, and removes
// the files of the chunks it evicts.
func TestReadReplica_SpillsClosedChunks(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	r := newSpillTestReplica(t, cfg)
	now := time.Now()
	pushToReplica(t, r, 1, now.Add(-2*time.Hour), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-2 * time.Hour), Line: "a1"})
	pushToReplica(t, r, 2, now.Add(-time.Minute), `{app="b"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "b1"})

	// The chunk of a is idle, the one of b is open.
	r.sweep(now)
	files := chunkFiles(t, cfg)
	require.Len(t, files, 1)
	a := replicaStream(t, r, `{app="a"}`)
	require.False(t, a.chunks[0].inMemory())
	require.True(t, replicaStream(t, r, `{app="b"}`).chunks[0].inMemory())
	require.Equal(t, 1.0, testutil.ToFloat64(r.replicaMetrics.chunksSpilled))
	require.Equal(t, 1.0, testutil.ToFloat64(r.metrics.memoryChunks))
	require.Equal(t, 1.0, testutil.ToFloat64(r.replicaMetrics.diskChunks))
	require.Equal(t, fileSizes(t, files...), testutil.ToFloat64(r.replicaMetrics.diskChunkBytes))
	require.Equal(t, time.Hour.Seconds(), testutil.ToFloat64(r.replicaMetrics.oldestChunkAge))
	require.ElementsMatch(t, []string{"a1", "b1"}, queryLines(t, r, `{app=~"a|b"}`))

	// A push to a stream whose last chunk is in a file starts a new chunk.
	pushToReplica(t, r, 3, now, `{app="a"}`, logproto.Entry{Timestamp: now, Line: "a2"})
	require.Len(t, a.chunks, 2)
	require.Equal(t, []string{"a1", "a2"}, queryLines(t, r, `{app="a"}`))

	// The first chunk of a was cut an hour ago, so it's evicted once the
	// retain period passed. The others are idle by then, and move to files.
	r.sweep(now.Add(cfg.RetainPeriod - time.Hour + time.Minute))
	require.NoFileExists(t, files[0])
	require.Len(t, chunkFiles(t, cfg), 2)
	require.Equal(t, 1.0, testutil.ToFloat64(r.replicaMetrics.chunksEvicted))
	require.Equal(t, 0.0, testutil.ToFloat64(r.metrics.memoryChunks))
	require.Equal(t, 2.0, testutil.ToFloat64(r.replicaMetrics.diskChunks))
	require.ElementsMatch(t, []string{"b1", "a2"}, queryLines(t, r, `{app=~"a|b"}`))

	// Once everything is evicted, no file is left.
	r.sweep(now.Add(cfg.RetainPeriod + 2*time.Hour))
	require.Empty(t, chunkFiles(t, cfg))
	require.Equal(t, 0.0, testutil.ToFloat64(r.replicaMetrics.diskChunks))
	require.Equal(t, 0.0, testutil.ToFloat64(r.replicaMetrics.diskChunkBytes))
	require.Equal(t, 0.0, testutil.ToFloat64(r.replicaMetrics.oldestChunkAge))
}

// A chunk that fails to move to a file stays in memory, and the next sweep
// moves it.
func TestReadReplica_SpillFailureRetries(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	r := newSpillTestReplica(t, cfg)
	now := time.Now()
	pushToReplica(t, r, 1, now.Add(-2*time.Hour), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-2 * time.Hour), Line: "a1"})

	require.NoError(t, os.RemoveAll(cfg.chunksDir()))
	r.sweep(now)
	require.Equal(t, 1.0, testutil.ToFloat64(r.replicaMetrics.chunkSpillFailures))
	s := replicaStream(t, r, `{app="a"}`)
	require.True(t, s.chunks[0].closed)
	require.True(t, s.chunks[0].inMemory())
	require.Equal(t, []string{"a1"}, queryLines(t, r, `{app="a"}`))

	require.NoError(t, os.MkdirAll(cfg.chunksDir(), 0o750))
	r.sweep(now)
	require.False(t, s.chunks[0].inMemory())
	require.Len(t, chunkFiles(t, cfg), 1)
	require.Equal(t, []string{"a1"}, queryLines(t, r, `{app="a"}`))
}

// A replica restores the streams of the chunk files it finds, and they resume
// after the entries their files hold.
func TestReadReplica_RestoresChunkFiles(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	now := time.Now()

	// A first replica with a longer retain period keeps a chunk that's past
	// the retain period of the second one.
	first := cfg
	first.RetainPeriod = 10 * time.Hour
	r1 := newSpillTestReplica(t, first)
	pushToReplica(t, r1, 3, now.Add(-5*time.Hour), `{app="old"}`, logproto.Entry{Timestamp: now.Add(-5 * time.Hour), Line: "old"})
	pushToReplica(t, r1, 4, now.Add(-2*time.Hour), `{app="a"}`,
		logproto.Entry{Timestamp: now.Add(-2 * time.Hour), Line: "a1"},
		logproto.Entry{Timestamp: now.Add(-2*time.Hour + time.Second), Line: "a2"},
	)
	r1.sweep(now)
	require.Len(t, chunkFiles(t, cfg), 2)

	// A crash leaves a half written file, and some file is corrupt.
	tmp := filepath.Join(cfg.chunksDir(), "half-written"+chunkFileTmpSuffix)
	corrupt := filepath.Join(cfg.chunksDir(), "corrupt"+chunkFileSuffix)
	other := filepath.Join(cfg.chunksDir(), "notes.txt")
	for _, p := range []string{tmp, corrupt, other} {
		require.NoError(t, os.WriteFile(p, []byte("not a chunk"), 0o600))
	}

	r2 := newSpillTestReplica(t, cfg)
	require.NoFileExists(t, tmp)
	require.NoFileExists(t, corrupt)
	require.FileExists(t, other, "files that aren't chunk files are left alone")
	require.Equal(t, 1.0, testutil.ToFloat64(r2.replicaMetrics.orphanChunkFilesRemoved.WithLabelValues(orphanChunkFileTmp)))
	require.Equal(t, 1.0, testutil.ToFloat64(r2.replicaMetrics.orphanChunkFilesRemoved.WithLabelValues(orphanChunkFileCorrupt)))
	require.ElementsMatch(t, []string{"old", "a1", "a2"}, queryLines(t, r2, `{app=~".+"}`))

	a := replicaStream(t, r2, `{app="a"}`)
	require.Equal(t, position{offset: 4, index: 2}, a.resume)
	require.Equal(t, a.resume, a.next)
	require.Equal(t, now.Add(-time.Hour).UnixNano(), a.chunks[0].cutAt.UnixNano())

	// The old chunk was cut four hours ago.
	r2.sweep(now)
	require.Len(t, chunkFiles(t, cfg), 1)
	require.Equal(t, []string{"a1", "a2"}, queryLines(t, r2, `{app=~".+"}`))

	// Consuming the records again stores only what the files don't hold.
	pushToReplica(t, r2, 4, now.Add(-2*time.Hour), `{app="a"}`,
		logproto.Entry{Timestamp: now.Add(-2 * time.Hour), Line: "a1"},
		logproto.Entry{Timestamp: now.Add(-2*time.Hour + time.Second), Line: "a2"},
	)
	pushToReplica(t, r2, 5, now.Add(-time.Minute), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "a3"})
	require.Equal(t, 2.0, testutil.ToFloat64(r2.metrics.resumeSkippedEntries))
	require.Equal(t, []string{"a1", "a2", "a3"}, queryLines(t, r2, `{app="a"}`))
}

// A restarted replica serves the chunks of its files, and consumes again only
// what they don't hold, even without a checkpoint.
func TestReadReplica_RestartServesChunkFiles(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	cfg := readReplicaTestConfig(t)
	now := time.Now()
	produce(t, kafkaCfg, now.Add(-2*time.Hour), `{app="a"}`,
		logproto.Entry{Timestamp: now.Add(-2 * time.Hour), Line: "a1"},
		logproto.Entry{Timestamp: now.Add(-2*time.Hour + time.Second), Line: "a2"},
	)

	r1 := newTestReadReplica(t, cfg, kafkaCfg)
	require.NoError(t, r1.StartAsync(context.Background()))
	require.NoError(t, r1.AwaitRunning(context.Background()))
	require.Eventually(t, func() bool {
		return len(queryLines(t, r1, `{app="a"}`)) == 2
	}, 10*time.Second, 50*time.Millisecond)
	r1.sweep(now)
	require.Len(t, chunkFiles(t, cfg), 1)

	// The open chunk of the next record isn't in a file when the replica
	// stops.
	produce(t, kafkaCfg, now.Add(-time.Minute), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-time.Minute), Line: "a3"})
	require.Eventually(t, func() bool {
		return len(queryLines(t, r1, `{app="a"}`)) == 3
	}, 10*time.Second, 50*time.Millisecond)
	r1.StopAsync()
	require.NoError(t, r1.AwaitTerminated(context.Background()))
	// Without its checkpoints, the replica consumes the retain period again.
	require.NoError(t, os.RemoveAll(cfg.checkpointsDir()))

	r2 := newTestReadReplica(t, cfg, kafkaCfg)
	startReadReplica(t, r2)
	require.Equal(t, 1.0, testutil.ToFloat64(r2.replicaMetrics.diskChunks))
	require.Eventually(t, func() bool {
		return len(queryLines(t, r2, `{app="a"}`)) >= 3
	}, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, []string{"a1", "a2", "a3"}, queryLines(t, r2, `{app="a"}`))
	require.Equal(t, 2.0, testutil.ToFloat64(r2.metrics.resumeSkippedEntries))
}

// The replica stops consuming while its disk is full, and resumes once it has
// space again.
func TestReadReplica_DiskFull(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	r := newSpillTestReplica(t, cfg)
	usage := 0.95
	r.diskUsage = func(dir string) (float64, error) {
		require.Equal(t, cfg.Directory, dir)
		return usage, nil
	}
	now := time.Now()
	push := func() error {
		_, err := r.PushWithTimestamp(user.InjectOrgID(context.Background(), replicaTestTenant), TimestampedPush{
			PushRequest: &logproto.PushRequest{Streams: []logproto.Stream{{Labels: `{app="a"}`, Entries: []logproto.Entry{{Timestamp: now, Line: "a"}}}}},
			IngestedAt:  now,
		})
		return err
	}

	r.sweep(now)
	require.ErrorIs(t, push(), ErrReadOnly, "the consumer retries the pushes")
	require.Equal(t, 1.0, testutil.ToFloat64(r.replicaMetrics.diskFull))

	usage = 0.5
	r.sweep(now)
	require.NoError(t, push())
	require.Equal(t, 0.0, testutil.ToFloat64(r.replicaMetrics.diskFull))

	t.Run("a zero threshold never pauses", func(t *testing.T) {
		cfg := readReplicaTestConfig(t)
		cfg.DiskFullThreshold = 0
		r := newSpillTestReplica(t, cfg)
		r.diskUsage = func(string) (float64, error) { return 1, nil }
		r.sweep(now)
		require.False(t, r.diskFull.Load())
	})
}

// Spill workers move the closed chunks that sweeps queue to files, while the
// replica consumes, serves queries and evicts. Once they stop, sweeps move
// chunks themselves.
func TestReadReplica_SpillWorkers(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	cfg.ConcurrentSpills = 4
	r := newSpillTestReplica(t, cfg)
	r.startSpillWorkers()
	now := time.Now()

	const streams = 40
	idle := func(i int) string { return fmt.Sprintf(`{app="idle-%d"}`, i) }
	for i := range streams {
		pushToReplica(t, r, int64(i), now.Add(-2*time.Hour), idle(i), logproto.Entry{Timestamp: now.Add(-2 * time.Hour), Line: fmt.Sprintf("idle-%d", i)})
	}

	// Other streams take pushes, and every stream queries, meanwhile.
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx := user.InjectOrgID(context.Background(), replicaTestTenant)
		for offset := int64(streams); ; offset++ {
			select {
			case <-done:
				return
			default:
			}
			if _, err := r.PushWithTimestamp(ctx, TimestampedPush{
				PushRequest: &logproto.PushRequest{Streams: []logproto.Stream{{
					Labels:  fmt.Sprintf(`{app="live-%d"}`, offset%4),
					Entries: []logproto.Entry{{Timestamp: now.Add(time.Duration(offset) * time.Microsecond), Line: fmt.Sprintf("live-%d", offset)}},
				}}},
				IngestedAt: now,
				Offset:     offset,
			}); err != nil {
				t.Error(err)
				return
			}
			if err := r.Query(&logproto.QueryRequest{
				Selector:  `{app=~".+"}`,
				Start:     time.Unix(0, 0),
				End:       now.Add(time.Hour),
				Direction: logproto.FORWARD,
				Limit:     100,
			}, &mockQuerierServer{ctx: ctx}); err != nil {
				t.Error(err)
				return
			}
		}
	}()

	r.sweep(now)
	// A worker counts a chunk once it points the chunk to its file.
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(r.replicaMetrics.chunksSpilled) == streams
	}, 10*time.Second, 10*time.Millisecond)
	r.sweep(now)
	close(done)
	wg.Wait()

	require.Len(t, chunkFiles(t, cfg), streams)
	require.Zero(t, testutil.ToFloat64(r.replicaMetrics.spillQueueLength))
	require.Zero(t, testutil.ToFloat64(r.replicaMetrics.chunkSpillFailures))
	for i := range streams {
		s := replicaStream(t, r, idle(i))
		s.chunkMtx.RLock()
		require.Len(t, s.chunks, 1)
		require.False(t, s.chunks[0].inMemory())
		s.chunkMtx.RUnlock()
		require.Equal(t, []string{fmt.Sprintf("idle-%d", i)}, queryLines(t, r, idle(i)))
	}

	r.stopSpillWorkers()
	require.Nil(t, r.spillQueues)
	r.sweep(now.Add(cfg.RetainPeriod + 3*time.Hour))
	require.Empty(t, chunkFiles(t, cfg))
	require.Zero(t, testutil.ToFloat64(r.metrics.memoryChunks))
}

// A running replica moves its closed chunks to files with its spill workers,
// and stops them when it stops.
func TestReadReplica_SpillWorkersWhileRunning(t *testing.T) {
	_, kafkaCfg := testkafka.CreateCluster(t, 1, "logs")
	cfg := readReplicaTestConfig(t)
	cfg.ConcurrentSpills = 2
	cfg.SweepInterval = 10 * time.Millisecond
	now := time.Now()
	produce(t, kafkaCfg, now.Add(-2*time.Hour), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-2 * time.Hour), Line: "a1"})

	r := newTestReadReplica(t, cfg, kafkaCfg)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), r))
	require.Eventually(t, func() bool {
		return len(chunkFiles(t, cfg)) == 1
	}, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"a1"}, queryLines(t, r, `{app="a"}`))
	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), r))
	require.Len(t, chunkFiles(t, cfg), 1)
}

// Queries measure the chunk files they read from disk, but not the ones they
// fail to read.
func TestReadReplica_ChunkFileReadMetrics(t *testing.T) {
	cfg := readReplicaTestConfig(t)
	r := newSpillTestReplica(t, cfg)
	now := time.Now()
	pushToReplica(t, r, 1, now.Add(-2*time.Hour), `{app="a"}`, logproto.Entry{Timestamp: now.Add(-2 * time.Hour), Line: "a1"})
	r.sweep(now)
	files := chunkFiles(t, cfg)
	require.Len(t, files, 1)
	size := fileSizes(t, files...)

	require.Equal(t, []string{"a1"}, queryLines(t, r, `{app="a"}`))
	require.Equal(t, []string{"a1"}, queryLines(t, r, `{app="a"}`))
	require.Equal(t, 2*size, testutil.ToFloat64(r.metrics.chunkFileReadBytes))
	require.Equal(t, uint64(2), histogramCount(t, r.metrics.chunkFileReadDuration))

	require.NoError(t, os.Remove(files[0]))
	require.Empty(t, queryLines(t, r, `{app="a"}`))
	require.Equal(t, 2*size, testutil.ToFloat64(r.metrics.chunkFileReadBytes))
	require.Equal(t, uint64(2), histogramCount(t, r.metrics.chunkFileReadDuration))
}

func histogramCount(t *testing.T, h prometheus.Histogram) uint64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, h.Write(&m))
	return m.GetHistogram().GetSampleCount()
}
