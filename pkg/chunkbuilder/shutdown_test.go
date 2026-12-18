package chunkbuilder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/modules"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/util/shutdownmarker"

	"github.com/grafana/loki/pkg/push"
)

// A stop during the start, as a SIGTERM while the reader catches up, stops as
// a running chunk-builder does, so what the catch-up built is checkpointed,
// or flushed after prepare-shutdown, instead of discarded: a partition that
// is being removed never builds it again.
func TestService_AStopDuringTheCatchUpStopsAsARunningOne(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		t.Run(fmt.Sprintf("prepared=%t", prepared), func(t *testing.T) {
			cfg := testConfig(t, 0)
			cfg.ShutdownMarkerPath = t.TempDir()
			cfg.CheckpointDirectory = t.TempDir()
			marker := shutdownMarkerFile(cfg.ShutdownMarkerPath)
			if prepared {
				require.NoError(t, shutdownmarker.Create(marker))
			}
			catchingUp := make(chan struct{})
			reader := &fakeReader{stop: make(chan error, 1)}
			reader.BasicService = services.NewBasicService(func(ctx context.Context) error {
				close(catchingUp)
				<-ctx.Done()
				return ctx.Err()
			}, func(ctx context.Context) error {
				<-ctx.Done()
				return nil
			}, nil).WithName("catching-up-reader")
			s, _ := newTestServiceWithConfig(t, cfg, reader, nil)
			require.NoError(t, s.StartAsync(context.Background()))
			<-catchingUp
			// The catch-up builds a chunk.
			s.next.Store(1)
			var buf []byte
			s.builder.push("tenant", []push.Entry{entry(base, "a1")}, labels.FromStrings("app", "a"), 0, base, testNow, &buf)

			s.StopAsync()
			err := s.AwaitTerminated(context.Background())
			if prepared {
				require.ErrorIs(t, err, modules.ErrStopProcess, "a prepared stop stops Loki")
				require.Len(t, s.flusher.writer.(*fakeWriter).uploaded(), 1, "the prepared stop flushed the chunk")
				requireMarker(t, marker, false)
				return
			}
			require.NoError(t, err)
			_, streams := readTestCheckpoint(t, cfg.CheckpointDirectory)
			require.Len(t, streams, 1, "the stop checkpointed the chunk")
		})
	}
}

// A chunk whose file lost what was written to it stops a running
// chunk-builder, so a restart builds it again from Kafka, and a prepared stop
// that could not flush it fails and keeps the marker.
func TestService_StopsOnALostChunk(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		s, _ := newTestService(t, newFakeReader(), nil)
		require.NoError(t, services.StartAndAwaitRunning(testContext(t), s))
		s.chunkLost(errCorruptChunkFile)
		err := s.AwaitTerminated(context.Background())
		require.ErrorIs(t, err, errCorruptChunkFile)
	})
	t.Run("prepared", func(t *testing.T) {
		cfg := testConfig(t, 0)
		cfg.ShutdownMarkerPath = t.TempDir()
		s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
		marker := shutdownMarkerFile(cfg.ShutdownMarkerPath)
		require.NoError(t, services.StartAndAwaitRunning(testContext(t), s))
		code, _ := request(s.PrepareShutdownHandler, http.MethodPost)
		require.Equal(t, http.StatusNoContent, code)
		s.lostChunks.Store(true)
		err := services.StopAndAwaitTerminated(context.Background(), s)
		require.ErrorContains(t, err, "the block store lost chunks")
		require.NotErrorIs(t, err, modules.ErrStopProcess)
		requireMarker(t, marker, true)
	})
}

