package log

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/grafana/regexp"
	"github.com/grafana/regexp/syntax"
	"github.com/stretchr/testify/require"
)

// regexBenchLines is a small corpus of realistic log lines. Most lines do not
// match the benchmarked regexes, which reflects how line filters are used in
// production: they discard the vast majority of the lines they scan.
var regexBenchLines = []string{
	`level=info ts=2026-12-10T09:14:22.512Z caller=http.go:194 org_id=29 traceID=5c1a2b3d4e5f6071 msg="GET /api/v1/users/42/profile (200) 3.21ms" duration=3.21ms status=200`,
	`level=debug ts=2026-12-10T09:14:22.519Z caller=pool.go:88 component=db-pool msg="connection acquired" pool_size=32 idle=12 wait_duration=0.04ms`,
	`{"ts":"2026-12-10T09:14:22.530Z","level":"info","service":"checkout","method":"POST","path":"/cart/items","status":201,"latency_ms":12,"user_agent":"Mozilla/5.0 (X11; Linux x86_64)"}`,
	`2026-12-10 09:14:22,541 INFO  [main] c.e.o.OrderService - Order 9f8e7d6c processed for customer 1234567 in 18 ms, items=3 total=59.97`,
	`level=info ts=2026-12-10T09:14:22.552Z caller=handler.go:61 msg="request completed" method=GET path=/healthz status=200 remote_addr=10.12.4.17:51234`,
	`{"ts":"2026-12-10T09:14:22.563Z","level":"debug","service":"search","msg":"cache hit","key":"results:page:3","ttl_s":120,"ip.address":"10.0.3.4"}`,
	`2026-12-10 09:14:22,574 WARN  [pool-3-thread-7] c.e.p.PaymentClient - retrying request to gateway, attempt=2 backoff=200ms`,
	`level=info ts=2026-12-10T09:14:22.585Z caller=auth.go:120 msg="user SignUp completed" path=/auth/login user_id=77812 provider=email`,
}

// BenchmarkRegexpFilterProdShapes benchmarks regex line filters that the
// RegexSimplifier cannot turn into literal filters, using shapes seen in
// production. Each iteration filters the whole corpus.
func BenchmarkRegexpFilterProdShapes(b *testing.B) {
	lines := make([][]byte, len(regexBenchLines))
	for i, l := range regexBenchLines {
		lines[i] = []byte(l)
	}
	for _, tc := range []struct {
		name string
		re   string
	}{
		{"space_alternation", ` (ERROR|WARN) `},
		{"case_insensitive_optional", `(?i)sign.?up`},
		{"case_insensitive_or_literal", `(?i)sign.?up|/auth/login`},
		{"literal_then_class_or_end", `ip\.addr([^0-9]|$)`},
		{"json_key_alternation", `"level": "(error|warn)"`},
		{"class_then_literal", `[0-9]+ ms, items`},
		{"case_insensitive_long", `(?i)payment.*gateway`},
		{"anchored_alternation", `^(10\.1\.2\.3|10\.4\.5\.6) - `},
		{"alternation_no_common_literal", `Processing s3|Writing .done marker`},
		{"many_branch_alternation", `request=(https?|ftp)(:|%3A)|webhook\.site/|dnslog\.cn|paste\.rs|interact\.sh|burpcollab|xss_probe|sqli_probe|evil\.example/|zdiag|GET /[a-z]{14}\.txt "`},
	} {
		f, err := parseRegexpFilter(tc.re, true, false)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			var m bool
			for i := 0; i < b.N; i++ {
				for _, l := range lines {
					m = f.Filter(l)
				}
			}
			res = m
		})
	}
}

// regexpFilterParts returns the regexpFilter in f and its prefilter. The
// prefilter is nil if f has no prefilter.
func regexpFilterParts(t *testing.T, f Filterer) (regexpFilter, *literalPrefilter) {
	t.Helper()
	switch v := f.(type) {
	case regexpFilter:
		return v, nil
	case prefilteredRegexpFilter:
		return v.regexpFilter, v.prefilter
	}
	t.Fatalf("%T is not a regexp filter", f)
	return regexpFilter{}, nil
}

// prefilterLiterals returns the literals of p, with "(?i)" in front of the
// case-insensitive ones.
func prefilterLiterals(p *literalPrefilter) []string {
	if p == nil {
		return nil
	}
	out := make([]string, 0, len(p.literals))
	for _, l := range p.literals {
		if l.fold {
			out = append(out, "(?i)"+string(l.text))
		} else {
			out = append(out, string(l.text))
		}
	}
	return out
}

