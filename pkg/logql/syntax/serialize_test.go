package syntax

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJSONSerializationRoundTrip(t *testing.T) {
	tests := map[string]struct {
		query string
	}{
		"simple matchers": {
			query: `{env="prod", app=~"loki.*"}`,
		},
		"simple aggregation": {
			query: `count_over_time({env="prod", app=~"loki.*"}[5m])`,
		},
		"simple aggregation with unwrap": {
			query: `sum_over_time({env="prod", app=~"loki.*"} | unwrap bytes[5m])`,
		},
		"bin op": {
			query: `(count_over_time({env="prod", app=~"loki.*"}[5m]) >= 0)`,
		},
		"label filter": {
			query: `{app="foo"} |= "bar" | json | ( latency>=250ms or ( status_code<500 , status_code>200 ) )`,
		},
		"regexp": {
			query: `{env="prod", app=~"loki.*"} |~ ".*foo.*"`,
		},
		"line filter": {
			query: `{env="prod", app=~"loki.*"} |= "foo" |= "bar" or "baz" | line_format "blip{{ .foo }}blop" |= "blip"`,
		},
		"vector matching": {
			query: `(sum by (cluster)(rate({foo="bar"}[5m])) / ignoring (cluster)  count(rate({foo="bar"}[5m])))`,
		},
		"sum over or vector": {
			query: `(sum(count_over_time({foo="bar"}[5m])) or vector(1.000000))`,
		},
		"label replace": {
			query: `label_replace(vector(0.000000),"foo","bar","","")`,
		},
		"filters with bytes": {
			query: `{app="foo"} |= "bar" | json | ( status_code <500 or ( status_code>200 , size>=2.5KiB ) )`,
		},
		"post filter": {
			query: `quantile_over_time(0.99998,{app="foo"} |= "bar" | json | latency >= 250ms or ( status_code < 500 and status_code > 200)
				| line_format "blip{{ .foo }}blop {{.status_code}}" | label_format foo=bar,status_code="buzz{{.bar}}" | unwrap foo
				| __error__ !~".+"[5m]) by (namespace,instance)`,
		},
		"multiple post filters": {
			query: `rate({app="foo"} | json | unwrap foo | latency >= 250ms or bytes > 42B or ( status_code < 500 and status_code > 200) or source = ip("") and user = "me" [1m])`,
		},
		"multiple post filters where one is a noop": {
			query: `rate({app="foo"} | json | unwrap foo | latency >= 250ms or bytes=~".*" [1m])`,
		},
		"empty label filter string": {
			query: `rate({app="foo"} |= "bar" | json | unwrap latency | path!="" [5m])`,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {

			expr, err := ParseExpr(test.query)
			require.NoError(t, err)

			var buf bytes.Buffer
			err = EncodeJSON(expr, &buf)
			require.NoError(t, err)

			t.Log(buf.String())

			actual, err := DecodeJSON(buf.String())
			require.NoError(t, err)

			require.Equal(t, expr.Pretty(0), actual.Pretty(0))
		})
	}
}

func TestJSONSerializationCountDistinctSketch(t *testing.T) {
	expr, err := ParseExpr(`approx_count_distinct(mac, {foo="bar"} | json [1h]) by (version)`)
	require.NoError(t, err)
	labelAgg, ok := expr.(*LabelAggregationExpr)
	require.True(t, ok)

	sketch := NewCountDistinctSketchFromLabelAggregation(labelAgg)

	var buf bytes.Buffer
	require.NoError(t, EncodeJSON(sketch, &buf))
	actual, err := DecodeJSON(buf.String())
	require.NoError(t, err)
	require.Equal(t, sketch.String(), actual.String())
}

func TestJSONSerializationCorpus(t *testing.T) {
	for _, e := range loadCorpus(t) {
		if !e.Valid {
			continue
		}
		t.Run(e.File+"/"+e.Name, func(t *testing.T) {
			ast, err := ParseExpr(e.Query)
			require.NoError(t, err)
			if reason, ok := e.Skips["string_roundtrip"]; ok {
				t.Skipf("JSON encoding goes through Expr.String(): %s", reason)
			}

			var buf bytes.Buffer
			err = EncodeJSON(ast, &buf)
			require.NoError(t, err)
			actual, err := DecodeJSON(buf.String())
			require.NoError(t, err)

			AssertExpressions(t, ast, actual)
			// AssertExpressions skips unexported fields, such as the labels of drop and keep.
			require.Equal(t, ast.String(), actual.String())
		})
	}
}
