package syntax

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logql/internal/corpus"
)

func loadCorpus(t *testing.T) []corpus.Entry {
	t.Helper()
	entries, err := corpus.LoadDir(corpus.DefaultDir())
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	return entries
}

func TestCorpus_ValidityMatchesDeclaration(t *testing.T) {
	for _, e := range loadCorpus(t) {
		t.Run(e.File+"/"+e.Name, func(t *testing.T) {
			_, err := ParseExpr(e.Query)
			if e.Valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// corpusSections builds the golden sections for each corpus file, keyed by file
// name, in the order LoadDir returns them.
func corpusSections(t *testing.T, entries []corpus.Entry) (files []string, sections map[string][]corpus.Section) {
	t.Helper()
	setMaxChars(t, corpusWidth)
	sections = map[string][]corpus.Section{}
	for _, e := range entries {
		if _, ok := sections[e.File]; !ok {
			files = append(files, e.File)
		}
		body := "tokens:\n"
		if toks := dumpTokens(e.Query); toks != "" {
			body += toks + "\n"
		}
		body += "result:\n" + dumpResult(e.Query)
		if e.Valid {
			expr, err := ParseExpr(e.Query)
			require.NoError(t, err)
			body += "\npretty:\n" + dumpPretty(expr) + "\nast:\n" + dumpAST(expr)
		}
		sections[e.File] = append(sections[e.File], corpus.Section{Name: e.Name, Body: body})
	}
	return files, sections
}

func TestCorpus_Golden(t *testing.T) {
	files, sections := corpusSections(t, loadCorpus(t))
	for _, file := range files {
		golden := filepath.Join(corpus.DefaultDir(), strings.TrimSuffix(file, ".logql")+".golden")
		corpus.CheckGolden(t, golden, sections[file])
	}
}

func TestCorpus_GoldenIsDeterministic(t *testing.T) {
	entries := loadCorpus(t)
	files1, sections1 := corpusSections(t, entries)
	files2, sections2 := corpusSections(t, entries)
	require.Equal(t, files1, files2)
	require.Equal(t, sections1, sections2)
}

// propT is the subset of *testing.T that a corpus property needs, so that a
// property can be run against a recorder in tests.
type propT interface {
	require.TestingT
	Helper()
	Skipf(format string, args ...any)
}

// propOps are the operations a property exercises. Tests replace one to inject
// a fault into that operation alone.
type propOps struct {
	str    func(Expr) string
	pretty func(Expr) string
	clone  func(Expr) (Expr, error)
}

var realOps = propOps{
	str:    Expr.String,
	pretty: Prettify,
	clone:  Clone[Expr],
}

// corpusWidth is the MaxCharsPerLine the goldens and the standard properties
// are computed at. corpusNarrowWidth is small enough to force Prettify to split.
const (
	corpusWidth       = 100
	corpusNarrowWidth = 20
)

func checkPrettyRoundTrip(t propT, ops propOps, expr Expr) {
	reparsed, err := ParseExpr(ops.pretty(expr))
	require.NoError(t, err)
	requireSameExpr(t, expr, reparsed)
}

func checkPrettyIdempotent(t propT, ops propOps, expr Expr) {
	pretty := ops.pretty(expr)
	reparsed, err := ParseExpr(pretty)
	require.NoError(t, err)
	require.Equal(t, pretty, ops.pretty(reparsed))
}

// corpusProperties lists the properties checked for every valid entry, in
// subtest order. width is the MaxCharsPerLine each runs under.
var corpusProperties = []struct {
	name  string
	width int
	check func(t propT, ops propOps, expr Expr)
}{
	{corpus.PropStringRoundTrip, corpusWidth, func(t propT, ops propOps, expr Expr) {
		reparsed, err := ParseExpr(ops.str(expr))
		require.NoError(t, err)
		requireSameExpr(t, expr, reparsed)
	}},
	{corpus.PropPrettyRoundTrip, corpusWidth, checkPrettyRoundTrip},
	{corpus.PropPrettyIdempotent, corpusWidth, checkPrettyIdempotent},
	{corpus.PropPrettyRoundTripNarrow, corpusNarrowWidth, checkPrettyRoundTrip},
	{corpus.PropPrettyIdempotentNarrow, corpusNarrowWidth, checkPrettyIdempotent},
	{corpus.PropCloneEqual, corpusWidth, func(t propT, ops propOps, expr Expr) {
		cloned, err := ops.clone(expr)
		require.NoError(t, err)
		requireSameExpr(t, expr, cloned)
		// The clone is AST-to-AST, so it must also keep the unexported fields
		// that EqualExportedValues skips.
		require.Equal(t, expr.String(), cloned.String())
	}},
	{corpus.PropRegexMatchesGo, corpusWidth, checkRegexFilters},
	{corpus.PropParserHintsEqual, corpusWidth, checkParserHints},
}

// requireSameExpr is AssertExpressions over a propT.
func requireSameExpr(t propT, expected, actual Expr) {
	t.Helper()
	require.EqualExportedValues(t,
		removeFastRegexMatcherFromExpr(expected),
		removeFastRegexMatcherFromExpr(actual),
		"%s\n!=\n%s", expected, actual)
}

// runProperty checks the named property against the parsed entry. A skip
// marker records a known failure, so a skipped property still runs: it is
// skipped while it fails, and fails once it passes, which says the marker is
// stale.
func runProperty(t propT, e corpus.Entry, name string, check func(t propT, ops propOps, expr Expr)) {
	t.Helper()
	expr, err := ParseExpr(e.Query)
	require.NoError(t, err)
	reason, skipped := e.Skips[name]
	if !skipped {
		check(t, realOps, expr)
		return
	}
	var r recorder
	r.try(func() { check(&r, realOps, expr) })
	if !r.failed {
		t.Errorf("%s now passes; remove its skip marker (%s)", name, reason)
		return
	}
	t.Skipf("%s", reason)
}

func checkProperties(t *testing.T, e corpus.Entry) {
	t.Helper()
	for _, p := range corpusProperties {
		t.Run(p.name, func(t *testing.T) {
			setMaxChars(t, p.width)
			runProperty(t, e, p.name, p.check)
		})
	}
}

func TestCorpus_Properties(t *testing.T) {
	for _, e := range loadCorpus(t) {
		if !e.Valid {
			continue
		}
		t.Run(e.File+"/"+e.Name, func(t *testing.T) { checkProperties(t, e) })
	}
}

// Parse rejects a skip marker for a property the corpus package does not know.
// This test closes the other direction: every property it knows is checked.
func TestCorpus_EveryKnownPropertyIsChecked(t *testing.T) {
	var checked []string
	for _, p := range corpusProperties {
		checked = append(checked, p.name)
	}
	require.ElementsMatch(t, corpus.KnownProps(), checked)
}

// The width of a property is only a field of corpusProperties. This keeps the
// narrow properties narrow enough to split a line, and the others not.
func TestCorpus_NarrowPropertiesSplitLines(t *testing.T) {
	const query = `{app="a"} |= "aaaaaaaaaaaaaaaa" |= "bbbbbbbbbbbbbbbb"`
	for _, p := range corpusProperties {
		t.Run(p.name, func(t *testing.T) {
			setMaxChars(t, p.width)
			split := strings.Contains(Prettify(MustParseExpr(query)), "\n")
			require.Equal(t, strings.HasSuffix(p.name, "_narrow"), split)
		})
	}
}

// recorder is a propT that records the outcome instead of failing the test.
type recorder struct {
	failed  bool
	skipped string
}

type stopRun struct{}

func (r *recorder) Helper()                  {}
func (r *recorder) Errorf(string, ...any)    { r.failed = true }
func (r *recorder) FailNow()                 { r.failed = true; panic(stopRun{}) }
func (r *recorder) Skipf(f string, a ...any) { r.skipped = fmt.Sprintf(f, a...) }

// try runs f, and stops it at the first failed requirement.
func (r *recorder) try(f func()) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(stopRun); !ok {
				panic(p)
			}
		}
	}()
	f()
}

func (r *recorder) run(e corpus.Entry, name string, check func(propT, Expr)) {
	r.try(func() {
		runProperty(r, e, name, func(pt propT, _ propOps, expr Expr) { check(pt, expr) })
	})
}

func TestCorpus_PropertiesDetectBreakage(t *testing.T) {
	setMaxChars(t, corpusWidth)
	const good = `{app="a"}`
	const other = `{app="b"}`
	bad := func(s string) func(Expr) string { return func(Expr) string { return s } }

	cases := []struct {
		name  string
		prop  string
		fault func(*propOps)
	}{
		{"string unparsable", corpus.PropStringRoundTrip, func(o *propOps) { o.str = bad("{") }},
		{"string differs", corpus.PropStringRoundTrip, func(o *propOps) { o.str = bad(other) }},
		{"pretty differs", corpus.PropPrettyRoundTrip, func(o *propOps) { o.pretty = bad(other) }},
		{"pretty not a fixed point", corpus.PropPrettyIdempotent, func(o *propOps) {
			// The first call pads its output; the call on the reparse does not.
			calls := 0
			o.pretty = func(e Expr) string {
				calls++
				if calls == 1 {
					return Prettify(e) + " "
				}
				return Prettify(e)
			}
		}},
		{"clone differs", corpus.PropCloneEqual, func(o *propOps) {
			o.clone = func(Expr) (Expr, error) { return MustParseExpr(other), nil }
		}},
	}
	checks := map[string]func(propT, propOps, Expr){}
	for _, p := range corpusProperties {
		checks[p.name] = p.check
	}
	run := func(prop string, ops propOps) *recorder {
		r := &recorder{}
		r.run(corpus.Entry{Query: good, Valid: true}, prop, func(pt propT, expr Expr) { checks[prop](pt, ops, expr) })
		return r
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ops := realOps
			require.False(t, run(c.prop, ops).failed, "property fails without the fault")
			c.fault(&ops)
			r := run(c.prop, ops)
			require.True(t, r.failed, "property accepted the fault")
			require.Empty(t, r.skipped)
		})
	}

	skipEntry := corpus.Entry{Query: good, Valid: true, Skips: map[string]string{corpus.PropCloneEqual: "known gap"}}

	t.Run("skip of a failing property", func(t *testing.T) {
		r := &recorder{}
		r.run(skipEntry, corpus.PropCloneEqual, func(pt propT, _ Expr) { require.Fail(pt, "known gap") })
		require.Equal(t, "known gap", r.skipped)
		require.False(t, r.failed)
	})

	t.Run("skip of a passing property is stale", func(t *testing.T) {
		r := &recorder{}
		r.run(skipEntry, corpus.PropCloneEqual, func(propT, Expr) {})
		require.True(t, r.failed)
		require.Empty(t, r.skipped)
	})
}

