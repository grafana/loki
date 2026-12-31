package syntax

import (
	"regexp"
	"slices"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/logql/log"
)

// The properties in this file compare how a query evaluates with a second way to get the same answer.

// MARK: Regex filters

// regexLines are the lines that checkRegexFilters filters. Each regex with a known bug has a line here
// that shows it.
var regexLines = []string{
	"", " ",
	"info: all good", "error: disk full", "errno 5", "err", "errors", "ERROR", "warn",
	"GET /foo", "POST /bar", "status=200", "status=302", "status=404", "status=",
	"foo", "foobar", "foo bar", "foo-bar", "foo|bar", "foo\nbar", "fo", "FOO BAR", "barfoo", "a foo b",
	"fooab", "foocd", "fooabcd", "foocdab", "foo ab cd",
	"level=warn", "level=error", "level=ERROR", "LEVEL=warn", "LEVEL=ERROR", "level=", "level=info",
	"kelvin", "KELVIN", "300\u212Aelvin",
	"foo bar baz", "baz", "blip", "flip", "flap", "#", "`.`", "x", "xyz", "123",
}

// regexLabelValues are the label values that checkRegexFilters filters.
var regexLabelValues = []string{
	"", "api", "api-v2", "api-gateway", "my-api", "err", "error", "xerr", "xerror", "errors",
	"foo", "foobar", "a foo", "a foo b", "fo bar", "fobar", "FOO", "FOOBAR", "bar",
	"alpha", "prealpha", "al", "ERROR", "Exception", "x", "xy", "yx", "b", "bc", "ab", "UNSET", "`.`", "1",
}

// checkRegexFilters checks that each regex line filter and each regex label filter of expr keeps the
// lines that Go's regexp keeps.
func checkRegexFilters(t propT, _ propOps, expr Expr) {
	t.Helper()

	for _, f := range regexLineFilters(expr) {
		_, err := regexp.Compile(f.Match)
		_, pipelineErr := lineFilterPipeline(f)
		require.Equal(t, err == nil, pipelineErr == nil, "regex %q: Go error %v, pipeline error %v", f.Match, err, pipelineErr)
		if err != nil {
			continue
		}
		for _, line := range regexLines {
			kept, want := lineFilterKeeps(t, f, line)
			require.Equal(t, want, kept, "line filter %s %q on line %q", f.Ty, f.Match, line)
		}
	}
	for _, m := range regexLabelMatchers(expr) {
		for _, value := range regexLabelValues {
			kept, want := labelFilterKeeps(t, m, value)
			require.Equal(t, want, kept, "label filter %s on value %q", m, value)
		}
	}
}

func lineFilterPipeline(f LineFilter) (log.Pipeline, error) {
	return newPipelineExpr(newMatcherExpr(nil), MultiStageExpr{&LineFilterExpr{LineFilter: f}}).Pipeline()
}

// lineFilterKeeps reports whether a pipeline with the regex line filter f keeps line, and whether it
// should. A line filter matches any part of the line.
func lineFilterKeeps(t propT, f LineFilter, line string) (kept, want bool) {
	t.Helper()
	pipeline, err := lineFilterPipeline(f)
	require.NoError(t, err)
	_, _, kept = pipeline.ForStream(labels.EmptyLabels()).ProcessString(0, line, log.UnsafeLabels{})
	return kept, regexp.MustCompile(f.Match).MatchString(line) == (f.Ty == log.LineMatchRegexp)
}

// labelFilterKeeps reports whether a pipeline with the regex label filter m keeps a line whose label
// has value, and whether it should. A label filter matches the whole value.
func labelFilterKeeps(t propT, m *labels.Matcher, value string) (kept, want bool) {
	t.Helper()
	// The name does not matter to the comparison, but a stream cannot carry an error label.
	filter := log.NewStringLabelFilter(labels.MustNewMatcher(m.Type, "x", m.Value))
	pipeline, err := newPipelineExpr(newMatcherExpr(nil), MultiStageExpr{&LabelFilterExpr{LabelFilterer: filter}}).Pipeline()
	require.NoError(t, err)
	_, _, kept = pipeline.ForStream(labels.FromStrings("x", value)).ProcessString(0, "line", log.UnsafeLabels{})
	return kept, regexp.MustCompile("^(?:"+m.Value+")$").MatchString(value) == (m.Type == labels.MatchRegexp)
}

// regexLineFilters returns the regex line filters of expr, with each `or` alternative on its own.
func regexLineFilters(expr Expr) []LineFilter {
	var out []LineFilter
	expr.Walk(func(e Expr) bool {
		if f, ok := e.(*LineFilterExpr); ok && f.Op == "" && (f.Ty == log.LineMatchRegexp || f.Ty == log.LineMatchNotRegexp) {
			out = append(out, f.LineFilter)
		}
		return true
	})
	return out
}

