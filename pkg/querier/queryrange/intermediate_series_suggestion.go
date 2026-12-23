package queryrange

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/grafana/dskit/httpgrpc"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
)

// IntermediateSeriesSuggestionMiddleware returns a middleware that appends a suggested
// alternative to the intermediate series limit error of a query, worked out from the
// original query rather than from the shard leg that hit the limit.
//
// Any other error, and an intermediate series limit error for a query that has no
// suggestion or does not parse, is returned unchanged.
func IntermediateSeriesSuggestionMiddleware() queryrangebase.Middleware {
	return queryrangebase.MiddlewareFunc(func(next queryrangebase.Handler) queryrangebase.Handler {
		return queryrangebase.HandlerFunc(func(ctx context.Context, req queryrangebase.Request) (queryrangebase.Response, error) {
			resp, err := next.Do(ctx, req)
			if err == nil {
				return resp, nil
			}
			return resp, withIntermediateSeriesSuggestion(err, req.GetQuery())
		})
	})
}

// withIntermediateSeriesSuggestion returns err with the suggestion for query appended to its
// message if err is an intermediate series limit error as the querier sends it to the
// query-frontend, a 400 httpgrpc error. Otherwise it returns err itself.
func withIntermediateSeriesSuggestion(err error, query string) error {
	resp, ok := httpgrpc.HTTPResponseFromError(err)
	if !ok || resp.Code != http.StatusBadRequest || !bytes.Contains(resp.Body, []byte(logqlerr.IntermediateSeriesLimitErrorPrefix)) {
		return err
	}

	expr, parseErr := syntax.ParseExpr(query)
	if parseErr != nil {
		return err
	}
	suggestion := intermediateSeriesSuggestion(expr)
	if suggestion == "" {
		return err
	}

	withSuggestion := *resp
	withSuggestion.Body = append(bytes.Clone(resp.Body), fmt.Sprintf(". You could instead %s", suggestion)...)
	return httpgrpc.ErrorFromHTTPResponse(&withSuggestion)
}

// intermediateSeriesSuggestion returns the alternatives to offer for a query over expr that
// hit the intermediate series limit, as one sentence fragment, or "" if it has none.
//
// Each alternative changes what the query returns, so they are phrased as options to consider,
// not as equivalent rewrites.
func intermediateSeriesSuggestion(expr syntax.Expr) string {
	var suggestions []string
	add := func(s string) {
		for _, existing := range suggestions {
			if existing == s {
				return
			}
		}
		suggestions = append(suggestions, s)
	}

	expr.Walk(func(e syntax.Expr) bool {
		switch e := e.(type) {
		case *syntax.VectorAggregationExpr:
			switch e.Operation {
			case syntax.OpTypeSort, syntax.OpTypeSortDesc:
				return true
			case syntax.OpTypeSum:
				return false
			}
			stages := inspectPipeline(e)
			for _, s := range vectorAggregationSuggestions(e, stages) {
				add(s)
			}
			for _, s := range pipelineSuggestions(stages) {
				add(s)
			}
			return false
		case *syntax.RangeAggregationExpr:
			stages := inspectPipeline(e)
			add(rangeAggregationSuggestion(e))
			for _, s := range pipelineSuggestions(stages) {
				add(s)
			}
			return false
		}
		return true
	})

	return strings.Join(suggestions, "; or ")
}

// labelPlaceholder stands for the labels the user chooses to keep in a suggestion.
const labelPlaceholder = "<labels>"

// vectorAggregationSuggestions returns the suggestions for a vector aggregation other than
// sum, sort and sort_desc, which keep the intermediate series bounded or are not the cause.
// The suggestions quote the query's own expressions; only the labels to keep are left to the user.
func vectorAggregationSuggestions(e *syntax.VectorAggregationExpr, stages pipelineStages) []string {
	inner := e.Left.String()
	switch e.Operation {
	case syntax.OpTypeTopK:
		if ungrouped(e.Grouping) {
			return []string{fmt.Sprintf("use `approx_topk(%d, %s)`, which estimates the top series without holding them all (instant queries only, and it takes no grouping)", e.Params, inner)}
		}
		return []string{reduceLabelsFirst(e, inner)}
	case syntax.OpTypeBottomK:
		return []string{reduceLabelsFirst(e, inner)}
	case syntax.OpTypeCount:
		if rangeAgg, ok := e.Left.(*syntax.RangeAggregationExpr); ok && stages.hasParser {
			return []string{fmt.Sprintf("count distinct values of a field with `approx_count_distinct(<field>, %s) by (%s)`, replacing `<field>` with the parsed field you are counting", rangeAgg.Left.String(), labelPlaceholder)}
		}
	}
	if rangeAgg, ok := e.Left.(*syntax.RangeAggregationExpr); ok {
		return []string{rangeAggregationSuggestion(rangeAgg)}
	}
	return []string{fmt.Sprintf("aggregate away the labels you do not need, for example `sum by (%s) (%s)`, replacing `%s` with the labels to keep", labelPlaceholder, inner, labelPlaceholder)}
}

