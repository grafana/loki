// Package maxminddbtag parses maxminddb struct tag values.
package maxminddbtag

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const key = "maxminddb"

// Options is the parsed form of a maxminddb struct tag value.
type Options struct {
	Name       string
	MaxSize    uint64
	HasName    bool
	HasMaxSize bool
	Ignored    bool
}

// Lookup returns the unquoted value of the maxminddb key in a raw struct
// tag. The bool reports whether the tag has the key. Like
// reflect.StructTag.Lookup, it stops at a pair with another key that has no
// `:"` after the key or no closing quote. It does not unquote the value of
// another key, so a bad escape there does not stop the scan. Unlike
// reflect.StructTag.Lookup, it returns an error for a maxminddb pair that is
// malformed or has invalid UTF-8.
func Lookup(raw string) (string, bool, error) {
	value, ok, _, err := LookupUnread(raw)
	return value, ok, err
}

// LookupUnread is Lookup, and it also returns the text that the scan did not
// read because it stopped at a malformed pair with another key. That text
// starts at the malformed pair. It is empty when the scan read the whole tag.
func LookupUnread(raw string) (value string, ok bool, unread string, err error) {
	for raw != "" {
		i := 0
		for i < len(raw) && raw[i] == ' ' {
			i++
		}
		raw = raw[i:]
		if raw == "" {
			break
		}

		i = 0
		for i < len(raw) && raw[i] > ' ' && raw[i] != ':' && raw[i] != '"' && raw[i] != 0x7f {
			i++
		}
		if i == 0 || i+1 >= len(raw) || raw[i] != ':' || raw[i+1] != '"' {
			if raw[:i] == key {
				return "", false, "", errors.New("missing quoted value")
			}
			// The text after a malformed pair has no reliable pair
			// boundary. A word in a value could look like the key.
			return "", false, raw, nil
		}
		pair := raw
		name := raw[:i]
		raw = raw[i+1:]

		i = 1
		for i < len(raw) && raw[i] != '"' {
			if raw[i] == '\\' {
				i++
			}
			i++
		}
		if i >= len(raw) {
			if name == key {
				return "", false, "", errors.New("unterminated value")
			}
			return "", false, pair, nil
		}
		quotedValue := raw[:i+1]
		raw = raw[i+1:]
		if name != key {
			continue
		}
		if !utf8.ValidString(quotedValue) {
			return "", false, "", errors.New("must be valid UTF-8")
		}
		value, err := strconv.Unquote(quotedValue)
		if err != nil {
			return "", false, "", fmt.Errorf("invalid quoted value: %w", err)
		}
		if !utf8.ValidString(value) {
			return "", false, "", errors.New("must be valid UTF-8")
		}
		return value, true, "", nil
	}
	return "", false, "", nil
}

