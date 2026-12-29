package syntax

import (
	"fmt"
	"go/ast"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

// maxInline is the longest one-line struct rendering before it is expanded.
const maxInline = 90

var (
	astMatcherType  = reflect.TypeOf(labels.Matcher{})
	astRegexpType   = reflect.TypeOf(regexp.Regexp{})
	astDurationType = reflect.TypeOf(time.Duration(0))
	astStringer     = reflect.TypeOf((*fmt.Stringer)(nil)).Elem()
)

// dumpAST renders e as a deterministic, human-readable tree. The corpus goldens
// record it, so every convention below is part of the golden format.
//
//   - One exported, non-zero field per line, indented two spaces per level. A
//     struct whose fields are all scalars collapses to `Name{Field: v}` when the
//     result fits in maxInline bytes.
//   - Matchers print as `name op "value"` and regexps by source, so the compiled
//     regexp internals (programs, func pointers) stay out.
//   - Zero values are omitted, so an absent Ty on a line or label filter means
//     the zero operator (|= for line filters, == or = for label filters).
//   - Durations print as Go durations; types with a String method print that.
//   - Unexported fields and unexported struct types are omitted. Most are parse
//     errors or values derived from an exported field.
//   - A struct with no exported fields prints as Name(String()). That covers
//     DropLabelsExpr, KeepLabelsExpr and DecolorizeExpr, whose state is all
//     unexported.
//   - A struct whose exported fields are all zero is omitted, so a binary
//     operation without modifiers has no empty Opts block.
//   - BinOpExpr's operands print as `Left:` and `Right:` instead of the embedded
//     interface name SampleExpr; each value still carries its node type.
//   - Pointers, addresses and capacities never print; map keys are sorted.
func dumpAST(e Expr) string {
	var sb strings.Builder
	astWrite(&sb, "", reflect.ValueOf(e), 0)
	return strings.TrimRight(sb.String(), "\n")
}

func astDeref(v reflect.Value) (reflect.Value, bool) {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return v, false
		}
		v = v.Elem()
	}
	return v, true
}

// astSkip reports whether v is a struct of an unexported type.
func astSkip(v reflect.Value) bool {
	v, ok := astDeref(v)
	return ok && v.Kind() == reflect.Struct && v.Type().Name() != "" && !ast.IsExported(v.Type().Name())
}

// astOmit reports whether a field value carries no information: it is zero, a
// struct of unexported type, or a struct whose exported fields are all zero.
func astOmit(v reflect.Value) bool {
	if v.IsZero() || astSkip(v) {
		return true
	}
	d, _ := astDeref(v)
	if d.Kind() != reflect.Struct || astExported(d.Type()) == 0 {
		return false
	}
	for i := 0; i < d.NumField(); i++ {
		if d.Type().Field(i).IsExported() && !astOmit(d.Field(i)) {
			return false
		}
	}
	return true
}

// astFieldName names field f of struct type t. BinOpExpr's embedded left operand
// is labelled Left and RHS is labelled Right.
func astFieldName(t reflect.Type, f reflect.StructField) string {
	if t == reflect.TypeOf(BinOpExpr{}) {
		switch f.Name {
		case "SampleExpr":
			return "Left"
		case "RHS":
			return "Right"
		}
	}
	return f.Name
}

func astExported(t reflect.Type) int {
	n := 0
	for i := 0; i < t.NumField(); i++ {
		if t.Field(i).IsExported() {
			n++
		}
	}
	return n
}

