package syntax

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/logql/log"
)

// Type alias for backward compatibility
type (
	Pipeline        = log.Pipeline
	SampleExtractor = log.SampleExtractor
)

// Expr is the root expression which can be a SampleExpr or LogSelectorExpr
type Expr interface {
	// Shardable performs a recursive check on the expression and its children to see whether it is shardable.
	Shardable(topLevel bool) bool
	// Accepts a walk function to recursively visit the AST
	// Works on expressions that are represented in the LogQL syntax as well as expressions from the "execution plan".
	Walkable
	// Accepts a visitor to recursively visit the AST.
	// Only works on expressions that are represented in the LogQL syntax.
	AcceptVisitor
	// Returns the string representation of the expression.
	fmt.Stringer
	// Pretty returns a nicely formatted string representation of the expression at given level.
	Pretty(level int) string
	// isExpr ensures that the interface is not implemented accidentally.
	isExpr()
}

func (MatchersExpr) isExpr()               {}
func (PipelineExpr) isExpr()               {}
func (RangeAggregationExpr) isExpr()       {}
func (VectorAggregationExpr) isExpr()      {}
func (LabelAggregationExpr) isExpr()       {}
func (CountDistinctSketchExpr) isExpr()    {}
func (LiteralExpr) isExpr()                {}
func (VectorExpr) isExpr()                 {}
func (LabelReplaceExpr) isExpr()           {}
func (LineParserExpr) isExpr()             {}
func (LogfmtParserExpr) isExpr()           {}
func (LineFilterExpr) isExpr()             {}
func (LabelFilterExpr) isExpr()            {}
func (DecolorizeExpr) isExpr()             {}
func (DropLabelsExpr) isExpr()             {}
func (KeepLabelsExpr) isExpr()             {}
func (LineFmtExpr) isExpr()                {}
func (LabelFmtExpr) isExpr()               {}
func (JSONExpressionParserExpr) isExpr()   {}
func (LogfmtExpressionParserExpr) isExpr() {}
func (LogRangeExpr) isExpr()               {}
func (OffsetExpr) isExpr()                 {} //nolint:unused // sealed-interface marker
func (UnwrapExpr) isExpr()                 {} //nolint:unused // sealed-interface marker

// LogSelectorExpr is a expression filtering and returning logs.
type LogSelectorExpr interface {
	Matchers() []*labels.Matcher
	Pipeline() (Pipeline, error)
	HasFilter() bool

	Expr
	// isLogSelectorExpr ensures that the interface is not implemented accidentally.
	isLogSelectorExpr()
}

func (MatchersExpr) isLogSelectorExpr()   {}
func (PipelineExpr) isLogSelectorExpr()   {}
func (MultiStageExpr) isLogSelectorExpr() {} //nolint:unused // sealed-interface marker
func (LiteralExpr) isLogSelectorExpr()    {}
func (VectorExpr) isLogSelectorExpr()     {}

// SampleExpr is a LogQL expression filtering logs and returning metric samples
type SampleExpr interface {
	Selector() (LogSelectorExpr, error)
	// Extractor returns the extractor to pull samples out of log lines. It is nil
	// for expressions that produce samples without reading logs, such as a literal
	// or a vector.
	Extractor() (SampleExtractor, error)
	MatcherGroups() ([]MatcherRange, error)

	Expr
	// isSampleExpr ensures that the interface is not implemented accidentally.
	isSampleExpr()
}

func (RangeAggregationExpr) isSampleExpr()    {}
func (VectorAggregationExpr) isSampleExpr()   {}
func (LabelAggregationExpr) isSampleExpr()    {}
func (CountDistinctSketchExpr) isSampleExpr() {}
func (LiteralExpr) isSampleExpr()             {}
func (VectorExpr) isSampleExpr()              {}
func (LabelReplaceExpr) isSampleExpr()        {}

// StageExpr is an expression defining a single step into a log pipeline
type StageExpr interface {
	Stage() (log.Stage, error)

	Expr
	// isStageExpr ensures that the interface is not implemented accidentally.
	isStageExpr()
}

func (LineParserExpr) isStageExpr()             {}
func (LogfmtParserExpr) isStageExpr()           {}
func (LineFilterExpr) isStageExpr()             {}
func (LabelFilterExpr) isStageExpr()            {}
func (DecolorizeExpr) isStageExpr()             {}
func (DropLabelsExpr) isStageExpr()             {}
func (KeepLabelsExpr) isStageExpr()             {}
func (LineFmtExpr) isStageExpr()                {}
func (LabelFmtExpr) isStageExpr()               {}
func (JSONExpressionParserExpr) isStageExpr()   {}
func (LogfmtExpressionParserExpr) isStageExpr() {}

func Clone[T Expr](e T) (T, error) {
	var empty T
	v := &cloneVisitor{}
	e.Accept(v)
	cast, ok := v.cloned.(T)
	if !ok {
		return empty, fmt.Errorf("unexpected type of cloned expression: want %T, got %T", empty, v.cloned)
	}
	return cast, nil
}

func MustClone[T Expr](e T) T {
	copied, err := Clone(e)
	if err != nil {
		panic(err)
	}
	return copied
}

func ExtractLineFilters(e Expr) []LineFilterExpr {
	if e == nil {
		return nil
	}
	var filters []LineFilterExpr
	visitor := &DepthFirstTraversal{
		VisitLineFilterFn: func(_ RootVisitor, e *LineFilterExpr) {
			if e != nil {
				filters = append(filters, *e)
			}
		},
	}
	e.Accept(visitor)
	return filters
}

func ExtractLabelFiltersBeforeParser(e Expr) []*LabelFilterExpr {
	if e == nil {
		return nil
	}
	var (
		filters         []*LabelFilterExpr
		foundParseStage bool
	)

	visitor := &DepthFirstTraversal{
		VisitLabelFilterFn: func(_ RootVisitor, e *LabelFilterExpr) {
			if !foundParseStage {
				filters = append(filters, e)
			}
		},

		// TODO(rfratto): Find a way to generically represent or test for an
		// expression that modifies extracted labels (parsers, keep, drop, etc.).
		//
		// As the AST is now, we can't prove at compile time that the list of
		// visitors below is complete. For example, if a new parser stage
		// expression is added without updating this list, blooms can silently
		// misbehave.

		VisitLogfmtParserFn:           func(_ RootVisitor, _ *LogfmtParserExpr) { foundParseStage = true },
		VisitLabelParserFn:            func(_ RootVisitor, _ *LineParserExpr) { foundParseStage = true },
		VisitJSONExpressionParserFn:   func(_ RootVisitor, _ *JSONExpressionParserExpr) { foundParseStage = true },
		VisitLogfmtExpressionParserFn: func(_ RootVisitor, _ *LogfmtExpressionParserExpr) { foundParseStage = true },
		VisitLabelFmtFn:               func(_ RootVisitor, _ *LabelFmtExpr) { foundParseStage = true },
		VisitKeepLabelFn:              func(_ RootVisitor, _ *KeepLabelsExpr) { foundParseStage = true },
		VisitDropLabelsFn:             func(_ RootVisitor, _ *DropLabelsExpr) { foundParseStage = true },
	}
	e.Accept(visitor)
	return filters
}

func IsMatchEqualFilterer(filterer log.LabelFilterer) bool {
	switch filter := filterer.(type) {
	case *log.LineFilterLabelFilter:
		return filter.Type == labels.MatchEqual
	case *log.StringLabelFilter:
		return filter.Type == labels.MatchEqual
	case *log.BinaryLabelFilter:
		return IsMatchEqualFilterer(filter.Left) && IsMatchEqualFilterer(filter.Right)
	default:
		return false
	}
}

// MultiStageExpr is multiple stages which implements a LogSelectorExpr.
type MultiStageExpr []StageExpr

func (m MultiStageExpr) Pipeline() (log.Pipeline, error) {
	stages, err := m.Stages()
	if err != nil {
		return nil, err
	}
	return log.NewPipeline(stages), nil
}

// Stages returns the stages of the pipeline. It leaves out the stages that keep every line.
func (m MultiStageExpr) Stages() (log.Stages, error) {
	c := make(log.Stages, 0, len(m))
	for _, e := range m.reorderStages() {
		p, err := e.Stage()
		if err != nil {
			return nil, logqlerr.NewStageError(e.String(), err)
		}
		if p == log.NoopStage {
			continue
		}
		c = append(c, p)
	}
	return c, nil
}

// reorderStages reorders m such that LineFilters
// are as close to the front of the filter as possible.
func (m MultiStageExpr) reorderStages() []StageExpr {
	var (
		result         = make([]StageExpr, 0, len(m))
		lineFilters    = make([]*LineFilterExpr, 0, len(m))
		notLineFilters = make([]StageExpr, 0, len(m))
	)

	combineFilters := func() {
		if len(lineFilters) > 0 {
			result = append(result, combineFilters(lineFilters))
		}

		result = append(result, notLineFilters...)

		lineFilters = lineFilters[:0]
		notLineFilters = notLineFilters[:0]
	}

	for _, s := range m {
		switch f := s.(type) {
		case *LabelFilterExpr:
			combineFilters()
			result = append(result, f)
		case *LineFilterExpr:
			lineFilters = append(lineFilters, f)
		case *LineFmtExpr, *DecolorizeExpr:
			// line_format and decolorize modify the contents of the line so any
			// line filter originally after one of them must still be after the
			// same stage.

			notLineFilters = append(notLineFilters, f)

			combineFilters()
		case *LineParserExpr:
			notLineFilters = append(notLineFilters, f)

			// unpack modifies the contents of the line so any line filter
			// originally after an unpack must still be after the same
			// unpack.
			if f.Op == OpParserTypeUnpack {
				combineFilters()
			}
		default:
			notLineFilters = append(notLineFilters, f)
		}
	}

	combineFilters()

	return result
}

func combineFilters(in []*LineFilterExpr) StageExpr {
	result := in[len(in)-1]
	for i := len(in) - 2; i >= 0; i-- {
		leaf := leafNode(result, in[i])
		if leaf != nil {
			leaf.Left = in[i]
		}
	}

	return result
}

func leafNode(in *LineFilterExpr, child *LineFilterExpr) *LineFilterExpr {
	current := in
	//nolint:revive
	for ; current.Left != nil; current = current.Left {
		if current == child || current.Left == child {
			return nil
		}
	}
	return current
}

// PushableLineFilters returns, as one filter, the line filters that can run before every other
// stage. These are the line filters before the first stage that can modify the line.
//
// It returns nil when no such filter exists or when the filters keep every line.
func (m MultiStageExpr) PushableLineFilters() (log.Filterer, error) {
	pushable, _, err := m.splitPushableLineFilterStages()
	if err != nil {
		return nil, err
	}

	filters := make([]log.Filterer, 0, len(pushable))
	for _, s := range pushable {
		f, err := s.Filter()
		if err != nil {
			return nil, logqlerr.NewStageError(s.String(), err)
		}
		filters = append(filters, f)
	}

	if f := log.NewAndFilters(filters); f != log.TrueFilter {
		return f, nil
	}
	return nil, nil
}

// WithoutPushableLineFilters returns m without the line filter stages before the first stage that
// can modify the line. It also removes a filter that keeps every line, which PushableLineFilters
// leaves out of its result.
func (m MultiStageExpr) WithoutPushableLineFilters() (MultiStageExpr, error) {
	_, rest, err := m.splitPushableLineFilterStages()
	return rest, err
}

// WithoutPushableLineFilters returns a copy of expr whose pipeline has no stage that
// [MultiStageExpr.WithoutPushableLineFilters] removes. It returns nil when expr has no such stage.
// It never changes expr.
func WithoutPushableLineFilters(expr SampleExpr) (SampleExpr, error) {
	selector, err := expr.Selector()
	if err != nil {
		return nil, err
	}
	pipeline, ok := selector.(*PipelineExpr)
	if !ok {
		return nil, nil
	}
	rest, err := pipeline.MultiStages.WithoutPushableLineFilters()
	if err != nil {
		return nil, err
	}
	if len(rest) == len(pipeline.MultiStages) {
		return nil, nil
	}

	clone, err := Clone[SampleExpr](expr)
	if err != nil {
		return nil, err
	}
	cloneSelector, err := clone.Selector()
	if err != nil {
		return nil, err
	}
	clonePipeline, ok := cloneSelector.(*PipelineExpr)
	if !ok {
		return nil, fmt.Errorf("the clone of %q lost its pipeline", expr)
	}

	// Do not reuse rest. Its stages are the nodes of expr, and building a pipeline from them changes
	// those nodes.
	clonePipeline.MultiStages, err = clonePipeline.MultiStages.WithoutPushableLineFilters()
	if err != nil {
		return nil, err
	}
	return clone, nil
}

