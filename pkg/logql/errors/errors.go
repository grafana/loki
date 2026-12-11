package errors

import (
	"errors"
	"fmt"

	"github.com/prometheus/prometheus/model/labels"
)

// PackedEntryKey is a special JSON key used by the pack promtail stage and unpack parser
const PackedEntryKey = "_entry"

// Those errors are useful for comparing error returned by the engine.
// e.g. errors.Is(err,ErrParse) let you know if this is a ast parsing error.
var (
	ErrParse                            = errors.New("failed to parse the log query")
	ErrPipeline                         = errors.New("failed execute pipeline")
	ErrLimit                            = errors.New("limit reached while evaluating the query")
	ErrIntervalLimit                    = errors.New("[interval] value exceeds limit")
	ErrBlocked                          = errors.New("query blocked by policy")
	ErrParseMatchers                    = errors.New("only label matchers are supported")
	ErrUnsupportedSyntaxForInstantQuery = errors.New(
		"log queries are not supported as an instant query type, please change your query to a range query type",
	)
	ErrMaxQueryBytesRead   = errors.New("query would read too many bytes")
	ErrQuerierTooManyBytes = errors.New("query too large to execute on a single querier")
	ErrMaxQueryParallelism = errors.New("querying is disabled, please contact your Loki operator")
	ErrMaxQueryLength      = errors.New("query time range exceeds the limit")
	ErrMaxEntriesLimit     = errors.New("max entries limit per query exceeded")
	ErrorLabel             = "__error__"
	ErrorDetailsLabel      = "__error_details__"
)

// ErrHistogramBucketLimit is for a histogram that has more non-empty buckets than a query may build. It is a limit
// of its own and not an ErrLimit, which is the limit of series: that one is reported as a series limit, and the dry
// run of the max_query_series cut-off counts a query that ends on it as one that agrees with the cut-off. It is a
// client error all the same, and it is not retried.
var ErrHistogramBucketLimit = errors.New("histogram bucket limit reached")

// IsPipelineErrorLabel reports whether name is one of the labels the pipeline sets when a stage
// fails.
func IsPipelineErrorLabel(name string) bool {
	return name == ErrorLabel || name == ErrorDetailsLabel
}

// ParseError is what is returned when we failed to parse.
type ParseError struct {
	msg       string
	line, col int
}

func (p ParseError) Error() string {
	if p.col == 0 && p.line == 0 {
		return fmt.Sprintf("parse error : %s", p.msg)
	}
	return fmt.Sprintf("parse error at line %d, col %d: %s", p.line, p.col, p.msg)
}

// WithoutFirstLinePrefix returns the error with its column adjusted for a
// synthetic prefix of the given width on the first line of the query.
func (p ParseError) WithoutFirstLinePrefix(columns int) ParseError {
	if p.line == 1 && columns > 0 && p.col > columns {
		p.col -= columns
	}
	return p
}

// Is allows to use errors.Is(err,ErrParse) on this error.
func (p ParseError) Is(target error) bool {
	return target == ErrParse
}

func NewParseError(msg string, line, col int) ParseError {
	return ParseError{
		msg:  msg,
		line: line,
		col:  col,
	}
}

func NewStageError(expr string, err error) ParseError {
	return ParseError{
		msg:  fmt.Sprintf(`stage '%s' : %s`, expr, err),
		line: 0,
		col:  0,
	}
}

type PipelineError struct {
	metric    labels.Labels
	errorType string
}

func NewPipelineErr(metric labels.Labels) *PipelineError {
	return &PipelineError{
		metric:    metric,
		errorType: metric.Get(ErrorLabel),
	}
}

func (e PipelineError) Error() string {
	return fmt.Sprintf(
		"pipeline error: '%s' for resulting series: '%s'.\n"+
			"Use a label filter to intentionally skip this error. (e.g | __error__!=\"%s\").\n"+
			"To skip all potential errors you can match empty errors.(e.g __error__=\"\")\n"+
			"The label filter can also be specified after unwrap. (e.g | unwrap latency | __error__=\"\" )\n",
		e.errorType, e.metric, e.errorType)
}

// Is allows to use errors.Is(err,ErrPipeline) on this error.
func (e PipelineError) Is(target error) bool {
	return target == ErrPipeline
}

type LimitError struct {
	error
}

func NewSeriesLimitError(limit int) *LimitError {
	return &LimitError{
		error: fmt.Errorf("maximum number of series (%d) reached for a single query; consider reducing query cardinality by adding more specific stream selectors, reducing the time range, or aggregating results with functions like sum() or count(), grouping by only the labels you need, for example 'sum by (<labels>) (<query>)'", limit),
	}
}

// IntermediateSeriesLimitErrorPrefix starts the message of every intermediate series limit error.
// It tells the error apart from the series limit error, which shares the ErrLimit sentinel.
const IntermediateSeriesLimitErrorPrefix = "maximum number of intermediate series"

// NewIntermediateSeriesLimitError returns the error for a query that would hold more than
// limit intermediate series while it evaluates.
func NewIntermediateSeriesLimitError(limit int64) *LimitError {
	return &LimitError{
		error: fmt.Errorf("%s (%d) reached for a single query; consider reducing query cardinality by adding more specific stream selectors, reducing the time range, or extracting only the labels you need", IntermediateSeriesLimitErrorPrefix, limit),
	}
}

// Is allows to use errors.Is(err,ErrLimit) on this error.
func (e LimitError) Is(target error) bool {
	return target == ErrLimit
}
