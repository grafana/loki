package log

import (
	"bytes"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestNewRareByte(t *testing.T) {
	for _, tc := range []struct {
		needle     string
		asciiLower bool
		rare       byte
	}{
		{needle: "exception", asciiLower: true, rare: 'x'},
		{needle: "/auth/login", asciiLower: true, rare: '/'},
		{needle: "ign", asciiLower: true, rare: 'g'},
		{needle: "payment", asciiLower: true, rare: 'y'},
		{needle: "timeout", asciiLower: true, rare: 'm'},
		{needle: "a\x01b", asciiLower: true, rare: '\x01'},
		{needle: "Error", asciiLower: false},
		{needle: "δοκιμή", asciiLower: false},
	} {
		t.Run(tc.needle, func(t *testing.T) {
			r := newRareByte([]byte(tc.needle))
			require.Equal(t, tc.asciiLower, r.asciiLower)
			if tc.asciiLower {
				require.Equal(t, tc.rare, tc.needle[r.idx])
				require.Equal(t, tc.rare, r.lower)
				require.Equal(t, bytes.ToUpper([]byte{tc.rare})[0], r.upper)
			}
		})
	}
}

func TestContainsLowerRare(t *testing.T) {
	for _, tc := range []struct {
		name     string
		line     string
		substr   string
		expected bool
	}{
		{name: "lower case match", line: "an exception happened", substr: "exception", expected: true},
		{name: "upper case match", line: "AN EXCEPTION HAPPENED", substr: "exception", expected: true},
		{name: "mixed case match", line: "an ExCePtIoN happened", substr: "exception", expected: true},
		{name: "match at start", line: "Timeout after 5s", substr: "timeout", expected: true},
		{name: "match at end", line: "request ended in a TIMEOUT", substr: "timeout", expected: true},
		{name: "whole line", line: "PAYMENT", substr: "payment", expected: true},
		{name: "rare byte found only outside the window", line: "xception", substr: "exception", expected: false},
		{name: "rare byte in both cases before the match", line: "Xx X x exception", substr: "exception", expected: true},
		{name: "upper case rare byte after lower case misses", line: "x x x EXCEPTION", substr: "exception", expected: true},
		{name: "non letter rare byte", line: "POST /AUTH/LOGIN 200", substr: "/auth/login", expected: true},
		{name: "non letter rare byte no match", line: "POST /auth/logout 200", substr: "/auth/login", expected: false},
		{name: "no match", line: "everything is fine", substr: "error", expected: false},
		{name: "empty needle", line: "anything", substr: "", expected: true},
		{name: "empty line and needle", line: "", substr: "", expected: true},
		{name: "needle longer than line", line: "err", substr: "error", expected: false},
		{name: "ascii match on non ascii line", line: "ошибка: ERROR", substr: "error", expected: true},
		{name: "kelvin sign matches k", line: "MON\u212AEY", substr: "monkey", expected: true},
		{name: "kelvin sign in a longer line", line: "level=info mon\u212Aey=value", substr: "monkey=", expected: true},
		{name: "dotted capital i matches i", line: "S\u0130GN", substr: "sign", expected: true},
		{name: "kelvin sign with a needle without k", line: "\u212A ERR\u212AOR", substr: "error", expected: false},
		{name: "dotted capital i with a needle without i", line: "\u0130 ERR\u0130OR", substr: "error", expected: false},
		{name: "kelvin sign and ascii match", line: "\u212A monkey", substr: "monkey", expected: true},
		// containsLowerUnicode compares the first byte of substr with the raw byte of the line, so a
		// rune that folds to ASCII matches only after the first byte of substr.
		{name: "kelvin sign does not match the first byte", line: "\u212Aey", substr: "key", expected: false},
		{name: "dotted capital i does not match the first byte", line: "\u0130gnore", substr: "ignore", expected: false},
		{name: "non ascii needle on ascii line", line: "ok", substr: "ö", expected: false},
		{name: "non ascii needle on non ascii line", line: "SCHÖN", substr: "schön", expected: true},
		{name: "upper case needle never matches", line: "ERROR error", substr: "Error", expected: false},
		{name: "invalid utf8 line", line: "\xff\xfeERROR", substr: "error", expected: true},
		{name: "invalid utf8 line no match", line: "\xff\xfeERR", substr: "error", expected: false},
		// In these lines the rare byte is common, so indexLowerASCII changes to scanLowerASCII.
		{name: "common rare byte with a match after the change", line: strings.Repeat("v", 200) + "LEVEL", substr: "level", expected: true},
		{name: "common rare byte with a match before the change", line: "vv level " + strings.Repeat("v", 200), substr: "level", expected: true},
		{name: "common rare byte without a match", line: strings.Repeat("vV", 200), substr: "level", expected: false},
		{name: "common rare byte that overlaps the match", line: strings.Repeat("lev", 40) + "EL", substr: "level", expected: true},
		{name: "common non letter rare byte", line: strings.Repeat("/", 200) + "/AUTH/LOGIN", substr: "/auth/login", expected: true},
		{name: "upper case rare byte only far after a lower case miss", line: "inf " + strings.Repeat("a", 100) + " INFO", substr: "info", expected: true},
		{name: "lower case rare byte only far after an upper case miss", line: "INF " + strings.Repeat("a", 100) + " info", substr: "info", expected: true},
		// Lines longer than firstWindow, which indexLowerASCII searches in windows.
		{name: "match across the first window end", line: strings.Repeat(".", firstWindow-2) + "INFO", substr: "info", expected: true},
		{name: "match in a later window", line: strings.Repeat(".", 4*firstWindow) + "Info", substr: "info", expected: true},
		{name: "long line without a match", line: strings.Repeat("info ", 2*firstWindow), substr: "infos", expected: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line, substr := []byte(tc.line), []byte(tc.substr)
			require.Equal(t, tc.expected, containsLowerFast(line, substr, newRareByte(substr)))
			require.Equal(t, tc.expected, containsLowerUnicode(line, substr), "containsLowerUnicode")
		})
	}

	// cases in filter_test.go adds long lines and lines in other scripts.
	for _, c := range cases {
		t.Run("cases/"+c.name, func(t *testing.T) {
			line, substr := []byte(c.line), []byte(c.substr)
			require.Equal(t, c.expected, containsLowerFast(line, substr, newRareByte(substr)))
		})
	}
}