// splitPushableLineFilterStages splits m at the first stage that can modify the line. It returns
// the line filter stages before that stage, and the remaining stages of m without them.
func (m MultiStageExpr) splitPushableLineFilterStages() (pushable []*LineFilterExpr, rest MultiStageExpr, err error) {
	var (
		allLineFilters     []*LineFilterExpr
		chainedLineFilters = map[*LineFilterExpr]struct{}{}
	)

	for i, e := range m {
		if f, ok := e.(*LineFilterExpr); ok {
			allLineFilters = append(allLineFilters, f)

			// Mark every filter that f reaches through Left. Filter on f already covers them.
			for l := f.Left; l != nil; l = l.Left {
				chainedLineFilters[l] = struct{}{}
			}
			continue
		}

		s, err := e.Stage()
		if err != nil {
			return nil, nil, logqlerr.NewStageError(e.String(), err)
		}
		rest = append(rest, e)
		if s.Hints().CanModifyLine {
			rest = append(rest, m[i+1:]...)
			break
		}
	}

	// Drop every filter that another filter reaches through Left. Filter on the last link of a chain
	// already covers the filters before it, so keeping both would run those filters twice.
	for _, f := range allLineFilters {
		if _, ok := chainedLineFilters[f]; !ok {
			pushable = append(pushable, f)
		}
	}
	return pushable, rest, nil
}

// PushableLabelFilters returns the label filters that are safe to push down to the storage layer,
// because they run before any stage that can change a label, such as a parser, and neither read
// nor set an error.
//
// It returns nil when no such filter exists.
func (m MultiStageExpr) PushableLabelFilters() ([]log.LabelFilterer, error) {
	// pushableFilter returns the part of f that neither sets nor reads the error label, or nil when
	// nothing is left. A label filter can modify labels only by setting the error label.
	//
	// A row that fails one side of an and also fails the and, so the other side alone is safe.
	// An or passes a row that either side passes, so an or with one unsafe side is dropped whole.
	var pushableFilter func(f log.LabelFilterer) log.LabelFilterer
	pushableFilter = func(f log.LabelFilterer) log.LabelFilterer {
		hints := f.Hints()
		if !hints.CanModifyLabels && !hints.ReadsErrorLabel {
			return f
		}

		binary, ok := f.(*log.BinaryLabelFilter)
		if !ok || !binary.And {
			return nil
		}

		left := pushableFilter(binary.Left)
		right := pushableFilter(binary.Right)
		switch {
		case left == nil:
			return right
		case right == nil:
			return left
		default:
			return log.NewAndLabelFilter(left, right)
		}
	}

	var filters []log.LabelFilterer

	for _, e := range m {
		if _, ok := e.(*LineFilterExpr); ok {
			continue
		}

		s, err := e.Stage()
		if err != nil {
			return nil, logqlerr.NewStageError(e.String(), err)
		}

		if f, ok := e.(*LabelFilterExpr); ok {
			// A label filter writes at most the error label, so it does not end the list. The
			// filters after it still read the stored labels.
			if kept := pushableFilter(f.LabelFilterer); kept != nil {
				filters = append(filters, kept)
			}
			continue
		}

		// A stage that can change a label ends the list. Later filters read the changed labels.
		if s.Hints().CanModifyLabels {
			break
		}
	}
	return filters, nil
}

func (m MultiStageExpr) String() string {
	var sb strings.Builder
	for i, e := range m {
		sb.WriteString(e.String())
		if i+1 != len(m) {
			sb.WriteString(" ")
		}
	}
	return sb.String()
}

func (MultiStageExpr) logQLExpr() {} // nolint:unused

type MatchersExpr struct {
	Mts []*labels.Matcher
}

func newMatcherExpr(matchers []*labels.Matcher) *MatchersExpr {
	return &MatchersExpr{Mts: matchers}
}

func (e *MatchersExpr) Matchers() []*labels.Matcher {
	return e.Mts
}

func (e *MatchersExpr) AppendMatchers(m []*labels.Matcher) {
	e.Mts = append(e.Mts, m...)
}

func (e *MatchersExpr) Shardable(_ bool) bool { return true }

func (e *MatchersExpr) Walk(f WalkFn) { f(e) }

func (e *MatchersExpr) Accept(v RootVisitor) { v.VisitMatchers(e) }

func (e *MatchersExpr) String() string {
	var sb strings.Builder
	sb.WriteString("{")
	for i, m := range e.Mts {
		sb.WriteString(m.String())
		if i+1 != len(e.Mts) {
			sb.WriteString(", ")
		}
	}
	sb.WriteString("}")
	return sb.String()
}

func (e *MatchersExpr) Pipeline() (log.Pipeline, error) {
	return log.NewNoopPipeline(), nil
}

func (e *MatchersExpr) HasFilter() bool {
	return false
}

type PipelineExpr struct {
	MultiStages MultiStageExpr
	Left        *MatchersExpr
}

func newPipelineExpr(left *MatchersExpr, pipeline MultiStageExpr) LogSelectorExpr {
	return &PipelineExpr{
		Left:        left,
		MultiStages: pipeline,
	}
}

func (e *PipelineExpr) Shardable(topLevel bool) bool {
	for _, p := range e.MultiStages {
		if !p.Shardable(topLevel) {
			return false
		}
	}
	return true
}

func (e *PipelineExpr) Walk(f WalkFn) {
	if !f(e) {
		return
	}
	if e.Left != nil {
		e.Left.Walk(f)
	}
	for _, p := range e.MultiStages {
		p.Walk(f)
	}
}

func (e *PipelineExpr) Accept(v RootVisitor) { v.VisitPipeline(e) }

func (e *PipelineExpr) Matchers() []*labels.Matcher {
	return e.Left.Matchers()
}

func (e *PipelineExpr) String() string {
	var sb strings.Builder
	sb.WriteString(e.Left.String())
	sb.WriteString(" ")
	sb.WriteString(e.MultiStages.String())
	return sb.String()
}

func (e *PipelineExpr) Pipeline() (log.Pipeline, error) {
	return e.MultiStages.Pipeline()
}

// HasFilter returns true if the pipeline contains stage that can filter out lines.
func (e *PipelineExpr) HasFilter() bool {
	for _, p := range e.MultiStages {
		switch v := p.(type) {
		case *LabelFilterExpr:
			return true
		case *LineFilterExpr:
			if v.hasFilter() {
				return true
			}
		default:
			continue
		}
	}
	return false
}

type LineFilter struct {
	Ty    log.LineMatchType
	Match string
	Op    string
}

type LineFilterExpr struct {
	LineFilter
	Left *LineFilterExpr
	// Or in LineFilterExpr works as follows.
	//
	// Case 1: With MatchEqual operators(|= or |~, etc)
	// example: `{app="loki"} |= "test" |= "foo" or "bar"`
	// expectation: match "test" AND (either "foo" OR "bar")
	//
	// Case 2: With NotMatchEqual operators (!= or !~, etc)
	// example: `{app="loki"} != "test" != "foo" or "bar"`
	// expectation: match !"test" AND !"foo" AND !"bar", Basically exactly as if `{app="loki"} != "test" != "foo" != "bar".

	// See LineFilterExpr tests for more examples.
	Or        *LineFilterExpr
	IsOrChild bool
}

func newLineFilterExpr(ty log.LineMatchType, op, match string) *LineFilterExpr {
	return &LineFilterExpr{
		LineFilter: LineFilter{
			Ty:    ty,
			Match: match,
			Op:    op,
		},
	}
}

func newOrLineFilterExpr(left, right *LineFilterExpr) *LineFilterExpr {
	right.Ty = left.Ty

	// NOTE: Consider, we have chain of "or", != "foo" or "bar" or "baz"
	// we parse from right to left, so first time left="bar", right="baz", and we don't know the actual `Ty` (equal: |=, notequal: !=, regex: |~, etc). So
	// it will have default (0, LineMatchEqual).
	// we only know real `Ty` in next stage, where left="foo", right="bar or baz", at this time, `Ty` is LineMatchNotEqual(!=).
	// Now we need to update not just `right.Ty = left.Ty`, we also have to update all the `right.Or`  until `right.Or` is nil.
	tmp := right
	for tmp.Or != nil {
		tmp.Or.Ty = left.Ty
		tmp = tmp.Or
	}

	if left.Ty == log.LineMatchEqual || left.Ty == log.LineMatchRegexp || left.Ty == log.LineMatchPattern {
		// The left hand may already carry an Or chain. If we simply replace left.Or
		// we would overwrite existing filters. Instead, we need to find the tail of
		// the Or chain (if any) and add the right hand to it.
		//
		// To be clear, we don't enter this case just with or-ed strings. A string
		// can continue an "or" chain in the grammar, so a chain of strings builds
		// its whole tail in one pass, and left.Or is nil here.
		//
		// The case where this can happen is when there's ip() involved. ip() cannot
		// continue a chain in the grammar. The parser attaches operands one at a time
		// instead, so left already carries a chain by the second attach.
		//
		// For example, given the linter filter `ip("a") or ip("b") or ip("c")`, it
		// reaches this branch twice:
		// - First with left=`ip("a")`, right=`ip("b")`
		// - Then with left=`ip("a") or ip("b")`, right=`ip("c")`
		tail := left
		for tail.Or != nil {
			tail = tail.Or
		}
		tail.Or = right
		right.IsOrChild = true
		return left
	}

	// !(left or right) == (!left and !right).
	return newNestedLineFilterExpr(left, right)
}

func newNestedLineFilterExpr(left *LineFilterExpr, right *LineFilterExpr) *LineFilterExpr {
	// NOTE: When parsing "or" chains in linefilter, particularly variations of NOT filters (!= or !~), we need to transform
	// say (!= "foo" or "bar "baz") => (!="foo" != "bar" != "baz")
	if right.Or != nil && (right.Ty != log.LineMatchEqual && right.Ty != log.LineMatchRegexp && right.Ty != log.LineMatchPattern) {
		right.Or.IsOrChild = false
		tmp := right.Or
		right.Or = nil
		right = newNestedLineFilterExpr(right, tmp)
	}

	// NOTE: Before supporting `or` in linefilter, `right` will always be a leaf node (right.next == nil)
	// After supporting `or` in linefilter, `right` may not be a leaf node (e.g: |= "a" or "b). Here "b".Left = "a")
	// We traverse the tree recursively untile we make `right` leaf node.
	// Consider the following expression. {app="loki"} != "test" != "foo" or "bar or "car""
	// It first creates following tree on the left and transformed into the one on the right.
	//                                                                              ┌────────────┐
	//               ┌────────────┐                                                 │   root     │
	//               │   root     │                                                 └──────┬─────┘
	//               └──────┬─────┘                                                        │
	//                      │                                                              │
	//                      │                                                              │
	//                      │                       ─────────►            ┌────────────────┴─────────────┐
	//     ┌────────────────┴─────────────┐                               │                              │
	//     │                              │                           ┌───┴────┐                         │
	//     │                              │                           │ foo    │                      ┌──┴────┐
	//     │                            ┌─┴────┐                      └───┬────┘                      │  bar  │
	// ┌───┴────┐                       │ bar  │                          │                           └───────┘
	// │  test  │                       └──┬───┘                          │
	// └────────┘                          │                              │
	//                                     │                     ┌────────┘
	//                                     │                     │
	//                           ┌─────────┘                     │
	//                           │                               │
	//                           │                           ┌───┴───┐
	//                           │                           │  test │
	//                         ┌─┴────┐                      └───────┘
	//                         │ foo  │
	//                         └──────┘
	if right.Left != nil {
		left = newNestedLineFilterExpr(left, right.Left)
	}
	return &LineFilterExpr{
		Left:       left,
		LineFilter: right.LineFilter,
		Or:         right.Or,
		IsOrChild:  right.IsOrChild,
	}
}