func TestService_PrepareShutdownHandler(t *testing.T) {
	t.Run("fails without a shutdown marker path", func(t *testing.T) {
		s, _ := newTestService(t, newFakeReader(), nil)
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			code, _ := request(s.PrepareShutdownHandler, method)
			require.Equal(t, http.StatusInternalServerError, code, method)
		}
		require.False(t, s.shutdownPrepared.Load())
		require.NoError(t, services.StopAndAwaitTerminated(ctx, s))
	})

	t.Run("prepares the shutdown and undoes it", func(t *testing.T) {
		cfg := testConfig(t, 0)
		cfg.ShutdownMarkerPath = t.TempDir()
		s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
		marker := shutdownMarkerFile(cfg.ShutdownMarkerPath)
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))

		code, body := request(s.PrepareShutdownHandler, http.MethodGet)
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, "unset", body)

		code, _ = request(s.PrepareShutdownHandler, http.MethodPost)
		require.Equal(t, http.StatusNoContent, code)
		requireMarker(t, marker, true)
		require.True(t, s.shutdownPrepared.Load(), "the stop flushes and stops Loki")
		require.False(t, s.lifecycler.CreatePartitionOnStartup())
		require.True(t, s.lifecycler.RemoveOwnerOnShutdown())
		require.Equal(t, 1.0, testutil.ToFloat64(s.builder.metrics.shutdownMarker))

		code, body = request(s.PrepareShutdownHandler, http.MethodGet)
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, "set", body)

		code, _ = request(s.PrepareShutdownHandler, http.MethodDelete)
		require.Equal(t, http.StatusNoContent, code)
		requireMarker(t, marker, false)
		require.False(t, s.shutdownPrepared.Load())
		require.True(t, s.lifecycler.CreatePartitionOnStartup(), "unlike the ingester's, DELETE restores the lifecycler")
		require.False(t, s.lifecycler.RemoveOwnerOnShutdown())
		require.Zero(t, testutil.ToFloat64(s.builder.metrics.shutdownMarker))

		code, _ = request(s.PrepareShutdownHandler, http.MethodPut)
		require.Equal(t, http.StatusMethodNotAllowed, code)

		require.NoError(t, services.StopAndAwaitTerminated(ctx, s), "an unprepared stop does not stop Loki")

		// The stop read the preparation, so a request that arrives once it
		// started cannot change it.
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			code, _ = request(s.PrepareShutdownHandler, method)
			require.Equal(t, http.StatusServiceUnavailable, code, method)
		}
		requireMarker(t, marker, false)
	})
}

func TestService_PreparePartitionDownscaleHandler(t *testing.T) {
	cfg := testConfig(t, 0)
	cfg.PartitionRing.MinOwnersDuration = 0
	s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)

	code, _ := request(s.PreparePartitionDownscaleHandler, http.MethodPost)
	require.Equal(t, http.StatusServiceUnavailable, code, "the chunk-builder is not running")

	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	defer func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s)) }()
	requireEventuallyState(t, cfg.PartitionRing.KVStore.Mock, ring.PartitionActive)

	code, body := request(s.PreparePartitionDownscaleHandler, http.MethodPost)
	require.Equal(t, http.StatusOK, code)
	require.Positive(t, timestampOf(t, body))
	require.Equal(t, ring.PartitionInactive, partitionRing(t, cfg.PartitionRing.KVStore.Mock).Partitions[0].State)

	code, body = request(s.PreparePartitionDownscaleHandler, http.MethodDelete)
	require.Equal(t, http.StatusOK, code)
	require.Zero(t, timestampOf(t, body))
	require.Equal(t, ring.PartitionActive, partitionRing(t, cfg.PartitionRing.KVStore.Mock).Partitions[0].State)
}