// regexLabelMatchers returns the matchers of the regex label filters of expr, including the ones after
// an unwrap.
func regexLabelMatchers(expr Expr) []*labels.Matcher {
	var out []*labels.Matcher
	var add func(f log.LabelFilterer)
	add = func(f log.LabelFilterer) {
		var m *labels.Matcher
		switch f := f.(type) {
		case *log.BinaryLabelFilter:
			add(f.Left)
			add(f.Right)
			return
		case *log.LineFilterLabelFilter:
			m = f.Matcher
		case *log.StringLabelFilter:
			m = f.Matcher
		case *log.NoopLabelFilter:
			m = f.Matcher
		case *log.BytesLabelFilter, *log.DurationLabelFilter, *log.NumericLabelFilter, *log.IPLabelFilter:
			// These filters hold no regex.
		}
		if m != nil && (m.Type == labels.MatchRegexp || m.Type == labels.MatchNotRegexp) {
			out = append(out, m)
		}
	}
	expr.Walk(func(e Expr) bool {
		switch e := e.(type) {
		case *LabelFilterExpr:
			add(e.LabelFilterer)
		case *LogRangeExpr:
			if e.Unwrap != nil {
				for _, f := range e.Unwrap.PostFilters {
					add(f)
				}
			}
		}
		return true
	})
	return out
}

// TestRegexFilters_DotOnANewline compares filters with Go's regexp on a value that holds a newline,
// which a dot does not match. The simplifier turns `.*` and `.+` into filters that ignore the newline,
// so the answer depends on whether a regex is simple enough. These cases are apart from
// checkRegexFilters, because every filter with a leading or trailing `.*` has the bug.
//
// A stream selector matches a newline with a dot. So a fix can also make the other cases keep the line.
func TestRegexFilters_DotOnANewline(t *testing.T) {
	const value = "foo\nbar"
	line := func(match, line string) func(*testing.T) (bool, bool) {
		return func(t *testing.T) (bool, bool) {
			return lineFilterKeeps(t, LineFilter{Ty: log.LineMatchRegexp, Match: match}, line)
		}
	}
	label := func(match string) func(*testing.T) (bool, bool) {
		return func(t *testing.T) (bool, bool) {
			return labelFilterKeeps(t, labels.MustNewMatcher(labels.MatchRegexp, "x", match), value)
		}
	}
	for name, tc := range map[string]struct {
		keeps    func(*testing.T) (kept, want bool)
		knownBug bool
	}{
		"line, some character":       {keeps: line(".+", "\n"), knownBug: true},
		"line, wildcard in between":  {keeps: line("foo.*bar", value)},
		"label, anything":            {keeps: label(".*"), knownBug: true},
		"label, some character":      {keeps: label(".+"), knownBug: true},
		"label, wildcard at the end": {keeps: label("foo.*"), knownBug: true},
		"label, wildcard around":     {keeps: label(".*foo.*"), knownBug: true},
		"label, wildcard in between": {keeps: label("foo.*bar")},
	} {
		t.Run(name, func(t *testing.T) {
			kept, want := tc.keeps(t)
			if tc.knownBug {
				require.NotEqual(t, want, kept, "the filter now agrees with Go's regexp: remove knownBug")
				return
			}
			require.Equal(t, want, kept)
		})
	}
}

// MARK: Parser hints

// hintedExtraction is a log range of a metric query, with the extractor that the engine runs and the
// labels that the query keeps of each sample.
type hintedExtraction struct {
	hinted, unhinted func() (log.SampleExtractor, error)
	grouping         *Grouping
	// dropped is the label that the unhinted extractor removes, because the sample value comes from it.
	dropped string
}

// hintedExtractions returns the extractions of expr. The parsers get no hints when an aggregation has
// no grouping, so the unhinted extractor is the same range aggregation without its grouping.
func hintedExtractions(expr Expr) []hintedExtraction {
	var out []hintedExtraction
	pushedDown := map[*RangeAggregationExpr]bool{}

	addRange := func(r *RangeAggregationExpr, hinted func() (log.SampleExtractor, error), grouping *Grouping) {
		ungrouped := *r
		ungrouped.Grouping = nil
		if r.Operation == OpRangeTypeAbsent {
			// absent_over_time never keeps a label, so it has hints without a grouping. These
			// operations extract the same samples.
			grouping = &Grouping{}
			ungrouped.Operation = OpRangeTypeCount
			if r.Left.Unwrap != nil {
				ungrouped.Operation = OpRangeTypeSum
			}
		}
		x := hintedExtraction{hinted: hinted, unhinted: ungrouped.Extractor, grouping: grouping}
		if r.Left.Unwrap != nil {
			x.dropped = r.Left.Unwrap.Identifier
		}
		out = append(out, x)
	}

	expr.Walk(func(e Expr) bool {
		switch e := e.(type) {
		case *VectorAggregationExpr:
			if e.CanInjectVectorGrouping() {
				r := e.Left.(*RangeAggregationExpr)
				pushedDown[r] = true
				addRange(r, e.Extractor, e.Grouping)
			}
		case *RangeAggregationExpr:
			if !pushedDown[e] {
				addRange(e, e.Extractor, e.Grouping)
			}
		case *LabelAggregationExpr:
			ungrouped := *e
			ungrouped.Grouping = nil
			out = append(out, hintedExtraction{hinted: e.Extractor, unhinted: ungrouped.Extractor, grouping: e.Grouping, dropped: e.Label})
		}
		return true
	})
	return out
}

