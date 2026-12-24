package compactor

import (
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
)

// indexFilterTask writes a new index that keeps only the rows of objectPaths
// from the source index. It keeps log data without rewriting it.
type indexFilterTask struct {
	// sourceIndexPaths are the paths of every index object of the source index
	// run, in posting key order. A run splits postings across its index
	// objects, so a filter over part of a run loses postings.
	sourceIndexPaths []string
	objectPaths      []string
	inputRange       timeRange
}

func (t indexFilterTask) physicalPlan(tenant string) *physical.Plan {
	return buildIndexFilterPlan(tenant, t.sourceIndexPaths, t.objectPaths)
}

func (t indexFilterTask) inputTimeRange() timeRange { return t.inputRange }