// anyOfCapLiterals returns n literals that share no first byte, so the parser
// cannot factor a common prefix out of their alternation.
func anyOfCapLiterals(n int) []string {
	const first = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	if n > len(first) {
		panic("too many literals")
	}
	out := make([]string, n)
	for i := range out {
		out[i] = strings.Repeat(first[i:i+1], 3) + "1"
	}
	return out
}

// anyOfCapRegex returns an alternation of anyOfCapLiterals(n) between digits.
func anyOfCapRegex(n int) string {
	return `\d(` + strings.Join(anyOfCapLiterals(n), "|") + `)\d`
}

func Test_bestPrefilter(t *testing.T) {
	for _, tc := range []struct {
		re string
		// expected is nil for no prefilter. Case-insensitive literals start
		// with "(?i)".
		expected []string
	}{
		// Production shapes.
		{re: ` (ERROR|WARN) `, expected: []string{"ERROR", "WARN"}},
		// 's' folds to LONG S (U+017F), so the literal starts after it.
		{re: `(?i)sign.?up`, expected: []string{"(?i)ign"}},
		// (?i) applies to every branch.
		{re: `(?i)sign.?up|/auth/login`, expected: []string{"(?i)/auth/login", "(?i)ign"}},
		{re: `(?i:sign.?up)|/auth/login`, expected: []string{"/auth/login", "(?i)ign"}},
		{re: `(?i)(sign.?up|sign%|%73)`, expected: []string{"(?i)ign", "(?i)%73"}},
		{re: `Processing s3|Writing .done marker`, expected: []string{"Processing s3", "done marker"}},
		{re: `ip\.addr([^0-9]|$)`, expected: []string{"ip.addr"}},
		{re: `"level": "(error|warn)"`, expected: []string{`"level": "`}},
		{re: `[0-9]+ ms, items`, expected: []string{" ms, items"}},
		{re: `(?i)payment.*gateway`, expected: []string{"(?i)payment"}},

		// Concatenation and capture groups keep literal text adjacent.
		{re: `foo(bar)baz\d`, expected: []string{"foobarbaz"}},
		{re: `\d(?:foo)(?:bar)\d`, expected: []string{"foobar"}},
		{re: `\babc\b\d`, expected: []string{"abc"}},

		// Plus and repeat with min >= 1 require their content.
		{re: `\d(abc)+\d`, expected: []string{"abc"}},
		{re: `\d(abc){2,3}\d`, expected: []string{"abcabc"}},
		{re: `\d(abcd){1,}`, expected: []string{"abcd"}},
		{re: `\d(foo|bar)+\d`, expected: []string{"foo", "bar"}},

		// Optional parts are never required.
		{re: `\d(abc)?\d`},
		{re: `\d(abc)*\d`},
		{re: `\d(?:abc){0,2}\d`},
		{re: `\d(abc)*xy`},
		{re: `ab\d?cd`},
		{re: `\d(foo|bar)*\d`},

		// Alternation: a literal that every branch requires wins.
		{re: `\d(error|foo error)\d`, expected: []string{"error"}},
		{re: `\d(?:error\d|\derror)`, expected: []string{"error"}},
		{re: `(?i)\d(error|warn error)`, expected: []string{"(?i)error"}},
		// The parser merges these branches into one case-insensitive literal.
		{re: `\d((?i)error|error)`, expected: []string{"(?i)error"}},

		// Otherwise, an any-of group of each branch's best literal.
		{re: `\d(foo_error|bar_error)\d`, expected: []string{"foo_error", "bar_error"}},
		{re: `\d(?:(?i:error)\d|\derror)`, expected: []string{"error", "(?i)error"}},
		{re: `\d((foo|bar)\d|bazz)`, expected: []string{"foo", "bar", "bazz"}},
		// "abcd" contains "abc", so a line with "abcd" also has "abc".
		{re: `\d(abc\d|xabcd|def)`, expected: []string{"abc", "def"}},
		{re: `\d(abc|def\d|abc)\d`, expected: []string{"abc", "def"}},
		// A branch without a usable literal means no group.
		{re: `\d(error|)\d`},
		{re: `\d(?:abcdef\d|x)`},
		{re: `\d(abc|de)\d`},
		{re: `\d(abc|d.*)\d`},
		// A group has at most maxAnyOfLiterals literals.
		{re: anyOfCapRegex(maxAnyOfLiterals), expected: anyOfCapLiterals(maxAnyOfLiterals)},
		{re: anyOfCapRegex(maxAnyOfLiterals + 1)},
		// A required literal beats a group, even a group of longer literals.
		{re: `abc\d(fooo|baar)`, expected: []string{"abc"}},

		// Case folding.
		{re: `(?i)kelvin\d`, expected: []string{"(?i)elvin"}},
		{re: `(?i)ÏBAR\d`, expected: []string{"(?i)bar"}},
		{re: `(?i)ab(?-i)CDEF\d`, expected: []string{"CDEF"}},
		{re: `(?i)abc(?-i)DEF\d`, expected: []string{"DEF"}},
		{re: `héllo\d`, expected: []string{"héllo"}},
		{re: `(?i)héllo\d`, expected: []string{"(?i)llo"}},

		// U+FFFD in the pattern matches invalid UTF-8 in the line.
		{re: "foo\uFFFDbarz\\d", expected: []string{"barz"}},
	} {
		t.Run(tc.re, func(t *testing.T) {
			reg, err := syntax.Parse(tc.re, syntax.Perl)
			require.NoError(t, err)
			got := prefilterLiterals(bestPrefilter(reg.Simplify(), ""))
			if tc.expected == nil {
				require.Nil(t, got)
				return
			}
			require.ElementsMatch(t, tc.expected, got)
		})
	}
}