func TestCorpus_EveryThemeFileHasAGolden(t *testing.T) {
	dir := corpus.DefaultDir()
	bases := func(ext string) map[string]bool {
		files, err := filepath.Glob(filepath.Join(dir, "*"+ext))
		require.NoError(t, err)
		out := map[string]bool{}
		for _, f := range files {
			out[strings.TrimSuffix(filepath.Base(f), ext)] = true
		}
		return out
	}
	themes, goldens := bases(".logql"), bases(".golden")
	require.NotEmpty(t, themes, "no .logql files in %s", dir)

	for base := range themes {
		require.Contains(t, goldens, base, "%s.logql has no %s.golden", base, base)
	}
	for base := range goldens {
		require.Contains(t, themes, base, "%s.golden has no %s.logql (stale golden)", base, base)
	}
}

// tokensNoValidQueryHolds are the entries of the lexer tables that no valid query can hold.
var tokensNoValidQueryHolds = map[string]string{
	".": "no grammar rule takes a dot",
	"[": "the lexer reads a range such as [1m] as one RANGE token",
	"]": "the lexer reads a range such as [1m] as one RANGE token",
}

// TestCorpus_ValidEntriesHoldEveryToken checks that every keyword, operator, function and parser flag
// of the lexer is in some valid entry. A function that only invalid entries name is parsed by none of
// the tests that read the corpus.
func TestCorpus_ValidEntriesHoldEveryToken(t *testing.T) {
	seen, seenFlags := map[int]bool{}, map[string]bool{}
	for _, e := range loadCorpus(t) {
		if !e.Valid {
			continue
		}
		l := &lexer{}
		l.Init(strings.NewReader(e.Query))
		var lval syntaxSymType
		for tok := l.Lex(&lval); tok != 0; tok = l.Lex(&lval) {
			seen[tok] = true
			if tok == FUNCTION_FLAG {
				seenFlags[lval.str] = true
			}
		}
	}

	for _, table := range []map[string]int{tokens, functionTokens} {
		for text, tok := range table {
			reason, exempt := tokensNoValidQueryHolds[text]
			if exempt {
				require.False(t, seen[tok], "a valid entry now holds %q: remove it from tokensNoValidQueryHolds (%s)", text, reason)
				continue
			}
			require.True(t, seen[tok], "no valid entry holds %q", text)
		}
	}
	for flag := range parserFlags {
		require.True(t, seenFlags[flag], "no valid entry holds %q", flag)
	}
}

// TestCorpus_ContainsEveryParseTestCase checks that each hand-written case in
// ParseTestCases is also a corpus entry, with the same validity.
func TestCorpus_ContainsEveryParseTestCase(t *testing.T) {
	byQuery := map[string]corpus.Entry{}
	for _, e := range loadCorpus(t) {
		byQuery[e.Query] = e
	}

	seen := map[string]int{}
	for i, tc := range ParseTestCases {
		first, dup := seen[tc.in]
		require.False(t, dup, "ParseTestCases[%d] repeats ParseTestCases[%d]: %q", i, first, tc.in)
		seen[tc.in] = i

		e, ok := byQuery[tc.in]
		require.True(t, ok, "ParseTestCases[%d] is missing from the corpus: %q", i, tc.in)
		require.Equal(t, tc.err == nil, e.Valid, "ParseTestCases[%d] validity: %q", i, tc.in)
	}
}
