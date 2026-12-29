package syntax

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_isFunction(t *testing.T) {
	tests := []struct {
		next string
		want bool
	}{
		{"   (", true},
		{"(", true},
		{"by (", true},
		{"by(", true},
		{"by    (", true},
		{"  by (", true},
		{" by(", true},
		{"by    (", true},
		{"without (", true},
		{"without(", true},
		{"without    (", true},
		{"  without (", true},
		{" without(", true},
		{"without    (", true},
		{"   ( whatever is this", true},
		{"   (foo,bar)", true},
		{"\r\n \t\t\r\n \n   (foo,bar)", true},
		{"\u00a0\u2003(", true},
		{"BY (", true},
		{"By(", true},
		{"bY\n\t(", true},
		{"WITHOUT (", true},
		{"WithOut(", true},
		{"by\u00a0(", true},
		// U+0130 lower cases to an ASCII i.
		{"w\u0130thout (", true},

		{"  foo (", false},
		{"123", false},
		{"", false},
		{"   ", false},
		{"   )(", false},
		{"byfoo", false},
		{"without foo", false},
		{"b", false},
		{"b(", false},
		{"b y (", false},
		{"by", false},
		{"by   ", false},
		{"by)(", false},
		{"bytes (", false},
		{"by_foo (", false},
		{"by by (", false},
		{"withou", false},
		{"withou(", false},
		{"without", false},
		{"without\n", false},
		{"withoutfoo (", false},
		{"with out (", false},
		{"é(", false},
		{"bé (", false},
		{"byé (", false},
		{"日本語 by (", false},
		{`="a" | foo=ip("192.0.2.1")`, false},
		{`="a" by (foo)`, false},
	}
	for _, tt := range tests {
		t.Run(tt.next, func(t *testing.T) {
			sc := Scanner{}
			sc.Init(strings.NewReader(tt.next))
			la := newLookahead(&sc)
			if got := isFunction(&la); got != tt.want {
				t.Errorf("isFunction() = %v, want %v", got, tt.want)
			}
		})
	}
}

// labelsNamedLikeFunctionQuery returns a query with n chained label filters on a
// label that has the same name as a function.
func labelsNamedLikeFunctionQuery(label string, n int) string {
	var sb strings.Builder
	sb.WriteString(`{app="foo"} | logfmt`)
	for i := range n {
		fmt.Fprintf(&sb, ` | %s=ip("192.0.2.%d")`, label, i%256)
	}
	return sb.String()
}

func TestParse_ManyLabelsNamedLikeFunction(t *testing.T) {
	const n = 250
	for _, label := range []string{"ip", "rate", "count", "bytes", "duration"} {
		t.Run(label, func(t *testing.T) {
			expr, err := ParseExpr(labelsNamedLikeFunctionQuery(label, n))
			require.NoError(t, err)

			// The same query with a label that isn't named like a function takes a
			// different path in the lexer, and must give the same expression.
			other, err := ParseExpr(labelsNamedLikeFunctionQuery("placeholder", n))
			require.NoError(t, err)
			require.Equal(t, strings.ReplaceAll(other.String(), "placeholder=", label+"="), expr.String())
			require.Equal(t, n, strings.Count(expr.String(), label+`=ip("192.0.2.`))
		})
	}
}

func Test_isFunction_StopsEarly(t *testing.T) {
	for _, prefix := range []string{`="a"`, `bytes`, `withou_`, `by foo`, `by (`, `(`} {
		t.Run(prefix, func(t *testing.T) {
			sc := Scanner{}
			sc.Init(strings.NewReader(prefix + strings.Repeat(" foo", 10)))
			la := newLookahead(&sc)
			isFunction(&la)
			require.NotEmpty(t, la.rest, "isFunction read the whole input")
		})
	}
}

func TestParseExpr_InvalidCharacterInLookahead(t *testing.T) {
	for _, tc := range []struct {
		name, query, err string
	}{
		{"UTF-8 after function", "sum \xffby (level)", "parse error at line 1, col 1: invalid UTF-8 encoding"},
		{"NUL after by", "sum by \x00(level)", "parse error at line 1, col 1: invalid character NUL"},
		{"UTF-8 after duration", "5w\x94", "parse error at line 1, col 1: invalid UTF-8 encoding"},
		{"NUL after flag", "--unknown\x00", "parse error at line 1, col 1: invalid character NUL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseExpr(tc.query)
			require.EqualError(t, err, tc.err)
		})
	}
}

func TestLex_DoesNotCopyScanner(t *testing.T) {
	const runs = 100
	for name, query := range metricQueries {
		t.Run(name, func(t *testing.T) {
			// Reuse one lexer. ParseExpr takes it from a sync.Pool, which can drop it.
			l := &lexer{}
			var lval syntaxSymType

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for range runs {
				l.Init(strings.NewReader(query))
				for l.Lex(&lval) != 0 { //nolint:revive
				}
				require.Empty(t, l.errs)
			}
			runtime.ReadMemStats(&after)

			// A single copy of the Scanner is larger than maxInputSize.
			require.Less(t, (after.TotalAlloc-before.TotalAlloc)/runs, uint64(maxInputSize/2))
		})
	}
}

var metricQueries = map[string]string{
	"rate":        `sum by (level) (rate({app="foo", namespace="prod"} |= "error" | logfmt [5m]))`,
	"error_ratio": `sum(rate({app="foo"} |= "error" [5m])) by (pod) / sum(rate({app="foo"}[5m])) by (pod)`,
	"quantile":    `topk(10, quantile_over_time(0.99, {app="foo"} | json | duration > 1s | unwrap duration(duration) [5m]) by (route))`,
	"flag_bytes":  `sum(count_over_time({app="foo"} | logfmt --strict | size > 10KB [5m]))`,
}

func BenchmarkParseExpr_MetricQueries(b *testing.B) {
	for name, query := range metricQueries {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for b.Loop() {
				if _, err := ParseExpr(query); err != nil {
					b.Fatal(err)
				}
			}
			runtime.ReadMemStats(&after)
			b.ReportMetric(float64(after.NumGC-before.NumGC)*1000/float64(b.N), "GCs/1000op")
		})
	}
}

func BenchmarkParseExpr_LabelsNamedLikeFunction(b *testing.B) {
	for _, n := range []int{10, 50, 250} {
		query := labelsNamedLikeFunctionQuery("ip", n)
		b.Run(fmt.Sprintf("filters=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(query)))
			for b.Loop() {
				if _, err := ParseExpr(query); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func Test_parseDuration(t *testing.T) {
	const MICROSECOND = 1000 * time.Nanosecond
	const DAY = 24 * time.Hour
	const WEEK = 7 * DAY
	const YEAR = 365 * DAY

	for _, tc := range []struct {
		input    string
		expected time.Duration
	}{
		{"1ns", time.Nanosecond},
		{"1s", time.Second},
		{"1us", MICROSECOND},
		{"1m", time.Minute},
		{"1h", time.Hour},
		{"1µs", MICROSECOND},
		{"1y", YEAR},
		{"1w", WEEK},
		{"1d", DAY},
		{"1h15m30.918273645s", time.Hour + 15*time.Minute + 30*time.Second + 918273645*time.Nanosecond},
		{"-1s", -1 * time.Second},
	} {
		actual, err := parseDuration(tc.input)

		require.Equal(t, err, nil)
		require.Equal(t, tc.expected, actual)
	}
}
