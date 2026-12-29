package logqltest

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
)

// epoch is the base time the script's relative timestamps are added to. Timestamps in a
// script (`@ 10s`, `eval instant at 60s`) are durations offset from this base.
//
// A realistic base, not Unix(0,0): the query-range HTTP codec sends times as integer nanoseconds,
// and loghttp.parseTimestamp reads any value with 10 or fewer digits as seconds. Times near
// Unix(0,0) have <= 10 digits and are misread as seconds; a 2026 base keeps them at 19 digits.
var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

var (
	// reInstant, reRange, and reSelect match the remainder of an `eval instant`/`eval range`/
	// `eval select` line (after the mode keyword), capturing the trailing query to end of line.
	reInstant = regexp.MustCompile(`^at\s+(\S+)\s+(.+)$`)
	reRange   = regexp.MustCompile(`^from\s+(\S+)\s+to\s+(\S+)\s+step\s+(\S+)\s+(.+)$`)
	reSelect  = regexp.MustCompile(`^from\s+(\S+)\s+to\s+(\S+)\s+((?i:forward|backward))\s+(.+)$`)

	// reAt, reRepeat, reMetadata and reParsed are anchored to the head so each line directive matches
	// only its own leading segment and can never reach into a later [metadata …] value.
	reAt       = regexp.MustCompile(`^\s*@\s*(\S+)`)
	reRepeat   = regexp.MustCompile(`^\s*\[repeat every\s+(\S+)\s+for\s+(\d+)\]`)
	reMetadata = regexp.MustCompile(`^\s*\[metadata\s+(.*?)\]`)
	reParsed   = regexp.MustCompile(`^\s*\[parsed\s+(.*?)\]`)

	// reSkip matches a `skip <what> on <stacks>` directive in an expectation block. parseStacks reads
	// the stacks.
	reSkip = regexp.MustCompile(`^skip\s+(\S+)\s+on\s+(.+)$`)

	// reValuesToleration matches an `expect values-toleration <epsilon> on <stacks>` directive.
	// parseStacks reads the stacks.
	reValuesToleration = regexp.MustCompile(`^expect\s+values-toleration\s+(\S+)\s+on\s+(.+)$`)

	// reTrailingStacks matches failure text that ends in ` on "<name>"` or ` on <group>`.
	reTrailingStacks = regexp.MustCompile(`(?:^|\s)on\s+("[^"]+"|` + strings.Join(stackGroupNames, "|") + `)$`)

	// reKeyValuePairs scans the key="value" pairs inside an already-extracted [metadata …] or
	// [parsed …] block; it is intentionally not anchored.
	reKeyValuePairs = regexp.MustCompile(`(?:"([^"]*)"|([^\s"=]+))="([^"]*)"`)
)

type streamsParser struct {
	streamsOrder []string
	streams      map[string]*logproto.Stream
}

func newStreamsParser() *streamsParser {
	return &streamsParser{streams: map[string]*logproto.Stream{}}
}

func (p *streamsParser) parse(line string) error {
	// Each step below consumes its segment from the head of `rest`; whatever is left at the end
	// must be empty, so a typo'd or unterminated directive can't be silently ignored (e.g. a broken
	// `[repeat ...]` would otherwise quietly load a single entry).

	// Consume the stream labels. Canonicalize them so equivalent labels – that differ only in
	// label order or spacing key – end up being assigned to the same log stream.
	streamLabels, rest, err := splitStreamLabels(line)
	if err != nil {
		return err
	}
	parsedStreamLabels, err := syntax.ParseLabels(streamLabels)
	if err != nil {
		return fmt.Errorf("invalid stream labels %q: %w", streamLabels, err)
	}
	streamLabels = parsedStreamLabels.String()

	// Consume the log message.
	message, rest, err := splitQuoted(rest)
	if err != nil {
		return err
	}

	// Consume the '@ <start>' timestamp (required).
	m := reAt.FindStringSubmatch(rest)
	if m == nil {
		return fmt.Errorf("missing '@ <start>' timestamp")
	}
	start, err := time.ParseDuration(m[1])
	if err != nil {
		return fmt.Errorf("invalid start %q: %w", m[1], err)
	}
	rest = rest[len(m[0]):]

	// Consume the optional '[repeat every <step> for <count>]' clause.
	step := time.Duration(0)
	count := 1
	if r := reRepeat.FindStringSubmatch(rest); r != nil {
		if step, err = time.ParseDuration(r[1]); err != nil {
			return fmt.Errorf("invalid repeat step %q: %w", r[1], err)
		}
		if count, err = strconv.Atoi(r[2]); err != nil {
			return fmt.Errorf("invalid repeat count %q: %w", r[2], err)
		}
		if count < 1 {
			return fmt.Errorf("repeat count must be at least 1, got %q", r[2])
		}
		rest = rest[len(r[0]):]
	}

	// Consume the optional '[metadata key="value" ...]' clause.
	metadata, rest, err := parseMetadata(rest)
	if err != nil {
		return err
	}

	// Ensure there's nothing left to parse.
	if leftover := strings.TrimSpace(rest); leftover != "" {
		return fmt.Errorf("unexpected content after log line: %q", leftover)
	}

	// Create the log stream.
	stream, ok := p.streams[streamLabels]
	if !ok {
		stream = &logproto.Stream{Labels: streamLabels}
		p.streams[streamLabels] = stream
		p.streamsOrder = append(p.streamsOrder, streamLabels)
	}
	for i := 0; i < count; i++ {
		stream.Entries = append(stream.Entries, push.Entry{
			Timestamp:          epoch.Add(start + time.Duration(i)*step),
			Line:               strings.ReplaceAll(message, "{{.i}}", strconv.Itoa(i)),
			StructuredMetadata: metadata,
		})
	}

	return nil
}