// hasFilter returns true if any filter in the chain, including or branches,
// can filter out lines.
func (e *LineFilterExpr) hasFilter() bool {
	if e == nil {
		return false
	}
	// Filters that build to log.TrueFilter, such as |= "" and |~ ".*",
	// match everything. Such an or branch does not make its group match
	// everything, because building the or filter drops it.
	if f, err := newLineFilterer(e.LineFilter); err != nil || f != log.TrueFilter {
		return true
	}
	return e.Left.hasFilter() || e.Or.hasFilter()
}

func (e *LineFilterExpr) Walk(f WalkFn) {
	if !f(e) {
		return
	}
	if e.Left != nil {
		e.Left.Walk(f)
	}
	if e.Or != nil {
		e.Or.Walk(f)
	}
}

func (e *LineFilterExpr) Accept(v RootVisitor) {
	v.VisitLineFilter(e)
}

// AddFilterExpr adds a filter expression to a logselector expression.
func AddFilterExpr(expr LogSelectorExpr, ty log.LineMatchType, op, match string) (LogSelectorExpr, error) {
	filter := newLineFilterExpr(ty, op, match)
	switch e := expr.(type) {
	case *MatchersExpr:
		return newPipelineExpr(e, MultiStageExpr{filter}), nil
	case *PipelineExpr:
		e.MultiStages = append(e.MultiStages, filter)
		return e, nil
	default:
		return nil, fmt.Errorf("unknown LogSelector: %v+", expr)
	}
}

func (e *LineFilterExpr) Shardable(_ bool) bool { return true }

func (e *LineFilterExpr) String() string {
	var sb strings.Builder
	if e.Left != nil {
		sb.WriteString(e.Left.String())
		sb.WriteString(" ")
	}

	if !e.IsOrChild { // Only write the type when we're not chaining "or" filters
		sb.WriteString(e.Ty.String())
		sb.WriteString(" ")
	}

	if e.Op == "" {
		sb.WriteString(strconv.Quote(e.Match))
	} else {
		sb.WriteString(e.Op)
		sb.WriteString("(")
		sb.WriteString(strconv.Quote(e.Match))
		sb.WriteString(")")
	}

	if e.Or != nil {
		sb.WriteString(" or ")
		// This is dirty but removes the leading MatchType from the or expression.
		sb.WriteString(e.Or.String())
	}

	return sb.String()
}

func (e *LineFilterExpr) Filter() (log.Filterer, error) {
	acc := make([]log.Filterer, 0)
	for curr := e; curr != nil; curr = curr.Left {
		var next log.Filterer
		var err error
		if curr.Or != nil {
			next, err = newOrLineFilter(curr)
		} else {
			next, err = newLineFilterer(curr.LineFilter)
		}
		if err != nil {
			return nil, err
		}
		acc = append(acc, next)
	}

	if len(acc) == 1 {
		return acc[0], nil
	}

	// The accumulation is right to left so it needs to be reversed.
	for i := len(acc)/2 - 1; i >= 0; i-- {
		opp := len(acc) - 1 - i
		acc[i], acc[opp] = acc[opp], acc[i]
	}

	return log.NewAndFilters(acc), nil
}

// newLineFilterer returns the Filterer for a single line filter node.
func newLineFilterer(f LineFilter) (log.Filterer, error) {
	switch f.Op {
	case "":
		return log.NewFilter(f.Match, f.Ty)
	case OpFilterIP:
		return log.NewIPLineFilter(f.Match, f.Ty)
	default:
		return nil, fmt.Errorf("unknown line filter op %q", f.Op)
	}
}

func newOrLineFilter(f *LineFilterExpr) (log.Filterer, error) {
	orFilter, err := newLineFilterer(f.LineFilter)
	if err != nil {
		return nil, err
	}

	for or := f.Or; or != nil; or = or.Or {
		filter, err := newLineFilterer(or.LineFilter)
		if err != nil {
			return nil, err
		}
		orFilter = log.ChainOrFilter(orFilter, filter)
	}

	return orFilter, nil
}

func (e *LineFilterExpr) Stage() (log.Stage, error) {
	f, err := e.Filter()
	if err != nil {
		return nil, err
	}
	return f.ToStage(), nil
}

type LogfmtParserExpr struct {
	Strict    bool
	KeepEmpty bool
}

func newLogfmtParserExpr(flags []string) *LogfmtParserExpr {
	e := LogfmtParserExpr{}
	for _, f := range flags {
		switch f {
		case OpStrict:
			e.Strict = true
		case OpKeepEmpty:
			e.KeepEmpty = true
		}
	}

	return &e
}

func (e *LogfmtParserExpr) Shardable(_ bool) bool { return true }

func (e *LogfmtParserExpr) Walk(f WalkFn) { f(e) }

func (e *LogfmtParserExpr) Accept(v RootVisitor) { v.VisitLogfmtParser(e) }

func (e *LogfmtParserExpr) Stage() (log.Stage, error) {
	return log.NewLogfmtParser(e.Strict, e.KeepEmpty), nil
}

func (e *LogfmtParserExpr) String() string {
	var sb strings.Builder
	sb.WriteString(OpPipe)
	sb.WriteString(" ")
	sb.WriteString(OpParserTypeLogfmt)

	if e.Strict {
		sb.WriteString(" ")
		sb.WriteString(OpStrict)
	}

	if e.KeepEmpty {
		sb.WriteString(" ")
		sb.WriteString(OpKeepEmpty)
	}

	return sb.String()
}

type LineParserExpr struct {
	Op    string
	Param string
}

func newLabelParserExpr(op, param string) *LineParserExpr {
	if op == OpParserTypeRegexp {
		_, err := log.NewRegexpParser(param)
		if err != nil {
			panic(logqlerr.NewParseError(fmt.Sprintf("invalid regexp parser: %s", err.Error()), 0, 0))
		}
	}
	if op == OpParserTypePattern {
		_, err := log.NewPatternParser(param)
		if err != nil {
			panic(logqlerr.NewParseError(fmt.Sprintf("invalid pattern parser: %s", err.Error()), 0, 0))
		}
	}

	return &LineParserExpr{
		Op:    op,
		Param: param,
	}
}

func (e *LineParserExpr) Shardable(_ bool) bool { return true }

func (e *LineParserExpr) Walk(f WalkFn) { f(e) }

func (e *LineParserExpr) Accept(v RootVisitor) { v.VisitLabelParser(e) }

func (e *LineParserExpr) Stage() (log.Stage, error) {
	switch e.Op {
	case OpParserTypeJSON:
		return log.NewJSONParser(false), nil
	case OpParserTypeRegexp:
		return log.NewRegexpParser(e.Param)
	case OpParserTypeUnpack:
		return log.NewUnpackParser(), nil
	case OpParserTypePattern:
		return log.NewPatternParser(e.Param)
	default:
		return nil, fmt.Errorf("unknown parser operator: %s", e.Op)
	}
}

func (e *LineParserExpr) String() string {
	var sb strings.Builder
	sb.WriteString(OpPipe)
	sb.WriteString(" ")
	sb.WriteString(e.Op)
	if e.Param != "" {
		sb.WriteString(" ")
		sb.WriteString(strconv.Quote(e.Param))
	}
	if (e.Op == OpParserTypeRegexp || e.Op == OpParserTypePattern) && e.Param == "" {
		sb.WriteString(" \"\"")
	}
	return sb.String()
}

type LabelFilterExpr struct {
	log.LabelFilterer
}

func newLabelFilterExpr(filterer log.LabelFilterer) *LabelFilterExpr {
	return &LabelFilterExpr{
		LabelFilterer: filterer,
	}
}

func (e *LabelFilterExpr) Shardable(_ bool) bool { return true }

func (e *LabelFilterExpr) Walk(f WalkFn) { f(e) }

func (e *LabelFilterExpr) Accept(v RootVisitor) { v.VisitLabelFilter(e) }

func (e *LabelFilterExpr) Stage() (log.Stage, error) {
	switch f := e.LabelFilterer.(type) {
	case *log.IPLabelFilter:
		return f, f.PatternError()
	case *log.NoopLabelFilter:
		return log.NoopStage, nil
	default:
		return e.LabelFilterer, nil
	}
}

func (e *LabelFilterExpr) String() string {
	return fmt.Sprintf("%s %s", OpPipe, e.LabelFilterer.String())
}

type LineFmtExpr struct {
	Value string
}

func newLineFmtExpr(value string) *LineFmtExpr {
	return &LineFmtExpr{
		Value: value,
	}
}

type DecolorizeExpr struct {
}

func newDecolorizeExpr() *DecolorizeExpr {
	return &DecolorizeExpr{}
}

func (e *DecolorizeExpr) Shardable(_ bool) bool { return true }

func (e *DecolorizeExpr) Stage() (log.Stage, error) {
	return log.NewDecolorizer()
}

func (e *DecolorizeExpr) String() string {
	return fmt.Sprintf("%s %s", OpPipe, OpDecolorize)
}
func (e *DecolorizeExpr) Walk(f WalkFn) { f(e) }

func (e *DecolorizeExpr) Accept(v RootVisitor) { v.VisitDecolorize(e) }

type DropLabelsExpr struct {
	dropLabels []log.NamedLabelMatcher
}

func newDropLabelsExpr(dropLabels []log.NamedLabelMatcher) *DropLabelsExpr {
	return &DropLabelsExpr{dropLabels: dropLabels}
}

func (e *DropLabelsExpr) Shardable(_ bool) bool { return true }

func (e *DropLabelsExpr) Stage() (log.Stage, error) {
	return log.NewDropLabels(e.dropLabels), nil
}

func (e *DropLabelsExpr) HasNamedMatchers() bool {
	for _, dropLabel := range e.dropLabels {
		if dropLabel.Matcher != nil {
			return true
		}
	}
	return false
}

func (e *DropLabelsExpr) Names() []string {
	names := []string{}
	for _, dropLabel := range e.dropLabels {
		if dropLabel.Name != "" {
			names = append(names, dropLabel.Name)
		} else if dropLabel.Matcher != nil {
			names = append(names, dropLabel.Matcher.Name)
		}
	}
	return names
}

// UnconditionalNames returns the names of the labels this drop stage removes
// from every line, that is the labels dropped by plain name (for example
// `| drop level`). Labels dropped by a matcher (for example
// `| drop level=~"error"`) are only removed from the lines they match, so
// their names are not returned.
func (e *DropLabelsExpr) UnconditionalNames() []string {
	names := []string{}
	for _, dropLabel := range e.dropLabels {
		if dropLabel.Matcher == nil && dropLabel.Name != "" {
			names = append(names, dropLabel.Name)
		}
	}
	return names
}

// UnconditionallyDroppedLabelNames walks the given log selector expression and
// returns the names of all labels that drop stages remove from every line of
// the response, i.e. labels dropped by plain name (for example `| drop level`).
// Callers that report information derived from the original log lines, such as
// the detected fields endpoint, use this to leave out fields that the query
// removed from the view. Labels only dropped by a matcher remain visible on the
// lines they don't match, and are therefore not included.
func UnconditionallyDroppedLabelNames(expr LogSelectorExpr) []string {
	names := []string{}
	if expr == nil {
		return names
	}
	expr.Walk(func(e Expr) bool {
		drop, ok := e.(*DropLabelsExpr)
		if !ok {
			return true
		}
		names = append(names, drop.UnconditionalNames()...)
		return true
	})
	return names
}

func (e *DropLabelsExpr) String() string {
	var sb strings.Builder

	fmt.Fprintf(&sb, "%s %s ", OpPipe, OpDrop)

	for i, dropLabel := range e.dropLabels {
		if dropLabel.Matcher != nil {
			sb.WriteString(dropLabel.Matcher.String())
			if i+1 != len(e.dropLabels) {
				sb.WriteString(",")
			}
		}
		if dropLabel.Name != "" {
			sb.WriteString(dropLabel.Name)
			if i+1 != len(e.dropLabels) {
				sb.WriteString(",")
			}
		}
	}
	str := sb.String()
	return str
}
func (e *DropLabelsExpr) Walk(f WalkFn) { f(e) }