func Test_parseRegexpFilterPrefilter(t *testing.T) {
	for _, tc := range []struct {
		re       string
		expected []string // nil means no prefilter
	}{
		{re: `(?i)sign.?up`, expected: []string{"(?i)ign"}},
		{re: `[0-9]+ ms, items`, expected: []string{" ms, items"}},
		{re: ` (ERROR|WARN) `, expected: []string{"ERROR", "WARN"}},
		{re: `(?i)sign.?up|/auth/login`, expected: []string{"(?i)ign", "(?i)/auth/login"}},
		// The regexp engine already skips ahead to its literal prefix.
		{re: `ip\.addr([^0-9]|$)`},
		// An any-of group is not used when the regexp has a literal prefix.
		{re: `"level": "(error|warn)"`},
		// Anchored regexps fail fast at the start of the line on their own.
		{re: `^(10\.1\.2\.3|10\.4\.5\.6) - `},
		{re: `^\d+ (?i)payment`},
		{re: `\A(\d+) payment`},
		// With the m flag, ^ matches after every newline, so it is not anchored.
		{re: `(?m)^\d+ payment`, expected: []string{" payment"}},
		// More than 8 branches still get a group.
		{re: `request=(https?|ftp)(:|%3A)|webhook\.site/|dnslog\.cn|paste\.rs|interact\.sh|burpcollab|xss_probe|sqli_probe|evil\.example/|zdiag|GET /[a-z]{14}\.txt "`, expected: []string{
			"request=", "webhook.site/", "dnslog.cn", "paste.rs", "interact.sh", "burpcollab", "xss_probe", "sqli_probe", "evil.example/", "zdiag", `.txt "`,
		}},
	} {
		t.Run(tc.re, func(t *testing.T) {
			for _, match := range []bool{true, false} {
				f, err := parseRegexpFilter(tc.re, match, false)
				require.NoError(t, err)
				if !match {
					f = f.(notFilter).MatcherFilterer
				}
				_, pf := regexpFilterParts(t, f)
				if tc.expected == nil {
					require.Nil(t, pf)
					continue
				}
				require.ElementsMatch(t, tc.expected, prefilterLiterals(pf))
			}
		})
	}

	// Label regexes are anchored, so they never get a prefilter.
	f, err := parseRegexpFilter(`[0-9]+ ms, items`, true, true)
	require.NoError(t, err)
	_, pf := regexpFilterParts(t, f)
	require.Nil(t, pf)

	// The prefilter must not change results.
	for _, re := range []string{`(?i)sign.?up`, `[0-9]+ ms, items`, `(?i)payment.*gateway`, ` (ERROR|WARN) `, `(?i)sign.?up|/auth/login`} {
		plain, err := newRegexpFilter(re, re, true)
		require.NoError(t, err)
		f, err := parseRegexpFilter(re, true, false)
		require.NoError(t, err)
		notPlain, err := newRegexpFilter(re, re, false)
		require.NoError(t, err)
		notF, err := parseRegexpFilter(re, false, false)
		require.NoError(t, err)
		for _, line := range append(regexBenchLines, "SIGNUP", "ſignup", "sign-up", "SİGNUP", " WARN ", " ERROR", "/AUTH/LOGIN", "") {
			l := []byte(line)
			require.Equal(t, plain.Filter(l), f.Filter(l), "re %q line %q", re, line)
			require.Equal(t, notPlain.Filter(l), notF.Filter(l), "re %q line %q", re, line)
		}
	}
}