// get returns the parsed log streams in the same order they appear in the script.
func (p *streamsParser) get() []logproto.Stream {
	out := make([]logproto.Stream, 0, len(p.streamsOrder))
	for _, k := range p.streamsOrder {
		out = append(out, *p.streams[k])
	}
	return out
}

// splitStreamLabels returns the leading `{...}` log stream labels and the remainder of the line.
func splitStreamLabels(line string) (streamLabels, rest string, err error) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return "", "", fmt.Errorf("expected stream labels starting with '{'")
	}
	end := strings.IndexByte(line, '}')
	if end < 0 {
		return "", "", fmt.Errorf("unterminated stream labels")
	}
	return line[:end+1], line[end+1:], nil
}

// splitQuoted returns the first quoted log line in s and the remainder after it. The line may be
// delimited by double quotes ("...") or by backticks (`...`). Backticks are raw and let the line
// hold double quotes, e.g. a JSON object. Neither form processes escape sequences.
func splitQuoted(s string) (text, rest string, err error) {
	start := strings.IndexAny(s, "\"`")
	if start < 0 {
		return "", "", fmt.Errorf("missing quoted log line")
	}
	quote := s[start]
	end := strings.IndexByte(s[start+1:], quote)
	if end < 0 {
		return "", "", fmt.Errorf("unterminated quoted log line")
	}
	end += start + 1
	return s[start+1 : end], s[end+1:], nil
}

// parseMetadata extracts the optional `[metadata key="value" ...]` block, returning the parsed
// metadata and `rest` with that block removed.
func parseMetadata(rest string) ([]logproto.LabelAdapter, string, error) {
	metadata, rest, err := parseLabelClause(rest, reMetadata)
	if err != nil {
		return nil, rest, fmt.Errorf("[metadata ...]: %w", err)
	}
	return metadata, rest, nil
}

// parseParsed extracts the optional `[parsed key="value" ...]` block, returning the parsed labels
// and `rest` with that block removed. Unlike metadata, parsed labels are produced by the query
// pipeline rather than loaded, so this clause is valid only on an expectation line.
func parseParsed(rest string) ([]logproto.LabelAdapter, string, error) {
	parsed, rest, err := parseLabelClause(rest, reParsed)
	if err != nil {
		return nil, rest, fmt.Errorf("[parsed ...]: %w", err)
	}
	return parsed, rest, nil
}

// parseLabelClause extracts an optional `[<clause> key="value" ...]` block matched by re, returning
// its labels and `rest` with that block removed. A block that is present but malformed (e.g. an
// unquoted value) is an error rather than silently dropped.
//
// Errors name only what is wrong inside the block; the caller wraps them with the clause it was
// reading.
func parseLabelClause(rest string, re *regexp.Regexp) ([]logproto.LabelAdapter, string, error) {
	m := re.FindStringSubmatch(rest)
	if m == nil {
		return nil, rest, nil
	}
	inner := strings.TrimSpace(m[1])
	var out []logproto.LabelAdapter
	for _, kv := range reKeyValuePairs.FindAllStringSubmatch(inner, -1) {
		key := kv[1]
		if key == "" {
			key = kv[2]
		}
		if key == "" {
			return nil, rest, fmt.Errorf("empty key in %q", inner)
		}
		out = append(out, logproto.LabelAdapter{Name: key, Value: kv[3]})
	}
	// Every token inside the block must be a key="value" pair; anything left over is malformed.
	if leftover := strings.TrimSpace(reKeyValuePairs.ReplaceAllString(inner, "")); leftover != "" {
		return nil, rest, fmt.Errorf("invalid %q: expected key=\"value\" pairs", inner)
	}
	if len(out) == 0 {
		return nil, rest, fmt.Errorf("block is empty")
	}
	return out, rest[len(m[0]):], nil
}