func (e *DropLabelsExpr) Accept(v RootVisitor) { v.VisitDropLabels(e) }

type KeepLabelsExpr struct {
	keepLabels []log.NamedLabelMatcher
}

func newKeepLabelsExpr(keepLabels []log.NamedLabelMatcher) *KeepLabelsExpr {
	return &KeepLabelsExpr{keepLabels: keepLabels}
}

func (e *KeepLabelsExpr) Shardable(_ bool) bool { return true }

func (e *KeepLabelsExpr) Stage() (log.Stage, error) {
	return log.NewKeepLabels(e.keepLabels), nil
}

func (e *KeepLabelsExpr) String() string {
	var sb strings.Builder

	fmt.Fprintf(&sb, "%s %s ", OpPipe, OpKeep)

	for i, keepLabel := range e.keepLabels {
		if keepLabel.Matcher != nil {
			sb.WriteString(keepLabel.Matcher.String())
			if i+1 != len(e.keepLabels) {
				sb.WriteString(",")
			}
		}
		if keepLabel.Name != "" {
			sb.WriteString(keepLabel.Name)
			if i+1 != len(e.keepLabels) {
				sb.WriteString(",")
			}
		}
	}
	str := sb.String()
	return str
}

func (e *KeepLabelsExpr) Walk(f WalkFn) { f(e) }

func (e *KeepLabelsExpr) Accept(v RootVisitor) { v.VisitKeepLabel(e) }

func (e *LineFmtExpr) Shardable(_ bool) bool { return true }

func (e *LineFmtExpr) Walk(f WalkFn) { f(e) }

func (e *LineFmtExpr) Accept(v RootVisitor) { v.VisitLineFmt(e) }

func (e *LineFmtExpr) Stage() (log.Stage, error) {
	return log.NewFormatter(e.Value)
}

func (e *LineFmtExpr) String() string {
	return fmt.Sprintf("%s %s %s", OpPipe, OpFmtLine, strconv.Quote(e.Value))
}

type LabelFmtExpr struct {
	Formats []log.LabelFmt
}

func newLabelFmtExpr(fmts []log.LabelFmt) *LabelFmtExpr {
	return &LabelFmtExpr{
		Formats: fmts,
	}
}

func (e *LabelFmtExpr) Shardable(_ bool) bool {
	// While LabelFmt is shardable in certain cases, it is not always,
	// but this is left to the shardmapper to determine
	return true
}

func (e *LabelFmtExpr) Walk(f WalkFn) { f(e) }

func (e *LabelFmtExpr) Accept(v RootVisitor) { v.VisitLabelFmt(e) }

func (e *LabelFmtExpr) Stage() (log.Stage, error) {
	return log.NewLabelsFormatter(e.Formats)
}

func (e *LabelFmtExpr) String() string {
	var sb strings.Builder

	fmt.Fprintf(&sb, "%s %s ", OpPipe, OpFmtLabel)

	for i, f := range e.Formats {
		sb.WriteString(f.Name)
		sb.WriteString("=")
		if f.Rename {
			sb.WriteString(f.Value)
		} else {
			sb.WriteString(strconv.Quote(f.Value))
		}
		if i+1 != len(e.Formats) {
			sb.WriteString(",")
		}
	}
	return sb.String()
}

type JSONExpressionParserExpr struct {
	Expressions []log.LabelExtractionExpr
}

func newJSONExpressionParser(expressions []log.LabelExtractionExpr) *JSONExpressionParserExpr {
	return &JSONExpressionParserExpr{
		Expressions: expressions,
	}
}

func (j *JSONExpressionParserExpr) Shardable(_ bool) bool { return true }

func (j *JSONExpressionParserExpr) Walk(f WalkFn) { f(j) }

func (j *JSONExpressionParserExpr) Accept(v RootVisitor) { v.VisitJSONExpressionParser(j) }

func (j *JSONExpressionParserExpr) Stage() (log.Stage, error) {
	return log.NewJSONExpressionParser(j.Expressions)
}

func (j *JSONExpressionParserExpr) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s %s ", OpPipe, OpParserTypeJSON)
	for i, exp := range j.Expressions {
		sb.WriteString(exp.Identifier)
		sb.WriteString("=")
		sb.WriteString(strconv.Quote(exp.Expression))

		if i+1 != len(j.Expressions) {
			sb.WriteString(",")
		}
	}
	return sb.String()
}

type LogfmtExpressionParserExpr struct {
	Expressions       []log.LabelExtractionExpr
	Strict, KeepEmpty bool
}

func newLogfmtExpressionParser(expressions []log.LabelExtractionExpr, flags []string) *LogfmtExpressionParserExpr {
	e := LogfmtExpressionParserExpr{
		Expressions: expressions,
	}

	for _, flag := range flags {
		switch flag {
		case OpStrict:
			e.Strict = true
		case OpKeepEmpty:
			e.KeepEmpty = true
		}
	}

	return &e
}

func (l *LogfmtExpressionParserExpr) Shardable(_ bool) bool { return true }

func (l *LogfmtExpressionParserExpr) Walk(f WalkFn) { f(l) }

func (l *LogfmtExpressionParserExpr) Accept(v RootVisitor) { v.VisitLogfmtExpressionParser(l) }

func (l *LogfmtExpressionParserExpr) Stage() (log.Stage, error) {
	return log.NewLogfmtExpressionParser(l.Expressions, l.Strict)
}

func (l *LogfmtExpressionParserExpr) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s %s ", OpPipe, OpParserTypeLogfmt)
	if l.Strict {
		sb.WriteString(OpStrict)
		sb.WriteString(" ")
	}

	if l.KeepEmpty {
		sb.WriteString(OpKeepEmpty)
		sb.WriteString(" ")
	}

	for i, exp := range l.Expressions {
		sb.WriteString(exp.Identifier)
		sb.WriteString("=")
		sb.WriteString(strconv.Quote(exp.Expression))

		if i+1 != len(l.Expressions) {
			sb.WriteString(",")
		}
	}
	return sb.String()
}

func mustNewMatcher(t labels.MatchType, n, v string) *labels.Matcher {
	m, err := labels.NewMatcher(t, n, v)
	if err != nil {
		panic(logqlerr.NewParseError(err.Error(), 0, 0))
	}
	return m
}

func mustNewNumericLabelFilter(t log.LabelFilterType, name string, lit *LiteralExpr) log.LabelFilterer {
	v, err := lit.Value()
	if err != nil {
		panic(err)
	}
	f := log.NewNumericLabelFilter(t, name, v)
	mustNotCompareReservedErrorLabel(name, f)
	return f
}

func mustNewDurationLabelFilter(t log.LabelFilterType, name string, d time.Duration) log.LabelFilterer {
	f := log.NewDurationLabelFilter(t, name, d)
	mustNotCompareReservedErrorLabel(name, f)
	return f
}

func mustNewBytesLabelFilter(t log.LabelFilterType, name string, b uint64) log.LabelFilterer {
	f := log.NewBytesLabelFilter(t, name, b)
	mustNotCompareReservedErrorLabel(name, f)
	return f
}

func mustNewIPLabelFilter(pattern, name string, t log.LabelFilterType) log.LabelFilterer {
	f := log.NewIPLabelFilter(pattern, name, t)
	mustNotCompareReservedErrorLabel(name, f)
	return f
}

// mustNotCompareReservedErrorLabel panics if name is __error__ or
// __error_details__.
func mustNotCompareReservedErrorLabel(name string, filter fmt.Stringer) {
	if name != logqlerr.ErrorLabel && name != logqlerr.ErrorDetailsLabel {
		return
	}
	panic(logqlerr.NewParseError(fmt.Sprintf(
		"%s is a string label and cannot be compared with %s; use a string comparison instead, for example %s=\"\" or %s!=\"\"",
		name, filter.String(), name, name,
	), 0, 0))
}

type UnwrapExpr struct {
	Identifier string
	Operation  string

	PostFilters []log.LabelFilterer
}

func (u UnwrapExpr) String() string {
	var sb strings.Builder
	if u.Operation != "" {
		fmt.Fprintf(&sb, " %s %s %s(%s)", OpPipe, OpUnwrap, u.Operation, u.Identifier)
	} else {
		fmt.Fprintf(&sb, " %s %s %s", OpPipe, OpUnwrap, u.Identifier)
	}
	for _, f := range u.PostFilters {
		fmt.Fprintf(&sb, " %s %s", OpPipe, f)
	}
	return sb.String()
}

func (u *UnwrapExpr) addPostFilter(f log.LabelFilterer) *UnwrapExpr {
	u.PostFilters = append(u.PostFilters, f)
	return u
}

func newUnwrapExpr(id string, operation string) *UnwrapExpr {
	return &UnwrapExpr{Identifier: id, Operation: operation}
}

type LogRangeExpr struct {
	Left     LogSelectorExpr
	Interval time.Duration
	Offset   time.Duration
	Unwrap   *UnwrapExpr
}

// impls Stringer
func (r LogRangeExpr) String() string {
	var sb strings.Builder
	sb.WriteString(r.Left.String())
	if r.Unwrap != nil {
		sb.WriteString(r.Unwrap.String())
	}
	fmt.Fprintf(&sb, "[%v]", model.Duration(r.Interval))
	if r.Offset != 0 {
		offsetExpr := OffsetExpr{Offset: r.Offset}
		sb.WriteString(offsetExpr.String())
	}
	return sb.String()
}

func (r *LogRangeExpr) Shardable(topLevel bool) bool { return r.Left.Shardable(topLevel) }

func (r *LogRangeExpr) Walk(f WalkFn) {
	if !f(r) {
		return
	}
	if r.Left != nil {
		r.Left.Walk(f)
	}
}

func (r *LogRangeExpr) Accept(v RootVisitor) {
	v.VisitLogRange(r)
}

// HasUnwrapPostFilterOnErrorLabel reports whether a post filter of the unwrap depends on the error
// of the line.
func (r *LogRangeExpr) HasUnwrapPostFilterOnErrorLabel() bool {
	if r.Unwrap == nil {
		return false
	}

	for _, f := range r.Unwrap.PostFilters {
		// ReadsErrorLabel is true for any filter that depends on the error of the line, whether it
		// asks to keep or to drop the errored lines.
		if f.Hints().ReadsErrorLabel {
			return true
		}
	}
	return false
}

// WithoutUnwrap returns a copy of the log range without the unwrap statement.
func (r *LogRangeExpr) WithoutUnwrap() (*LogRangeExpr, error) {
	left, err := Clone(r.Left)
	if err != nil {
		return nil, err
	}
	return &LogRangeExpr{
		Left:     left,
		Interval: r.Interval,
		Offset:   r.Offset,
	}, nil
}

func newLogRange(left LogSelectorExpr, interval time.Duration, u *UnwrapExpr, o *OffsetExpr) *LogRangeExpr {
	var offset time.Duration
	if o != nil {
		offset = o.Offset
	}
	return &LogRangeExpr{
		Left:     left,
		Interval: interval,
		Unwrap:   u,
		Offset:   offset,
	}
}

type OffsetExpr struct {
	Offset time.Duration
}

func (o *OffsetExpr) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, " %s %s", OpOffset, o.Offset.String())
	return sb.String()
}

func newOffsetExpr(offset time.Duration) *OffsetExpr {
	return &OffsetExpr{
		Offset: offset,
	}
}

