package regexliteral

import (
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/grafana/regexp"
	"github.com/grafana/regexp/syntax"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logline"
	"github.com/grafana/loki/v3/pkg/logline/needle"
)

func TestLiterals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pattern string
		want    []string
	}{
		// Plain literals.
		{"literal", `database timeout`, []string{"database timeout"}},
		{"escaped metacharacters", `a\.b\*c`, []string{"a.b*c"}},
		{"quoted", `\Qa.b*c\E`, []string{"a.b*c"}},
		{"empty pattern", ``, nil},

		// Wildcards around and between literals.
		{"wildcard wrapped", `.*2254266819291842746.*`, []string{"2254266819291842746"}},
		{"leading space kept", `.* 2254266819291842746.*`, []string{" 2254266819291842746"}},
		{"dot all", `(?s).*needle.*`, []string{"needle"}},
		{"two runs", `.*kubelet.*error_code=500123.*`, []string{"error_code=500123", "kubelet"}},
		{"char class splits", `request_id=[0-9a-f]+ status=timeout`, []string{" status=timeout", "request_id="}},
		{"digit class splits", `foo\d+barbazqux`, []string{"barbazqux", "foo"}},
		{"single dot splits", `data.ase`, []string{"ase", "data"}},
		{"duplicates removed", `abcdef.*abcdef`, []string{"abcdef"}},
		{"contained removed", `abcdef.*xabcdefy`, []string{"xabcdefy"}},

		// Anchors are zero-width, so the literals on both sides join.
		{"anchored both ends", `^start_of.*end$`, []string{"end", "start_of"}},
		{"anchor inside", `abc$\ndef`, []string{"abc\ndef"}},
		{"word boundary inside", `abc\bdef`, []string{"abcdef"}},
		{"multiline anchors", `(?m)^level=error$`, []string{"level=error"}},

		// Captures are transparent.
		{"capture", `abc(def)ghi`, []string{"abcdefghi"}},
		{"nested captures", `((abc)(def))`, []string{"abcdef"}},
		{"capture with wildcard", `x(abc.*def)y`, []string{"defy", "xabc"}},

		// Repeats. The first min copies join the left, the last copy joins the right.
		{"counted repeat", `(abc){2}`, []string{"abcabc"}},
		{"counted range", `(abc){2,3}x`, []string{"abcabc", "abcx"}},
		{"plus joins both sides", `x(abcdef)+ghi`, []string{"abcdefghi", "xabcdef"}},
		{"plus on a concat", `(abc.*def)+ghi`, []string{"abc", "def", "ghi"}},
		{"plus on single rune", `ab+cd`, []string{"ab", "bcd"}},
		{"optional", `x(?:abcdef)?y`, []string{"x", "y"}},
		{"star", `(abcdef)*`, nil},

		// Alternation contributes only what every branch shares, but the text
		// around it does.
		{"alternation", `foo|bar`, nil},
		{"alternation with suffix", `(foo|bar)bazqux`, []string{"bazqux"}},
		// Parse factors the common prefix, which becomes a required literal.
		{"factored prefix", `abcdefgh|abcdefxy`, []string{"abcdef"}},
		{"alternation then literal", `(GET|POST) /api`, []string{" /api"}},
		// Literals shared by every branch are required.
		{"shared branch literal", `a.*xyz|b.*xyz`, []string{"xyz"}},
		{"shared branch literal then suffix", `(foo.*bar|baz.*bar)qux`, []string{"bar", "qux"}},

		// Case folding. Literals keep the parser's canonical form, uppercase for ASCII.
		{"case-insensitive", `(?i)ERROR TIMEOUT`, []string{"ERROR TIMEOUT"}},
		{"case-insensitive wrapped", `(?i).*error.*`, []string{"ERROR"}},
		{"case-insensitive k and s", `(?i)kubelet_restarted`, []string{"KUBELET_RESTARTED"}},
		{"case-insensitive scope", `abc(?i:DEF)ghi`, []string{"abcDEFghi"}},
		{"case-insensitive tail", `KS(?i)KS`, []string{"KSKS"}},
		{"case-insensitive char class", `[Aa]bcdef`, []string{"Abcdef"}},
		{"case-insensitive non-ASCII", `(?i)caféé`, []string{"CAFÉÉ"}},
		{"case-insensitive dotted I stays non-ASCII", "(?i)x\u0130stanbul", []string{"X\u0130STANBUL"}},
		{"case-insensitive unicode same group as ascii", `(?i)databaſe error`, []string{"DATABASE ERROR"}},

		// Nothing required.
		{"dot plus", `.+`, nil},
		{"class only", `[a-z]+`, nil},
		{"invalid", `(`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, Literals(tc.pattern))
		})
	}
}