// evalMode is the kind of `eval` command: `instant`, `range` (both metric queries), or `select`
// (a log-selection query, which has no notion of a step).
type evalMode int

const (
	evalInstant evalMode = iota
	evalRange
	evalSelect
)

type evalCmd struct {
	mode             evalMode
	ts               time.Duration      // instant queries
	start, end, step time.Duration      // range and select queries
	direction        logproto.Direction // select queries
	query            string
	limits           evalLimits // set by a `limits` line in the eval block
}

// getTimeRange returns the query's [start, end] range and step.
func (c evalCmd) getTimeRange() (start, end, step time.Duration) {
	switch c.mode {
	case evalInstant:
		return c.ts, c.ts, 0
	case evalRange:
		return c.start, c.end, c.step
	case evalSelect:
		return c.start, c.end, c.step
	default:
		panic(fmt.Sprintf("unknown eval mode %v", c.mode))
	}
}

// label returns the name of the subtest of the eval: its mode and its query.
func (c evalCmd) label() string {
	switch c.mode {
	case evalInstant:
		return "instant: " + c.query
	case evalRange:
		return "range: " + c.query
	case evalSelect:
		return "select " + strings.ToLower(c.direction.String()) + ": " + c.query
	default:
		panic(fmt.Sprintf("unknown eval mode %v", c.mode))
	}
}

func parseEval(line string) (evalCmd, error) {
	rest := strings.TrimSpace(strings.TrimPrefix(line, "eval"))
	switch {
	case strings.HasPrefix(rest, "instant"):
		m := reInstant.FindStringSubmatch(strings.TrimSpace(strings.TrimPrefix(rest, "instant")))
		if m == nil {
			return evalCmd{}, fmt.Errorf("malformed 'eval instant': %q", line)
		}
		ts, err := time.ParseDuration(m[1])
		if err != nil {
			return evalCmd{}, fmt.Errorf("invalid instant time %q: %w", m[1], err)
		}
		return evalCmd{mode: evalInstant, ts: ts, query: strings.TrimSpace(m[2])}, nil
	case strings.HasPrefix(rest, "range"):
		m := reRange.FindStringSubmatch(strings.TrimSpace(strings.TrimPrefix(rest, "range")))
		if m == nil {
			return evalCmd{}, fmt.Errorf("malformed 'eval range': %q", line)
		}
		start, err := time.ParseDuration(m[1])
		if err != nil {
			return evalCmd{}, fmt.Errorf("invalid range start %q: %w", m[1], err)
		}
		end, err := time.ParseDuration(m[2])
		if err != nil {
			return evalCmd{}, fmt.Errorf("invalid range end %q: %w", m[2], err)
		}
		step, err := time.ParseDuration(m[3])
		if err != nil {
			return evalCmd{}, fmt.Errorf("invalid range step %q: %w", m[3], err)
		}
		if step <= 0 {
			return evalCmd{}, fmt.Errorf("range step must be positive, got %q", m[3])
		}
		if end < start {
			return evalCmd{}, fmt.Errorf("range end %q is before start %q", m[2], m[1])
		}
		return evalCmd{mode: evalRange, start: start, end: end, step: step, query: strings.TrimSpace(m[4])}, nil
	case strings.HasPrefix(rest, "select"):
		m := reSelect.FindStringSubmatch(strings.TrimSpace(strings.TrimPrefix(rest, "select")))
		if m == nil {
			return evalCmd{}, fmt.Errorf("malformed 'eval select': %q", line)
		}
		start, err := time.ParseDuration(m[1])
		if err != nil {
			return evalCmd{}, fmt.Errorf("invalid select start %q: %w", m[1], err)
		}
		end, err := time.ParseDuration(m[2])
		if err != nil {
			return evalCmd{}, fmt.Errorf("invalid select end %q: %w", m[2], err)
		}
		if end <= start {
			return evalCmd{}, fmt.Errorf("select end %q must be after start %q", m[2], m[1])
		}
		direction := logproto.FORWARD
		if strings.EqualFold(m[3], "backward") {
			direction = logproto.BACKWARD
		}
		// A log-selection query has no notion of a step; use one step covering the whole
		// window so a query that unexpectedly turns out to be a metric query fails fast
		// (wrong result shape) instead of hanging the step evaluator on a zero step.
		return evalCmd{mode: evalSelect, start: start, end: end, step: end - start, direction: direction, query: strings.TrimSpace(m[4])}, nil
	default:
		return evalCmd{}, fmt.Errorf("expected 'instant', 'range', or 'select' after eval: %q", line)
	}
}

// evalLimits holds the overrides of one eval. Positive fields override stack limits; zero fields
// retain them.
type evalLimits struct {
	maxQuerySeries             int
	maxQueryIntermediateSeries int
}

