package physicalpb_test

import (
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/engine/internal/proto/physicalpb"
)

func TestRetention_UnmarshalPhysical(t *testing.T) {
	t.Run("encodes the zero cutoff as 0", func(t *testing.T) {
		var msg physicalpb.Retention
		require.NoError(t, msg.UnmarshalPhysical(&physical.Retention{Tenant: "t"}))
		require.Zero(t, msg.CutoffUnixNanos)
	})

	t.Run("encodes a non-UTC cutoff as the same instant", func(t *testing.T) {
		cutoff := time.Date(2026, 11, 4, 12, 0, 0, 0, time.FixedZone("UTC+2", 2*60*60))
		var msg physicalpb.Retention
		require.NoError(t, msg.UnmarshalPhysical(&physical.Retention{Tenant: "t", Cutoff: cutoff}))
		require.Equal(t, cutoff.UnixNano(), msg.CutoffUnixNanos)
	})
}

func TestRetention_MarshalPhysical(t *testing.T) {
	t.Run("decodes a cutoff of 0 as the zero time, so the worker rejects the plan", func(t *testing.T) {
		node, err := (&physicalpb.Retention{Tenant: "t"}).MarshalPhysical(ulid.Make())
		require.NoError(t, err)
		retention, ok := node.(*physical.Retention)
		require.True(t, ok)
		require.True(t, retention.Cutoff.IsZero())
		require.ErrorContains(t, retention.Validate(time.Now()), "malformed plan: no cutoff")
	})

	t.Run("decodes a cutoff as the same instant in UTC", func(t *testing.T) {
		cutoff := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
		node, err := (&physicalpb.Retention{Tenant: "t", CutoffUnixNanos: cutoff.UnixNano()}).MarshalPhysical(ulid.Make())
		require.NoError(t, err)
		retention, ok := node.(*physical.Retention)
		require.True(t, ok)
		require.Equal(t, cutoff, retention.Cutoff)
	})
}