func TestNewRareByteFolds(t *testing.T) {
	for _, tc := range []struct {
		needle         string
		foldsI, foldsK bool
	}{
		{needle: "error"},
		{needle: "ign"},
		{needle: "key"},
		{needle: "timeout", foldsI: true},
		{needle: "monkey", foldsK: true},
		{needle: "kiki", foldsI: true, foldsK: true},
	} {
		r := newRareByte([]byte(tc.needle))
		require.Equal(t, tc.foldsI, r.foldsI, tc.needle)
		require.Equal(t, tc.foldsK, r.foldsK, tc.needle)
	}
}

// TestOnlyTwoRunesLowerToASCII checks the fact that containsLowerRare relies on: unicode.ToLower
// maps only "İ" and the Kelvin sign from outside ASCII to ASCII. A new Unicode version that
// adds such a rune breaks this test, and containsLowerRare must then handle the new rune.
func TestOnlyTwoRunesLowerToASCII(t *testing.T) {
	got := map[rune]rune{}
	for r := rune(utf8.RuneSelf); r <= unicode.MaxRune; r++ {
		if l := unicode.ToLower(r); l < utf8.RuneSelf {
			got[r] = l
		}
	}
	require.Equal(t, map[rune]rune{'\u0130': 'i', '\u212A': 'k'}, got)
}

// FuzzContainsLower checks that containsLowerRare gives the same result as containsLowerUnicode,
// the implementation that it speeds up.
func FuzzContainsLower(f *testing.F) {
	for _, c := range cases {
		f.Add([]byte(c.line), []byte(c.substr))
	}
	for _, seed := range [][2]string{
		{"\u212Aey", "key"},
		{"MON\u212AEY", "monkey"},
		{"\u0130gnore", "ignore"},
		{"S\u0130GN", "sign"},
		{"level=warn msg=T\u0130MEOUT mon\u212Aey=1", "timeout"},
		{"ſtatus", "status"},
		{"\xff\xfe\xfdERROR", "error"},
		{"ERROR", "\xff"},
		{"short", "much longer needle"},
		{"", ""},
		{"anything", ""},
		{"Xx X x exception", "exception"},
		{"SCHÖN Ö", "ö"},
		{"ΣΑΣ ΓΕΙΑ", "γεια"},
	} {
		f.Add([]byte(seed[0]), []byte(seed[1]))
	}

	f.Fuzz(func(t *testing.T, line, substr []byte) {
		// Callers pass a lowercase needle. Test the raw needle too, since the result must match for
		// any input.
		for _, s := range [][]byte{substr, bytes.ToLower(substr)} {
			want := containsLowerUnicode(line, s)
			if got := containsLowerFast(line, s, newRareByte(s)); got != want {
				t.Fatalf("containsLowerRare(%q, %q) = %v, containsLowerUnicode = %v", line, s, got, want)
			}
		}
	})
}