// Parse parses a maxminddb struct tag value: a name and options, separated
// by commas as in encoding/json/v2. Unknown options are ignored so future
// versions can add options without breaking older decoders. Unlike
// encoding/json/v2 in Go 1.27, Parse accepts a single-quoted option that
// needs its quotes, such as '123' or 'future-option', and an unknown option
// with a value, such as future:1. It ignores both as unknown.
//
//nolint:nestif // Quoted names and ordinary names share the initial token dispatch.
func Parse(tag string) (Options, error) {
	var out Options
	if !utf8.ValidString(tag) {
		return out, errors.New("must be valid UTF-8")
	}
	if tag == "-" {
		out.Ignored = true
		return out, nil
	}

	quotedName := false
	if tag != "" && tag[0] != ',' {
		if tag[0] == '\'' {
			name, n, err := consumeOption(tag)
			if err != nil {
				return out, err
			}
			out.Name, out.HasName = name, true
			tag = tag[n:]
			quotedName = true
		} else {
			n := strings.IndexByte(tag, ',')
			if n < 0 {
				n = len(tag)
			}
			out.Name, out.HasName = tag[:n], true
			tag = tag[n:]
		}
	}
	if out.HasName && out.Name == "-" && !quotedName {
		return out, fmt.Errorf(
			"name %q must be quoted as %q when options are present",
			out.Name,
			"'-'",
		)
	}

	seen := make(map[string]bool)
	for tag != "" {
		if tag[0] != ',' {
			return out, fmt.Errorf(
				"invalid character %q before next option (expecting ',')",
				tag[0],
			)
		}
		tag = tag[1:]
		if tag == "" {
			return out, errors.New("invalid trailing ',' character")
		}

		option, n, err := consumeOption(tag)
		if err != nil {
			return out, err
		}
		rawOption := tag[:n]
		tag = tag[n:]
		// The unquoted form is an option only if it starts as an identifier.
		first, _ := utf8.DecodeRuneInString(option)
		if rawOption[0] == '\'' && (first == '_' || unicode.IsLetter(first)) &&
			strings.TrimFunc(option, isLetterOrDigit) == "" {
			return out, fmt.Errorf(
				"unnecessarily quoted appearance of %q option; specify %q instead",
				rawOption,
				option,
			)
		}
		if seen[option] {
			return out, fmt.Errorf("duplicate appearance of %q option", rawOption)
		}
		seen[option] = true

		switch option {
		case "maxsize":
			if !strings.HasPrefix(tag, ":") {
				return out, fmt.Errorf(
					"missing value for %q option; specify %q instead",
					"maxsize",
					"maxsize:N",
				)
			}
			tag = tag[1:]
			n = strings.IndexByte(tag, ',')
			if n < 0 {
				n = len(tag)
			}
			value := tag[:n]
			if value == "" {
				return out, fmt.Errorf("missing value for %q option", "maxsize")
			}
			maximum, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return out, fmt.Errorf("invalid value %q for %q option", value, "maxsize")
			}
			out.MaxSize, out.HasMaxSize = maximum, true
			tag = tag[n:]
		default:
			normalized := strings.ReplaceAll(strings.ToLower(option), "_", "")
			if normalized == "maxsize" {
				return out, fmt.Errorf(
					"invalid appearance of %q option; specify %q instead",
					option,
					"maxsize",
				)
			}
			if strings.HasPrefix(tag, ":") {
				tag = tag[1:]
				n, err := consumeUnknownOptionValue(tag)
				if err != nil {
					return out, fmt.Errorf("invalid value for %q option: %w", option, err)
				}
				tag = tag[n:]
			}
		}
	}
	return out, nil
}

func consumeUnknownOptionValue(in string) (int, error) {
	if in == "" {
		return 0, errors.New("missing value")
	}
	if in[0] >= '0' && in[0] <= '9' {
		n := len(in) - len(strings.TrimLeftFunc(in, unicode.IsNumber))
		return n, nil
	}
	_, n, err := consumeOption(in)
	return n, err
}

// consumeOption consumes an unquoted option or a single-quoted string. An
// unquoted option starts with a Unicode letter or '_'. Unicode letters,
// Unicode numbers and '_' can follow, so it is not always a Go identifier.
func consumeOption(in string) (string, int, error) {
	i := strings.IndexByte(in, ',')
	if i < 0 {
		i = len(in)
	}

	switch r, _ := utf8.DecodeRuneInString(in); {
	case r == '_' || unicode.IsLetter(r):
		n := len(in) - len(strings.TrimLeftFunc(in, isLetterOrDigit))
		return in[:n], n, nil
	case r == '\'':
		var escaped bool
		quoted := []byte{'"'}
		n := 1
		for len(in) > n {
			r, runeLen := utf8.DecodeRuneInString(in[n:])
			switch {
			case escaped:
				if r == '\'' {
					quoted = quoted[:len(quoted)-1]
				}
				escaped = false
			case r == '\\':
				escaped = true
			case r == '"':
				quoted = append(quoted, '\\')
			case r == '\'':
				quoted = append(quoted, '"')
				n++
				value, err := strconv.Unquote(string(quoted))
				if err != nil {
					return in[:i], i, fmt.Errorf("invalid single-quoted string: %s", in[:n])
				}
				// An escape such as \xff can produce invalid UTF-8.
				if !utf8.ValidString(value) {
					return in[:i], i, errors.New("must be valid UTF-8")
				}
				return value, n, nil
			default:
				// Preserve the rune below.
			}
			quoted = append(quoted, in[n:n+runeLen]...)
			n += runeLen
		}
		return in[:i], i, errors.New("single-quoted string not terminated")
	case len(in) == 0:
		return "", 0, io.ErrUnexpectedEOF
	default:
		return in[:i], i, fmt.Errorf(
			"invalid character %q at start of option (expecting Unicode letter or single quote)",
			r,
		)
	}
}

func isLetterOrDigit(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}