func TestService_FlushesOnAPreparedShutdown(t *testing.T) {
	cfg := testConfig(t, 0)
	cfg.ShutdownMarkerPath = t.TempDir()
	// Each flush op makes one attempt, so a failure goes back to the queue.
	cfg.FlushOpBackoff.MinBackoff = time.Millisecond
	cfg.FlushOpBackoff.MaxBackoff = time.Millisecond
	cfg.FlushOpBackoff.MaxRetries = 1
	s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
	w := s.flusher.writer.(*fakeWriter)
	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	require.Equal(t, []string{"chunk-builder-0"}, ownersOf(partitionRing(t, cfg.PartitionRing.KVStore.Mock), 0))

	// An unflushed chunk of stream a, whose flush failed after its retries,
	// then an open chunk of a and one of b.
	var buf []byte
	m := s.builder.metrics
	w.failNext(1)
	s.builder.push("tenant", []push.Entry{entry(base, "a1")}, labels.FromStrings("app", "a"), 0, base, testNow, &buf)
	s.builder.sweep(testNow.Add(time.Hour))
	require.Eventually(t, func() bool { return testutil.ToFloat64(m.flushOpsDropped) == 1 }, 10*time.Second, time.Millisecond)
	s.builder.push("tenant", []push.Entry{entry(base.Add(time.Second), "a2")}, labels.FromStrings("app", "a"), 0, base, testNow, &buf)
	s.builder.push("tenant", []push.Entry{entry(base, "b1")}, labels.FromStrings("app", "b"), 0, base, testNow, &buf)
	require.Equal(t, 2.0, testutil.ToFloat64(m.openChunks))
	require.Equal(t, 1.0, testutil.ToFloat64(m.unflushedChunks))

	code, _ := request(s.PrepareShutdownHandler, http.MethodPost)
	require.Equal(t, http.StatusNoContent, code)
	// The store fails the first uploads of the shutdown, then recovers.
	w.failNext(3)

	s.StopAsync()
	require.ErrorIs(t, s.AwaitTerminated(context.Background()), modules.ErrStopProcess, "a prepared chunk-builder stops Loki, as the ingester")

	require.Len(t, w.uploaded(), 3, "every open and unflushed chunk is uploaded")
	require.Equal(t, 2.0, testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeForced)))
	require.GreaterOrEqual(t, testutil.ToFloat64(m.flushFailures), 3.0)
	require.Equal(t, 1.0, testutil.ToFloat64(m.flushOpsDropped), "a flush on shutdown is never dropped")
	require.Zero(t, testutil.ToFloat64(m.openChunks))
	require.Zero(t, testutil.ToFloat64(m.unflushedChunks))
	require.Zero(t, s.flusher.queued.Load(), "the immediate flushes queued again are counted")
	require.Empty(t, ownersOf(partitionRing(t, cfg.PartitionRing.KVStore.Mock), 0), "the owner is removed")
	requireMarker(t, shutdownMarkerFile(cfg.ShutdownMarkerPath), false)
}

func TestService_KeepsThePreparationAcrossARestart(t *testing.T) {
	cfg := testConfig(t, 0)
	cfg.ShutdownMarkerPath = t.TempDir()
	require.NoError(t, shutdownmarker.Create(shutdownMarkerFile(cfg.ShutdownMarkerPath)))

	t.Run("registers in a partition that exists, without creating it", func(t *testing.T) {
		require.NoError(t, cfg.PartitionRing.KVStore.Mock.CAS(t.Context(), PartitionRingKey, func(in any) (any, bool, error) {
			desc := ring.GetOrCreatePartitionRingDesc(in)
			desc.AddPartition(0, ring.PartitionActive, time.Now())
			return desc, true, nil
		}))
		s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))
		require.True(t, s.shutdownPrepared.Load())
		require.False(t, s.lifecycler.CreatePartitionOnStartup())
		require.Equal(t, 1.0, testutil.ToFloat64(s.builder.metrics.shutdownMarker))
		require.Equal(t, []string{"chunk-builder-0"}, ownersOf(partitionRing(t, cfg.PartitionRing.KVStore.Mock), 0))

		s.StopAsync()
		require.ErrorIs(t, s.AwaitTerminated(context.Background()), modules.ErrStopProcess)
		requireMarker(t, shutdownMarkerFile(cfg.ShutdownMarkerPath), false)
	})
}