// limitNames are the keys a `limits` line accepts.
var limitNames = []string{"max_query_series", "max_query_intermediate_series"}

// parseLimits parses a `limits <key>=<value> ...` line. It returns zero limits and an error for
// missing or malformed pairs, unknown or duplicate keys, or values that are not positive integers.
func parseLimits(line string) (evalLimits, error) {
	var (
		limits evalLimits
		seen   = map[string]bool{}
	)
	pairs := strings.Fields(strings.TrimPrefix(line, "limits"))
	if len(pairs) == 0 {
		return evalLimits{}, fmt.Errorf("`limits` requires at least one <key>=<value> pair (known keys: %s)", strings.Join(limitNames, ", "))
	}
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		if !ok || key == "" {
			return evalLimits{}, fmt.Errorf("invalid limit %q: expected <key>=<value>", pair)
		}
		if seen[key] {
			return evalLimits{}, fmt.Errorf("duplicate limit %q", key)
		}
		seen[key] = true

		var target *int
		switch key {
		case "max_query_series":
			target = &limits.maxQuerySeries
		case "max_query_intermediate_series":
			target = &limits.maxQueryIntermediateSeries
		default:
			return evalLimits{}, fmt.Errorf("unknown limit %q (known: %s)", key, strings.Join(limitNames, ", "))
		}
		v, err := strconv.Atoi(value)
		if err != nil || v <= 0 {
			return evalLimits{}, fmt.Errorf("invalid value %q for limit %q: must be a positive integer", value, key)
		}
		*target = v
	}
	return limits, nil
}

type sample struct {
	present bool
	value   float64
}

// failMatch selects how an `expect fail` assertion checks the error.
type failMatch uint8

const (
	failAny   failMatch = iota // any error satisfies the assertion
	failMsg                    // the error must contain the text as a substring
	failRegex                  // the error must match the text as a regex
)

// failExpectation is how a query must fail: the kind of match, and the text the error must match.
type failExpectation struct {
	kind failMatch
	text string
}

// expectations is the parsed expected result of an `eval` command. The default result is either a
// failure assertion, a scalar value, an empty-result assertion, a set of series (for vector/matrix
// results), or a set of log streams (for log-selection results). scopedFails replaces it for the
// stacks it names.
type expectations struct {
	fail    *failExpectation // when set, the query must fail
	empty   bool             // when set, the result must contain no series/streams (`expect empty`)
	ordered bool             // when set, series are compared positionally (for sort/sort_desc); instant only
	scalar  *float64
	series  []expectedSeries
	streams []expectedStream

	// scopedFails holds, by stack name, the failures set by `expect fail on <stacks>` lines.
	scopedFails map[string]failExpectation

	// isValueComparisonSkipped holds the execution stacks (by name) whose result values are not
	// compared, set by a `skip values-comparison on <stacks>` directive. The stack still runs and
	// must not error; only the value/series comparison is skipped.
	isValueComparisonSkipped map[string]bool

	// valuesToleration holds, for a stack covered by an `expect values-toleration <epsilon> on
	// <stacks>` directive, the relative tolerance to use for that stack's value comparison
	// instead of defaultEpsilon.
	valuesToleration map[string]float64
}

// forStack returns the expectation of one stack: its scoped failure if it has one, or the default.
func (e expectations) forStack(stackName string) expectations {
	if fail, ok := e.scopedFails[stackName]; ok {
		return expectations{fail: &fail}
	}
	e.scopedFails = nil
	return e
}

// validate ensures an eval asserts exactly one result on every stack. The default is one of series,
// log streams, a scalar, `expect empty`, or `expect fail`. It can be absent only when scoped
// `expect fail` lines cover every stack. This catches a forgotten expectation block (which would
// otherwise pass vacuously on an empty result) and contradictory combinations that would be
// silently ignored.
func (e expectations) validate() error {
	kinds := 0
	for _, set := range []bool{e.fail != nil, e.empty, e.scalar != nil, len(e.series) > 0, len(e.streams) > 0} {
		if set {
			kinds++
		}
	}
	switch {
	case kinds == 0 && len(e.scopedFails) == 0:
		return fmt.Errorf("eval has no expectation: provide series, log streams, a scalar, `expect empty`, or `expect fail`")
	case kinds > 1:
		return fmt.Errorf("conflicting expectations: use exactly one of series, log streams, a scalar, `expect empty`, or `expect fail`")
	case e.ordered && len(e.series) == 0:
		return fmt.Errorf("`expect ordered` requires series")
	case kinds == 1 && len(e.scopedFails) == len(stackNames):
		return fmt.Errorf("the unscoped expectation is unused: scoped `expect fail` lines cover every stack")
	}

	// Only the direct stacks check a scalar. The query-frontend stacks skip it.
	if e.scalar != nil && !slices.ContainsFunc(stacksInGroup("direct"), func(stack string) bool {
		_, scoped := e.scopedFails[stack]
		return !scoped
	}) {
		return fmt.Errorf("the unscoped expectation is unused: only the direct stacks check a scalar, and scoped `expect fail` lines cover them all")
	}

	for _, stack := range stackNames {
		_, scoped := e.scopedFails[stack]
		if !scoped && kinds == 0 {
			return fmt.Errorf("no expectation for stack %q: add an unscoped expectation, or one that covers it", stack)
		}
		if !scoped && e.fail == nil {
			continue
		}
		if _, ok := e.valuesToleration[stack]; ok {
			return fmt.Errorf("stack %q expects a failure, so values-toleration cannot apply to it", stack)
		}
		if e.isValueComparisonSkipped[stack] {
			return fmt.Errorf("stack %q expects a failure, so skip values-comparison cannot apply to it", stack)
		}
	}
	return nil
}