// reduceLabelsFirst returns the suggestion to sum the series of a topk or bottomk expression by
// the labels to keep, before the selection. It reuses the labels the expression groups by.
func reduceLabelsFirst(e *syntax.VectorAggregationExpr, inner string) string {
	labels, replace := labelPlaceholder, fmt.Sprintf(", replacing `%s` with the labels to keep", labelPlaceholder)
	if !ungrouped(e.Grouping) && !e.Grouping.Without {
		labels, replace = strings.Join(e.Grouping.Groups, ", "), ""
	}
	return fmt.Sprintf("reduce the labels before selecting, for example `%s(%d, sum by (%s) (%s))`%s", e.Operation, e.Params, labels, inner, replace)
}

// ungrouped returns true if g does not group, so the aggregation sees the series as one group.
func ungrouped(g *syntax.Grouping) bool {
	return g == nil || (len(g.Groups) == 0 && !g.Without)
}

// rangeAggregationSuggestion returns the suggestion for a range aggregation that nothing
// aggregates: the one that suits the operation's grouping. An operation that is additive can be
// summed as the logs are read; any other takes its own grouping.
func rangeAggregationSuggestion(e *syntax.RangeAggregationExpr) string {
	switch e.Operation {
	case syntax.OpRangeTypeCount, syntax.OpRangeTypeRate, syntax.OpRangeTypeBytes, syntax.OpRangeTypeBytesRate, syntax.OpRangeTypeSum:
		return fmt.Sprintf("aggregate away the labels you do not need, for example `sum by (%s) (%s)`, replacing `%s` with the labels to keep", labelPlaceholder, e.String(), labelPlaceholder)
	}
	if e.Grouping != nil {
		return fmt.Sprintf("group by fewer labels in `%s`", e.String())
	}
	return fmt.Sprintf("group the range aggregation, for example `%s by (%s)`, replacing `%s` with the labels to keep", e.String(), labelPlaceholder, labelPlaceholder)
}

// pipelineSuggestions returns the suggestions for the label extraction in stages, if it is
// open-ended: a parser that takes no parameters, or no parser and no keep or drop.
func pipelineSuggestions(stages pipelineStages) []string {
	if stages.hasKeepOrDrop {
		return nil
	}
	if stages.hasBareParser {
		return []string{fmt.Sprintf("name the fields the parser extracts, for example `| %s <field1>, <field2>`, or add `| keep <label1>, <label2>` after it", stages.bareParserName)}
	}
	if !stages.hasParser {
		return []string{"remove labels you do not need with `| drop <label1>, <label2>`, or list the ones to keep with `| keep <label1>, <label2>`"}
	}
	return nil
}

// pipelineStages describes the label extraction stages of the log pipelines under an expression.
type pipelineStages struct {
	// hasParser is true if any parser stage is present, with or without parameters.
	hasParser bool
	// hasBareParser is true if a `| json` or `| logfmt` that extracts every field is present.
	hasBareParser  bool
	bareParserName string
	// hasKeepOrDrop is true if a keep or drop stage is present.
	hasKeepOrDrop bool
}

// inspectPipeline returns the label extraction stages found under expr.
func inspectPipeline(expr syntax.Expr) pipelineStages {
	var p pipelineStages
	noteParser := func() { p.hasParser = true }
	expr.Walk(func(e syntax.Expr) bool {
		switch e := e.(type) {
		case *syntax.LineParserExpr:
			noteParser()
			if e.Op == syntax.OpParserTypeJSON && !p.hasBareParser {
				p.hasBareParser, p.bareParserName = true, e.Op
			}
		case *syntax.LogfmtParserExpr:
			noteParser()
			if !p.hasBareParser {
				p.hasBareParser, p.bareParserName = true, syntax.OpParserTypeLogfmt
			}
		case *syntax.JSONExpressionParserExpr:
			noteParser()
		case *syntax.LogfmtExpressionParserExpr:
			noteParser()
		case *syntax.DropLabelsExpr, *syntax.KeepLabelsExpr:
			p.hasKeepOrDrop = true
		}
		return true
	})
	return p
}
