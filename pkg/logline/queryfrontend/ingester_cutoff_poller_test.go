package queryfrontend

import (
	"context"
	"errors"
	"flag"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/kafka"
)

func TestProgressPoller(t *testing.T) {
	const (
		topic = "logs"
		group = "logline-index-builder"
	)
	at := func(hour int) time.Time {
		return time.Date(2026, 12, 3, hour, 0, 0, 0, time.UTC)
	}
	newPoller := func(t *testing.T, addr string) *progressPoller {
		t.Helper()
		var kafkaCfg kafka.Config
		kafkaCfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		kafkaCfg.ReaderConfig.Address = addr
		kafkaCfg.Topic = topic
		poller, err := newProgressPoller(
			IngesterCutoffConfig{PollInterval: 10 * time.Millisecond},
			kafkaCfg, group, log.NewNopLogger(), prometheus.NewPedanticRegistry(),
		)
		require.NoError(t, err)
		return poller
	}

	t.Run("no snapshot before the first poll", func(t *testing.T) {
		_, addr, cleanup := progressCluster(t, 1)
		defer cleanup()
		poller := newPoller(t, addr)
		defer poller.client.Close()
		require.Equal(t, progressSnapshot{}, poller.snapshot())
	})

	t.Run("polls on start and keeps polling", func(t *testing.T) {
		client, addr, cleanup := progressCluster(t, 1)
		defer cleanup()
		produceRecords(t, addr, topic, 0, at(8), at(9))
		commitOffset(t, client, topic, group, 0, 1, at(8))

		poller := newPoller(t, addr)
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), poller))
		defer func() { require.NoError(t, services.StopAndAwaitTerminated(t.Context(), poller)) }()

		// Starting does the first poll, so a snapshot exists as soon as it runs.
		snap := poller.snapshot()
		require.NoError(t, snap.err)
		require.Len(t, snap.parts, 1)
		require.Equal(t, int64(1), snap.parts[0].committed)
		require.True(t, at(8).Equal(snap.parts[0].lastRecordTs))

		// A later commit shows up in a later poll.
		commitOffset(t, client, topic, group, 0, 2, at(9))
		require.Eventually(t, func() bool {
			return poller.snapshot().parts[0].committed == 2
		}, 5*time.Second, 10*time.Millisecond)
	})
}

func TestWithProgressPoller(t *testing.T) {
	newPoller := func(t *testing.T) *progressPoller {
		t.Helper()
		_, addr, cleanup := progressCluster(t, 1)
		t.Cleanup(cleanup)
		var kafkaCfg kafka.Config
		kafkaCfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		kafkaCfg.ReaderConfig.Address = addr
		kafkaCfg.Topic = "logs"
		poller, err := newProgressPoller(
			IngesterCutoffConfig{PollInterval: time.Minute},
			kafkaCfg, "logline-index-builder", log.NewNopLogger(), prometheus.NewPedanticRegistry(),
		)
		require.NoError(t, err)
		return poller
	}

	t.Run("starts and stops both", func(t *testing.T) {
		poller := newPoller(t)
		storeSvc := services.NewIdleService(nil, nil)
		svc := withProgressPoller(storeSvc, poller)

		require.NoError(t, services.StartAndAwaitRunning(t.Context(), svc))
		require.Equal(t, services.Running, storeSvc.State())
		require.Equal(t, services.Running, poller.State())

		require.NoError(t, services.StopAndAwaitTerminated(t.Context(), svc))
		require.Equal(t, services.Terminated, storeSvc.State())
		require.Equal(t, services.Terminated, poller.State())
	})

	t.Run("a failing store fails the service", func(t *testing.T) {
		poller := newPoller(t)
		fail := make(chan struct{})
		storeSvc := services.NewBasicService(nil, func(context.Context) error {
			<-fail
			return errors.New("store failed")
		}, nil)
		svc := withProgressPoller(storeSvc, poller)

		require.NoError(t, services.StartAndAwaitRunning(t.Context(), svc))
		close(fail)
		require.Error(t, svc.AwaitTerminated(t.Context()))
		require.Error(t, svc.FailureCase())
		require.Equal(t, services.Terminated, poller.State(), "the poller stops with it")
	})

	t.Run("a poller that fails to start does not fail the service", func(t *testing.T) {
		poller := newPoller(t)
		poller.Service = services.NewBasicService(func(context.Context) error { return errors.New("poller failed") }, nil, nil)
		storeSvc := services.NewIdleService(nil, nil)
		svc := withProgressPoller(storeSvc, poller)

		require.NoError(t, services.StartAndAwaitRunning(t.Context(), svc))
		require.Equal(t, services.Running, storeSvc.State())
		require.NoError(t, services.StopAndAwaitTerminated(t.Context(), svc))
		require.Equal(t, services.Terminated, storeSvc.State())
	})
}
