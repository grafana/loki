package executor

import (
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/engine/internal/util/dag"
)

func TestExecuteRetention(t *testing.T) {
	run := func(t *testing.T, node *physical.Retention) error {
		var graph dag.Graph[physical.Node]
		graph.Add(node)
		pipeline := Run(t.Context(), Config{}, physical.FromGraph(graph), log.NewNopLogger())
		defer pipeline.Close()
		if err := pipeline.Open(t.Context()); err != nil {
			return err
		}
		_, err := pipeline.Read(t.Context())
		return err
	}
	cutoff := time.Now().Add(-physical.MinRetentionPeriod)

	t.Run("fails a plan without a tenant as malformed", func(t *testing.T) {
		err := run(t, &physical.Retention{Cutoff: cutoff})
		require.ErrorContains(t, err, "retention: malformed plan: empty tenant")
	})

	t.Run("fails a plan without a cutoff as malformed", func(t *testing.T) {
		err := run(t, &physical.Retention{Tenant: "t1"})
		require.ErrorContains(t, err, "retention: malformed plan: no cutoff")
	})

	t.Run("fails a plan with a cutoff in the future as malformed", func(t *testing.T) {
		err := run(t, &physical.Retention{Tenant: "t1", Cutoff: time.Now().Add(time.Hour), Delete: true})
		require.ErrorContains(t, err, "retention: malformed plan: cutoff")
	})

	t.Run("fails a well-formed plan as not implemented", func(t *testing.T) {
		err := run(t, &physical.Retention{Tenant: "t1", Cutoff: cutoff, Delete: true})
		require.ErrorIs(t, err, errRetentionNotImplemented)
	})
}
