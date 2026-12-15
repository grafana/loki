package syntax

import (
	"unicode"

	"github.com/grafana/regexp/syntax"
	"github.com/prometheus/prometheus/model/labels"
)

// SplitFiltersAndMatchers splits empty matchers off, which are treated as filters, see #220
func SplitFiltersAndMatchers(allMatchers []*labels.Matcher) (filters, matchers []*labels.Matcher) {
	for _, matcher := range allMatchers {
		// If a matcher matches "", we need to fetch possible chunks where
		// there is no value and will therefore not be in our label index.
		// e.g. {foo=""} and {foo!="bar"} both match "", so we need to return
		// chunks which do not have a foo label set. When looking entries in
		// the index, we should ignore this matcher to fetch all possible chunks
		// and then filter on the matcher after the chunks have been fetched.
		if matcher.Matches("") {
			// Skip a matcher that matches every value. It cannot narrow the result.
			if IsMatchAll(matcher) {
				continue
			}
			filters = append(filters, matcher)
		} else {
			matchers = append(matchers, matcher)
		}
	}
	return
}

// IsMatchAll reports whether the matcher matches every string, including the empty string.
//
// A true result is certain. A false result means that the matcher does not match every
// string, or that IsMatchAll cannot tell. A true result covers at least these forms:
//   - .* and other ways to write it, such as (.*), (?s:.*) and [\s\S]*
//   - a group of these forms with a *, + or ? operator, such as (.*)+ and (.*)?
//   - a star over a group of alternatives where one is any character, such as (ab|.)*
//   - an alternation with one of these forms as a branch, such as a|.*
//   - a concatenation of these forms, such as .*.*
//   - these forms with ^ at the start, $ at the end, or both, such as ^.*$
//
// A dot that excludes a newline, as in (?-s:.*), does not match every string.
func IsMatchAll(m *labels.Matcher) bool {
	if m.Type != labels.MatchRegexp {
		return false
	}

	// Parse the expression with the flags that Prometheus uses. The dot then matches a newline too.
	re, err := syntax.Parse(m.Value, syntax.Perl|syntax.DotNL)
	if err != nil {
		return false
	}
	return matchesEverything(withoutEdgeAnchors(re))
}

// withoutEdgeAnchors returns re without a begin-text anchor at its start and an
// end-text anchor at its end. It does not modify re.
func withoutEdgeAnchors(re *syntax.Regexp) *syntax.Regexp {
	if re.Op != syntax.OpConcat {
		return re
	}

	// Prometheus matches the whole value, so an anchor at an edge changes nothing.
	parts := re.Sub
	if len(parts) > 0 && parts[0].Op == syntax.OpBeginText {
		parts = parts[1:]
	}
	if len(parts) > 0 && parts[len(parts)-1].Op == syntax.OpEndText {
		parts = parts[:len(parts)-1]
	}
	return &syntax.Regexp{Op: syntax.OpConcat, Sub: parts}
}

// matchesEverything reports whether re matches every string. A false result can also
// mean that matchesEverything cannot tell.
func matchesEverything(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpCapture, syntax.OpPlus, syntax.OpQuest:
		// Each of these matches every string that its operand matches.
		return matchesEverything(re.Sub[0])
	case syntax.OpStar:
		// Repeating any character matches every string. Repeating an expression
		// that matches every string does too.
		return matchesAnyChar(re.Sub[0]) || matchesEverything(re.Sub[0])
	case syntax.OpAlternate:
		for _, branch := range re.Sub {
			if matchesEverything(branch) {
				return true
			}
		}
	case syntax.OpConcat:
		// An empty concatenation matches only the empty string.
		if len(re.Sub) == 0 {
			return false
		}

		// Each part matches every string, so one part takes the whole value and the
		// other parts take the empty string.
		for _, part := range re.Sub {
			if !matchesEverything(part) {
				return false
			}
		}
		return true
	}
	return false
}

// matchesAnyChar reports whether re matches every string of one character.
func matchesAnyChar(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpAnyChar:
		return true
	case syntax.OpCharClass:
		// The parser merges adjacent ranges, so a class of every character has one range.
		return len(re.Rune) == 2 && re.Rune[0] == 0 && re.Rune[1] == unicode.MaxRune
	case syntax.OpCapture:
		return matchesAnyChar(re.Sub[0])
	case syntax.OpAlternate:
		for _, branch := range re.Sub {
			if matchesAnyChar(branch) {
				return true
			}
		}
	}
	return false
}