const (
	// vector ops
	OpTypeSum      = "sum"
	OpTypeAvg      = "avg"
	OpTypeMax      = "max"
	OpTypeMin      = "min"
	OpTypeCount    = "count"
	OpTypeStddev   = "stddev"
	OpTypeStdvar   = "stdvar"
	OpTypeBottomK  = "bottomk"
	OpTypeTopK     = "topk"
	OpTypeSort     = "sort"
	OpTypeSortDesc = "sort_desc"

	// range vector ops
	OpRangeTypeCount       = "count_over_time"
	OpRangeTypeRate        = "rate"
	OpRangeTypeRateCounter = "rate_counter"
	OpRangeTypeBytes       = "bytes_over_time"
	OpRangeTypeBytesRate   = "bytes_rate"
	OpRangeTypeAvg         = "avg_over_time"
	OpRangeTypeSum         = "sum_over_time"
	OpRangeTypeMin         = "min_over_time"
	OpRangeTypeMax         = "max_over_time"
	OpRangeTypeStdvar      = "stdvar_over_time"
	OpRangeTypeStddev      = "stddev_over_time"
	OpRangeTypeQuantile    = "quantile_over_time"
	OpRangeTypeFirst       = "first_over_time"
	OpRangeTypeLast        = "last_over_time"
	OpRangeTypeAbsent      = "absent_over_time"
	OpRangeTypeHistogram   = "histogram_over_time"

	// vector
	OpTypeVector = "vector"

	// binops - logical/set
	OpTypeOr     = "or"
	OpTypeAnd    = "and"
	OpTypeUnless = "unless"

	// binops - arithmetic
	OpTypeAdd = "+"
	OpTypeSub = "-"
	OpTypeMul = "*"
	OpTypeDiv = "/"
	OpTypeMod = "%"
	OpTypePow = "^"

	// binops - comparison
	OpTypeCmpEQ = "=="
	OpTypeNEQ   = "!="
	OpTypeGT    = ">"
	OpTypeGTE   = ">="
	OpTypeLT    = "<"
	OpTypeLTE   = "<="

	// parsers
	OpParserTypeJSON    = "json"
	OpParserTypeLogfmt  = "logfmt"
	OpParserTypeRegexp  = "regexp"
	OpParserTypeUnpack  = "unpack"
	OpParserTypePattern = "pattern"

	OpFmtLine    = "line_format"
	OpFmtLabel   = "label_format"
	OpDecolorize = "decolorize"

	OpPipe   = "|"
	OpUnwrap = "unwrap"
	OpOffset = "offset"

	OpOn       = "on"
	OpIgnoring = "ignoring"

	OpGroupLeft  = "group_left"
	OpGroupRight = "group_right"

	// conversion Op
	OpConvBytes           = "bytes"
	OpConvDuration        = "duration"
	OpConvDurationSeconds = "duration_seconds"

	OpLabelReplace = "label_replace"

	// function filters
	OpFilterIP = "ip"

	// drop labels
	OpDrop = "drop"

	// keep labels
	OpKeep = "keep"

	// parser flags
	OpStrict    = "--strict"
	OpKeepEmpty = "--keep-empty"

	// internal expressions not represented in LogQL. These are used to
	// evaluate expressions differently resulting in intermediate formats
	// that are not consumable by LogQL clients but are used for sharding.
	OpRangeTypeQuantileSketch     = "__quantile_sketch_over_time__"
	OpRangeTypeFirstWithTimestamp = "__first_over_time_ts__"
	OpRangeTypeLastWithTimestamp  = "__last_over_time_ts__"

	OpTypeCountMinSketch      = "__count_min_sketch__"
	OpTypeCountDistinctSketch = "__count_distinct_sketch__"

	// probabilistic aggregations
	OpTypeApproxTopK          = "approx_topk"
	OpTypeApproxCountDistinct = "approx_count_distinct"
)

func IsComparisonOperator(op string) bool {
	switch op {
	case OpTypeCmpEQ, OpTypeNEQ, OpTypeGT, OpTypeGTE, OpTypeLT, OpTypeLTE:
		return true
	default:
		return false
	}
}

// IsLogicalBinOp tests whether an operation is a logical/set binary operation
func IsLogicalBinOp(op string) bool {
	switch op {
	case OpTypeOr, OpTypeAnd, OpTypeUnless:
		return true
	default:
		return false
	}
}

// RangeAggregationExpr not all range vector aggregation expressions support grouping by/without label(s),
// therefore the Grouping struct can be nil.
type RangeAggregationExpr struct {
	Left      *LogRangeExpr
	Operation string

	Params *float64
	// Buckets selects custom buckets for histogram_over_time. It is nil for every
	// other operation, and for the default exponential buckets.
	Buckets  *BucketSpec
	Grouping *Grouping
	err      error
}

// newBucketedRangeAggregationExpr builds a range aggregation that takes a
// bucket spec as its first argument, which only histogram_over_time does.
func newBucketedRangeAggregationExpr(left *LogRangeExpr, operation string, gr *Grouping, buckets *BucketSpec) SampleExpr {
	e := &RangeAggregationExpr{
		Left:      left,
		Operation: operation,
		Grouping:  gr,
		Buckets:   buckets,
	}
	if err := e.Validate(); err != nil {
		return &RangeAggregationExpr{err: logqlerr.NewParseError(err.Error(), 0, 0)}
	}
	return e
}

func newRangeAggregationExpr(left *LogRangeExpr, operation string, gr *Grouping, stringParams *string) SampleExpr {
	var params *float64
	if stringParams != nil {
		if operation != OpRangeTypeQuantile && operation != OpRangeTypeQuantileSketch {
			return &RangeAggregationExpr{err: logqlerr.NewParseError(fmt.Sprintf("parameter %s not supported for operation %s", *stringParams, operation), 0, 0)}
		}
		var err error
		params = new(float64)
		*params, err = strconv.ParseFloat(*stringParams, 64)
		if err != nil {
			return &RangeAggregationExpr{err: logqlerr.NewParseError(fmt.Sprintf("invalid parameter for operation %s: %s", operation, err), 0, 0)}
		}

	} else {
		if operation == OpRangeTypeQuantile {
			return &RangeAggregationExpr{err: logqlerr.NewParseError(fmt.Sprintf("parameter required for operation %s", operation), 0, 0)}
		}
	}
	e := &RangeAggregationExpr{
		Left:      left,
		Operation: operation,
		Grouping:  gr,
		Params:    params,
	}
	if err := e.Validate(); err != nil {
		return &RangeAggregationExpr{err: logqlerr.NewParseError(err.Error(), 0, 0)}
	}
	return e
}

func (e *RangeAggregationExpr) Selector() (LogSelectorExpr, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.Left.Left, nil
}

func (e *RangeAggregationExpr) MatcherGroups() ([]MatcherRange, error) {
	if e.err != nil {
		return nil, e.err
	}
	xs := e.Left.Left.Matchers()
	if len(xs) > 0 {
		return []MatcherRange{
			{
				Matchers: xs,
				Interval: e.Left.Interval,
				Offset:   e.Left.Offset,
			},
		}, nil
	}
	return nil, nil
}

func (e RangeAggregationExpr) Validate() error {
	if e.Grouping != nil {
		switch e.Operation {
		case OpRangeTypeAvg, OpRangeTypeStddev, OpRangeTypeStdvar, OpRangeTypeQuantile,
			OpRangeTypeQuantileSketch, OpRangeTypeMax, OpRangeTypeMin, OpRangeTypeFirst,
			OpRangeTypeLast, OpRangeTypeFirstWithTimestamp, OpRangeTypeLastWithTimestamp,
			OpRangeTypeHistogram:
		default:
			return fmt.Errorf("grouping not allowed for %s aggregation", e.Operation)
		}
	}
	if e.Operation == OpRangeTypeHistogram && e.Params != nil {
		return fmt.Errorf("parameter not allowed for %s aggregation", e.Operation)
	}
	if e.Buckets != nil {
		if e.Operation != OpRangeTypeHistogram {
			return fmt.Errorf("buckets not allowed for %s aggregation", e.Operation)
		}
		if err := e.Buckets.Validate(); err != nil {
			return err
		}
	}
	if e.Left.Unwrap != nil {
		switch e.Operation {
		case OpRangeTypeAvg, OpRangeTypeSum, OpRangeTypeMax, OpRangeTypeMin, OpRangeTypeStddev,
			OpRangeTypeStdvar, OpRangeTypeQuantile, OpRangeTypeRate, OpRangeTypeRateCounter,
			OpRangeTypeAbsent, OpRangeTypeFirst, OpRangeTypeLast, OpRangeTypeQuantileSketch,
			OpRangeTypeFirstWithTimestamp, OpRangeTypeLastWithTimestamp, OpRangeTypeHistogram:
			return nil
		default:
			return fmt.Errorf("invalid aggregation %s with unwrap", e.Operation)
		}
	}
	switch e.Operation {
	case OpRangeTypeBytes, OpRangeTypeBytesRate, OpRangeTypeCount, OpRangeTypeRate, OpRangeTypeAbsent:
		return nil
	default:
		return fmt.Errorf("invalid aggregation %s without unwrap", e.Operation)
	}
}

// impls Stringer
func (e *RangeAggregationExpr) String() string {
	var sb strings.Builder
	sb.WriteString(e.Operation)
	sb.WriteString("(")
	if e.Params != nil {
		sb.WriteString(strconv.FormatFloat(*e.Params, 'f', -1, 64))
		sb.WriteString(",")
	}
	if e.Buckets != nil {
		sb.WriteString(e.Buckets.String())
		sb.WriteString(",")
	}
	sb.WriteString(e.Left.String())
	sb.WriteString(")")
	if e.Grouping != nil {
		sb.WriteString(e.Grouping.String())
	}
	return sb.String()
}

// impl SampleExpr
func (e *RangeAggregationExpr) Shardable(topLevel bool) bool {
	// Here we are blocking sharding of quantile operations if they are not
	// the top level aggregation in a query, such as max(quantile_over_time(...)).
	// The sharding here will be blocked even if the feature flag in the shardmapper
	// to enable sharding of quantile queries is enabled.
	if e.Operation == OpRangeTypeQuantile && !topLevel {
		return false
	}
	return shardableOps[e.Operation] && e.Left.Shardable(topLevel)
}

func (e *RangeAggregationExpr) Walk(f WalkFn) {
	if !f(e) {
		return
	}
	if e.Left != nil {
		e.Left.Walk(f)
	}
}

func (e *RangeAggregationExpr) Accept(v RootVisitor) { v.VisitRangeAggregation(e) }

// LabelAggregationExpr approximates aggregations over distinct values of a
// label or extracted field (for example approx_count_distinct).
type LabelAggregationExpr struct {
	Left      *LogRangeExpr
	Grouping  *Grouping
	Operation string
	Label     string
	err       error
}

func mustNewLabelAggregationExpr(operation, label string, gr *Grouping, left *LogRangeExpr) SampleExpr {
	e := &LabelAggregationExpr{
		Left:      left,
		Grouping:  gr,
		Operation: operation,
		Label:     label,
	}
	if err := e.Validate(); err != nil {
		return &LabelAggregationExpr{err: logqlerr.NewParseError(err.Error(), 0, 0)}
	}
	return e
}

func (e *LabelAggregationExpr) Validate() error {
	if e.err != nil {
		return e.err
	}
	switch e.Operation {
	case OpTypeApproxCountDistinct:
	default:
		return fmt.Errorf("unsupported label aggregation operation: %s()", e.Operation)
	}
	if e.Label == "" {
		return fmt.Errorf("%s() requires a non-empty field name", e.Operation)
	}
	if e.Left == nil {
		return fmt.Errorf("%s() requires a log query with a duration, for example {job=\"app\"}[1d]", e.Operation)
	}
	if e.Left.Interval <= 0 {
		return fmt.Errorf("%s() requires a positive duration, for example [1d]", e.Operation)
	}
	if e.Left.Unwrap != nil {
		return fmt.Errorf("unwrap is not supported for %s()", e.Operation)
	}
	if e.Grouping != nil && e.Grouping.Without {
		return fmt.Errorf("without is not supported for %s()", e.Operation)
	}
	if e.Grouping != nil {
		for _, g := range e.Grouping.Groups {
			if g == e.Label {
				return fmt.Errorf("%s() cannot group by the counted field %q", e.Operation, e.Label)
			}
		}
	}
	return nil
}

func (e *LabelAggregationExpr) Selector() (LogSelectorExpr, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.Left.Left, nil
}

func (e *LabelAggregationExpr) MatcherGroups() ([]MatcherRange, error) {
	if e.err != nil {
		return nil, e.err
	}
	xs := e.Left.Left.Matchers()
	if len(xs) > 0 {
		return []MatcherRange{
			{
				Matchers: xs,
				Interval: e.Left.Interval,
				Offset:   e.Left.Offset,
			},
		}, nil
	}
	return nil, nil
}

