package queryfrontend

import (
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
