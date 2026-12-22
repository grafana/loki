package logql

import (
	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

// AnalyzeSampleProjection describes extractor inputs, not the inputs needed to compute
// sample identity. The chunk reader must independently preserve the sample hash
// contract, even when the extractor itself does not read the original line.
// This is computed at the store receiving the query, rather than sent in context
// through an RPC. Opaque wrappers and deletion filters require the full line.
func AnalyzeSampleProjection(expr syntax.SampleExpr, opaque bool) (chunkenc.ProjectionPlan, error) {
	p := chunkenc.ProjectionPlan{NeedMetadata: true, NeedBody: opaque}
	if opaque {
		return p, nil
	}
	knownRange := false
	var err error
	expr.Walk(func(node syntax.Expr) bool {
		if err != nil {
			return false
		}
		switch e := node.(type) {
		case *syntax.RangeAggregationExpr:
			knownRange = true
			if e.Left == nil {
				p.NeedBody = true
				break
			}
			if e.Left.Unwrap == nil {
				switch e.Operation {
				case syntax.OpRangeTypeCount, syntax.OpRangeTypeRate, syntax.OpRangeTypeAbsent:
				case syntax.OpRangeTypeBytes, syntax.OpRangeTypeBytesRate:
					p.NeedLength = true
				default:
					p.NeedBody = true
				}
			}
			if e.Left.Unwrap != nil {
				for _, f := range e.Left.Unwrap.PostFilters {
					h := f.Hints()
					p.NeedBody = p.NeedBody || h.ReadsLine || h.CanModifyLine
				}
			}
		case *syntax.PipelineExpr:
			for _, stageExpr := range e.MultiStages {
				// Only audited body-independent stage types may omit the line.
				// New stages default to the full input regardless of their hints.
				switch stageExpr.(type) {
				case *syntax.LabelFilterExpr, *syntax.LabelFmtExpr, *syntax.DropLabelsExpr, *syntax.KeepLabelsExpr:
				default:
					p.NeedBody = true
				}
			}
			stages, stageErr := e.MultiStages.Stages()
			if stageErr != nil {
				err = stageErr
				return false
			}
			for _, stage := range stages {
				h := stage.Hints()
				p.NeedBody = p.NeedBody || h.ReadsLine || h.CanModifyLine
			}
		case *syntax.VectorAggregationExpr, *syntax.BinOpExpr, *syntax.LabelReplaceExpr,
			*syntax.MatchersExpr, *syntax.LogRangeExpr, *syntax.LiteralExpr, *syntax.VectorExpr,
			*syntax.LabelFilterExpr, *syntax.LabelFmtExpr, *syntax.DropLabelsExpr, *syntax.KeepLabelsExpr:
			// These nodes do not independently inspect the line. Their children
			// and pipeline stage hints are visited separately.
		default:
			p.NeedBody = true
		}
		return true
	})
	if !knownRange {
		p.NeedBody = true
	}
	return p, err
}