// benchmarkLogLines are realistic log lines for BenchmarkContainsFilterCaseInsensitive. They
// mix logfmt, JSON and plain text.
var benchmarkLogLines = []string{
	`level=info ts=2024-03-12T10:15:32.123456789Z caller=handler.go:142 msg="request completed" method=GET path=/api/v1/users status=200 duration=12.3ms`,
	`{"level":"error","ts":"2024-03-12T10:15:33.001Z","logger":"payment-service","msg":"Payment declined by provider","order_id":"8f14e45f","amount":129.99,"currency":"EUR"}`,
	`2024-03-12 10:15:33,512 WARN  [http-nio-8080-exec-7] c.e.s.AuthController - Login attempt failed for user=jdoe from 10.42.0.17: invalid credentials`,
	`level=debug ts=2024-03-12T10:15:34.777Z caller=cache.go:88 msg="cache miss" key=session:5a1b2c3d ttl=300s backend=redis`,
	`10.42.0.17 - - [12/Mar/2024:10:15:35 +0000] "POST /auth/login HTTP/1.1" 302 0 "https://shop.example.com/" "Mozilla/5.0 (X11; Linux x86_64)"`,
	`{"level":"info","ts":"2024-03-12T10:15:36.250Z","msg":"upstream call finished","service":"inventory","latency_ms":842,"retries":2,"timeout":false}`,
	`time="2024-03-12T10:15:37Z" level=error msg="java.lang.IllegalStateException: Connection pool exhausted" thread=worker-12 pool=primary`,
	`I0312 10:15:38.901234       1 controller.go:211] Reconciling deployment default/frontend: 3/3 replicas available, generation=17 observedGeneration=17`,
}

// BenchmarkContainsFilterCaseInsensitive measures case-insensitive line filters, for example
// `|~ "(?i)error"`, on benchmarkLogLines. Each iteration tests every line once.
func BenchmarkContainsFilterCaseInsensitive(b *testing.B) {
	lines := make([][]byte, len(benchmarkLogLines))
	for i, l := range benchmarkLogLines {
		lines[i] = []byte(l)
	}
	nonASCII := make([][]byte, len(lines))
	for i, l := range lines {
		// The same lines, each with one non-ASCII rune at the end. They take the general path.
		nonASCII[i] = append(append([]byte{}, l...), " ✓"...)
	}

	for _, needle := range []string{"ign", "error", "exception", "/auth/login", "payment", "timeout"} {
		for _, set := range []struct {
			name  string
			lines [][]byte
		}{
			{"ascii", lines},
			{"nonascii", nonASCII},
		} {
			f := newContainsFilter([]byte(needle), true)
			b.Run(set.name+"/"+needle, func(b *testing.B) {
				var n int
				for b.Loop() {
					for _, l := range set.lines {
						if f.Filter(l) {
							n++
						}
					}
				}
				res = n > 0
			})
		}
	}
}

// BenchmarkContainsFilterCaseInsensitiveLongLine covers the cases where the rare byte search has
// the most cost: a match near the start of a long line, and a line where the rare byte is common.
func BenchmarkContainsFilterCaseInsensitiveLongLine(b *testing.B) {
	long := []byte("level=info " + strings.Repeat("level=info msg=\"request served\" duration=12ms path=/api/v1/query status=200 ", 200))
	for _, tc := range []struct {
		name   string
		line   []byte
		needle string
	}{
		{"match at start", long, "info"},
		{"no match", long, "exception"},
		{"common rare byte", bytes.Repeat([]byte("v"), len(long)), "level"},
	} {
		f := newContainsFilter([]byte(tc.needle), true)
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(tc.line)))
			var n int
			for b.Loop() {
				if f.Filter(tc.line) {
					n++
				}
			}
			res = n > 0
		})
	}
}
