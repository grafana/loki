package executor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
)

// errRetentionNotImplemented fails every well-formed Retention task. Failing
// is safer than reporting success for a task that deleted nothing.
var errRetentionNotImplemented = errors.New("Retention: not implemented")

// executeRetention returns a pipeline that fails when it opens. It fails with
// a malformed-plan error if [physical.Retention.Validate] rejects the node,
// and with errRetentionNotImplemented otherwise.
func (c *Context) executeRetention(node *physical.Retention) Pipeline {
	return newLazyPipeline(func(ctx context.Context) Pipeline {
		if err := node.Validate(time.Now()); err != nil {
			return errorPipeline(ctx, fmt.Errorf("Retention: %w", err))
		}
		return errorPipeline(ctx, errRetentionNotImplemented)
	})
}