// checkRequiredLiterals verifies that every match of pattern contains the
// extracted literals, and that the prefiltered filter agrees with the regexp.
func checkRequiredLiterals(t testing.TB, pattern string, line []byte) {
	t.Helper()
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return
	}
	simplified := parsed.Simplify()
	re, err := regexp.Compile(simplified.String())
	if err != nil {
		return
	}
	plain := re.Match(line)
	if loc := re.FindIndex(line); loc != nil {
		m := line[loc[0]:loc[1]]
		req := extractRequirements(simplified)
		for _, l := range req.all {
			if !l.containedIn(m) {
				t.Fatalf("pattern %q: required literal %q (fold=%v) not in match %q of line %q", pattern, l.text, l.fold, m, line)
			}
		}
		for _, g := range req.anyOf {
			if !(&literalPrefilter{literals: g}).mayMatch(m) {
				t.Fatalf("pattern %q: no literal of group %q in match %q of line %q", pattern, prefilterLiterals(&literalPrefilter{literals: g}), m, line)
			}
		}
	}
	pf := bestPrefilter(simplified, "")
	if pf == nil {
		return
	}
	f := prefilteredRegexpFilter{regexpFilter: regexpFilter{Regexp: re, orig: pattern}, prefilter: pf}
	if got := f.Filter(line); got != plain {
		t.Fatalf("pattern %q line %q: prefiltered=%v plain=%v (prefilter %q)", pattern, line, got, plain, prefilterLiterals(pf))
	}
}

func FuzzRegexpFilterRequiredLiteral(f *testing.F) {
	seeds := []struct{ pattern, line string }{
		{` (ERROR|WARN) `, "level ERROR msg"},
		{`(?i)sign.?up`, "user SignUp done"},
		{`(?i)sign.?up`, "user \u017fign-UP done"},
		{`(?i)sign.?up|/auth/login`, "GET /auth/login"},
		{`ip\.addr([^0-9]|$)`, "ip.addr=x"},
		{`"key": "(a|b)"`, `{"key": "b"}`},
		{`(?i)kelvin\d`, "\u212aELVIN1"},
		{`(?i)ab(?-i)CD\d+`, "xAbCD12"},
		{"foo\uFFFDbarz\\d", "foo\xffbarz1"},
		{`\d(error|foo error)\d`, "1foo error2"},
		{`(abc)+x`, "abcabcx"},
	}
	for _, s := range seeds {
		f.Add(s.pattern, []byte(s.line))
	}
	f.Fuzz(func(t *testing.T, pattern string, line []byte) {
		if len(pattern) > 256 {
			return
		}
		checkRequiredLiterals(t, pattern, line)
	})
}

// Test_RequiredLiteralRandom builds random patterns and lines from fragments
// that stress case folding and invalid UTF-8, so that many lines match. It
// complements FuzzRegexpFilterRequiredLiteral, which rarely finds matches.
func Test_RequiredLiteralRandom(t *testing.T) {
	fragments := []string{
		"foo", "Sign", "up", "k", "K", "\u212a", "s", "S", "\u017f", "error", "ERROR",
		" ", "é", "É", "\xff", "\uFFFD", "/auth/login", "ip.addr", "1", "x", "İ", "i",
	}
	rnd := rand.New(rand.NewSource(42))
	pick := func() string { return fragments[rnd.Intn(len(fragments))] }

	var gen func(depth int) string
	gen = func(depth int) string {
		n := rnd.Intn(4) + 1
		var b strings.Builder
		for i := 0; i < n; i++ {
			k := rnd.Intn(12)
			if depth > 2 {
				k = 0
			}
			switch k {
			case 0, 1, 2:
				b.WriteString(regexp.QuoteMeta(pick()))
			case 3:
				b.WriteString("(?i:" + regexp.QuoteMeta(pick()) + ")")
			case 4:
				b.WriteString([]string{".?", ".*", `\d+`, "[^0-9]", "$", `\b`, "."}[rnd.Intn(7)])
			case 5, 6:
				b.WriteString("(" + gen(depth+1) + "|" + gen(depth+1) + ")")
			case 7:
				b.WriteString("(" + gen(depth+1) + ")+")
			case 8:
				b.WriteString("(" + gen(depth+1) + "){1,2}")
			case 9:
				b.WriteString("(" + gen(depth+1) + ")?")
			case 10:
				b.WriteString("(" + gen(depth+1) + ")*")
			case 11:
				b.WriteString("(?i)" + gen(depth+1))
			}
		}
		return b.String()
	}
	genLine := func() []byte {
		n := rnd.Intn(8)
		var b []byte
		for i := 0; i < n; i++ {
			frag := pick()
			switch rnd.Intn(3) {
			case 0:
				frag = strings.ToUpper(frag)
			case 1:
				frag = strings.ToLower(frag)
			}
			b = append(b, frag...)
		}
		return b
	}

	for i := 0; i < 3000; i++ {
		pattern := gen(0)
		for j := 0; j < 30; j++ {
			checkRequiredLiterals(t, pattern, genLine())
		}
	}
}