func TestNeedles(t *testing.T) {
	for _, tc := range []struct {
		name            string
		pattern         string
		maxConjunctions int
		want            string
	}{
		// Alternation.
		{"alternation", `foo|bar`, 64, `{"bar"} or {"foo"}`},
		{"alternation joined to a suffix", `(GET|POST) /api/users`, 64, `{"GET /api/users"} or {"POST /api/users"}`},
		{"alternation joined to a prefix", `user_id=(123456|789012)`, 64, `{"user_id=123456"} or {"user_id=789012"}`},
		{"factored into a class", `error_code=500|error_code=503`, 64, `{"error_code=500"} or {"error_code=503"}`},
		{"alternation on both sides", `(GET|PUT) /api (ok|fail)`, 64, `{"GET /api fail"} or {"GET /api ok"} or {"PUT /api fail"} or {"PUT /api ok"}`},
		{"single letters become a class", `(a|b)xyz(c|d)`, 64, `{"AxyzC"} or {"AxyzD"} or {"BxyzC"} or {"BxyzD"}`},
		{"case-insensitive", `(?i)timeout|error`, 64, `{"ERROR"} or {"TIMEOUT"}`},
		{"case-insensitive letter in a class", `(?i)status=ok`, 64, `{"STATUS=OK"}`},

		// Optional parts.
		{"optional rune", `colou?r`, 64, `{"color"} or {"colour"}`},
		{"optional suffix absorbs", `errors?`, 64, `{"error"}`},
		{"optional prefix absorbs", `x?abc`, 64, `{"abc"}`},

		// Repeats.
		{"plus on an alternation", `(abc|def)+ghi`, 64, `{"abcghi"} or {"defghi"}`},
		{"plus on a literal", `x(abcdef)+ghi`, 64, `{"abcdefghi", "xabcdef"}`},

		// Small classes become exact sets. Large ones split the run.
		{"small class", `id=[0-3]x`, 64, `{"id=0x"} or {"id=1x"} or {"id=2x"} or {"id=3x"}`},
		{"class letters uppercased", `[ab]cd`, 64, `{"Acd"} or {"Bcd"}`},
		{"large class splits", `request_id=[0-9a-f]+ status=timeout`, 64, `{" status=timeout", "request_id="}`},

		// A run that would grow past maxExact is split.
		// Here the first 16 strings are flushed and the run restarts at the
		// third class. Compile(16) collapses the product with them.
		{"run split", `[0-3][0-3][0-3]x`, 16, `{"0x"} or {"1x"} or {"2x"} or {"3x"}`},

		// Non-exact alternation, each branch walked on its own.
		{"wildcard branches", `abc.*def|xyz.*uvw`, 64, `{"abc", "def"} or {"uvw", "xyz"}`},
		{"branch with nothing required", `abc|.*`, 64, "TRUE"},
		{"empty branch", `abc|`, 64, "TRUE"},
		{"alternation next to required text", `kubelet.*(abc.*|def.*)`, 64, `{"abc", "kubelet"} or {"def", "kubelet"}`},

		// Fixed exact-set enumeration is independent of the final DNF cap.
		// The basic walk keeps the plain text next to an alternation even
		// when the rich walk's alternatives exceed the DNF cap.
		{"one conjunction keeps the plain literal", `(a|b)verylongliteral`, 1, `{"verylongliteral"}`},
		{"two conjunctions collapse to shared text", `(a|b|c)xyz`, 2, `{"xyz"}`},
		{"one conjunction without required text", `foo|bar`, 1, "TRUE"},

		// Every set also carries the literals of one conjunction, so text a
		// run joined into each set is still its own literal.
		{
			"one-conjunction literals in every set", `(GET|POST|PUT|DELETE) /api/v1/(users|orders)`, 4,
			`{" /api/v1/", "orders"} or {" /api/v1/", "users"}`,
		},
		// Fixed enumeration joins all four rich alternatives into one run.
		// Unlike enumeration capped at two, it does not split the run into
		// two joined prefixes and two suffixes. Compile(2) therefore falls
		// back to basic literals, while Compile(4) keeps all complete runs.
		{
			"basic suffix survives collapsed rich run", `prefix_(a|b)_middle_(c|d)_suffix`, 2,
			`{"_middle_", "_suffix", "prefix_"}`,
		},
		{
			"fixed enumeration keeps complete rich runs", `prefix_(a|b)_middle_(c|d)_suffix`, 4,
			`{"prefix_A_middle_C_suffix"} or {"prefix_A_middle_D_suffix"} or {"prefix_B_middle_C_suffix"} or {"prefix_B_middle_D_suffix"}`,
		},

		// Nothing required.
		{"star", `(abcdef)*`, 64, "TRUE"},
		{"class only", `[a-z]+`, 64, "TRUE"},
		{"empty pattern", ``, 64, "TRUE"},
		{"invalid", `(`, 64, "TRUE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, Needles(tc.pattern).Compile(tc.maxConjunctions).String())
		})
	}
}

