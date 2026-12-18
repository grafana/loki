package log

// This file contains the required-literal prefilter for regexpFilter.
//
// RegexSimplifier cannot change some regexps into contains or equals filters.
// For these regexps, the regexp engine examines every line. Most lines do not
// match, and the engine is slow to find that a line does not match. The
// prefilter makes this frequent case fast:
//
//  1. When parseRegexpFilter makes the filter, extractRequirements walks the
//     simplified syntax tree one time. It collects the literals that every
//     match contains:
//     - Required literals. Every match contains each of these literals.
//     - Any-of groups. Every match contains at least one literal of the group.
//     A group has one literal for each branch of an alternation.
//  2. bestPrefilter selects the most selective requirement. This is the
//     longest required literal. If there is no usable required literal, it is
//     the any-of group whose shortest literal is the longest. bestPrefilter
//     does not use literals shorter than minRequiredLiteralLen. It also does
//     not use groups larger than maxAnyOfLiterals.
//  3. If there is a usable requirement, newRegexpFilterWithPrefilter returns a
//     prefilteredRegexpFilter. For each line, its Filter method examines the
//     prefilter literals first. If the line contains none of them, Filter
//     rejects the line. If the line contains one of them, Filter runs the
//     regexp.
//
// The prefilter rejects only the lines that the regexp cannot match. Thus, the
// filter results do not change. The extraction is conservative. A part of the
// regexp that the extraction does not understand gives no literal.
//
// Regexps that start with ^ or \A get no prefilter. Label regexps also get no
// prefilter. For these regexps, the regexp engine already stops quickly on a
// line that does not match.

import (
	"bytes"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/grafana/regexp/syntax"
)

// minRequiredLiteralLen is the length, in bytes, of the shortest literal that
// regexpFilter uses in a prefilter. Shorter literals occur in too many lines,
// so they do not decrease the work.
const minRequiredLiteralLen = 3

// maxAnyOfLiterals is the maximum number of literals in an any-of prefilter.
//
// The prefilter scans a rejected line one time for each literal. A regexp with
// that many alternatives and no literal prefix usually needs microseconds per
// line in the backtracker. Thus, 32 SIMD scans are still much faster.
//
// In production data, the prefilter costs less than one tenth of the regexp
// cost for groups of up to 32 literals. Above approximately 64 literals, the
// prefilter costs more than the regexp.
const maxAnyOfLiterals = 32

// prefilteredRegexpFilter is a regexpFilter with a literal prefilter.
//
// It is a type that is different from regexpFilter. Thus, regexpFilter.Filter
// stays small, and the compiler can inline it for regexps without a prefilter.
type prefilteredRegexpFilter struct {
	regexpFilter
	prefilter *literalPrefilter
}

// Filter rejects line if line contains none of the prefilter literals.
// Otherwise, Filter runs the regexp.
func (r prefilteredRegexpFilter) Filter(line []byte) bool {
	return r.prefilter.mayMatch(line) && r.Match(line)
}

// ToStage returns a stage that uses the prefilter. The ToStage method of the
// embedded regexpFilter does not use the prefilter.
func (r prefilteredRegexpFilter) ToStage() Stage {
	return NewStageFunc(nil, lineFilterHints(), func(_ int64, line UnsafeBytes, _ *LabelsBuilder) (UnsafeBytes, bool) {
		return line, r.Filter(line.UnsafeData)
	})
}

// literalPrefilter rejects lines that a regexp cannot match. Every match of the
// regexp contains at least one of its literals.
type literalPrefilter struct {
	literals []requiredLiteral
}

// mayMatch reports whether line contains at least one of the literals.
func (p *literalPrefilter) mayMatch(line []byte) bool {
	for _, l := range p.literals {
		if l.containedIn(line) {
			return true
		}
	}
	return false
}

// requiredLiteral is a literal that a match of a regexp contains.
type requiredLiteral struct {
	// text is lowercase when fold is true.
	text []byte
	// fold is true when the prefilter matches the literal case-insensitively.
	fold bool
}

func (l requiredLiteral) containedIn(line []byte) bool {
	if l.fold {
		return containsLower(line, l.text)
	}
	return bytes.Contains(line, l.text)
}

// containedBy reports whether every line that contains o also contains l.
func (l requiredLiteral) containedBy(o requiredLiteral) bool {
	return l.fold == o.fold && bytes.Contains(o.text, l.text)
}

