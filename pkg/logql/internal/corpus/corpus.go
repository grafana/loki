// Package corpus loads the committed LogQL query corpus.
//
// A corpus file holds any number of entries. Each entry starts with a header
// line and runs until the next header line or the end of the file:
//
//	-- NAME KIND [quoted] [skip:PROPERTY="REASON"]... --
//	{app="a"} |= "x"
//
// NAME matches [A-Za-z0-9_.-]+ and KIND is "valid" or "invalid". The body is
// every line up to the next header, with one trailing newline removed. With
// "quoted" the body is a Go string literal, which lets an entry carry bytes
// that do not survive in a text file. Blank lines and lines starting with "#"
// before the first header are ignored.
package corpus

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// Property names that an entry may skip with a skip:PROPERTY="REASON" flag.
const (
	PropStringRoundTrip  = "string_roundtrip"
	PropPrettyRoundTrip  = "pretty_roundtrip"
	PropPrettyIdempotent = "pretty_idempotent"
	// The narrow properties run the pretty ones at a width that forces
	// Prettify to split lines.
	PropPrettyRoundTripNarrow  = "pretty_roundtrip_narrow"
	PropPrettyIdempotentNarrow = "pretty_idempotent_narrow"
	PropCloneEqual             = "clone_equal"
	// The differential properties compare how the query evaluates with a second
	// way to get the same answer.
	PropRegexMatchesGo   = "regex_matches_go"
	PropParserHintsEqual = "parser_hints_equal"
)

var knownProps = map[string]struct{}{
	PropStringRoundTrip:        {},
	PropPrettyRoundTrip:        {},
	PropPrettyIdempotent:       {},
	PropPrettyRoundTripNarrow:  {},
	PropPrettyIdempotentNarrow: {},
	PropCloneEqual:             {},
	PropRegexMatchesGo:         {},
	PropParserHintsEqual:       {},
}