func TestNeedles_JoinedCross(t *testing.T) {
	upperLong := func(s string) (string, bool) { return strings.ToUpper(s), len(s) >= 6 }
	for _, tc := range []struct {
		name    string
		pattern string
		mapLit  func(string) (string, bool)
		want    map[int]string
	}{
		{
			name:    "whole joined literals",
			pattern: `(GET|PUT) /api (ok|fail)`,
			want: map[int]string{
				1: `{" /api "}`,
				2: `{" /api ", "GET"} or {" /api ", "PUT"}`,
				4: `{"GET /api fail"} or {"GET /api ok"} or {"PUT /api fail"} or {"PUT /api ok"}`,
			},
		},
		{
			name:    "folded literals with retained basic alternatives",
			pattern: `(GETGET|PUTPUT) /api (okayokay|failfail)`,
			mapLit:  upperLong,
			want: map[int]string{
				1: `{" /API "}`,
				2: `{" /API ", "GETGET"} or {" /API ", "PUTPUT"}`,
				4: `{"GETGET /API FAILFAIL"} or {"GETGET /API OKAYOKAY"} or {"PUTPUT /API FAILFAIL"} or {"PUTPUT /API OKAYOKAY"}`,
			},
		},
		{
			name:    "folded literals with short basic alternatives dropped",
			pattern: `(get|put) /api (ok|fail)`,
			mapLit:  upperLong,
			want: map[int]string{
				1: `{" /API "}`,
				2: `{" /API "}`,
				4: `{"GET /API FAIL"} or {"GET /API OK"} or {"PUT /API FAIL"} or {"PUT /API OK"}`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := Needles(tc.pattern)
			if tc.mapLit != nil {
				e = e.Map(tc.mapLit)
			}
			for _, cap := range []int{1, 2, 4} {
				t.Run("cap="+strconv.Itoa(cap), func(t *testing.T) {
					require.Equal(t, tc.want[cap], e.Compile(cap).String())
				})
			}
		})
	}
}

