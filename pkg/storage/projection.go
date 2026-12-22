package storage

import (
	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

func sampleProjection(expr syntax.SampleExpr, opaque bool) (chunkenc.ProjectionPlan, error) {
	return logql.AnalyzeSampleProjection(expr, opaque)
}