func TestService_StopFailsWithTheLifecyclerFailure(t *testing.T) {
	for _, prepared := range []bool{true, false} {
		t.Run(fmt.Sprintf("prepared=%t", prepared), func(t *testing.T) {
			cfg := testConfig(t, 0)
			cfg.ShutdownMarkerPath = t.TempDir()
			s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
			marker := shutdownMarkerFile(cfg.ShutdownMarkerPath)
			if prepared {
				require.NoError(t, shutdownmarker.Create(marker))
				s.setPrepareShutdown()
			}
			// What starting sets before it starts the lifecycler.
			offsets, err := s.newOffsets()
			require.NoError(t, err)
			s.offsets = offsets
			s.reader, err = s.newReader(-1)
			require.NoError(t, err)

			// The lifecycler fails, while running did not see it: without
			// its partition, it waits for it until its start times out.
			s.lifecycler.SetCreatePartitionOnStartup(false)
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			require.NoError(t, s.lifecycler.StartAsync(ctx))
			require.Error(t, s.lifecycler.AwaitTerminated(context.Background()))
			require.Equal(t, services.Failed, s.lifecycler.State())

			err = s.stopping(nil)
			require.ErrorContains(t, err, "the partition ring lifecycler failed")
			require.NotErrorIs(t, err, modules.ErrStopProcess, "a stop whose lifecycler failed does not look clean")
			requireMarker(t, marker, prepared)
		})
	}
}

func TestService_PreparedStopFailsWhenTheOwnerStays(t *testing.T) {
	cfg := testConfig(t, 0)
	cfg.ShutdownMarkerPath = t.TempDir()
	store := &failingCASKV{Client: cfg.PartitionRing.KVStore.Mock}
	cfg.PartitionRing.KVStore.Mock = store
	s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
	s.ownerCheckTimeout = 300 * time.Millisecond
	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	code, _ := request(s.PrepareShutdownHandler, http.MethodPost)
	require.Equal(t, http.StatusNoContent, code)

	// The KV store fails the update that removes the owner. The lifecycler
	// logs it and stops cleanly.
	store.fail.Store(true)
	s.StopAsync()
	err := s.AwaitTerminated(context.Background())
	require.ErrorContains(t, err, "the owner chunk-builder-0 of partition 0 is still in the partition ring")
	require.NotErrorIs(t, err, modules.ErrStopProcess, "a stop that left the owner in the ring does not stop Loki")
	requireMarker(t, shutdownMarkerFile(cfg.ShutdownMarkerPath), true)
	require.Equal(t, []string{"chunk-builder-0"}, ownersOf(partitionRing(t, store), 0))
}

// A prepared stop during the catch-up, before the lifecycler ran, removes the
// owner that the previous run left, as an unprepared stop keeps it, since the
// lifecycler that would remove it never runs its stopping.
func TestService_APreparedStopDuringTheCatchUpRemovesTheOwner(t *testing.T) {
	cfg := testConfig(t, 0)
	cfg.ShutdownMarkerPath = t.TempDir()
	store := cfg.PartitionRing.KVStore.Mock
	// The previous run's owner.
	require.NoError(t, store.CAS(t.Context(), PartitionRingKey, func(any) (any, bool, error) {
		desc := ring.NewPartitionRingDesc()
		desc.AddPartition(0, ring.PartitionActive, time.Now())
		desc.AddOrUpdateOwner("chunk-builder-0", ring.OwnerActive, 0, time.Now())
		return desc, true, nil
	}))
	catchingUp := make(chan struct{})
	reader := &fakeReader{stop: make(chan error, 1)}
	reader.BasicService = services.NewBasicService(func(ctx context.Context) error {
		close(catchingUp)
		<-ctx.Done()
		return ctx.Err()
	}, func(ctx context.Context) error {
		<-ctx.Done()
		return nil
	}, nil).WithName("catching-up-reader")
	s, _ := newTestServiceWithConfig(t, cfg, reader, nil)
	require.NoError(t, s.StartAsync(context.Background()))
	<-catchingUp
	code, _ := request(s.PrepareShutdownHandler, http.MethodPost)
	require.Equal(t, http.StatusNoContent, code)
	require.Equal(t, services.New, s.lifecycler.State(), "the lifecycler starts after the catch-up")

	s.StopAsync()
	require.ErrorIs(t, s.AwaitTerminated(context.Background()), modules.ErrStopProcess)
	require.Empty(t, ownersOf(partitionRing(t, store), 0))
	requireMarker(t, shutdownMarkerFile(cfg.ShutdownMarkerPath), false)
}