func TestNeedles_JoinedCrossWithMandatorySeed(t *testing.T) {
	for _, seedFirst := range []bool{true, false} {
		t.Run("seedFirst="+strconv.FormatBool(seedFirst), func(t *testing.T) {
			for _, tc := range []struct {
				cap  int
				want string
			}{
				{1, `{" /api ", "tenant=acme"}`},
				{2, `{" /api ", "GET", "tenant=acme"} or {" /api ", "PUT", "tenant=acme"}`},
				{4, `{"GET /api fail", "tenant=acme"} or {"GET /api ok", "tenant=acme"} or {"PUT /api fail", "tenant=acme"} or {"PUT /api ok", "tenant=acme"}`},
			} {
				t.Run("cap="+strconv.Itoa(tc.cap), func(t *testing.T) {
					ops := []needle.Expr{Needles(`(GET|PUT) /api (ok|fail)`), needle.Lit("tenant=acme")}
					if seedFirst {
						ops[0], ops[1] = ops[1], ops[0]
					}
					require.Equal(t, tc.want, needle.And(ops...).Compile(tc.cap).String())
				})
			}

			t.Run("mapped cap=4", func(t *testing.T) {
				ops := []needle.Expr{Needles(`(GETGET|PUTPUT) /api (okayokay|failfail)`), needle.Lit("tenant=acme")}
				if seedFirst {
					ops[0], ops[1] = ops[1], ops[0]
				}
				e := needle.And(ops...).Map(func(s string) (string, bool) { return strings.ToUpper(s), len(s) >= 6 })
				require.Equal(t,
					`{"GETGET /API FAILFAIL", "TENANT=ACME"} or {"GETGET /API OKAYOKAY", "TENANT=ACME"} or {"PUTPUT /API FAILFAIL", "TENANT=ACME"} or {"PUTPUT /API OKAYOKAY", "TENANT=ACME"}`,
					e.Compile(4).String(),
				)
			})
		})
	}
}

func TestNeedles_OrCollapse(t *testing.T) {
	upper := func(s string) (string, bool) { return strings.ToUpper(s), true }
	// The two regexes have five alternatives in total. Their shared text
	// must survive combining and mapping before the final cap.
	e := needle.Or(
		Needles(`(get|put) foo`).Map(upper),
		Needles(`(1|2|3) foobaz`).Map(upper),
	)
	for _, maxConjunctions := range []int{1, 2, 3, 4, 5, 64} {
		t.Run(strconv.Itoa(maxConjunctions), func(t *testing.T) {
			want := `{" FOO"}`
			if maxConjunctions >= 5 {
				want = `{"1 FOOBAZ"} or {"2 FOOBAZ"} or {"3 FOOBAZ"} or {"GET FOO"} or {"PUT FOO"}`
			}
			require.Equal(t, want, e.Compile(maxConjunctions).String())
		})
	}
}

func TestNeedles_CompileAfterMap(t *testing.T) {
	t.Run("OR survives walking", func(t *testing.T) {
		// Neither branch is exact. Walking must not collapse the alternation
		// before the caller chooses its DNF cap.
		e := Needles(`alpha.*left|beta.*right`)
		require.Equal(t, `{"alpha", "left"} or {"beta", "right"}`, e.Compile(2).String())
		require.Equal(t, "TRUE", e.Compile(1).String())
	})

	t.Run("map precedes the DNF cap", func(t *testing.T) {
		// There is no shared case-sensitive literal. Folding before the
		// final cap reveals one; eagerly collapsing the OR would lose it.
		e := Needles(`foo|FOO`)
		require.Equal(t, "TRUE", e.Compile(1).String())
		mapped := e.Map(func(s string) (string, bool) { return strings.ToUpper(s), true })
		require.Equal(t, `{"FOO"}`, mapped.Compile(1).String())
	})
}

// A long counted repeat adds at most maxRepeatBytes to a run, and the text
// after it starts a new run, because the copies left out sit in between.
func TestLiterals_LongRepeat(t *testing.T) {
	a := strings.Repeat("a", maxRepeatBytes)
	require.Equal(t, []string{"ab", "x" + a}, Literals(`xa{1000}b`))
	for _, lit := range Literals(strings.Repeat("a{1000}", 100)) {
		require.LessOrEqual(t, len(lit), 2*maxRepeatBytes)
	}
	require.Equal(t, []string{"abcabcabcx"}, Literals(`(abc){3}x`))
}

