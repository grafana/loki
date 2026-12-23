package syntax

import (
	"bytes"
	"text/scanner"
	"unicode"
	"unicode/utf8"
)

// lookahead reads the input that follows the current token without advancing the
// Scanner. A Scanner holds its whole input buffer, so copying one to look ahead
// allocates more than 128KB.
//
// It only sees input that the Scanner has buffered. That is all of it, because
// the buffer has room for the longest query that the parser accepts.
type lookahead struct {
	rest []byte
}

func newLookahead(s *Scanner) lookahead {
	s.Peek() // fills the buffer if nothing was read yet
	// The Scanner is always one rune ahead: srcPos is after the rune that Peek returns.
	return lookahead{rest: s.srcBuf[s.srcPos-s.lastCharLen : s.srcEnd]}
}

// next returns the next rune, or scanner.EOF at the end of the input.
func (la *lookahead) next() rune {
	if len(la.rest) == 0 {
		return scanner.EOF
	}
	r, size := utf8.DecodeRune(la.rest)
	la.rest = la.rest[size:]
	return r
}

func (la *lookahead) trimSpace() {
	la.rest = bytes.TrimLeftFunc(la.rest, unicode.IsSpace)
}

// takeWhile returns the longest run of next runes that all satisfy accept.
func (la *lookahead) takeWhile(accept func(rune) bool) string {
	after := bytes.TrimLeftFunc(la.rest, accept)
	run := la.rest[:len(la.rest)-len(after)]
	la.rest = after
	return string(run)
}

// tryScan extends the current token with the runes after it that satisfy accept,
// and parses the result. It advances the Scanner past those runes only if there
// are any and parse succeeds.
func tryScan[T any](s *Scanner, accept func(rune) bool, parse func(string) (T, error)) (T, bool) {
	var zero T

	la := newLookahead(s)
	suffix := la.takeWhile(accept)
	if suffix == "" {
		return zero, false
	}

	value, err := parse(s.TokenText() + suffix)
	if err != nil {
		return zero, false
	}

	for range utf8.RuneCountInString(suffix) {
		s.Next()
	}
	return value, true
}