func (e *LabelAggregationExpr) String() string {
	var sb strings.Builder
	sb.WriteString(e.Operation)
	sb.WriteString("(")
	sb.WriteString(e.Label)
	sb.WriteString(",")
	sb.WriteString(e.Left.String())
	sb.WriteString(")")
	if e.Grouping != nil {
		sb.WriteString(e.Grouping.String())
	}
	return sb.String()
}

func (e *LabelAggregationExpr) Shardable(topLevel bool) bool {
	return shardableOps[e.Operation] && e.Left.Shardable(topLevel)
}

func (e *LabelAggregationExpr) Walk(f WalkFn) {
	if !f(e) {
		return
	}
	if e.Left != nil {
		e.Left.Walk(f)
	}
}

func (e *LabelAggregationExpr) Accept(v RootVisitor) { v.VisitLabelAggregation(e) }

// CountDistinctSketchExpr is an internal shard-child expression that returns
// mergeable HyperLogLog sketches. Shards must return sketches, not derived estimates
type CountDistinctSketchExpr struct {
	Left     *LogRangeExpr
	Grouping *Grouping
	Label    string
	err      error
}

// NewCountDistinctSketchExpr builds an internal sketch-producing expression.
func NewCountDistinctSketchExpr(label string, left *LogRangeExpr, gr *Grouping) *CountDistinctSketchExpr {
	return &CountDistinctSketchExpr{
		Left:     left,
		Grouping: gr,
		Label:    label,
	}
}

// NewCountDistinctSketchFromLabelAggregation converts a public label
// aggregation into its sketch-producing form for sharded evaluation.
func NewCountDistinctSketchFromLabelAggregation(e *LabelAggregationExpr) *CountDistinctSketchExpr {
	return NewCountDistinctSketchExpr(e.Label, e.Left, e.Grouping)
}

// Validate reports whether the internal sketch expression is well-formed.
func (e *CountDistinctSketchExpr) Validate() error {
	if e.err != nil {
		return e.err
	}
	if e.Label == "" {
		return fmt.Errorf("%s() requires a non-empty field name", OpTypeCountDistinctSketch)
	}
	if e.Left == nil {
		return fmt.Errorf("%s() requires a log query with a duration, for example {job=\"app\"}[1d]", OpTypeCountDistinctSketch)
	}
	if e.Left.Interval <= 0 {
		return fmt.Errorf("%s() requires a positive duration, for example [1d]", OpTypeCountDistinctSketch)
	}
	if e.Left.Unwrap != nil {
		return fmt.Errorf("unwrap is not supported for %s()", OpTypeCountDistinctSketch)
	}
	if e.Grouping != nil && e.Grouping.Without {
		return fmt.Errorf("without is not supported for %s()", OpTypeCountDistinctSketch)
	}
	if e.Grouping != nil {
		for _, g := range e.Grouping.Groups {
			if g == e.Label {
				return fmt.Errorf("%s() cannot group by the counted field %q", OpTypeCountDistinctSketch, e.Label)
			}
		}
	}
	return nil
}

func (e *CountDistinctSketchExpr) Selector() (LogSelectorExpr, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.Left.Left, nil
}

func (e *CountDistinctSketchExpr) MatcherGroups() ([]MatcherRange, error) {
	if e.err != nil {
		return nil, e.err
	}
	xs := e.Left.Left.Matchers()
	if len(xs) > 0 {
		return []MatcherRange{
			{
				Matchers: xs,
				Interval: e.Left.Interval,
				Offset:   e.Left.Offset,
			},
		}, nil
	}
	return nil, nil
}

func (e *CountDistinctSketchExpr) String() string {
	var sb strings.Builder
	sb.WriteString(OpTypeCountDistinctSketch)
	sb.WriteString("(")
	sb.WriteString(e.Label)
	sb.WriteString(",")
	sb.WriteString(e.Left.String())
	sb.WriteString(")")
	if e.Grouping != nil {
		sb.WriteString(e.Grouping.String())
	}
	return sb.String()
}

func (e *CountDistinctSketchExpr) Shardable(_ bool) bool {
	return false
}

func (e *CountDistinctSketchExpr) Walk(f WalkFn) {
	if !f(e) {
		return
	}
	if e.Left != nil {
		e.Left.Walk(f)
	}
}

func (e *CountDistinctSketchExpr) Accept(v RootVisitor) { v.VisitCountDistinctSketch(e) }

// Grouping struct represents the grouping by/without label(s) for vector aggregators and range vector aggregators.
// The representation is as follows:
//   - No Grouping (labels dismissed): <operation> (<expr>) => Grouping{Without: false, Groups: nil}
//   - Grouping by empty label set: <operation> by () (<expr>) => Grouping{Without: false, Groups: []}
//   - Grouping by label set: <operation> by (<labels...>) (<expr>) => Grouping{Without: false, Groups: [<labels...>]}
//   - Grouping without empty label set: <operation> without () (<expr>) => Grouping{Without: true, Groups: []}
//   - Grouping without label set: <operation> without (<labels...>) (<expr>) => Grouping{Without: true, Groups: [<labels...>]}
type Grouping struct {
	// Groups is in the order the query text wrote it, not sorted.
	//
	// A Grouping may be shared by more than one node and access concurrently,
	// so it's not safe to change or sort Groups in place. A consumer that needs
	// sorted order must sort its own copy.
	Groups  []string
	Without bool
}

// impls Stringer
func (g Grouping) String() string {
	var sb strings.Builder

	if g.Without {
		sb.WriteString(" without ")
	} else {
		sb.WriteString(" by ")
	}

	sb.WriteString("(")
	sb.WriteString(strings.Join(g.Groups, ","))
	sb.WriteString(")")

	return sb.String()
}

// whether grouping doesn't change the result
func (g Grouping) Noop() bool {
	return len(g.Groups) == 0 && g.Without
}

// whether grouping reduces the result to a single value
// with no labels
func (g Grouping) Singleton() bool {
	return len(g.Groups) == 0 && !g.Without
}

// VectorAggregationExpr all vector aggregation expressions support grouping by/without label(s),
// therefore the Grouping struct can never be nil.
type VectorAggregationExpr struct {
	Left SampleExpr `json:"sample_expr"`

	Grouping  *Grouping `json:"grouping,omitempty"`
	Params    int       `json:"params"`
	Operation string    `json:"operation"`
	err       error
}

func mustNewVectorAggregationExpr(left SampleExpr, operation string, gr *Grouping, params *string) SampleExpr {
	var p int
	var err error
	switch operation {
	case OpTypeBottomK, OpTypeTopK, OpTypeApproxTopK:
		if params == nil {
			return &VectorAggregationExpr{err: logqlerr.NewParseError(fmt.Sprintf("parameter required for operation %s", operation), 0, 0)}
		}
		p, err = strconv.Atoi(*params)
		if err != nil {
			return &VectorAggregationExpr{err: logqlerr.NewParseError(fmt.Sprintf("invalid parameter %s(%s,", operation, *params), 0, 0)}
		}
		if p <= 0 {
			return &VectorAggregationExpr{err: logqlerr.NewParseError(fmt.Sprintf("invalid parameter (must be greater than 0) %s(%s", operation, *params), 0, 0)}
		}
		if operation == OpTypeApproxTopK && gr != nil {
			return &VectorAggregationExpr{err: logqlerr.NewParseError(fmt.Sprintf("grouping not allowed for %s aggregation", operation), 0, 0)}
		}

	default:
		if params != nil {
			return &VectorAggregationExpr{err: logqlerr.NewParseError(fmt.Sprintf("unsupported parameter for operation %s(%s,", operation, *params), 0, 0)}
		}
	}
	if gr == nil {
		gr = &Grouping{}
	}
	return &VectorAggregationExpr{
		Left:      left,
		Operation: operation,
		Grouping:  gr,
		Params:    p,
	}
}

func (e *VectorAggregationExpr) MatcherGroups() ([]MatcherRange, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.Left.MatcherGroups()
}

func (e *VectorAggregationExpr) Selector() (LogSelectorExpr, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.Left.Selector()
}

func (e *VectorAggregationExpr) Extractor() (SampleExtractor, error) {
	if e.err != nil {
		return nil, e.err
	}

	// Inject the outer grouping into the range aggregation's extractor, so the source drops
	// the labels the outer aggregation would drop anyway.
	if e.CanInjectVectorGrouping() {
		return e.Left.(*RangeAggregationExpr).extractor(e.Grouping)
	}

	return e.Left.Extractor()
}

// CanInjectVectorGrouping tells whether e can inject its grouping into the extractor
// of its range aggregation. It returns false when e must not push its grouping down,
// so the range aggregation keeps every label of its series.
//
// Injection merges, at extraction time, the series that the outer aggregation would merge later.
// That keeps the result unchanged only when:
//   - the left side is a range aggregation without its own grouping.
//   - the operation pair is one that [allowedAggPairs] allows, so that aggregating the
//     merged series gives the same value as aggregating each series and then the results.
func (e *VectorAggregationExpr) CanInjectVectorGrouping() bool {
	// Nothing to inject
	if e.err != nil || e.Grouping == nil {
		return false
	}

	// Do not override grouping if range aggregation already has one.
	r, ok := e.Left.(*RangeAggregationExpr)
	if !ok || r.Grouping != nil || !allowedAggPairs(e.Operation, r.Operation) {
		return false
	}

	switch e.Operation {
	case OpTypeMin, OpTypeMax:
		// Without pushdown, the extractor drops the unwrapped label from every series, so an
		// outer `by` that names it finds no value and merges everything, e.g.
		// `max by (v) (max_over_time(... | unwrap v [5m]))` returns a single `{}` series.
		// Pushing that `by` down would keep `v` and return one series per value instead.
		// Skip pushdown when the grouping names the unwrapped label, so min and max return the
		// same result as before.
		//
		// TODO: decide whether a `by` naming the unwrapped label should keep it. Keeping it
		// seems the more natural reading of the query, and is what sum already does because it
		// pushes this grouping down. Changing it would alter results for queries that do not
		// push down today.
		if r.Left != nil && r.Left.Unwrap != nil && slices.Contains(e.Grouping.Groups, r.Left.Unwrap.Identifier) {
			return false
		}
	}

	return true
}

// allowedAggPairs tells if a vector operation can inject grouping into the nested range
// vector, judging by the two operations alone.
//
// The allowed pairs are those where running the range aggregation over the series merged by the
// grouping at extraction gives the same value as running it per series and then aggregating the
// results by the grouping:
//   - sum over count_over_time, rate, bytes_over_time, bytes_rate and sum_over_time: counting or
//     summing the merged samples equals summing the per-series counts or sums.
//   - min over min_over_time and max over max_over_time: the minimum (maximum) of a set of values
//     equals the minimum (maximum) of the minimums (maximums) of its parts.
func allowedAggPairs(vecOp, rangeOp string) bool {
	switch vecOp {
	case OpTypeSum:
		switch rangeOp {
		case OpRangeTypeBytes, OpRangeTypeBytesRate, OpRangeTypeSum, OpRangeTypeRate, OpRangeTypeCount:
			return true
		default:
			return false
		}
	case OpTypeMin:
		return rangeOp == OpRangeTypeMin
	case OpTypeMax:
		return rangeOp == OpRangeTypeMax
	default:
		return false
	}
}

func (e *VectorAggregationExpr) String() string {
	var params []string
	switch e.Operation {
	// bottomK and topk can have first parameter as 0
	case OpTypeBottomK, OpTypeTopK, OpTypeApproxTopK:
		params = []string{fmt.Sprintf("%d", e.Params), e.Left.String()}
	default:
		if e.Params != 0 {
			params = []string{fmt.Sprintf("%d", e.Params), e.Left.String()}
		} else {
			params = []string{e.Left.String()}
		}
	}
	return formatVectorOperation(e.Operation, e.Grouping, params...)
}

