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
			body += "\npretty:\n" + dumpPretty(expr)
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

// corpusProperties lists the properties checked for every valid entry, in
// subtest order.
var corpusProperties = []struct {
	name  string
	check func(t propT, expr Expr)
}{
	{corpus.PropStringRoundTrip, func(t propT, expr Expr) {
		reparsed, err := ParseExpr(expr.String())
		require.NoError(t, err)
		requireSameExpr(t, expr, reparsed)
	}},
	{corpus.PropPrettyRoundTrip, func(t propT, expr Expr) {
		reparsed, err := ParseExpr(Prettify(expr))
		require.NoError(t, err)
		requireSameExpr(t, expr, reparsed)
	}},
	{corpus.PropPrettyIdempotent, func(t propT, expr Expr) {
		pretty := Prettify(expr)
		reparsed, err := ParseExpr(pretty)
		require.NoError(t, err)
		require.Equal(t, pretty, Prettify(reparsed))
	}},
	{corpus.PropCloneEqual, func(t propT, expr Expr) {
		cloned, err := Clone[Expr](expr)
		require.NoError(t, err)
		requireSameExpr(t, expr, cloned)
	}},
}

// requireSameExpr is AssertExpressions over a propT.
func requireSameExpr(t propT, expected, actual Expr) {
	t.Helper()
	require.EqualExportedValues(t,
		removeFastRegexMatcherFromExpr(expected),
		removeFastRegexMatcherFromExpr(actual),
		"%s\n!=\n%s", expected, actual)
}

// runProperty skips the named property when the entry lists it in Skips, and
// otherwise checks it against the parsed entry.
func runProperty(t propT, e corpus.Entry, name string, check func(t propT, expr Expr)) {
	t.Helper()
	if reason, ok := e.Skips[name]; ok {
		t.Skipf("%s", reason)
		return
	}
	expr, err := ParseExpr(e.Query)
	require.NoError(t, err)
	check(t, expr)
}

func checkProperties(t *testing.T, e corpus.Entry) {
	t.Helper()
	for _, p := range corpusProperties {
		t.Run(p.name, func(t *testing.T) { runProperty(t, e, p.name, p.check) })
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

func TestCorpus_SkipsNeedARealProperty(t *testing.T) {
	known := map[string]bool{}
	for _, p := range corpusProperties {
		known[p.name] = true
	}
	require.Equal(t, map[string]bool{
		corpus.PropStringRoundTrip:  true,
		corpus.PropPrettyRoundTrip:  true,
		corpus.PropPrettyIdempotent: true,
		corpus.PropCloneEqual:       true,
	}, known)
	for _, e := range loadCorpus(t) {
		for prop := range e.Skips {
			require.Contains(t, known, prop, "%s/%s", e.File, e.Name)
		}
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

func (r *recorder) run(e corpus.Entry, name string, check func(propT, Expr)) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(stopRun); !ok {
				panic(p)
			}
		}
	}()
	runProperty(r, e, name, check)
}

// brokenExpr wraps a valid expression and misbehaves in one method.
type brokenExpr struct {
	Expr
	str    string
	pretty string
	accept Expr
}

func (b brokenExpr) String() string {
	if b.str != "" {
		return b.str
	}
	return b.Expr.String()
}

func (b brokenExpr) Pretty(level int) string {
	if b.pretty != "" {
		return b.pretty
	}
	return b.Expr.Pretty(level)
}

func (b brokenExpr) Accept(v RootVisitor) {
	if b.accept != nil {
		b.accept.Accept(v)
		return
	}
	b.Expr.Accept(v)
}

func TestCorpus_PropertiesDetectBreakage(t *testing.T) {
	good := `{app="a"}`
	base := MustParseExpr(good)
	other := MustParseExpr(`{app="b"}`)

	cases := []struct {
		name   string
		prop   string
		expr   Expr
		failed bool
	}{
		{"string unparsable", corpus.PropStringRoundTrip, brokenExpr{Expr: base, str: "{"}, true},
		{"string differs", corpus.PropStringRoundTrip, brokenExpr{Expr: base, str: `{app="b"}`}, true},
		{"pretty differs", corpus.PropPrettyRoundTrip, brokenExpr{Expr: base, pretty: `{app="b"}`}, true},
		{"pretty not a fixed point", corpus.PropPrettyIdempotent, brokenExpr{Expr: base, pretty: good + " "}, true},
		{"clone differs", corpus.PropCloneEqual, brokenExpr{Expr: base, accept: other}, true},
		{"intact", corpus.PropStringRoundTrip, base, false},
	}
	checks := map[string]func(propT, Expr){}
	for _, p := range corpusProperties {
		checks[p.name] = p.check
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &recorder{}
			r.run(corpus.Entry{Query: good, Valid: true}, c.prop, func(pt propT, _ Expr) { checks[c.prop](pt, c.expr) })
			require.Equal(t, c.failed, r.failed)
			require.Empty(t, r.skipped)
		})
	}

	t.Run("skip", func(t *testing.T) {
		r := &recorder{}
		e := corpus.Entry{Query: good, Valid: true, Skips: map[string]string{corpus.PropCloneEqual: "known gap"}}
		r.run(e, corpus.PropCloneEqual, func(propT, Expr) { t.Fatal("skipped property ran") })
		require.Equal(t, "known gap", r.skipped)
		require.False(t, r.failed)
	})
}