func astLeaf(t reflect.Type) bool {
	if t == reflect.TypeOf(&labels.Matcher{}) {
		return true
	}
	switch t.Kind() {
	case reflect.String, reflect.Bool, reflect.Int, reflect.Int64, reflect.Float64, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

// astInline renders v on one line, or reports false when v needs a block.
func astInline(v reflect.Value) (string, bool) {
	v, ok := astDeref(v)
	if !ok {
		return "nil", true
	}
	t := v.Type()
	switch {
	case t == astMatcherType:
		m := v.Addr().Interface().(*labels.Matcher)
		return fmt.Sprintf("%s%s%q", m.Name, m.Type, m.Value), true
	case t == astRegexpType:
		return fmt.Sprintf("regexp %q", v.Addr().Interface().(*regexp.Regexp).String()), true
	case t == astDurationType:
		return time.Duration(v.Int()).String(), true
	}
	switch v.Kind() {
	case reflect.String:
		return fmt.Sprintf("%q", v.String()), true
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return fmt.Sprintf("%v", v.Interface()), true // uses String() when the type has one
	case reflect.Struct:
		if astExported(t) == 0 {
			if v.CanAddr() && v.Addr().Type().Implements(astStringer) {
				return fmt.Sprintf("%s(%s)", t.Name(), v.Addr().Interface().(fmt.Stringer).String()), true
			}
			return t.Name(), true
		}
		var parts []string
		for i := 0; i < v.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() || astOmit(v.Field(i)) {
				continue
			}
			s, ok := astInline(v.Field(i))
			if !ok {
				return "", false
			}
			parts = append(parts, astFieldName(t, f)+": "+s)
		}
		out := t.Name() + "{" + strings.Join(parts, ", ") + "}"
		return out, len(out) <= maxInline
	case reflect.Slice, reflect.Array:
		if v.Len() == 0 {
			return "[]", true
		}
		if !astLeaf(t.Elem()) {
			return "", false
		}
		parts := make([]string, v.Len())
		for i := range parts {
			parts[i], _ = astInline(v.Index(i))
		}
		return "[" + strings.Join(parts, ", ") + "]", true
	}
	return "", false
}

func astWrite(sb *strings.Builder, label string, v reflect.Value, depth int) {
	v, ok := astDeref(v)
	if !ok {
		return
	}
	pad := strings.Repeat("  ", depth)
	if s, ok := astInline(v); ok {
		fmt.Fprintf(sb, "%s%s%s\n", pad, label, s)
		return
	}
	switch v.Kind() {
	case reflect.Struct:
		fmt.Fprintf(sb, "%s%s%s\n", pad, label, v.Type().Name())
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if !f.IsExported() || astOmit(v.Field(i)) {
				continue
			}
			astWrite(sb, astFieldName(v.Type(), f)+": ", v.Field(i), depth+1)
		}
	case reflect.Slice, reflect.Array:
		fmt.Fprintf(sb, "%s%s[\n", pad, label)
		for i := 0; i < v.Len(); i++ {
			astWrite(sb, "", v.Index(i), depth+1)
		}
		fmt.Fprintf(sb, "%s]\n", pad)
	case reflect.Map:
		fmt.Fprintf(sb, "%s%s{\n", pad, label)
		keys := v.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i].Interface()) < fmt.Sprint(keys[j].Interface()) })
		for _, k := range keys {
			astWrite(sb, fmt.Sprintf("%v: ", k.Interface()), v.MapIndex(k), depth+1)
		}
		fmt.Fprintf(sb, "%s}\n", pad)
	default:
		fmt.Fprintf(sb, "%s%s<%s>\n", pad, label, v.Type())
	}
}

func TestDumpAST_IsDeterministicAndOrdered(t *testing.T) {
	dump := func(q string) string {
		expr, err := ParseExpr(q)
		require.NoError(t, err)
		return dumpAST(expr)
	}

	require.Equal(t, dump(`{app="a"} |= "x" | json`), dump(`{app="a"} |= "x" | json`))
	require.NotEqual(t, dump(`{app="a"} |= "x" | json`), dump(`{app="a"} | json |= "x"`))
	require.NotEqual(t,
		dump(`vector(1) / vector(2) / vector(3)`),
		dump(`vector(1) / (vector(2) / vector(3))`),
	)
}

func TestDumpAST_OmitsAddressesAndCapacities(t *testing.T) {
	for _, q := range []string{
		`{app=~"prod.*"} |~ "a.*b" | json | foo="bar"`,
		`sum by (a) (rate({app="a"} | unwrap x [5m]))`,
		`vector(1) + on(a) group_left(b) vector(2)`,
	} {
		expr, err := ParseExpr(q)
		require.NoError(t, err)
		out := dumpAST(expr)
		require.NotRegexp(t, regexp.MustCompile(`0x[0-9a-f]{6,}`), out, q)
		require.NotContains(t, out, "cap=", q)
	}
}

func TestDumpAST_Format(t *testing.T) {
	for name, tc := range map[string]struct {
		query string
		want  string
	}{
		"selector": {
			query: `{app="a", env!="b"}`,
			want:  `MatchersExpr{Mts: [app="a", env!="b"]}`,
		},
		"line filter chain": {
			query: `{app="a"} |= "x" != "y"`,
			want: `PipelineExpr
  MultiStages: [
    LineFilterExpr
      LineFilter: LineFilter{Ty: !=, Match: "y"}
      Left: LineFilterExpr{LineFilter: LineFilter{Match: "x"}}
  ]
  Left: MatchersExpr{Mts: [app="a"]}`,
		},
		"vector aggregation": {
			query: `sum by (a) (rate({app="a"}[5m]))`,
			want: `VectorAggregationExpr
  Left: RangeAggregationExpr
    Left: LogRangeExpr{Left: MatchersExpr{Mts: [app="a"]}, Interval: 5m0s}
    Operation: "rate"
  Grouping: Grouping{Groups: ["a"]}
  Operation: "sum"`,
		},
		"binary operation with vector matching": {
			query: `vector(1) + on(a) group_left(b) vector(2)`,
			want: `BinOpExpr
  Left: VectorExpr{Val: 1}
  Right: VectorExpr{Val: 2}
  Op: "+"
  Opts: BinOpOptions
    VectorMatching: VectorMatching{Card: many-to-one, MatchingLabels: ["a"], On: true, Include: ["b"]}`,
		},
		"binary operation without modifiers": {
			query: `vector(1) + vector(2)`,
			want:  `BinOpExpr{Left: VectorExpr{Val: 1}, Right: VectorExpr{Val: 2}, Op: "+"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			expr, err := ParseExpr(tc.query)
			require.NoError(t, err)
			require.Equal(t, tc.want, dumpAST(expr))
		})
	}
}