// impl SampleExpr
func (e *VectorAggregationExpr) Shardable(topLevel bool) bool {
	if !shardableOps[e.Operation] || !e.Left.Shardable(topLevel) {
		return false
	}

	switch e.Operation {

	case OpTypeCount, OpTypeAvg:
		// count is shardable if labels are not mutated
		// otherwise distinct values can be present in multiple shards and
		// counted twice.
		// avg is similar since it's remapped to sum/count.
		// TODO(owen-d): this is hard to figure out; we should refactor to
		// make these relationships clearer, safer, and more extensible.
		shardable := !ReducesLabels(e.Left)

		return shardable

	case OpTypeMax, OpTypeMin:
		// max(<range_aggr>) can be sharded by pushing down the max|min aggregation,
		// but max(<vector_aggr>) cannot. It needs to perform the
		// aggregation on the total result set, and then pick the max|min.
		// For instance, `max(max_over_time)` or `max(rate)` can turn into
		// `max( max(rate(shard1)) ++ max(rate(shard2)) ... etc)`,
		// but you can’t do
		// `max( max(sum(rate(shard1))) ++ max(sum(rate(shard2))) ... etc)`
		// because it’s only taking the maximum from each shard,
		// but we actually need to sum all the shards then put the max on top
		if _, ok := e.Left.(*RangeAggregationExpr); ok && e.Left.Shardable(false) {
			return true
		}
		return false

	case OpTypeSum:
		// sum can shard & merge vector & range aggregations, but only if
		// the resulting computation is commutative and associative.
		// This does not apply to min & max, because while `min(min(min))`
		// satisfies the above, sum( sum(min(shard1) ++ sum(min(shard2)) )
		// does not
		if child, ok := e.Left.(*VectorAggregationExpr); ok {
			switch child.Operation {
			case OpTypeMin, OpTypeMax:
				return false
			}
		}
		return true

	}

	return true
}

func (e *VectorAggregationExpr) Walk(f WalkFn) {
	if !f(e) {
		return
	}
	if e.Left != nil {
		e.Left.Walk(f)
	}
}

func (e *VectorAggregationExpr) Accept(v RootVisitor) { v.VisitVectorAggregation(e) }

// VectorMatchCardinality describes the cardinality relationship
// of two Vectors in a binary operation.
type VectorMatchCardinality int

const (
	CardOneToOne VectorMatchCardinality = iota
	CardManyToOne
	CardOneToMany
)

func (vmc VectorMatchCardinality) String() string {
	switch vmc {
	case CardOneToOne:
		return "one-to-one"
	case CardManyToOne:
		return "many-to-one"
	case CardOneToMany:
		return "one-to-many"
	}
	panic("promql.VectorMatchCardinality.String: unknown match cardinality")
}

// VectorMatching describes how elements from two Vectors in a binary
// operation are supposed to be matched.
type VectorMatching struct {
	// The cardinality of the two Vectors.
	Card VectorMatchCardinality
	// MatchingLabels contains the labels which define equality of a pair of
	// elements from the Vectors.
	MatchingLabels []string
	// On includes the given label names from matching,
	// rather than excluding them.
	On bool
	// Include contains additional labels that should be included in
	// the result from the side with the lower cardinality.
	Include []string
}

type BinOpOptions struct {
	ReturnBool     bool
	VectorMatching *VectorMatching
}

type BinOpExpr struct {
	SampleExpr
	RHS  SampleExpr
	Op   string
	Opts *BinOpOptions
	err  error
}

func (e *BinOpExpr) MatcherGroups() ([]MatcherRange, error) {
	if e.err != nil {
		return nil, e.err
	}
	groups, err := e.SampleExpr.MatcherGroups()
	if err != nil {
		return nil, err
	}
	RHSGroups, err := e.RHS.MatcherGroups()
	if err != nil {
		return nil, err
	}
	return append(groups, RHSGroups...), nil
}

func (e *BinOpExpr) String() string {
	op := e.Op
	if e.Opts != nil {
		if e.Opts.ReturnBool {
			op = fmt.Sprintf("%s bool", op)
		}
		if e.Opts.VectorMatching != nil {
			group := ""
			switch e.Opts.VectorMatching.Card {
			case CardManyToOne:
				group = OpGroupLeft
			case CardOneToMany:
				group = OpGroupRight
			}
			if e.Opts.VectorMatching.Include != nil {
				group = fmt.Sprintf("%s (%s)", group, strings.Join(e.Opts.VectorMatching.Include, ","))
			}

			// group_left and group_right are only valid after on or ignoring, so they keep an empty ignoring ().
			if e.Opts.VectorMatching.On || e.Opts.VectorMatching.MatchingLabels != nil || e.Opts.VectorMatching.Card != CardOneToOne {
				on := OpOn
				if !e.Opts.VectorMatching.On {
					on = OpIgnoring
				}
				op = fmt.Sprintf("%s %s (%s) %s", op, on, strings.Join(e.Opts.VectorMatching.MatchingLabels, ","), group)
			}
		}
	}
	return fmt.Sprintf("(%s %s %s)", e.SampleExpr.String(), op, e.RHS.String())
}

// impl SampleExpr
func (e *BinOpExpr) Shardable(topLevel bool) bool {
	if e.Opts != nil && e.Opts.VectorMatching != nil {
		matching := e.Opts.VectorMatching
		// prohibit sharding when we're changing the label groupings,
		// such as when using `on` grouping or when using
		// `ignoring` with a non-zero set of labels to ignore.
		// `ignoring ()` is effectively the zero value
		// that doesn't mutate labels and is shardable.
		if matching.On || len(matching.MatchingLabels) > 0 {
			return false
		}
	}
	return shardableOps[e.Op] && e.SampleExpr.Shardable(topLevel) && e.RHS.Shardable(topLevel)
}

func (e *BinOpExpr) Walk(f WalkFn) {
	if !f(e) {
		return
	}
	if e.SampleExpr != nil {
		e.SampleExpr.Walk(f)
	}
	if e.RHS != nil {
		e.RHS.Walk(f)
	}
}

func (e *BinOpExpr) Accept(v RootVisitor) { v.VisitBinOp(e) }

func mustNewBinOpExpr(op string, opts *BinOpOptions, lhs, rhs Expr) SampleExpr {
	left, ok := lhs.(SampleExpr)
	if !ok {
		return &BinOpExpr{err: logqlerr.NewParseError(fmt.Sprintf(
			"unexpected type for left leg of binary operation (%s): %T",
			op,
			lhs,
		), 0, 0)}
	}

	right, ok := rhs.(SampleExpr)
	if !ok {
		return &BinOpExpr{err: logqlerr.NewParseError(fmt.Sprintf(
			"unexpected type for right leg of binary operation (%s): %T",
			op,
			rhs,
		), 0, 0)}
	}

	leftLit, lOk := left.(*LiteralExpr)
	rightLit, rOk := right.(*LiteralExpr)
	var leftVal float64
	var rightVal float64
	if lOk {
		leftV, err := leftLit.Value()
		if err != nil {
			return &BinOpExpr{err: err}
		}
		leftVal = leftV
	}
	if rOk {
		rightV, err := rightLit.Value()
		if err != nil {
			return &BinOpExpr{err: err}
		}
		rightVal = rightV
	}
	if IsLogicalBinOp(op) {

		if lOk {
			return &BinOpExpr{err: logqlerr.NewParseError(fmt.Sprintf(
				"unexpected literal for left leg of logical/set binary operation (%s): %f",
				op,
				leftVal,
			), 0, 0)}
		}

		if rOk {
			return &BinOpExpr{err: logqlerr.NewParseError(fmt.Sprintf(
				"unexpected literal for right leg of logical/set binary operation (%s): %f",
				op,
				rightVal,
			), 0, 0)}
		}
	}

	// map expr like (1+1) -> 2
	if lOk && rOk {
		return reduceBinOp(op, leftVal, rightVal)
	}

	return &BinOpExpr{
		SampleExpr: left,
		RHS:        right,
		Op:         op,
		Opts:       opts,
		err:        nil,
	}
}

// Reduces a binary operation expression. A binop is reducible if both of its legs are literal expressions.
// This is because literals need match all labels, which is currently difficult to encode into StepEvaluators.
// Therefore, we ensure a binop can be reduced/simplified, maintaining the invariant that it does not have two literal legs.
func reduceBinOp(op string, left, right float64) *LiteralExpr {
	merged, err := MergeBinOp(
		op,
		&promql.Sample{F: left},
		&promql.Sample{F: right},
		false,
		false,
		false,
	)
	if err != nil {
		return &LiteralExpr{err: err}
	}
	return &LiteralExpr{Val: merged.F}
}

// MergeBinOp performs `op` on `left` and `right` arguments and return the `promql.Sample` value.
// In case of vector and scalar arguments, MergeBinOp assumes `left` is always vector.
// pass `swap=true` otherwise.
// This matters because, either it's (vector op scalar) or (scalar op vector), the return sample value should
// always be sample value of vector argument.
// https://github.com/grafana/loki/issues/10741
func MergeBinOp(op string, left, right *promql.Sample, swap, filter, isVectorComparison bool) (*promql.Sample, error) {
	var merger func(left, right *promql.Sample) *promql.Sample

	switch op {
	case OpTypeAdd:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}
			res := *left
			res.F += right.F
			return &res
		}

	case OpTypeSub:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}
			res := *left
			res.F -= right.F
			return &res
		}

	case OpTypeMul:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}
			res := *left
			res.F *= right.F
			return &res
		}

	case OpTypeDiv:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}
			res := *left
			// guard against divide by zero
			if right.F == 0 {
				res.F = math.NaN()
			} else {
				res.F /= right.F
			}
			return &res
		}

	case OpTypeMod:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}
			res := *left
			// guard against divide by zero
			if right.F == 0 {
				res.F = math.NaN()
			} else {
				res.F = math.Mod(res.F, right.F)
			}
			return &res
		}

	case OpTypePow:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}

			res := *left
			res.F = math.Pow(left.F, right.F)
			return &res
		}

	case OpTypeCmpEQ:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}

			res := *left

			val := 0.
			if left.F == right.F {
				val = 1.
			} else if filter {
				return nil
			}
			res.F = val
			return &res
		}

	case OpTypeNEQ:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}

			res := *left
			val := 0.
			if left.F != right.F {
				val = 1.
			} else if filter {
				return nil
			}
			res.F = val
			return &res
		}

	case OpTypeGT:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}

			res := *left
			val := 0.
			if left.F > right.F {
				val = 1.
			} else if filter {
				return nil
			}
			res.F = val
			return &res
		}

	case OpTypeGTE:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}

			res := *left
			val := 0.
			if left.F >= right.F {
				val = 1.
			} else if filter {
				return nil
			}
			res.F = val
			return &res
		}

	case OpTypeLT:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}

			res := *left
			val := 0.
			if left.F < right.F {
				val = 1.
			} else if filter {
				return nil
			}
			res.F = val
			return &res
		}

	case OpTypeLTE:
		merger = func(left, right *promql.Sample) *promql.Sample {
			if left == nil || right == nil {
				return nil
			}

			res := *left
			val := 0.
			if left.F <= right.F {
				val = 1.
			} else if filter {
				return nil
			}
			res.F = val
			return &res
		}

	default:
		return nil, errors.Errorf("should never happen: unexpected operation: (%s)", op)
	}

	res := merger(left, right)
	if !isVectorComparison {
		return res, nil
	}

	if filter {
		// if a filter is enabled vector-wise comparison has returned non-nil,
		// ensure we return the vector hand side's sample value, instead of the
		// comparison operator's result (1: the truthy answer. a.k.a bool)

		retSample := left
		if swap {
			retSample = right
		}

		if res != nil {
			return retSample, nil
		}
	}
	return res, nil
}

type LiteralExpr struct {
	Val float64 `json:"val"`
	err error
}

func mustNewLiteralExpr(s string, invert bool) *LiteralExpr {
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		err = logqlerr.NewParseError(fmt.Sprintf("unable to parse literal as a float: %s", err.Error()), 0, 0)
	}

	if invert {
		n = -n
	}

	return &LiteralExpr{
		Val: n,
		err: err,
	}
}

func (e *LiteralExpr) String() string {
	return fmt.Sprint(e.Val)
}

