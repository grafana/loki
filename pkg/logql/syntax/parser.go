package syntax

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/prometheus/prometheus/model/labels"
	promql_parser "github.com/prometheus/prometheus/promql/parser"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	syntaxutil "github.com/grafana/loki/v3/pkg/util/syntax"
)

const (
	EmptyMatchers = "{}"

	errAtleastOneEqualityMatcherRequired = "queries require at least one regexp or equality matcher that does not have an empty-compatible value. For instance, app=~\".*\" does not meet this requirement, but app=~\".+\" will"

	// Prometheus internal data structure panics if given more than this.
	maxStreamLabelsSize = 1<<24 - 1 // 16MB
)

var parserPool = sync.Pool{
	New: func() interface{} {
		p := &parser{
			p:      &syntaxParserImpl{},
			Reader: strings.NewReader(""),
			lexer:  &lexer{},
		}
		return p
	},
}

// (E.Welch) We originally added this limit from fuzz testing and realizing there should be some maximum limit to an allowed query size.
// The original limit was 5120 based on some internet searching and a best estimate of what a reasonable limit would be.
// We have seen use cases with queries containing a lot of filter expressions or long expanded variable names where this limit was too small.
// Apparently the spec does not specify a limit, and more internet searching suggests almost all browsers will handle 100k+ length urls without issue
// Some limit here still seems prudent however, so the new limit is now 128k.
// Also note this is used to allocate the buffer for reading the query string, so there is some memory cost to making this larger.
const maxInputSize = 131072

func init() {
	// Improve the error messages coming out of yacc.
	syntaxErrorVerbose = true
	// uncomment when you need to understand yacc rule tree.
	// exprDebug = 3
	for str, tok := range tokens {
		syntaxToknames[tok-syntaxPrivate+1] = str
	}
}

type parser struct {
	p *syntaxParserImpl
	*lexer
	expr Expr
	*strings.Reader
}

// ParseExpr parses a string and returns an Expr.
func ParseExpr(input string) (Expr, error) {
	expr, err := ParseExprWithoutValidation(input)
	if err != nil {
		return nil, err
	}
	if err := validateExpr(expr); err != nil {
		return nil, err
	}
	return expr, nil
}

// ParseExprWithoutValidation parses a string and returns an Expr, skipping the
// semantic validation done by ParseExpr.
//
// The parse itself is inlined here rather than living on the parser type: parts
// of LogQL parsing panic deliberately and rely on the recover below, so there
// must be no way to invoke them without it.
func ParseExprWithoutValidation(input string) (expr Expr, err error) {
	if len(input) >= maxInputSize {
		return nil, logqlerr.NewParseError(fmt.Sprintf("input size too long (%d > %d)", len(input), maxInputSize), 0, 0)
	}

	defer func() {
		if r := recover(); r != nil {
			var ok bool
			if err, ok = r.(error); ok {
				if errors.Is(err, logqlerr.ErrParse) {
					return
				}
				err = logqlerr.NewParseError(err.Error(), 0, 0)
			}
		}
	}()

	p := parserPool.Get().(*parser)
	defer parserPool.Put(p)

	p.Reset(input)
	p.Init(p.Reader)

	p.errs = p.errs[:0]
	p.Scanner.Error = func(_ *Scanner, msg string) {
		p.Error(msg)
	}
	if e := p.p.Parse(p); e != 0 || len(p.errs) > 0 {
		return nil, p.errs[0]
	}
	return p.expr, nil
}

func MustParseExpr(input string) Expr {
	expr, err := ParseExpr(input)
	if err != nil {
		panic(err)
	}
	return expr
}

func validateExpr(expr Expr) error {
	switch e := expr.(type) {
	case SampleExpr:
		// A histogram vector cannot be a query result, because the query API
		// only returns float samples. ParseExpr is for the queries that users
		// write, and this is where they get the error early, as a client error.
		//
		// The part of a sharded query that a shard runs has a histogram at its
		// root too, and it is not a user query. It reaches a querier as a plan,
		// which is not parsed and so never gets here, but that is not what lets
		// it through: the engine returns a histogram only for a query that has
		// shards, and fails any other with the error that this check gives.
		// Code that has to parse the string of such a part uses
		// ParseExprWithoutValidation. The JSON encoding between the query
		// frontend and the queriers cannot carry the answer of a shard, which is
		// a HistogramResponse and has no JSON form, so sharding histograms needs
		// the protobuf encoding.
		// TODO: allow it for every query once the query API can return native histograms.
		if IsHistogramValued(e) {
			return logqlerr.NewParseError("a histogram_over_time expression returns a histogram, which a query cannot return, read it with a histogram_* function", 0, 0)
		}
		return validateSampleExpr(e)
	case LogSelectorExpr:
		return validateLogSelectorExpression(e)
	default:
		return logqlerr.NewParseError(fmt.Sprintf("unexpected expression type: %v", e), 0, 0)
	}
}

// ValidateMatchers checks whether a query would touch all the streams in the query range or uses at least one matcher to select specific streams.
func ValidateMatchers(matchers []*labels.Matcher) error {
	_, matchers = syntaxutil.SplitFiltersAndMatchers(matchers)
	if len(matchers) == 0 {
		return logqlerr.NewParseError(errAtleastOneEqualityMatcherRequired, 0, 0)
	}
	return nil
}