// For random patterns and random lines they match, every n-gram of every
// literal must be one the index emits for that line, for every index version.
// Otherwise a lookup would miss the line.
func TestLiterals_NoFalseNegatives(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	checked := 0
	for range 20000 {
		pattern := randomPattern(rng, 3)
		re, err := regexp.Compile(pattern)
		if err != nil {
			continue
		}
		literals := Literals(pattern)
		if len(literals) == 0 {
			continue
		}
		parsed, err := syntax.Parse(pattern, syntax.Perl)
		require.NoError(t, err)

		for _, foldNonASCII := range []bool{false, true} {
			for range 2 {
				var sb strings.Builder
				sb.WriteString(randomText(rng))
				generateMatch(rng, parsed, &sb, foldNonASCII)
				sb.WriteString(randomText(rng))
				line := sb.String()
				// Generation ignores anchors, so let the engine decide.
				if !re.MatchString(line) {
					continue
				}
				checked++
				for _, version := range logline.AllVersions() {
					if foldNonASCII && (version == "v3" || version == "v4") {
						continue
					}
					for n := 1; n <= 6; n++ {
						if missing := missingNgram(t, version, n, literals, line); missing != "" {
							t.Fatalf("false negative: version=%s n=%d pattern=%q line=%q literals=%q missing=%q",
								version, n, pattern, line, literals, missing)
						}
					}
				}
			}
		}
	}
	require.Greater(t, checked, 1000)
}

// missingNgram returns the first term a literal needs that the index does not
// emit for line, or "" when all are present.
func missingNgram(t *testing.T, version string, n int, literals []string, line string) string {
	t.Helper()
	extract, err := logline.ExtractorForVersion(version)
	require.NoError(t, err)
	format, err := logline.FormatterForVersion(version)
	require.NoError(t, err)

	indexed := map[string]struct{}{}
	for _, key := range extract(n, line, nil, nil, nil) {
		indexed[format(key, n)] = struct{}{}
	}
	for _, lit := range literals {
		for _, key := range extract(n, lit, nil, nil, nil) {
			if term := format(key, n); !isIndexed(indexed, term) {
				return term
			}
		}
	}
	return ""
}

func isIndexed(indexed map[string]struct{}, term string) bool {
	_, ok := indexed[term]
	return ok
}

var (
	atoms    = []string{"a", "b", "k", "s", "K", "S", "x", "1", "2", "9", "_", "-", ".", " ", ":", "é", "\u212A", "\u017F", "\u0130", "\u0131"}
	textPool = []rune{'a', 'k', 's', 'Z', '0', '7', '_', '-', ' ', ',', '"', '\\', '\n', 'é', '\u212A', '\u017F', '\u0130', '\u0131', '\uFFFD'}
)

func randomText(rng *rand.Rand) string {
	var sb strings.Builder
	for i := rng.Intn(4); i > 0; i-- {
		sb.WriteRune(textPool[rng.Intn(len(textPool))])
	}
	return sb.String()
}

func randomPattern(rng *rand.Rand, depth int) string {
	if depth == 0 {
		var sb strings.Builder
		for i := 1 + rng.Intn(8); i > 0; i-- {
			sb.WriteString(regexp.QuoteMeta(atoms[rng.Intn(len(atoms))]))
		}
		return sb.String()
	}
	switch rng.Intn(14) {
	case 0:
		return randomPattern(rng, depth-1) + "|" + randomPattern(rng, depth-1)
	case 1:
		quantifiers := []string{"*", "+", "?", "{2}", "{1,3}", "{0,2}", "{2,}"}
		return "(" + randomPattern(rng, depth-1) + ")" + quantifiers[rng.Intn(len(quantifiers))]
	case 2:
		return "(?i)" + randomPattern(rng, depth-1)
	case 3:
		return "(?i:" + randomPattern(rng, depth-1) + ")" + randomPattern(rng, depth-1)
	case 4:
		classes := []string{".*", ".+", ".", "[a-z]", "[kK]", "[sS]", "[-_]", `\d+`, `\w`, `\s`, "[^a]"}
		return classes[rng.Intn(len(classes))] + randomPattern(rng, depth-1)
	case 5:
		anchors := []string{"^", "$", `\b`, `\B`, "(?m)^", "(?s)"}
		return anchors[rng.Intn(len(anchors))] + randomPattern(rng, depth-1)
	default:
		return randomPattern(rng, depth-1) + randomPattern(rng, depth-1)
	}
}