// literlExpr impls SampleExpr & LogSelectorExpr mainly to reduce the need for more complicated typings
// to facilitate sum types. We'll be type switching when evaluating them anyways
// and they will only be present in binary operation legs.
func (e *LiteralExpr) Selector() (LogSelectorExpr, error)     { return e, e.err }
func (e *LiteralExpr) HasFilter() bool                        { return false }
func (e *LiteralExpr) Shardable(_ bool) bool                  { return true }
func (e *LiteralExpr) Walk(f WalkFn)                          { f(e) }
func (e *LiteralExpr) Accept(v RootVisitor)                   { v.VisitLiteral(e) }
func (e *LiteralExpr) Pipeline() (log.Pipeline, error)        { return log.NewNoopPipeline(), nil }
func (e *LiteralExpr) Matchers() []*labels.Matcher            { return nil }
func (e *LiteralExpr) MatcherGroups() ([]MatcherRange, error) { return nil, e.err }
func (e *LiteralExpr) Extractor() (log.SampleExtractor, error) {
	return nil, e.err
}
func (e *LiteralExpr) Value() (float64, error) {
	if e.err != nil {
		return 0, e.err
	}
	return e.Val, nil
}

// helper used to impl Stringer for vector and range aggregations
// nolint:interfacer
func formatVectorOperation(op string, grouping *Grouping, params ...string) string {
	nonEmptyParams := make([]string, 0, len(params))
	for _, p := range params {
		if p != "" {
			nonEmptyParams = append(nonEmptyParams, p)
		}
	}

	var sb strings.Builder
	sb.WriteString(op)
	if grouping != nil && !grouping.Singleton() {
		sb.WriteString(grouping.String())
	}
	sb.WriteString("(")
	sb.WriteString(strings.Join(nonEmptyParams, ","))
	sb.WriteString(")")
	return sb.String()
}

type LabelReplaceExpr struct {
	Left        SampleExpr
	Dst         string
	Replacement string
	Src         string
	Regex       string
	Re          *regexp.Regexp
	err         error
}

func mustNewLabelReplaceExpr(left SampleExpr, dst, replacement, src, regex string) *LabelReplaceExpr {
	re, err := regexp.Compile("^(?:" + regex + ")$")
	if err != nil {
		return &LabelReplaceExpr{
			err: logqlerr.NewParseError(fmt.Sprintf("invalid regex in label_replace: %s", err.Error()), 0, 0),
		}
	}
	return &LabelReplaceExpr{
		Left:        left,
		Dst:         dst,
		Replacement: replacement,
		Src:         src,
		Re:          re,
		Regex:       regex,
	}
}

func (e *LabelReplaceExpr) Selector() (LogSelectorExpr, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.Left.Selector()
}

func (e *LabelReplaceExpr) MatcherGroups() ([]MatcherRange, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.Left.MatcherGroups()
}

func (e *LabelReplaceExpr) Extractor() (SampleExtractor, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.Left.Extractor()
}

func (e *LabelReplaceExpr) Shardable(_ bool) bool {
	return false
}

func (e *LabelReplaceExpr) Walk(f WalkFn) {
	if !f(e) {
		return
	}
	if e.Left != nil {
		e.Left.Walk(f)
	}
}

func (e *LabelReplaceExpr) Accept(v RootVisitor) { v.VisitLabelReplace(e) }

func (e *LabelReplaceExpr) String() string {
	var sb strings.Builder
	sb.WriteString(OpLabelReplace)
	sb.WriteString("(")
	sb.WriteString(e.Left.String())
	sb.WriteString(",")
	sb.WriteString(strconv.Quote(e.Dst))
	sb.WriteString(",")
	sb.WriteString(strconv.Quote(e.Replacement))
	sb.WriteString(",")
	sb.WriteString(strconv.Quote(e.Src))
	sb.WriteString(",")
	sb.WriteString(strconv.Quote(e.Regex))
	sb.WriteString(")")
	return sb.String()
}

// shardableOps lists the operations which may be sharded, but are not
// guaranteed to be. See the `Shardable()` implementations
// on the respective expr types for more details.
// topk, botk, max, & min all must be concatenated and then evaluated in order to avoid
// potential data loss due to series distribution across shards.
// For example, grouping by `cluster` for a `max` operation may yield
// 2 results on the first shard and 10 results on the second. If we prematurely
// calculated `max`s on each shard, the shard/label combination with `2` may be
// discarded and some other combination with `11` may be reported falsely as the max.
//
// Explanation: this is my (owen-d) best understanding.
//
// For an operation to be shardable, first the sample-operation itself must be associative like (+, *) but not (%, /, ^).
// Secondly, if the operation is part of a vector aggregation expression or utilizes logical/set binary ops,
// the vector operation must be distributive over the sample-operation.
// This ensures that the vector merging operation can be applied repeatedly to data in different shards.
// references:
// https://en.wikipedia.org/wiki/Associative_property
// https://en.wikipedia.org/wiki/Distributive_property
var shardableOps = map[string]bool{
	// vector ops
	OpTypeSum: true,
	// avg is only marked as shardable because we remap it into sum/count.
	OpTypeAvg:   true,
	OpTypeCount: true,
	OpTypeMax:   true,
	OpTypeMin:   true,

	OpTypeApproxTopK:          true,
	OpTypeApproxCountDistinct: true,

	// range vector ops
	OpRangeTypeAvg:       true,
	OpRangeTypeCount:     true,
	OpRangeTypeFirst:     true,
	OpRangeTypeLast:      true,
	OpRangeTypeRate:      true,
	OpRangeTypeBytes:     true,
	OpRangeTypeBytesRate: true,
	OpRangeTypeSum:       true,
	OpRangeTypeMax:       true,
	OpRangeTypeMin:       true,
	OpRangeTypeQuantile:  true,

	// binops - arith
	OpTypeAdd: true,
	OpTypeMul: true,
}

type MatcherRange struct {
	Matchers         []*labels.Matcher
	Interval, Offset time.Duration
}

// Widen shifts the bounds back by this group's range and offset. The start
// moves by interval+offset and the end moves by offset. A log selector has
// both durations zero, so its bounds stay put.
func (m MatcherRange) Widen(from, through time.Time) (time.Time, time.Time) {
	return from.Add(-(m.Interval + m.Offset)), through.Add(-m.Offset)
}

func MatcherGroups(expr Expr) ([]MatcherRange, error) {
	switch e := expr.(type) {
	case SampleExpr:
		return e.MatcherGroups()
	case LogSelectorExpr:
		if xs := e.Matchers(); len(xs) > 0 {
			return []MatcherRange{
				{
					Matchers: xs,
				},
			}, nil
		}
		return nil, nil
	default:
		return nil, nil
	}
}

type VectorExpr struct {
	Val float64
	err error
}

func NewVectorExpr(scalar string) *VectorExpr {
	n, err := strconv.ParseFloat(scalar, 64)
	if err != nil {
		err = logqlerr.NewParseError(fmt.Sprintf("unable to parse vectorExpr as a float: %s", err.Error()), 0, 0)
	}
	return &VectorExpr{
		Val: n,
		err: err,
	}
}

func (e *VectorExpr) Err() error {
	return e.err
}

func (e *VectorExpr) String() string {
	var sb strings.Builder
	sb.WriteString(OpTypeVector)
	sb.WriteString("(")
	fmt.Fprintf(&sb, "%f", e.Val)
	sb.WriteString(")")
	return sb.String()
}

func (e *VectorExpr) Value() (float64, error) {
	if e.err != nil {
		return 0, e.err
	}
	return e.Val, nil
}

func (e *VectorExpr) Selector() (LogSelectorExpr, error) { return e, e.err }
func (e *VectorExpr) HasFilter() bool                    { return false }
func (e *VectorExpr) Shardable(_ bool) bool              { return false }
func (e *VectorExpr) Walk(f WalkFn)                      { f(e) }
func (e *VectorExpr) Accept(v RootVisitor)               { v.VisitVector(e) }

func (e *VectorExpr) Pipeline() (log.Pipeline, error)        { return log.NewNoopPipeline(), nil }
func (e *VectorExpr) Matchers() []*labels.Matcher            { return nil }
func (e *VectorExpr) MatcherGroups() ([]MatcherRange, error) { return nil, e.err }

func (e *VectorExpr) Extractor() (log.SampleExtractor, error) { return nil, nil }

func ReducesLabels(e Expr) (conflict bool) {
	e.Walk(func(e Expr) bool {
		switch expr := e.(type) {
		case *RangeAggregationExpr:
			if groupingReducesLabels(expr.Grouping) {
				conflict = true
			}
		case *VectorAggregationExpr:
			if groupingReducesLabels(expr.Grouping) {
				conflict = true
			}
		case *LabelAggregationExpr:
			if groupingReducesLabels(expr.Grouping) {
				conflict = true
			}
		case *CountDistinctSketchExpr:
			if groupingReducesLabels(expr.Grouping) {
				conflict = true
			}
		// Technically, any parser that mutates labels could cause the query
		// to be non-shardable _if_ the total (inherent+extracted) labels
		// exist on two different shards, but this is incredibly unlikely
		// for parsers which add new labels so I (owen-d) am preferring
		// to continue sharding in those cases and only prevent sharding
		// when using `drop` or `keep` which reduce labels to a smaller subset
		// more likely to collide across shards.
		case *KeepLabelsExpr, *DropLabelsExpr:
			conflict = true
		case *LabelFmtExpr:
			// TODO(owen-d): renaming is shardable in many cases, but will
			// likely require a `sum without ()` wrapper to combine the
			// same extracted labelsets executed on different shards
			for _, f := range expr.Formats {
				if f.Rename {
					conflict = true
					break
				}
			}
		}
		return true
	})
	return
}

// IsAdditiveRangeOp reports whether a range aggregation op is additive across
// shards: combining per-shard partial results by addition yields the true
// global result. The additive set matches the operations in [rangeMergeMap]
// (in the shardmapper) that map to [OpTypeSum] as their cross-shard combiner.
//
// Additive: count_over_time, rate, bytes_over_time, bytes_rate, sum_over_time.
// Non-additive: max_over_time, min_over_time, avg_over_time, quantile_over_time,
// stddev_over_time, stdvar_over_time, first_over_time, last_over_time,
// absent_over_time, rate_counter. For non-additive ops, an outer `sum` must not
// opaquely push down into per-shard `sum(<op>)` when downstream stages can
// collapse the same output labelset across shards, because the cross-shard
// combiner then adds where it should max/min/re-avg/etc.
func IsAdditiveRangeOp(op string) bool {
	switch op {
	case OpRangeTypeCount, OpRangeTypeRate, OpRangeTypeBytes, OpRangeTypeBytesRate, OpRangeTypeSum:
		return true
	}
	return false
}

// HasNonAdditiveAggr reports whether e contains any aggregation whose
// operation is non-additive across shards (see [IsAdditiveRangeOp]), or a
// nested [VectorAggregationExpr] that is non-additive under an outer sum.
//
// Used by the shard mapper's [OpTypeSum] case together with [ReducesLabels]
// to detect queries whose opaque per-shard sum-pushdown would inflate the
// result: label reduction can produce the same output labelset on multiple
// shards, and outer sum is the wrong combiner for non-additive per-shard
// partial values.
//
// Nested vector aggregations considered non-additive here are limited to
// [OpTypeAvg]. sum/count are additive across shards. min/max are already
// rejected by the outer sum's own Shardable check when nested as its direct
// child (see [VectorAggregationExpr.Shardable] OpTypeSum branch). Other
// non-additive vector ops (stddev/stdvar/topk/bottomk) are absent from
// [shardableOps], so the outer expression becomes unshardable and this
// helper is not reached for them.
func HasNonAdditiveAggr(e Expr) (found bool) {
	e.Walk(func(node Expr) bool {
		switch n := node.(type) {
		case *RangeAggregationExpr:
			if !IsAdditiveRangeOp(n.Operation) {
				found = true
				return false
			}
		case *VectorAggregationExpr:
			if n.Operation == OpTypeAvg {
				found = true
				return false
			}
		case *LabelAggregationExpr, *CountDistinctSketchExpr:
			// HLL estimates are non-additive across shards.
			found = true
			return false
		}
		return true
	})
	return
}

func groupingReducesLabels(grp *Grouping) bool {
	if grp == nil || grp.Noop() {
		return false
	}

	// by (foo), without (foo), and by () all reduce the label set.
	return true
}