// expectedSeries is one expected output series: its label set (in `{a="b"}` string form) and
// the expected sample at each step.
type expectedSeries struct {
	labels  string
	samples []sample
}

// expectedLogEntry is one expected log line within an expectedStream: its timestamp (as a
// duration offset from the script epoch), text, structured metadata, and parsed labels.
type expectedLogEntry struct {
	ts       time.Duration
	line     string
	metadata labels.Labels
	parsed   labels.Labels
}

// expectedStream is one expected output log stream (for a log-selection query): its label set
// (in `{a="b"}` string form) and its expected log lines, in order.
type expectedStream struct {
	labels  string
	entries []expectedLogEntry
}

type expectationsParser struct {
	exp expectations
}

func newExpectationsParser() *expectationsParser {
	return &expectationsParser{}
}

// parse consumes one expectation line: an `expect` annotation (`fail [on <stacks>] [msg:|regex:]` /
// `empty` / `ordered` / `values-toleration <epsilon> on <stacks>`), a `skip values-comparison on
// <stacks>` directive, a `{labels} p0 p1 ...` series line, a `{labels} "line" @ <ts>` log-stream
// line, or a bare scalar value.
func (p *expectationsParser) parse(line string) error {
	switch {
	case strings.HasPrefix(line, "expect fail"):
		return p.parseFail(strings.TrimSpace(strings.TrimPrefix(line, "expect fail")))
	case line == "expect empty":
		// The result must contain no series or streams.
		p.exp.empty = true
	case line == "expect ordered":
		// Compare the following series positionally rather than as a set (for sort/sort_desc).
		p.exp.ordered = true
	case strings.HasPrefix(line, "expect values-toleration"):
		return p.parseValuesToleration(line)
	case strings.HasPrefix(line, "expect "):
		// Reject unrecognized `expect` annotations rather than silently skipping them,
		// which would let a script assert something the harness never actually checks.
		return fmt.Errorf("unsupported expect annotation %q", line)
	case strings.HasPrefix(line, "skip "):
		return p.parseSkip(line)
	case strings.HasPrefix(line, "{") && isLogLine(line):
		lbls, entry, err := parseLogLine(line)
		if err != nil {
			return err
		}
		p.addLogEntry(lbls.String(), entry)
	case strings.HasPrefix(line, "{"):
		lbls, samples, err := parseSeriesLine(line)
		if err != nil {
			return err
		}
		p.exp.series = append(p.exp.series, expectedSeries{labels: lbls.String(), samples: samples})
	default:
		v, err := parseFloat(line)
		if err != nil {
			return fmt.Errorf("invalid scalar expectation %q: %w", line, err)
		}
		p.exp.scalar = &v
	}
	return nil
}

// parseValuesToleration consumes an `expect values-toleration <epsilon> on <stacks>` line.
func (p *expectationsParser) parseValuesToleration(line string) error {
	invalid := fmt.Errorf("invalid values-toleration directive %q (use: expect values-toleration <epsilon> on <stacks>, where <stacks> is a group (%s) or a quoted stack name)", line, strings.Join(stackGroupNames, ", "))
	m := reValuesToleration.FindStringSubmatch(line)
	if m == nil {
		return invalid
	}
	epsilon, err := strconv.ParseFloat(m[1], 64)
	if err != nil || !(epsilon > 0) || math.IsInf(epsilon, 0) {
		return fmt.Errorf("invalid values-toleration value %q: must be a positive, finite number", m[1])
	}
	stacks, rest, err := parseStacks(m[2])
	if err != nil {
		return err
	}
	if rest != "" {
		return invalid
	}

	if p.exp.valuesToleration == nil {
		p.exp.valuesToleration = map[string]float64{}
	}
	for _, stack := range stacks {
		if p.exp.isValueComparisonSkipped[stack] {
			return fmt.Errorf("stack %q already has values-comparison skipped; cannot also set a toleration", stack)
		}
		if _, dup := p.exp.valuesToleration[stack]; dup {
			return fmt.Errorf("duplicate values-toleration directive for stack %q", stack)
		}
		p.exp.valuesToleration[stack] = epsilon
	}
	return nil
}