// requirements describes the literals that every match of a regexp contains.
// The extraction is conservative. It can miss literals, but it reports only
// literals that every match contains.
type requirements struct {
	// all are literals that every match contains.
	all []requiredLiteral
	// anyOf are groups of literals. Every match contains at least one literal
	// of each group.
	anyOf [][]requiredLiteral
}

// bestRequired returns the longest literal in r.all that has at least
// minRequiredLiteralLen bytes. If there is no such literal, it returns nil.
//
// It skips case-sensitive literals that are in prefix. If two literals have
// the same length, it prefers the case-sensitive literal, because
// bytes.Contains is several times faster than containsLower.
func (r requirements) bestRequired(prefix string) *requiredLiteral {
	var best *requiredLiteral
	for i := range r.all {
		l := &r.all[i]
		if len(l.text) < minRequiredLiteralLen || (!l.fold && strings.Contains(prefix, string(l.text))) {
			continue
		}
		if best == nil || len(l.text) > len(best.text) || (len(l.text) == len(best.text) && best.fold && !l.fold) {
			best = l
		}
	}
	return best
}

// bestAnyOf returns the group in r.anyOf whose shortest literal is the
// longest. If two groups are equal, it prefers the group with fewer literals.
// If r.anyOf is empty, it returns nil.
func (r requirements) bestAnyOf() []requiredLiteral {
	var best []requiredLiteral
	bestMin := 0
	for _, g := range r.anyOf {
		m := len(slices.MinFunc(g, func(a, b requiredLiteral) int { return len(a.text) - len(b.text) }).text)
		if best == nil || m > bestMin || (m == bestMin && len(g) < len(best)) {
			best, bestMin = g, m
		}
	}
	return best
}

// best returns the literals of the best requirement. This is one required
// literal. If there is no usable required literal, it is an any-of group. If
// there is no usable requirement, best returns nil.
//
// prefix is the literal prefix of the compiled regexp. The regexp engine
// already finds the prefix with one scan before it tries a match. Thus,
// required literals in the prefix add nothing. An any-of group scans the line
// one time for each literal. Thus, best does not use a group when the prefix
// has at least minRequiredLiteralLen bytes.
func (r requirements) best(prefix string) []requiredLiteral {
	if l := r.bestRequired(prefix); l != nil {
		return []requiredLiteral{*l}
	}
	if len(prefix) >= minRequiredLiteralLen {
		return nil
	}
	return r.bestAnyOf()
}

// bestPrefilter returns a prefilter for re. If re has no usable literals, it
// returns nil. prefix is the literal prefix of the compiled regexp.
func bestPrefilter(re *syntax.Regexp, prefix string) *literalPrefilter {
	if lits := extractRequirements(re).best(prefix); lits != nil {
		return &literalPrefilter{literals: lits}
	}
	return nil
}

// startsWithBeginText reports whether re starts with an anchor for the start
// of the text. This anchor is ^ without the m flag, or \A.
func startsWithBeginText(re *syntax.Regexp) bool {
	for {
		switch re.Op {
		case syntax.OpBeginText:
			return true
		case syntax.OpCapture:
			re = re.Sub[0]
		case syntax.OpConcat:
			if len(re.Sub) == 0 {
				return false
			}
			re = re.Sub[0]
		default:
			return false
		}
	}
}

// extractRequirements returns the literals that every match of re contains.
// The caller must simplify re first, so that re has no counted repetitions.
func extractRequirements(re *syntax.Regexp) requirements {
	var b literalBuilder
	b.walk(re)
	b.flush()
	return b.req
}

// literalBuilder collects runs of literal text that every match of a regexp
// contains, in sequence and without gaps.
type literalBuilder struct {
	req     requirements
	cur     []byte
	curFold bool
}

// flush ends the current run of literal text.
func (b *literalBuilder) flush() {
	if len(b.cur) > 0 {
		b.req.all = append(b.req.all, requiredLiteral{text: b.cur, fold: b.curFold})
	}
	b.cur = nil
}

func (b *literalBuilder) addRune(r rune, fold bool) {
	if !literalRuneSafe(r, fold) {
		b.flush()
		return
	}
	if len(b.cur) > 0 && fold != b.curFold {
		b.flush()
	}
	if fold {
		r = unicode.ToLower(r)
	}
	b.curFold = fold
	b.cur = utf8.AppendRune(b.cur, r)
}

