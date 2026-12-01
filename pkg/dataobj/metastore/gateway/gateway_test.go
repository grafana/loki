package gateway

import (
	"testing"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/stretchr/testify/require"
)

func TestNew(t *testing.T) {
	t.Run("returns a service that has not started", func(t *testing.T) {
		g := New(log.NewNopLogger())

		require.Equal(t, services.New, g.State())
	})

	t.Run("returns a service that starts and stops without error", func(t *testing.T) {
		g := New(log.NewNopLogger())

		require.NoError(t, services.StartAndAwaitRunning(t.Context(), g))
		require.Equal(t, services.Running, g.State())

		require.NoError(t, services.StopAndAwaitTerminated(t.Context(), g))
		require.Equal(t, services.Terminated, g.State())
	})
}