// parseSkip consumes a `skip values-comparison on <stacks>` line.
func (p *expectationsParser) parseSkip(line string) error {
	invalid := fmt.Errorf("invalid skip directive %q (use: skip <what> on <stacks>, where <stacks> is a group (%s) or a quoted stack name)", line, strings.Join(stackGroupNames, ", "))
	m := reSkip.FindStringSubmatch(line)
	if m == nil {
		return invalid
	}
	if what := m[1]; what != "values-comparison" {
		return fmt.Errorf("unsupported skip target %q (only %q)", what, "values-comparison")
	}
	stacks, rest, err := parseStacks(m[2])
	if err != nil {
		return err
	}
	if rest != "" {
		return invalid
	}

	if p.exp.isValueComparisonSkipped == nil {
		p.exp.isValueComparisonSkipped = map[string]bool{}
	}
	for _, stack := range stacks {
		if _, hasToleration := p.exp.valuesToleration[stack]; hasToleration {
			return fmt.Errorf("stack %q already has a values-toleration; cannot also skip values-comparison", stack)
		}
		if p.exp.isValueComparisonSkipped[stack] {
			return fmt.Errorf("duplicate skip directive for stack %q", stack)
		}
		p.exp.isValueComparisonSkipped[stack] = true
	}
	return nil
}

// parseFail consumes the part of an `expect fail` line after the keywords:
// `[on <stacks>] [msg: <substring> | regex: <re>]`.
func (p *expectationsParser) parseFail(body string) error {
	stacks, qualifier, err := parseFailScope(body)
	if err != nil {
		return err
	}
	fail, err := parseFailQualifier(qualifier)
	if err != nil {
		return err
	}

	if stacks == nil {
		if p.exp.fail != nil {
			return fmt.Errorf("eval has two unscoped `expect fail` lines")
		}
		p.exp.fail = &fail
		return nil
	}

	if p.exp.scopedFails == nil {
		p.exp.scopedFails = map[string]failExpectation{}
	}
	for _, stack := range stacks {
		if _, dup := p.exp.scopedFails[stack]; dup {
			return fmt.Errorf("stack %q has two `expect fail` lines", stack)
		}
		p.exp.scopedFails[stack] = fail
	}
	return nil
}

// parseFailScope extracts the optional `on <stacks>` head of an `expect fail` body. It returns the
// names of the stacks, or nil when the body has no scope, and the remainder of the body.
func parseFailScope(body string) (stacks []string, rest string, err error) {
	keyword, scope := cutField(body)
	if keyword != "on" {
		return nil, body, nil
	}
	if scope == "" {
		return nil, "", fmt.Errorf("`expect fail on` requires a stack group (%s) or a quoted stack name", strings.Join(stackGroupNames, ", "))
	}

	return parseStacks(scope)
}

// parseStacks reads the stacks at the start of s: a quoted stack name, or a stack group. It returns
// the names of the stacks and the trimmed remainder of s.
func parseStacks(s string) (stacks []string, rest string, err error) {
	if quoted, ok := strings.CutPrefix(s, `"`); ok {
		stack, rest, ok := strings.Cut(quoted, `"`)
		if !ok {
			return nil, "", fmt.Errorf("unterminated stack name in %q", s)
		}
		if !isKnownStackName(stack) {
			return nil, "", fmt.Errorf("unknown stack %q (known: %s)", stack, strings.Join(stackNames, ", "))
		}
		return []string{stack}, strings.TrimSpace(rest), nil
	}

	group, rest := cutField(s)
	stacks = stacksInGroup(group)
	if stacks == nil {
		return nil, "", fmt.Errorf("unknown stack group %q (use %s, or a quoted stack name)", group, strings.Join(stackGroupNames, ", "))
	}
	return stacks, rest, nil
}

