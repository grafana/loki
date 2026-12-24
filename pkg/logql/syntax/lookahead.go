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
// It only sees input that the Scanner has buffered. That is the whole query,
// because the buffer has room for the longest query that the parser accepts, and
// the parser reads from a strings.Reader, which fills the buffer in one Read. A
// reader that returns the query in parts would cut the lookahead short.
type lookahead struct {
	s    *Scanner
	rest []byte
}

func newLookahead(s *Scanner) lookahead {
	s.Peek() // fills the buffer if nothing was read yet
	// The Scanner is always one rune ahead: srcPos is after the rune that Peek returns.
	return lookahead{s: s, rest: s.srcBuf[s.srcPos-s.lastCharLen : s.srcEnd]}
}

// next returns the next rune, or scanner.EOF at the end of the input.
func (la *lookahead) next() rune {
	if len(la.rest) == 0 {
		return scanner.EOF
	}
	r, size := utf8.DecodeRune(la.rest)
	la.advance(size)
	return r
}

func (la *lookahead) trimSpace() {
	la.takeWhile(unicode.IsSpace)
}

// takeWhile returns the longest run of next runes that all satisfy accept.
func (la *lookahead) takeWhile(accept func(rune) bool) []byte {
	run := la.rest[:len(la.rest)-len(bytes.TrimLeftFunc(la.rest, accept))]
	la.advance(len(run))
	return run
}

// advance skips n bytes, and reports the next rune if it is invalid. The parser
// can reject the query before the Scanner gets to that rune, with an error that
// does not mention it.
func (la *lookahead) advance(n int) {
	if n == 0 {
		return
	}
	la.rest = la.rest[n:]

	if len(la.rest) == 0 || la.s.Error == nil {
		return
	}
	switch r, size := utf8.DecodeRune(la.rest); {
	case r == utf8.RuneError && size == 1:
		la.s.Error(la.s, "invalid UTF-8 encoding")
	case r == 0:
		la.s.Error(la.s, "invalid character NUL")
	}
}

// tryScan extends the current token with the runes after it that satisfy accept,
// and parses the result. It advances the Scanner past those runes only if there
// are any and parse succeeds.
func tryScan[T any](s *Scanner, accept func(rune) bool, parse func(string) (T, error)) (T, bool) {
	var zero T

	la := newLookahead(s)
	suffix := string(la.takeWhile(accept))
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