// ParseMatchers parses a string and returns labels matchers, if the expression contains
// anything else it will return an error.
func ParseMatchers(input string, validate bool) ([]*labels.Matcher, error) {
	var (
		expr Expr
		err  error
	)

	if validate {
		expr, err = ParseExpr(input)
	} else {
		expr, err = ParseExprWithoutValidation(input)
	}

	if err != nil {
		return nil, err
	}
	matcherExpr, ok := expr.(*MatchersExpr)
	if !ok {
		return nil, logqlerr.ErrParseMatchers
	}
	return matcherExpr.Mts, nil
}

func MatchersString(xs []*labels.Matcher) string {
	return newMatcherExpr(xs).String()
}

// ParseSampleExpr parses a string and returns the sampleExpr
func ParseSampleExpr(input string) (SampleExpr, error) {
	expr, err := ParseExpr(input)
	if err != nil {
		return nil, err
	}
	sampleExpr, ok := expr.(SampleExpr)
	if !ok {
		return nil, errors.New("only sample expression supported")
	}

	return sampleExpr, nil
}

func validateSampleExpr(expr SampleExpr) error {
	switch e := expr.(type) {
	case *BinOpExpr:
		if e.err != nil {
			return e.err
		}
		if err := validateHistogramUse(e); err != nil {
			return err
		}
		if err := validateSampleExpr(e.SampleExpr); err != nil {
			return err
		}
		return validateSampleExpr(e.RHS)
	case *LiteralExpr:
		if e.err != nil {
			return e.err
		}
		return nil
	case *VectorExpr:
		if e.err != nil {
			return e.err
		}
		return nil
	case *VectorAggregationExpr:
		if e.err != nil {
			return e.err
		}
		if err := validateHistogramUse(e); err != nil {
			return err
		}
		if e.Operation == OpTypeSort || e.Operation == OpTypeSortDesc {
			if err := validateSortGrouping(e.Grouping); err != nil {
				return err
			}
		}
		return validateSampleExpr(e.Left)
	case *LabelAggregationExpr:
		if e.err != nil {
			return e.err
		}
		if err := e.Validate(); err != nil {
			return err
		}
		return validateSampleSelector(e)
	case *CountDistinctSketchExpr:
		if e.err != nil {
			return e.err
		}
		if err := e.Validate(); err != nil {
			return err
		}
		return validateSampleSelector(e)
	case *LabelReplaceExpr:
		if e.err != nil {
			return e.err
		}
		if err := validateHistogramUse(e); err != nil {
			return err
		}
		return validateSampleExpr(e.Left)
	case *HistogramFuncExpr:
		if e.err != nil {
			return e.err
		}
		// Validate the argument first, so its own error is not hidden by the check that it is a histogram.
		if err := validateSampleExpr(e.Left); err != nil {
			return err
		}
		return validateHistogramFunc(e)
	default:
		return validateSampleSelector(e)
	}
}

func validateSampleSelector(expr SampleExpr) error {
	selector, err := expr.Selector()
	if err != nil {
		return err
	}
	return validateLogSelectorExpression(selector)
}

func validateLogSelectorExpression(expr LogSelectorExpr) error {
	switch e := expr.(type) {
	case *VectorExpr:
		return nil
	default:
		return ValidateMatchers(e.Matchers())
	}
}

// validateSortGrouping prevent by|without groupings on sort operations.
// This will keep compatibility with promql and allowing sort by (foo) doesn't make much sense anyway when sort orders by value instead of labels.
func validateSortGrouping(grouping *Grouping) error {
	if grouping != nil && len(grouping.Groups) > 0 {
		return logqlerr.NewParseError("sort and sort_desc doesn't allow grouping by ", 0, 0)
	}
	return nil
}

// ParseLogSelector parses a log selector expression `{app="foo"} |= "filter"`
func ParseLogSelector(input string, validate bool) (LogSelectorExpr, error) {
	expr, err := ParseExprWithoutValidation(input)
	if err != nil {
		return nil, err
	}
	logSelector, ok := expr.(LogSelectorExpr)
	if !ok {
		return nil, errors.New("only log selector is supported")
	}
	if validate {
		if err := validateExpr(expr); err != nil {
			return nil, err
		}
	}
	return logSelector, nil
}

// MustParseLogSelector parses a log selector, and panics when the input does not parse.
func MustParseLogSelector(input string, validate bool) LogSelectorExpr {
	expr, err := ParseLogSelector(input, validate)
	if err != nil {
		panic(err)
	}
	return expr
}

// ParseLabels parses stream labels from a string using the logql parser.
//
// It drops labels with an empty value. An empty value and an absent label mean
// the same thing in Prometheus, but they hash differently, so Loki normalizes
// them away to keep a stream's hash stable.
func ParseLabels(lbs string) (labels.Labels, error) {
	ls, err := ParseMetric(lbs)
	if err != nil {
		return labels.EmptyLabels(), err
	}
	return ls.WithoutEmpty(), nil
}

// ParseMetric parses a label set from a string using the logql parser,
// keeping empty-value labels.
//
// Use this for labels that come from query processing, such as range-vector
// aggregation output or extracted fields, where an empty value is distinct
// from an absent label. Use ParseLabels instead for stream labels read from
// storage, which Loki normalizes to drop empty values at write time.
func ParseMetric(lbs string) (labels.Labels, error) {
	if len(lbs) > maxStreamLabelsSize {
		return labels.EmptyLabels(), fmt.Errorf("labels size %d MiB exceeds limit of %d", len(lbs)>>20, maxStreamLabelsSize>>20)
	}
	//nolint:forbidigo // this is the wrapper other packages must call instead
	return promql_parser.NewParser(promql_parser.Options{}).ParseMetric(lbs)
}