// parseFailQualifier parses the optional `msg: <substring>` or `regex: <re>` of an `expect fail`
// line. Without one, any error satisfies the line.
func parseFailQualifier(s string) (failExpectation, error) {
	var fail failExpectation
	switch {
	case s == "":
		return fail, nil
	case strings.HasPrefix(s, "msg:"):
		fail = failExpectation{kind: failMsg, text: strings.TrimSpace(strings.TrimPrefix(s, "msg:"))}
		if fail.text == "" {
			return fail, fmt.Errorf("`expect fail msg:` requires a message substring")
		}
	case strings.HasPrefix(s, "regex:"):
		fail = failExpectation{kind: failRegex, text: strings.TrimSpace(strings.TrimPrefix(s, "regex:"))}
		if fail.text == "" {
			return fail, fmt.Errorf("`expect fail regex:` requires a regex pattern")
		}
		if _, err := regexp.Compile(fail.text); err != nil {
			return fail, fmt.Errorf("invalid regex in `expect fail`: %w", err)
		}
	default:
		// A typo'd qualifier (e.g. `mesg:`) must not silently degrade to "any error".
		return fail, fmt.Errorf("unsupported `expect fail` qualifier %q (use `msg:` or `regex:`)", s)
	}

	// The other stack directives put the stack last. Here it would become part of the text.
	// A quoted name that is not a stack is kept, because it can be part of a real message.
	if m := reTrailingStacks.FindStringSubmatch(fail.text); m != nil {
		stacks := m[1]
		if name, quoted := strings.CutPrefix(stacks, `"`); !quoted || isKnownStackName(strings.TrimSuffix(name, `"`)) {
			keyword, _, _ := strings.Cut(s, ":")
			return fail, fmt.Errorf("put the stack before the message: expect fail on %s %s: <text>", stacks, keyword)
		}
	}
	return fail, nil
}

// cutField returns the first whitespace-separated field of s and the trimmed remainder.
func cutField(s string) (field, rest string) {
	s = strings.TrimSpace(s)
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimSpace(s[i:])
}

// addLogEntry appends one expected log line to the stream keyed by labels, creating it on first
// use. Streams are compared as a set (see compareStreams), so a linear scan to find the matching
// stream is fine for the handful of expected lines a test script ever has.
func (p *expectationsParser) addLogEntry(labels string, entry expectedLogEntry) {
	for i := range p.exp.streams {
		if p.exp.streams[i].labels == labels {
			p.exp.streams[i].entries = append(p.exp.streams[i].entries, entry)
			return
		}
	}
	p.exp.streams = append(p.exp.streams, expectedStream{labels: labels, entries: []expectedLogEntry{entry}})
}

// get returns the accumulated expectations.
func (p *expectationsParser) get() expectations {
	return p.exp
}

// parseSeriesLine parses a `{labels} p0 p1 ...` result line into labels and expanded samples.
func parseSeriesLine(line string) (labels.Labels, []sample, error) {
	line = strings.TrimSpace(line)

	// Parse series labels.
	if !strings.HasPrefix(line, "{") {
		return labels.EmptyLabels(), nil, fmt.Errorf("expected series line to start with '{'")
	}
	end := strings.IndexByte(line, '}')
	if end < 0 {
		return labels.EmptyLabels(), nil, fmt.Errorf("unterminated label set")
	}
	lbls, err := parseSeriesLabels(line[:end+1])
	if err != nil {
		return labels.EmptyLabels(), nil, err
	}

	// Parse samples.
	samples, err := parseSamples(strings.Fields(line[end+1:]))
	if err != nil {
		return labels.EmptyLabels(), nil, err
	}
	if len(samples) == 0 {
		return labels.EmptyLabels(), nil, fmt.Errorf("series line %q has no sample values", line)
	}
	return lbls, samples, nil
}

// isLogLine reports whether an expectation line starting with '{' is a log-stream result line
// (`{labels} "line" @ <ts>`) rather than a numeric series line (`{labels} p0 p1 ...`). The two
// are unambiguous: no sample token (a float, `_`, `NaN`, `Inf`, or a `x`-expansion) can start
// with a quote.
func isLogLine(line string) bool {
	_, rest, ok := strings.Cut(line, "}")
	if !ok {
		return false
	}
	rest = strings.TrimSpace(rest)
	return strings.HasPrefix(rest, `"`) || strings.HasPrefix(rest, "`")
}