// A SIGTERM that arrives while a prepare-shutdown request is being answered
// stops prepared: the lifecycler runs with a context of its own, so only the
// stop stops it, once it read the preparation, and it removes the owner.
func TestService_ASIGTERMDuringAPrepareShutdownRequestStopsPrepared(t *testing.T) {
	cfg := testConfig(t, 0)
	cfg.ShutdownMarkerPath = t.TempDir()
	s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
	require.NoError(t, services.StartAndAwaitRunning(testContext(t), s))
	store := cfg.PartitionRing.KVStore.Mock
	require.Equal(t, []string{"chunk-builder-0"}, ownersOf(partitionRing(t, store), 0))

	// The request holds the lock while it creates the marker.
	s.shutdownMtx.Lock()
	s.StopAsync()
	require.Never(t, func() bool { return s.lifecycler.State() != services.Running }, 300*time.Millisecond, 10*time.Millisecond,
		"the SIGTERM does not stop the lifecycler before the stop reads the preparation")
	require.NoError(t, shutdownmarker.Create(shutdownMarkerFile(cfg.ShutdownMarkerPath)))
	s.setPrepareShutdown()
	s.shutdownMtx.Unlock()

	require.ErrorIs(t, s.AwaitTerminated(context.Background()), modules.ErrStopProcess)
	require.Empty(t, ownersOf(partitionRing(t, store), 0))
	requireMarker(t, shutdownMarkerFile(cfg.ShutdownMarkerPath), false)
}

func TestService_KeepsItsShutdownMarkerApartFromTheIngesters(t *testing.T) {
	// Both default to common.path_prefix.
	cfg := testConfig(t, 0)
	cfg.ShutdownMarkerPath = t.TempDir()
	ingesterMarker := shutdownmarker.GetPath(cfg.ShutdownMarkerPath)
	require.NoError(t, shutdownmarker.Create(ingesterMarker))

	s, _ := newTestServiceWithConfig(t, cfg, newFakeReader(), nil)
	ctx := testContext(t)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	require.False(t, s.shutdownPrepared.Load(), "the ingester's marker does not prepare the chunk-builder")
	code, body := request(s.PrepareShutdownHandler, http.MethodGet)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "unset", body)

	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		code, _ = request(s.PrepareShutdownHandler, method)
		require.Equal(t, http.StatusNoContent, code)
		requireMarker(t, ingesterMarker, true)
	}
	require.NoError(t, services.StopAndAwaitTerminated(ctx, s))
	requireMarker(t, ingesterMarker, true)
}

// A failingCASKV fails every CAS once fail is set.
type failingCASKV struct {
	kv.Client
	fail atomic.Bool
}

func (f *failingCASKV) CAS(ctx context.Context, key string, fn func(in any) (out any, retry bool, err error)) error {
	if f.fail.Load() {
		return errors.New("injected CAS failure")
	}
	return f.Client.CAS(ctx, key, fn)
}

// request sends a request with method to handler, and returns the status code
// and the body.
func request(handler http.HandlerFunc, method string) (int, string) {
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(method, "/", nil))
	return rec.Code, rec.Body.String()
}

func timestampOf(t *testing.T, body string) int64 {
	t.Helper()
	var resp struct {
		Timestamp int64 `json:"timestamp"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &resp))
	return resp.Timestamp
}

func requireMarker(t *testing.T, p string, want bool) {
	t.Helper()
	exists, err := shutdownmarker.Exists(p)
	require.NoError(t, err)
	require.Equal(t, want, exists)
}

func requireEventuallyState(t *testing.T, store kv.Client, want ring.PartitionState) {
	t.Helper()
	require.Eventually(t, func() bool {
		p, ok := partitionRing(t, store).Partitions[0]
		return ok && p.State == want
	}, 10*time.Second, 10*time.Millisecond)
}