// generateMatch appends a string re probably matches. When foldNonASCII is
// false (v3 and v4), case-folded literals keep ASCII and non-ASCII runes
// separate. When true (v5+), full SimpleFold orbits including U+017F and
// U+212A are used.
func generateMatch(rng *rand.Rand, re *syntax.Regexp, sb *strings.Builder, foldNonASCII bool) {
	switch re.Op {
	case syntax.OpLiteral:
		for _, r := range re.Rune {
			if re.Flags&syntax.FoldCase != 0 {
				orbit := []rune{r}
				for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
					if foldNonASCII || (f < utf8.RuneSelf) == (r < utf8.RuneSelf) {
						orbit = append(orbit, f)
					}
				}
				r = orbit[rng.Intn(len(orbit))]
			}
			sb.WriteRune(r)
		}
	case syntax.OpCharClass:
		if len(re.Rune) == 0 {
			return
		}
		i := 2 * rng.Intn(len(re.Rune)/2)
		lo, hi := re.Rune[i], min(re.Rune[i+1], re.Rune[i]+200)
		sb.WriteRune(lo + rune(rng.Intn(int(hi-lo)+1)))
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		sb.WriteRune(textPool[rng.Intn(len(textPool))])
	case syntax.OpCapture:
		generateMatch(rng, re.Sub[0], sb, foldNonASCII)
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			generateMatch(rng, sub, sb, foldNonASCII)
		}
	case syntax.OpAlternate:
		generateMatch(rng, re.Sub[rng.Intn(len(re.Sub))], sb, foldNonASCII)
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpRepeat:
		lo, hi := 0, 3
		switch re.Op {
		case syntax.OpPlus:
			lo = 1
		case syntax.OpQuest:
			hi = 1
		case syntax.OpRepeat:
			lo, hi = re.Min, re.Max
			if hi < 0 {
				hi = lo + 2
			}
		}
		for i := lo + rng.Intn(hi-lo+1); i > 0; i-- {
			generateMatch(rng, re.Sub[0], sb, foldNonASCII)
		}
	}
}

func TestLiterals_V5CaseFolding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pattern string
		line    string
	}{
		{"ascii s finds long s", `(?i)database timeout`, "msg=databa\u017Fe timeout"},
		{"long s finds ascii s", "(?i)databa\u017Fe timeout", "msg=database timeout"},
		{"ascii k finds kelvin", `(?i)kelvin_scale`, "unit=\u212Aelvin_scale"},
		{"kelvin finds ascii k", "(?i)\u212Aelvin_scale", "unit=kelvin_scale"},
		{"ascii i finds dotted I", `(?i)xistanbul`, "city=x\u0130stanbul"},
		{"ascii i finds dotless i", `(?i)xistanbul`, "city=x\u0131stanbul"},
		{"dotted I finds ascii i", "(?i)x\u0130stanbul", "city=xistanbul"},
		{"dotless i finds ascii I", "(?i)x\u0131stanbul", "city=XISTANBUL"},
		{"case-sensitive fold runes find own line", "x\u0130\u0131\u017F\u212Ayz", "val=x\u0130\u0131\u017F\u212Ayz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			literals := Literals(tc.pattern)
			require.NotEmpty(t, literals)
			for n := 1; n <= 6; n++ {
				require.Empty(t, missingNgram(t, "v5", n, literals, tc.line), "n=%d", n)
			}
		})
	}
}