// parseLogLine parses an expected log-stream result line:
// `{labels} "line" @ <ts> [metadata key="value" ...] [parsed key="value" ...]` (or a
// backtick-delimited raw line). Mirrors the `load` line format (selector, quoted line, timestamp,
// metadata), minus the load-only `[repeat ...]` clause and plus the result-only `[parsed ...]`.
func parseLogLine(line string) (labels.Labels, expectedLogEntry, error) {
	var none expectedLogEntry

	line = strings.TrimSpace(line)
	end := strings.IndexByte(line, '}')
	if end < 0 {
		return labels.EmptyLabels(), none, fmt.Errorf("unterminated label set")
	}
	lbls, err := parseSeriesLabels(line[:end+1])
	if err != nil {
		return labels.EmptyLabels(), none, err
	}

	text, rest, err := splitQuoted(line[end+1:])
	if err != nil {
		return labels.EmptyLabels(), none, err
	}

	m := reAt.FindStringSubmatch(rest)
	if m == nil {
		return labels.EmptyLabels(), none, fmt.Errorf("missing '@ <ts>' timestamp")
	}
	ts, err := time.ParseDuration(m[1])
	if err != nil {
		return labels.EmptyLabels(), none, fmt.Errorf("invalid timestamp %q: %w", m[1], err)
	}
	rest = rest[len(m[0]):]

	// Consume the optional '[metadata key="value" ...]' clause.
	metadata, rest, err := parseMetadata(rest)
	if err != nil {
		return labels.EmptyLabels(), none, err
	}

	// Consume the optional '[parsed key="value" ...]' clause.
	parsed, rest, err := parseParsed(rest)
	if err != nil {
		return labels.EmptyLabels(), none, err
	}

	if leftover := strings.TrimSpace(rest); leftover != "" {
		return labels.EmptyLabels(), none, fmt.Errorf("unexpected content after log line: %q", leftover)
	}
	return lbls, expectedLogEntry{
		ts:       ts,
		line:     text,
		metadata: sortedLabels(metadata),
		parsed:   sortedLabels(parsed),
	}, nil
}

// sortedLabels canonicalizes a categorized label set into sorted order, so an expectation and a
// result compare independently of the order their pairs are written or returned in. Note that when
// encoded in JSON, the order of labels is not guaranteed, so there is no meaningful output order from
// the query frontend and sorting before comparing is valid. direct engine output may be assertable
func sortedLabels(categorized []logproto.LabelAdapter) labels.Labels {
	b := labels.NewScratchBuilder(len(categorized))
	for _, l := range categorized {
		b.Add(l.Name, l.Value)
	}
	b.Sort()
	return b.Labels()
}

func parseSeriesLabels(s string) (labels.Labels, error) {
	if strings.TrimSpace(s) == "{}" {
		return labels.EmptyLabels(), nil
	}
	// Unlike syntax.ParseLabels, ParseMetric keeps empty-value labels instead of dropping
	// them with WithoutEmpty(). A query result can carry a label with an empty value
	// (e.g. a json expression whose path is missing sets `age=""`), and a test must
	// assert `{age=""}` as distinct from an absent `age`.
	return syntax.ParseMetric(s)
}

// parseSamples expands a series of tokens (`5`, `_`, `NaN`, `2+3x4`, `2-1x4`, `2x4`) into samples.
func parseSamples(tokens []string) ([]sample, error) {
	var out []sample
	for _, tok := range tokens {
		if tok == "_" {
			out = append(out, sample{present: false})
			continue
		}
		if idx := strings.IndexByte(tok, 'x'); idx >= 0 {
			expanded, err := expandSamples(tok, idx)
			if err != nil {
				return nil, err
			}
			out = append(out, expanded...)
			continue
		}
		v, err := parseFloat(tok)
		if err != nil {
			return nil, err
		}
		out = append(out, sample{present: true, value: v})
	}
	return out, nil
}

// expandSamples handles the `<base>[±<step>]x<count>` repetition, producing count+1 samples.
func expandSamples(tok string, xIdx int) ([]sample, error) {
	head, tail := tok[:xIdx], tok[xIdx+1:]
	count, err := strconv.Atoi(tail)
	if err != nil {
		return nil, fmt.Errorf("invalid repeat count in %q: %w", tok, err)
	}
	if count < 0 {
		return nil, fmt.Errorf("negative repeat count in %q", tok)
	}
	base, step := head, "0"
	if plus := strings.LastIndexByte(head, '+'); plus > 0 {
		base, step = head[:plus], head[plus+1:]
	} else if minus := strings.LastIndexByte(head, '-'); minus > 0 {
		base, step = head[:minus], head[minus:] // keep the sign
	}
	b, err := parseFloat(base)
	if err != nil {
		return nil, fmt.Errorf("invalid base in %q: %w", tok, err)
	}
	s, err := parseFloat(step)
	if err != nil {
		return nil, fmt.Errorf("invalid step in %q: %w", tok, err)
	}
	out := make([]sample, 0, count+1)
	for i := 0; i <= count; i++ {
		out = append(out, sample{present: true, value: b + float64(i)*s})
	}
	return out, nil
}

func parseFloat(value string) (float64, error) {
	switch value {
	case "NaN":
		return math.NaN(), nil
	case "+Inf", "Inf":
		return math.Inf(1), nil
	case "-Inf":
		return math.Inf(-1), nil
	}
	return strconv.ParseFloat(value, 64)
}

// stripComment removes a trailing `# ...` comment, ignoring `#` inside "..." or `...` quotes.
func stripComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '`':
			quote = c
		case c == '#':
			return strings.TrimRight(line[:i], " \t")
		}
	}
	return line
}