// KnownProps returns the property names a skip marker may name, sorted.
func KnownProps() []string {
	names := make([]string, 0, len(knownProps))
	for name := range knownProps {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Entry is a single query from a corpus file.
type Entry struct {
	// File is the name of the file the entry came from.
	File string
	// Name identifies the entry within File.
	Name string
	// Query is the LogQL text, empty when the body is empty.
	Query string
	// Valid reports whether Query is expected to parse.
	Valid bool
	// Skips maps a property name to the reason the entry is exempt from it.
	Skips map[string]string
}

var (
	// headerLine selects lines that are meant as headers. A line that matches
	// this but not the header grammar is an error, not a body line. Parse
	// rejects a line that ends in CR before it gets here.
	headerLine  = regexp.MustCompile(`^-- (.*) --$`)
	namePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// Parse reads the entries of one corpus file. file is recorded on each entry.
func Parse(file string, src []byte) ([]Entry, error) {
	text := string(src)
	var (
		entries []Entry
		cur     *Entry
		quoted  bool
		bodyAt  int
		seen    = map[string]struct{}{}
		lineNo  int
	)

	finish := func(end int) error {
		if cur == nil {
			return nil
		}
		body := strings.TrimSuffix(text[bodyAt:end], "\n")
		if quoted {
			q, err := strconv.Unquote(body)
			if err != nil {
				return fmt.Errorf("%s: entry %q: body is not a Go string literal: %w", file, cur.Name, err)
			}
			body = q
		}
		cur.Query = body
		entries = append(entries, *cur)
		cur = nil
		return nil
	}

	for pos := 0; pos < len(text); {
		lineNo++
		next := len(text)
		line := text[pos:]
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
			next = pos + i + 1
		}

		if strings.HasSuffix(line, "\r") {
			return nil, fmt.Errorf("%s:%d: line ends in CR; corpus files use LF, and a query that needs \\r is a quoted entry", file, lineNo)
		}

		if m := headerLine.FindStringSubmatch(line); m != nil {
			if err := finish(pos); err != nil {
				return nil, err
			}
			e, q, err := parseHeader(m[1])
			if err != nil {
				return nil, fmt.Errorf("%s:%d: %w", file, lineNo, err)
			}
			if _, dup := seen[e.Name]; dup {
				return nil, fmt.Errorf("%s:%d: duplicate entry name %q", file, lineNo, e.Name)
			}
			seen[e.Name] = struct{}{}
			e.File = file
			cur, quoted, bodyAt = &e, q, next
		} else if cur == nil && line != "" && !strings.HasPrefix(line, "#") {
			return nil, fmt.Errorf("%s:%d: text before the first header", file, lineNo)
		}
		pos = next
	}
	if err := finish(len(text)); err != nil {
		return nil, err
	}
	return entries, nil
}

// parseHeader parses the text between "-- " and " --".
func parseHeader(h string) (e Entry, quoted bool, err error) {
	name, rest, _ := strings.Cut(h, " ")
	if !namePattern.MatchString(name) {
		return e, false, fmt.Errorf("invalid entry name %q", name)
	}
	e.Name = name

	kind, rest, _ := strings.Cut(rest, " ")
	switch kind {
	case "valid":
		e.Valid = true
	case "invalid":
	default:
		return e, false, fmt.Errorf("entry %q: kind must be valid or invalid, got %q", name, kind)
	}

	for rest != "" {
		switch {
		case rest == "quoted" || strings.HasPrefix(rest, "quoted "):
			quoted = true
			rest = strings.TrimPrefix(strings.TrimPrefix(rest, "quoted"), " ")
		case strings.HasPrefix(rest, "skip:"):
			prop, afterProp, ok := strings.Cut(strings.TrimPrefix(rest, "skip:"), "=")
			if _, known := knownProps[prop]; !known {
				return e, false, fmt.Errorf("entry %q: unknown skip property %q", name, prop)
			}
			if !ok {
				return e, false, fmt.Errorf("entry %q: skip:%s needs =\"reason\"", name, prop)
			}
			lit, err := strconv.QuotedPrefix(afterProp)
			if err != nil {
				return e, false, fmt.Errorf("entry %q: skip:%s needs a quoted reason", name, prop)
			}
			reason, err := strconv.Unquote(lit)
			if err != nil || reason == "" {
				return e, false, fmt.Errorf("entry %q: skip:%s needs a non-empty quoted reason", name, prop)
			}
			if e.Skips == nil {
				e.Skips = map[string]string{}
			}
			e.Skips[prop] = reason
			rest = afterProp[len(lit):]
			if rest != "" {
				if !strings.HasPrefix(rest, " ") {
					return e, false, fmt.Errorf("entry %q: flags must be separated by a space", name)
				}
				rest = rest[1:]
			}
		default:
			flag, _, _ := strings.Cut(rest, " ")
			return e, false, fmt.Errorf("entry %q: unknown flag %q", name, flag)
		}
	}
	return e, quoted, nil
}

// LoadDir reads every *.logql file in dir, ordered by file name, with entries
// in file order. It fails on a directory without *.logql files, on a file without entries and on a query that
// appears twice anywhere in the corpus.
func LoadDir(dir string) ([]Entry, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.logql"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no *.logql files in %s", dir)
	}
	sort.Strings(files)

	var (
		all  []Entry
		seen = map[string]string{}
	)
	for _, path := range files {
		src, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		base := filepath.Base(path)
		entries, err := Parse(base, src)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			return nil, fmt.Errorf("%s: no entries", base)
		}
		for _, e := range entries {
			if prev, dup := seen[e.Query]; dup {
				return nil, fmt.Errorf("%s: entry %q repeats the query of %s", base, e.Name, prev)
			}
			seen[e.Query] = base + ":" + e.Name
		}
		all = append(all, entries...)
	}
	return all, nil
}

// DefaultDir returns the absolute path of the committed corpus directory,
// pkg/logql/syntax/testdata/corpus, regardless of the importing package.
func DefaultDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "syntax", "testdata", "corpus")
}
