package executor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/retention"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
)

// executeRetention returns a pipeline that runs the Retention task of node
// when the pipeline opens.
//
// The task finds the ToCs of the tenant whose windows end at or before
// node.Cutoff. If node.Delete is true, the task deletes them and logs the path
// of each deleted ToC.
//
// The task then logs a summary, also in a dry run and when a delete fails. On
// an error, the pipeline returns the error.
//
// On success, the pipeline emits one record with the ToC directory, because
// the dispatcher requires exactly one result record for each task.
func (c *Context) executeRetention(node *physical.Retention) Pipeline {
	return newLazyPipeline(func(ctx context.Context) Pipeline {
		artifact, err := c.doRetention(ctx, node)
		if err != nil {
			return errorPipeline(ctx, err)
		}
		rec, err := v2.EncodeResultArtifacts(memory.DefaultAllocator, []v2.ResultArtifact{*artifact})
		if err != nil {
			return errorPipeline(ctx, err)
		}
		return NewBufferedPipeline(rec)
	})
}

func (c *Context) doRetention(ctx context.Context, node *physical.Retention) (*v2.ResultArtifact, error) {
	start := time.Now()
	if err := node.Validate(start); err != nil {
		return nil, fmt.Errorf("retention: %w", err)
	}
	bucket := c.indexBucket
	if bucket == nil {
		return nil, errors.New("retention: no index bucket configured")
	}

	logger := log.With(c.logger, "tenant", node.Tenant)
	expired, err := retention.FindExpired(ctx, bucket, node.Tenant, node.Cutoff)
	if err != nil {
		level.Warn(logger).Log("msg", "retention task failed to find the expired ToCs", "dry_run", !node.Delete, "cutoff", node.Cutoff, "err", err)
		return nil, fmt.Errorf("retention: %w", err)
	}
	windows := expired.Windows()

	var (
		deleted   []time.Time
		deleteErr error
	)
	if node.Delete {
		deleted, deleteErr = expired.Delete(ctx, bucket)
		for _, window := range deleted {
			level.Info(logger).Log("msg", "deleted expired ToC", "path", expired.Path(window))
		}
	}

	keyvals := []any{
		"msg", "retention task finished",
		"dry_run", !node.Delete,
		"cutoff", node.Cutoff,
		"expired_tocs", len(windows),
		"deleted_tocs", len(deleted),
		"duration", time.Since(start),
	}
	if len(windows) > 0 {
		keyvals = append(keyvals, "oldest_window", windows[0], "newest_window", windows[len(windows)-1])
	}
	if deleteErr != nil {
		keyvals = append(keyvals, "err", deleteErr)
		level.Warn(logger).Log(keyvals...)
		return nil, fmt.Errorf("retention: %w", deleteErr)
	}
	level.Info(logger).Log(keyvals...)
	return &v2.ResultArtifact{Path: metastore.TocPrefix}, nil
}
