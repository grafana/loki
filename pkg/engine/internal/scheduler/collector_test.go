package scheduler

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/engine/internal/obslock"
	"github.com/grafana/loki/v3/pkg/engine/internal/scheduler/wire"
	"github.com/grafana/loki/v3/pkg/engine/internal/workflow"
)

func TestCollector_Collect(t *testing.T) {
	t.Run("releases scheduler locks while it waits to send a metric", func(t *testing.T) {
		sched, err := New(Config{
			Logger:   log.NewNopLogger(),
			Listener: &wire.Local{Address: wire.LocalScheduler},
		})
		require.NoError(t, err)

		// An unbuffered channel that nobody reads stands in for a registry
		// that is busy writing earlier metrics.
		metrics := make(chan prometheus.Metric)
		go func() {
			sched.collector.Collect(metrics)
			close(metrics)
		}()
		defer func() {
			for range metrics {
			}
		}()

		for {
			requireWriteLockable(t, &sched.resourcesMut)
			requireWriteLockable(t, &sched.assignMut)

			if _, ok := <-metrics; !ok {
				return
			}
		}
	})

	t.Run("sends metrics that write without scheduler locks", func(t *testing.T) {
		sched, err := New(Config{
			Logger:   log.NewNopLogger(),
			Listener: &wire.Local{Address: wire.LocalScheduler},
		})
		require.NoError(t, err)

		metrics := make(chan prometheus.Metric)
		go func() {
			sched.collector.Collect(metrics)
			close(metrics)
		}()

		var collected []prometheus.Metric
		for m := range metrics {
			collected = append(collected, m)
		}

		resourcesGuard := sched.resourcesMut.Lock("test")
		defer resourcesGuard.Unlock()
		assignGuard := sched.assignMut.Lock("test")
		defer assignGuard.Unlock()

		written := make(chan error, 1)
		go func() {
			var errs []error
			for _, m := range collected {
				var out dto.Metric
				errs = append(errs, m.Write(&out))
			}
			written <- errors.Join(errs...)
		}()

		select {
		case err := <-written:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("a collected metric takes a scheduler lock when written")
		}
	})

	t.Run("reports load equal to the queued tasks without a result", func(t *testing.T) {
		sched := newTestScheduler(t)

		task := &workflow.Task{ULID: ulid.Make()}
		manifest := &workflow.Manifest{
			Tasks:               []*workflow.Task{task},
			StreamClosedHandler: nopStreamHandler,
			TaskResultHandler:   nopTaskHandler,
		}
		require.NoError(t, sched.RegisterManifest(t.Context(), manifest))
		require.NoError(t, sched.Start(t.Context(), task))

		expected := `
# HELP loki_engine_scheduler_load Current number of queued or assigned tasks without a terminal result
# TYPE loki_engine_scheduler_load gauge
loki_engine_scheduler_load 1
# HELP loki_engine_scheduler_tasks_inflight Number of queued or assigned tasks without a terminal result
# TYPE loki_engine_scheduler_tasks_inflight gauge
loki_engine_scheduler_tasks_inflight 1
`
		require.NoError(t, testutil.CollectAndCompare(sched.collector, strings.NewReader(expected),
			"loki_engine_scheduler_load", "loki_engine_scheduler_tasks_inflight"))
	})
}

// requireWriteLockable fails the test if mut cannot be write-locked within a
// timeout.
func requireWriteLockable(t *testing.T, mut *obslock.RWMutex) {
	t.Helper()

	locked := make(chan struct{})
	go func() {
		guard := mut.Lock("test")
		guard.Unlock()
		close(locked)
	}()

	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		t.Fatal("collector holds a scheduler lock while it waits to send a metric")
	}
}