// literalRuneSafe reports whether the prefilter matches r in the same way as
// the regexp engine.
//
// The regexp engine decodes invalid UTF-8 as utf8.RuneError. Thus, a literal
// U+FFFD in the pattern matches bytes that bytes.Contains does not match.
//
// For case-insensitive literals, the regexp engine matches every rune in the
// unicode.SimpleFold orbit of r. But containsLower folds only ASCII reliably.
// The only ASCII letters with a non-ASCII rune in their orbit are 'k' (KELVIN
// SIGN) and 's' (LATIN SMALL LETTER LONG S).
func literalRuneSafe(r rune, fold bool) bool {
	if r == utf8.RuneError {
		return false
	}
	if !fold {
		return true
	}
	switch unicode.ToLower(r) {
	case 'k', 's':
		return false
	}
	return r < utf8.RuneSelf
}

func (b *literalBuilder) walk(re *syntax.Regexp) {
	switch re.Op {
	case syntax.OpLiteral:
		fold := re.Flags&syntax.FoldCase != 0
		for _, r := range re.Rune {
			b.addRune(r, fold)
		}
	case syntax.OpCapture:
		b.walk(re.Sub[0])
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			b.walk(sub)
		}
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpBeginText, syntax.OpEndText, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		// These operators match no characters. Thus, the text before and
		// after them stays adjacent.
	case syntax.OpPlus:
		// A match of x+ contains x at least one time. The builder does not
		// join x with the text around it.
		b.flush()
		sub := extractRequirements(re.Sub[0])
		b.req.all = append(b.req.all, sub.all...)
		b.req.anyOf = append(b.req.anyOf, sub.anyOf...)
	case syntax.OpAlternate:
		b.flush()
		perBranch := make([]requirements, len(re.Sub))
		for i, sub := range re.Sub {
			perBranch[i] = extractRequirements(sub)
		}
		b.req.all = append(b.req.all, commonRequiredLiterals(perBranch)...)
		if g := anyOfBranches(perBranch); g != nil {
			b.req.anyOf = append(b.req.anyOf, g)
		}
	default:
		// Optional parts (star, quest), character classes and any-char
		// operators end the current run. They give no literal.
		b.flush()
	}
}

// commonRequiredLiterals returns the required literals of a branch that all
// other branches also require. Another branch can contain the same literal, or
// a longer literal that contains it.
func commonRequiredLiterals(perBranch []requirements) []requiredLiteral {
	var out []requiredLiteral
	for i, r := range perBranch {
		for _, cand := range r.all {
			if inAllBranches(cand, perBranch, i) && !containedByAny(cand, out) {
				out = append(out, cand)
			}
		}
	}
	return out
}

func inAllBranches(cand requiredLiteral, perBranch []requirements, skip int) bool {
	for j, r := range perBranch {
		if j != skip && !containedByAny(cand, r.all) {
			return false
		}
	}
	return true
}

func containedByAny(l requiredLiteral, lits []requiredLiteral) bool {
	return slices.ContainsFunc(lits, l.containedBy)
}

// anyOfBranches returns literals so that every match of an alternation
// contains at least one of them. These literals are the best requirement of
// each branch. It returns nil if a branch has no usable requirement. It also
// returns nil if the group has more than maxAnyOfLiterals literals.
func anyOfBranches(perBranch []requirements) []requiredLiteral {
	var g []requiredLiteral
	for _, r := range perBranch {
		lits := r.best("")
		if lits == nil {
			return nil
		}
		g = append(g, lits...)
	}
	g = minimizeAnyOf(g)
	if len(g) > maxAnyOfLiterals {
		return nil
	}
	return g
}

// minimizeAnyOf removes duplicate literals from g. Then it removes each literal
// that contains another literal of the group. A line that contains the longer
// literal also contains the shorter literal. Thus, the longer literal adds
// nothing to an any-of check.
func minimizeAnyOf(g []requiredLiteral) []requiredLiteral {
	var uniq []requiredLiteral
	for _, l := range g {
		if !slices.ContainsFunc(uniq, func(o requiredLiteral) bool { return l.containedBy(o) && o.containedBy(l) }) {
			uniq = append(uniq, l)
		}
	}
	var out []requiredLiteral
	for i, l := range uniq {
		containsOther := false
		for j, o := range uniq {
			if j != i && o.containedBy(l) {
				containsOther = true
				break
			}
		}
		if !containsOther {
			out = append(out, l)
		}
	}
	return out
}
