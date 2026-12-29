package syntax

import (
	"fmt"
	"strings"
)

// dumpTokens lists the tokens of query, one per line, as `NAME "lexeme" line:col`,
// followed by one line per lexer error.
//
// The lexer consumes some tokens with Scanner.Next, which clears the scanner's
// token text and start position. The lexeme and its 1-based start position are
// instead derived from Scanner.Pos, the position after each token.
func dumpTokens(query string) string {
	l := &lexer{}
	l.Init(strings.NewReader(query))
	l.Scanner.Error = func(_ *Scanner, msg string) {
		l.Error(msg)
	}

	var lines []string
	var lval syntaxSymType
	prev := 0
	for {
		tok := l.Lex(&lval)
		if tok == 0 {
			break
		}
		end := l.Pos().Offset
		start := skipTrivia(query, prev, end)
		lines = append(lines, fmt.Sprintf("%s %q %s", tokenName(tok), query[start:end], lineCol(query, start)))
		prev = end
	}
	for _, err := range l.errs {
		lines = append(lines, "lexer error: "+err.Error())
	}
	return strings.Join(lines, "\n")
}

// tokenName names a token returned by Lex. Single characters are quoted.
func tokenName(tok int) string {
	if tok < syntaxPrivate {
		return fmt.Sprintf("%q", rune(tok))
	}
	return syntaxTokname(tok - syntaxPrivate + 2)
}

// skipTrivia returns the offset of the first byte in query[from:to] that is
// neither whitespace nor part of a '#' comment.
func skipTrivia(query string, from, to int) int {
	i := from
	for i < to {
		switch query[i] {
		case ' ', '\t', '\r', '\n':
			i++
		case '#':
			for i < to && query[i] != '\n' {
				i++
			}
		default:
			return i
		}
	}
	return i
}

// lineCol formats the 1-based line and column (in characters) of offset in query.
func lineCol(query string, offset int) string {
	line, col := 1, 1
	for _, r := range query[:offset] {
		if r == '\n' {
			line, col = line+1, 1
		} else {
			col++
		}
	}
	return fmt.Sprintf("%d:%d", line, col)
}

// dumpResult reports the outcome of ParseExpr on query.
func dumpResult(query string) string {
	expr, err := ParseExpr(query)
	if err != nil {
		return "error: " + err.Error()
	}
	return "parsed: " + expr.String()
}

// dumpPretty formats e with Prettify.
func dumpPretty(e Expr) string {
	return Prettify(e)
}