// kept returns the labels of a sample that the query keeps, without the empty ones. __error__ is
// always kept, because it fails the query.
func (x hintedExtraction) kept(lbs labels.Labels) map[string]string {
	out := map[string]string{}
	lbs.Range(func(l labels.Label) {
		if l.Value == "" || l.Name == x.dropped || l.Name == logqlerr.ErrorDetailsLabel {
			return
		}
		if l.Name == logqlerr.ErrorLabel || x.grouping == nil || slices.Contains(x.grouping.Groups, l.Name) != x.grouping.Without {
			out[l.Name] = l.Value
		}
	})
	return out
}

// hintEntries are the log entries that checkParserHints extracts samples from.
var hintEntries = []struct {
	stream, metadata labels.Labels
	line             string
}{
	{labels.FromStrings("app", "a"), labels.EmptyLabels(), `{"foo":"bar","bar":"10ms","lvl":"error","level":"error","status":"200","status_code":"404","latency":"300ms","duration":"2s","d":"5","e":"3","pod":"p","method":"GET","addr":"10.0.0.1","size":"5KiB","v":"1","msg":"ok","remote_user":"ann","nested":{"foo":"deep"},"foo-bar":"dash"}`},
	{labels.FromStrings("app", "a"), labels.EmptyLabels(), `foo=bar bar=10ms lvl=error level=error status=200 status_code=404 latency=300ms duration=2s d=5 e=3 pod=p method=GET addr=10.0.0.1 size=5KiB v=1 msg=ok remote_user=ann somefield=bar`},
	{labels.FromStrings("app", "a", "foo", "stream", "level", "info"), labels.EmptyLabels(), `{"foo":"bar","level":"error","d":"5"}`},
	{labels.FromStrings("app", "a", "foo", "stream", "level", "info"), labels.EmptyLabels(), `foo=bar level=error d=5`},
	{labels.FromStrings("app", "a"), labels.FromStrings("foo", "metadata", "d", "9"), `{"foo":"bar","d":"5"}`},
	{labels.FromStrings("app", "a"), labels.FromStrings("foo", "metadata", "d", "9"), `foo=bar d=5`},
	{labels.FromStrings("app", "a"), labels.EmptyLabels(), `{"_entry":"packed","foo":"bar","d":"5"}`},
	{labels.FromStrings("app", "a"), labels.EmptyLabels(), `foo bar buzz`},
	{labels.FromStrings("app", "a"), labels.EmptyLabels(), ``},
	{labels.FromStrings("app", "a"), labels.EmptyLabels(), `{"foo":"bar","d":"5","broken`},
}

// checkParserHints checks that each extraction of expr gives the same samples with and without parser
// hints. The hints tell a parser which labels a metric query needs, so a hint that misses one changes
// the result.
func checkParserHints(t propT, _ propOps, expr Expr) {
	t.Helper()

	for _, x := range hintedExtractions(expr) {
		hinted, err := x.hinted()
		unhinted, unhintedErr := x.unhinted()
		require.Equal(t, err == nil, unhintedErr == nil, "hinted error %v, unhinted error %v", err, unhintedErr)
		if err != nil {
			continue
		}
		for _, en := range hintEntries {
			got, ok := hinted.ForStream(en.stream).ProcessString(0, en.line, log.UnsafeLabels{UnsafeData: en.metadata})
			want, wantOK := unhinted.ForStream(en.stream).ProcessString(0, en.line, log.UnsafeLabels{UnsafeData: en.metadata})
			require.Equal(t, wantOK, ok, "stream %s line %q: extracts a sample", en.stream, en.line)
			if !ok {
				continue
			}
			require.Equal(t, x.kept(want.Labels.Labels()), x.kept(got.Labels.Labels()), "stream %s line %q: labels", en.stream, en.line)
			require.Equal(t, want.Value, got.Value, "stream %s line %q: value", en.stream, en.line)
		}
	}
}
