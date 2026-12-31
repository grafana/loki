package syntax

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"text/scanner"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLex(t *testing.T) {
	for _, tc := range []struct {
		input    string
		expected []int
	}{
		{`{foo="bar"}`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE}},
		{`{variants="bar"}`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE}},
		{`{of="bar"}`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE}},
		{"{foo=\"bar\"} |~  `\\w+`", []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING}},
		{`{foo="bar"} |~ "\\w+"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING}},
		{`{foo="bar"} |~ "\\w+" | latency > 250ms`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING, PIPE, IDENTIFIER, GT, DURATION}},
		{`{foo="bar"} |~ "\\w+" | foo = 0ms`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING, PIPE, IDENTIFIER, EQ, DURATION}},
		{`{foo="bar"} |~ "\\w+" | latency > 1h15m30.918273645s`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING, PIPE, IDENTIFIER, GT, DURATION}},
		{`{foo="bar"} |~ "\\w+" | latency > 1h0.0m0s`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING, PIPE, IDENTIFIER, GT, DURATION}},
		{
			`{foo="bar"} |~ "\\w+" | latency > 1h0.0m0s or foo == 4.00 and bar ="foo"`,
			[]int{
				OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING,
				PIPE, IDENTIFIER, GT, DURATION, OR, IDENTIFIER, CMP_EQ, NUMBER, AND, IDENTIFIER, EQ, STRING,
			},
		},
		{
			`{foo="bar"} |~ "\\w+" | duration > 1h0.0m0s or avg == 4.00 and bar ="foo"`,
			[]int{
				OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING,
				PIPE, IDENTIFIER, GT, DURATION, OR, IDENTIFIER, CMP_EQ, NUMBER, AND, IDENTIFIER, EQ, STRING,
			},
		},
		{
			`{foo="bar"} |~ "\\w+" | latency > 1h0.0m0s or foo == 4.00 and bar ="foo" | unwrap foo`,
			[]int{
				OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING,
				PIPE, IDENTIFIER, GT, DURATION, OR, IDENTIFIER, CMP_EQ, NUMBER, AND, IDENTIFIER, EQ, STRING, PIPE, UNWRAP, IDENTIFIER,
			},
		},
		{`{foo="bar"} |~ "\\w+" | size > 250kB`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING, PIPE, IDENTIFIER, GT, BYTES}},
		{
			`{foo="bar"} |~ "\\w+" | size > 250kB and latency <= 1h15m30s or bar=1`,
			[]int{
				OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING, PIPE,
				IDENTIFIER, GT, BYTES, AND, IDENTIFIER, LTE, DURATION, OR, IDENTIFIER, EQ, NUMBER,
			},
		},
		{
			`{foo="bar"} |~ "\\w+" | size > 200MiB or foo == 4.00`,
			[]int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING, PIPE, IDENTIFIER, GT, BYTES, OR, IDENTIFIER, CMP_EQ, NUMBER},
		},
		{`{ foo = "bar" }`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE}},
		{`{ foo != "bar" }`, []int{OPEN_BRACE, IDENTIFIER, NEQ, STRING, CLOSE_BRACE}},
		{`{ foo =~ "bar" }`, []int{OPEN_BRACE, IDENTIFIER, RE, STRING, CLOSE_BRACE}},
		{`{ foo !~ "bar" }`, []int{OPEN_BRACE, IDENTIFIER, NRE, STRING, CLOSE_BRACE}},
		{`{ foo = "bar", bar != "baz" }`, []int{
			OPEN_BRACE, IDENTIFIER, EQ, STRING,
			COMMA, IDENTIFIER, NEQ, STRING, CLOSE_BRACE,
		}},
		{`{ foo = "ba\"r" }`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE}},
		{`rate({foo="bar"}[10s])`, []int{RATE, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, CLOSE_PARENTHESIS}},
		{`rate_counter({foo="bar"} | unwrap foo[10s])`, []int{RATE_COUNTER, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, UNWRAP, IDENTIFIER, RANGE, CLOSE_PARENTHESIS}},
		{`count_over_time({foo="bar"}[5m])`, []int{COUNT_OVER_TIME, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, CLOSE_PARENTHESIS}},
		{`count_over_time({foo="bar"} |~ "\\w+" | unwrap foo[5m])`, []int{COUNT_OVER_TIME, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE_MATCH, STRING, PIPE, UNWRAP, IDENTIFIER, RANGE, CLOSE_PARENTHESIS}},
		{`sum(count_over_time({foo="bar"}[5m])) by (foo,bar)`, []int{SUM, OPEN_PARENTHESIS, COUNT_OVER_TIME, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS, BY, OPEN_PARENTHESIS, IDENTIFIER, COMMA, IDENTIFIER, CLOSE_PARENTHESIS}},
		{`SUM(Count_Over_Time({foo="bar"}[5m])) BY (foo,bar)`, []int{SUM, OPEN_PARENTHESIS, COUNT_OVER_TIME, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS, BY, OPEN_PARENTHESIS, IDENTIFIER, COMMA, IDENTIFIER, CLOSE_PARENTHESIS}},
		{`SUM BY (foo, bar) (Count_Over_Time({foo="bar"}[5m]))`, []int{SUM, BY, OPEN_PARENTHESIS, IDENTIFIER, COMMA, IDENTIFIER, CLOSE_PARENTHESIS, OPEN_PARENTHESIS, COUNT_OVER_TIME, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS}},
		{`topk(3,count_over_time({foo="bar"}[5m])) by (foo,bar)`, []int{TOPK, OPEN_PARENTHESIS, NUMBER, COMMA, COUNT_OVER_TIME, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS, BY, OPEN_PARENTHESIS, IDENTIFIER, COMMA, IDENTIFIER, CLOSE_PARENTHESIS}},
		{`bottomk(10,sum(count_over_time({foo="bar"}[5m])) by (foo,bar))`, []int{BOTTOMK, OPEN_PARENTHESIS, NUMBER, COMMA, SUM, OPEN_PARENTHESIS, COUNT_OVER_TIME, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS, BY, OPEN_PARENTHESIS, IDENTIFIER, COMMA, IDENTIFIER, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS}},
		{`BOTTOMK(10,Sum(COUNT_OVER_TIME({foo="bar"}[5m])) By (foo,bar))`, []int{BOTTOMK, OPEN_PARENTHESIS, NUMBER, COMMA, SUM, OPEN_PARENTHESIS, COUNT_OVER_TIME, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS, BY, OPEN_PARENTHESIS, IDENTIFIER, COMMA, IDENTIFIER, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS}},
		{`sum(max(rate({foo="bar"}[5m])) by (foo,bar)) by (foo)`, []int{SUM, OPEN_PARENTHESIS, MAX, OPEN_PARENTHESIS, RATE, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS, BY, OPEN_PARENTHESIS, IDENTIFIER, COMMA, IDENTIFIER, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS, BY, OPEN_PARENTHESIS, IDENTIFIER, CLOSE_PARENTHESIS}},
		{`{foo="bar"} #|~ "\\w+"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE}},
		{`#{foo="bar"} |~ "\\w+"`, []int{}},
		{`{foo="#"}`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE}},
		{`{foo="bar"}|logfmt --strict"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, FUNCTION_FLAG}},
		{`{foo="bar"}|LOGFMT --strict"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, FUNCTION_FLAG}},
		{`{foo="bar"}|logfmt|ip="b"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, PIPE, IDENTIFIER, EQ, STRING}},
		{`{foo="bar"}|logfmt|rate="b"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, PIPE, IDENTIFIER, EQ, STRING}},
		{`{foo="bar"}|logfmt|b=ip("b")`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, PIPE, IDENTIFIER, EQ, IP, OPEN_PARENTHESIS, STRING, CLOSE_PARENTHESIS}},
		{`{foo="bar"}|logfmt|=ip("b")`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, PIPE_EXACT, IP, OPEN_PARENTHESIS, STRING, CLOSE_PARENTHESIS}},
		{`{foo="bar"}|logfmt --strict --keep-empty|=ip("b")`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, FUNCTION_FLAG, FUNCTION_FLAG, PIPE_EXACT, IP, OPEN_PARENTHESIS, STRING, CLOSE_PARENTHESIS}},
		{`ip`, []int{IDENTIFIER}},
		{`rate`, []int{IDENTIFIER}},
		{`{foo="bar"} | json | baz="#"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, JSON, PIPE, IDENTIFIER, EQ, STRING}},
		{`{foo="bar"}
					# |~ "\\w+"
					| json`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, JSON}},
		{`{foo="bar"} | json code="response.code", param="request.params[0]"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, JSON, IDENTIFIER, EQ, STRING, COMMA, IDENTIFIER, EQ, STRING}},
		{`{foo="bar"} | logfmt code="response.code", IPAddress="host"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, IDENTIFIER, EQ, STRING, COMMA, IDENTIFIER, EQ, STRING}},
		{`{foo="bar"} | logfmt --strict code"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, FUNCTION_FLAG, IDENTIFIER}},
		{`{foo="bar"} | logfmt --keep-empty --strict code="response.code", IPAddress="host"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, FUNCTION_FLAG, FUNCTION_FLAG, IDENTIFIER, EQ, STRING, COMMA, IDENTIFIER, EQ, STRING}},
		{`decolorize`, []int{DECOLORIZE}},
		{`123`, []int{NUMBER}},
		{`-123`, []int{SUB, NUMBER}},
		{`123.45`, []int{NUMBER}},
		{`-123.45`, []int{SUB, NUMBER}},
		{`123KB`, []int{BYTES}},
		{`123PB`, []int{BYTES}},
		{`123PiB`, []int{BYTES}},
		// Skip -123KB: Negative bytes are explicitly not supported in the Lexer.
		{`123ms`, []int{DURATION}},
		{`1e6`, []int{NUMBER}},
		{`5µs)`, []int{DURATION, CLOSE_PARENTHESIS}},
		{`5dw`, []int{NUMBER, IDENTIFIER}},
		{`--unknown`, []int{SUB, SUB, IDENTIFIER}},
		{`-123ms`, []int{DURATION}},
		{`34 + - 123`, []int{NUMBER, ADD, SUB, NUMBER}},
		{`34 + -123`, []int{NUMBER, ADD, SUB, NUMBER}},
		{`34+-123`, []int{NUMBER, ADD, SUB, NUMBER}},
		{`34-123`, []int{NUMBER, SUB, NUMBER}},
		{`sum(rate({foo="bar"}[5m])-1 > 30`, []int{SUM, OPEN_PARENTHESIS, RATE, OPEN_PARENTHESIS, OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, CLOSE_PARENTHESIS, SUB, NUMBER, GT, NUMBER}},
		{`{foo="bar"} | logfmt | bytes  < 0B`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, PIPE, IDENTIFIER, LT, BYTES}},
		{`{foo="bar"} | logfmt | bytes  < 1B`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, LOGFMT, PIPE, IDENTIFIER, LT, BYTES}},
		{`0b01`, []int{NUMBER}},
		{`0b10`, []int{NUMBER}},
		{`0x1A`, []int{NUMBER}},
		{`0x1p3`, []int{NUMBER}},
		{`0x1P3`, []int{NUMBER}},
		{
			`histogram_over_time(buckets(-1, 0.5, +Inf), {app="api"} | unwrap foo [5m]) by (path)`,
			[]int{
				HISTOGRAM_OVER_TIME, OPEN_PARENTHESIS, BUCKETS, OPEN_PARENTHESIS, SUB, NUMBER, COMMA, NUMBER, COMMA, ADD, IDENTIFIER, CLOSE_PARENTHESIS, COMMA,
				OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, UNWRAP, IDENTIFIER, RANGE, CLOSE_PARENTHESIS, BY, OPEN_PARENTHESIS, IDENTIFIER, CLOSE_PARENTHESIS,
			},
		},
		{
			`histogram_fraction(-Inf, 0.005, histogram_count(x))`,
			[]int{HISTOGRAM_FRACTION, OPEN_PARENTHESIS, SUB, IDENTIFIER, COMMA, NUMBER, COMMA, HISTOGRAM_COUNT, OPEN_PARENTHESIS, IDENTIFIER, CLOSE_PARENTHESIS, CLOSE_PARENTHESIS},
		},
		{`histogram_quantile(0.9, x)`, []int{HISTOGRAM_QUANTILE, OPEN_PARENTHESIS, NUMBER, COMMA, IDENTIFIER, CLOSE_PARENTHESIS}},
		{`histogram_quantiles(x, "q", 0.5)`, []int{HISTOGRAM_QUANTILES, OPEN_PARENTHESIS, IDENTIFIER, COMMA, STRING, COMMA, NUMBER, CLOSE_PARENTHESIS}},
		{`histogram_sum(x)`, []int{HISTOGRAM_SUM, OPEN_PARENTHESIS, IDENTIFIER, CLOSE_PARENTHESIS}},
		{`histogram_avg(x)`, []int{HISTOGRAM_AVG, OPEN_PARENTHESIS, IDENTIFIER, CLOSE_PARENTHESIS}},
		// The histogram function names are only keywords when a parenthesis follows.
		{`{buckets="a"} | histogram_sum="b"`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, IDENTIFIER, EQ, STRING}},
		{`sum by (histogram_quantile, buckets) (x)`, []int{SUM, BY, OPEN_PARENTHESIS, IDENTIFIER, COMMA, IDENTIFIER, CLOSE_PARENTHESIS, OPEN_PARENTHESIS, IDENTIFIER, CLOSE_PARENTHESIS}},
		// offset is only a keyword when a duration follows.
		{`{offset="a"}`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE}},
		{`{foo="bar"} | unwrap offset [5m] offset 5m`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, PIPE, UNWRAP, IDENTIFIER, RANGE, OFFSET, DURATION}},
		{`{foo="bar"}[5m] OFFSET -5m`, []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, OFFSET, DURATION}},
		{"{foo=\"bar\"}[5m] offset # comment\n 5m", []int{OPEN_BRACE, IDENTIFIER, EQ, STRING, CLOSE_BRACE, RANGE, OFFSET, DURATION}},
	} {
		t.Run(tc.input, func(t *testing.T) {
			actual := []int{}
			l := lexer{
				Scanner: Scanner{
					Mode: scanner.SkipComments | scanner.ScanStrings,
				},
			}
			l.Init(strings.NewReader(tc.input))
			var lval syntaxSymType
			for {
				tok := l.Lex(&lval)
				if tok == 0 {
					break
				}
				actual = append(actual, tok)
			}
			require.Equal(t, tc.expected, actual)
		})
	}
}

func TestParse_UnexpectedCharacter(t *testing.T) {
	for _, c := range []string{"!", "$", "@", "?", ";", "~", "&", `\`} {
		for _, template := range []string{
			`{foo="bar"} | json %[1]s = "x"`,
			`{foo="bar"} | logfmt %[1]s = "x"`,
			`{foo="bar"} | label_format %[1]s = baz`,
			`{foo="bar"} | %[1]s = "x"`,
			`{%[1]s = "x"}`,
			`sum by (%[1]s) (rate({foo="bar"}[5m]))`,
		} {
			in := fmt.Sprintf(template, c)
			t.Run(in, func(t *testing.T) {
				_, err := ParseExpr(in)
				require.ErrorContains(t, err, fmt.Sprintf("unexpected character %q", c))
			})
		}
	}
}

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
