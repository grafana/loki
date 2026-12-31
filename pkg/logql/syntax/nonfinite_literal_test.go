package syntax

import (
	"bytes"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func literalValue(t *testing.T, expr Expr) float64 {
	t.Helper()
	literal, ok := expr.(*LiteralExpr)
	require.True(t, ok, "expected *LiteralExpr, got %T", expr)
	value, err := literal.Value()
	require.NoError(t, err)
	return value
}

func TestLiteralNonFiniteStringRoundTrip(t *testing.T) {
	for _, query := range []string{"0/0", "1e308*10", "-1e308*10"} {
		t.Run(query, func(t *testing.T) {
			expr, err := ParseExpr(query)
			require.NoError(t, err)

			reparsed, err := ParseExpr(expr.String())
			require.NoError(t, err)

			value := literalValue(t, expr)
			reparsedValue := literalValue(t, reparsed)
			if math.IsNaN(value) {
				require.True(t, math.IsNaN(reparsedValue))
			} else {
				require.Equal(t, value, reparsedValue)
			}
		})
	}
}

func TestLiteralNonFiniteNestedRoundTrip(t *testing.T) {
	for _, query := range []string{
		`sum(rate({a="b"}[5m])) * (0/0)`,
		`sum(rate({a="b"}[5m])) * (1e308*10)`,
		`sum(rate({a="b"}[5m])) * (-1e308*10)`,
	} {
		t.Run(query, func(t *testing.T) {
			expr, err := ParseExpr(query)
			require.NoError(t, err)

			_, err = ParseExpr(expr.String())
			require.NoError(t, err)

			var buf bytes.Buffer
			require.NoError(t, EncodeJSON(expr, &buf))

			decoded, err := DecodeJSON(buf.String())
			require.NoError(t, err)
			require.Equal(t, expr.String(), decoded.String())
		})
	}
}

func TestLiteralNonFiniteJSONRoundTrip(t *testing.T) {
	for _, query := range []string{"0/0", "1e308*10", "-1e308*10"} {
		t.Run(query, func(t *testing.T) {
			expr, err := ParseExpr(query)
			require.NoError(t, err)

			var buf bytes.Buffer
			require.NoError(t, EncodeJSON(expr, &buf))

			decoded, err := DecodeJSON(buf.String())
			require.NoError(t, err)

			value := literalValue(t, expr)
			decodedValue := literalValue(t, decoded)
			if math.IsNaN(value) {
				require.True(t, math.IsNaN(decodedValue))
			} else {
				require.Equal(t, value, decodedValue)
			}
		})
	}
}
