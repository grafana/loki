package compactor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/go-kit/log"
	"github.com/oklog/ulid/v2"

	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	compactionv2pb "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2/proto"
	"github.com/grafana/loki/v3/pkg/engine/internal/executor"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/engine/internal/util/dag"
	"github.com/grafana/loki/v3/pkg/engine/internal/workflow"
)

// buildIndexMergePlan returns a single-root physical.Plan with one IndexMerge
// node for task.
func buildIndexMergePlan(
	tenant string,
	window time.Time,
	task indexMergeTask,
) *physical.Plan {
	node := &physical.IndexMerge{
		NodeID:         ulid.Make(),
		Tenant:         tenant,
		ToCWindowStart: window.UnixNano(),
		Runs:           task.spec.Runs,
		KeySpan:        task.keySpan,
		StatsSources:   task.statsSources,
	}
	var g dag.Graph[physical.Node]
	g.Add(node)
	return physical.FromGraph(g)
}

func buildLogMergePlan(
	tenant string,
	window time.Time,
	task *compactionv2pb.TaskSpec,
) *physical.Plan {
	node := &physical.LogMerge{
		NodeID:         ulid.Make(),
		Tenant:         tenant,
		ToCWindowStart: window.UnixNano(),
		Runs:           task.Runs,
		KeyRange:       task.KeyRange,
		InputBytes:     task.InputBytes,
		OutputLevel:    task.OutputLevel,
	}
	var g dag.Graph[physical.Node]
	g.Add(node)
	return physical.FromGraph(g)
}

// buildIndexFilterPlan returns a single-root physical.Plan holding one
// IndexFilter node that keeps the rows of objectPaths from the index objects
// at sourceIndexPaths. sourceIndexPaths must be in posting key order.
func buildIndexFilterPlan(tenant string, sourceIndexPaths, objectPaths []string) *physical.Plan {
	node := &physical.IndexFilter{
		NodeID:            ulid.Make(),
		Tenant:            tenant,
		SourceIndexPaths:  sourceIndexPaths,
		SourcesInKeyOrder: true,
		ObjectPaths:       objectPaths,
	}
	var g dag.Graph[physical.Node]
	g.Add(node)
	return physical.FromGraph(g)
}

// buildDeletionSweepPlan returns a single-root physical.Plan holding one
// DeletionSweep node for tenant. The sweep deletes its deletion candidates
// only if deleteCandidates is true.
func buildDeletionSweepPlan(tenant string, deleteCandidates bool) *physical.Plan {
	node := &physical.DeletionSweep{
		NodeID: ulid.Make(),
		Tenant: tenant,
		Delete: deleteCandidates,
	}
	var g dag.Graph[physical.Node]
	g.Add(node)
	return physical.FromGraph(g)
}

// buildRetentionPlan returns a single-root physical.Plan holding one Retention
// node for tenant. The task deletes the ToCs of the windows that end at or
// before cutoff, and only if deleteExpired is true.
func buildRetentionPlan(tenant string, cutoff time.Time, deleteExpired bool) *physical.Plan {
	node := &physical.Retention{
		NodeID: ulid.Make(),
		Tenant: tenant,
		Cutoff: cutoff,
		Delete: deleteExpired,
	}
	var g dag.Graph[physical.Node]
	g.Add(node)
	return physical.FromGraph(g)
}

// runPlan constructs a workflow.Workflow from a single-root plan, runs it,
// and drains the pipeline. Success requires exactly one result record
// followed by successful pipeline completion.
func runPlan(
	ctx context.Context,
	logger log.Logger,
	runner workflow.Runner,
	opts workflow.Options,
	plan *physical.Plan,
) ([]v2.ResultArtifact, error) {
	wf, err := workflow.New(ctx, opts, logger, runner, plan)
	if err != nil {
		return nil, fmt.Errorf("workflow.New: %w", err)
	}
	defer wf.Close()

	pipeline, err := wf.Run(ctx)
	if err != nil {
		return nil, fmt.Errorf("workflow.Run: %w", err)
	}
	return readCompactionResult(ctx, pipeline)
}

// readCompactionResult owns the pipeline and returned records. It decodes the
// artifacts of the one result record before releasing it, but does not return
// them until EOF.
func readCompactionResult(ctx context.Context, pipeline executor.Pipeline) ([]v2.ResultArtifact, error) {
	reader := executor.TranslateEOF(pipeline)
	defer reader.Close()

	if err := reader.Open(ctx); err != nil {
		return nil, fmt.Errorf("pipeline.Open: %w", err)
	}

	var result []v2.ResultArtifact
	haveResult := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rec, err := reader.Read(ctx)
		if err != nil && rec != nil {
			rec.Release()
		}
		if errors.Is(err, io.EOF) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !haveResult {
				return nil, fmt.Errorf("compaction job produced no result record")
			}
			return result, nil
		}
		if err != nil {
			return nil, fmt.Errorf("pipeline.Read: %w", err)
		}
		if haveResult {
			if rec != nil {
				rec.Release()
			}
			return nil, fmt.Errorf("compaction job produced more than one result record")
		}
		result, err = v2.DecodeResultArtifacts(rec)
		if rec != nil {
			rec.Release()
		}
		if err != nil {
			return nil, fmt.Errorf("decode compaction result: %w", err)
		}
		haveResult = true
	}
}
