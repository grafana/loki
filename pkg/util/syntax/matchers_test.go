package syntax

import (
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

// matchAllProbes holds values that expose a wrong dot flag or a wrong class bound: line breaks,
// invalid UTF-8, multi-byte characters and U+10FFFF.
var matchAllProbes = []string{
	"",
	"a",
	"\x00",
	"x\ny",
	"\n",
	"x\r\ny",
	"x\u2028y",
	"\xff\xfe",
	"h\u00e9llo w\u00f6rld",
	"\u20ac",
	"\U0010ffff",
	strings.Repeat("ab\n", 100),
}

var matchAllPatterns = []struct {
	name    string
	pattern string
	want    bool
}{
	{"returns true for the regular expression .*", `.*`, true},
	{"returns true for a group around .*", `(.*)`, true},
	{"returns true for a non-capturing group around .*", `(?:.*)`, true},
	{"returns true for .* with the dot matching a newline", `(?s:.*)`, true},
	{"returns true for .* with a case-insensitive flag", `(?i).*`, true},
	{"returns true for a non-greedy .*", `.*?`, true},
	{"returns true for a repetition of a class of every character", `[\s\S]*`, true},
	{"returns true for a repetition of a class from U+0000 to U+10FFFF", `[\x00-\x{10FFFF}]*`, true},
	{"returns true for two .* in a row", `.*.*`, true},
	{"returns true for two groups of .* in a row", `(.*)(.*)`, true},
	{"returns true for .* as the second alternative", `a|.*`, true},
	{"returns true for .* as the first alternative", `.*|a`, true},
	{"returns true for .* between other alternatives", `a|b|.*|c`, true},
	{"returns true for .* with an empty alternative", `.*|`, true},
	{"returns true for a group of .* that repeats at least once", `(.*)+`, true},
	{"returns true for an optional group of .*", `(.*)?`, true},
	{"returns true for a group of .* that repeats any number of times", `(.*)*`, true},
	{"returns true for a repetition of a dot or a letter", `(.|a)*`, true},
	{"returns true for a repetition of a dot or a word", `(.|ab)*`, true},
	{"returns true for a repetition of a word or a dot", `(ab|.)*`, true},
	{"returns true for .* between a begin anchor and an end anchor", `^.*$`, true},
	{"returns true for .* after a begin anchor", `^.*`, true},
	{"returns true for .* before an end anchor", `.*$`, true},
	{"returns true for a group of .* between anchors", `^(.*)$`, true},
	{"returns true for .* between text anchors", `\A.*\z`, true},

	{"returns false for a dot that does not match a newline", `(?-s:.*)`, false},
	{"returns false for .+, which does not match the empty value", `.+`, false},
	{"returns false for .?, which matches one character at most", `.?`, false},
	{"returns false for a prefix before .*", `a.*`, false},
	{"returns false for a suffix after .*", `.*a`, false},
	{"returns false for .* with a suffix as one alternative", `.*a|b`, false},
	{"returns false for a repetition of a dot with a maximum", `.{0,5}`, false},
	{"returns false for a repetition of a dot with a minimum", `.{2,}`, false},
	{"returns false for an alternation of literals", `a|b`, false},
	{"returns false for the empty regular expression", ``, false},
	{"returns false for a group that repeats zero times", `(.*){0}`, false},
	{"returns false for a dot that repeats zero times", `.{0}`, false},
	{"returns false for a class that does not hold every character", `[a-z]*`, false},
	{"returns false for a negated class", `[^a]*`, false},
	{"returns false for a class that starts after U+0000", `[\x01-\x{10FFFF}]*`, false},
	{"returns false for a class that ends before the highest code point", `[\x00-\x{10FFFE}]*`, false},
	{"returns false for a class of the Latin-1 range", `[\x00-\x{ff}]*`, false},
	{"returns false for .+ before .*, which does not match the empty value", `.+.*`, false},
	{"returns false for .+ after .*, which does not match the empty value", `.*.+`, false},
	{"returns false for .+ between two .*, which does not match the empty value", `.*.+.*`, false},
	{"returns false for a dot after .*, which does not match the empty value", `.*.`, false},
	{"returns false for a dot before .*, which does not match the empty value", `..*`, false},
	{"returns false for a repetition of a class with no character", `[^\s\S]*`, false},
	{"returns false for .+ before a literal with an empty alternative", `.+a|`, false},
	{"returns false for .* before a literal with an empty alternative", `.*a|`, false},
	{"returns false for two .+ in a row with an empty alternative", `.+.+|`, false},
	{"returns false for a dot with an empty alternative", `.|`, false},
	{"returns false for a letter with a dot as the second alternative", `a|.`, false},
	{"returns false for a group of .+, which does not match the empty value", `(.+)`, false},
	{"returns false for a begin anchor before an end anchor", `^$`, false},
	{"returns false for .+ between anchors", `^.+$`, false},
	{"returns false for a begin anchor after .*", `.*^`, false},
	{"returns false for a line begin anchor after .*", `(?m).*^`, false},
	{"returns false for a line end anchor before .*", `(?m)$.*`, false},
	{"returns false for an end anchor before .*", `$.*`, false},
	{"returns false for a word boundary before .*", `\b.*`, false},
	{"returns false for a word boundary after .*", `.*\b`, false},
	{"returns false for a non-boundary before .*", `\B.*`, false},
	{"returns false for a repetition of a repetition of a letter", `(a*)*`, false},
	{"returns false for a repetition of an optional letter", `(a?)+`, false},
	{"returns false for an anchored empty group after .*", `.*(^$)`, false},
	{"returns false for an anchored empty group before .*", `(^$).*`, false},
	{"returns false for a repeated group of anchored .*", `(^.*$){2}`, false},
}

func TestIsMatchAll(t *testing.T) {
	for _, tc := range matchAllPatterns {
		t.Run(tc.name, func(t *testing.T) {
			m := labels.MustNewMatcher(labels.MatchRegexp, "team", tc.pattern)

			require.Equal(t, tc.want, IsMatchAll(m))
			if tc.want {
				for _, value := range matchAllProbes {
					require.Truef(t, m.Matches(value), "the matcher must match %q", value)
				}
			}
		})
	}

	t.Run("returns false for a regular expression that does not parse", func(t *testing.T) {
		m := &labels.Matcher{Type: labels.MatchRegexp, Name: "team", Value: "(.*"}

		require.False(t, IsMatchAll(m))
	})

	for _, matchType := range []labels.MatchType{labels.MatchEqual, labels.MatchNotEqual, labels.MatchNotRegexp} {
		t.Run("returns false for a matcher that uses the "+matchType.String()+" operator", func(t *testing.T) {
			require.False(t, IsMatchAll(labels.MustNewMatcher(matchType, "team", ".*")))
		})
	}
}

func TestSplitFiltersAndMatchers(t *testing.T) {
	t.Run("skips a matcher that matches every value", func(t *testing.T) {
		all := labels.MustNewMatcher(labels.MatchRegexp, "team", "a|.*")

		filters, matchers := SplitFiltersAndMatchers([]*labels.Matcher{all})

		require.Empty(t, filters)
		require.Empty(t, matchers)
	})

	t.Run("keeps a selector that matches the empty value as a filter and any other as a matcher", func(t *testing.T) {
		filter := labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev")
		partialRegexp := labels.MustNewMatcher(labels.MatchRegexp, "region", "x|")
		matcher := labels.MustNewMatcher(labels.MatchEqual, "app", "loki")
		all := labels.MustNewMatcher(labels.MatchRegexp, "team", "(.*)")

		filters, matchers := SplitFiltersAndMatchers([]*labels.Matcher{filter, partialRegexp, all, matcher})

		require.Equal(t, []*labels.Matcher{filter, partialRegexp}, filters)
		require.Equal(t, []*labels.Matcher{matcher}, matchers)
	})
}

func FuzzIsMatchAll(f *testing.F) {
	for _, tc := range matchAllPatterns {
		for _, probe := range matchAllProbes {
			f.Add(tc.pattern, probe)
		}
	}

	f.Fuzz(func(t *testing.T, pattern, value string) {
		m, err := labels.NewMatcher(labels.MatchRegexp, "team", pattern)
		if err != nil {
			t.Skip()
		}

		if IsMatchAll(m) {
			require.Truef(t, m.Matches(value), "the match-all matcher %q must match %q", pattern, value)
		}
	})
}
