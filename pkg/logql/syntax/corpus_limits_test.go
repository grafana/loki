package syntax

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseExpr_SizeBoundary(t *testing.T) {
	const query = `{app="a"} |= "x"`

	// ParseExpr rejects len(input) >= maxInputSize, although its message
	// reads "input size too long (n > max)".
	t.Run("one byte under the limit parses", func(t *testing.T) {
		input := query + strings.Repeat(" ", maxInputSize-1-len(query))
		require.Len(t, input, maxInputSize-1)

		expr, err := ParseExpr(input)
		require.NoError(t, err)
		require.Equal(t, `{app="a"} |= "x"`, expr.String())
	})

	t.Run("at the limit fails", func(t *testing.T) {
		input := query + strings.Repeat(" ", maxInputSize-len(query))
		require.Len(t, input, maxInputSize)

		_, err := ParseExpr(input)
		require.ErrorContains(t, err, "input size too long")
	})

	t.Run("over the limit fails", func(t *testing.T) {
		input := query + strings.Repeat(" ", maxInputSize+1-len(query))

		_, err := ParseExpr(input)
		require.ErrorContains(t, err, "input size too long")
	})

	t.Run("truncated mid-token near the limit fails without panicking", func(t *testing.T) {
		for _, tail := range []string{`{app="a"} |= "x`, `{app="a"} | logfmt --str`, `rate({app="a"}[5`, `sum by (`, `{app="a"} | logfmt | d > 1h3`, `{app="a"} |`} {
			for _, size := range []int{maxInputSize - 1, maxInputSize - 2} {
				input := strings.Repeat(" ", size-len(tail)) + tail
				require.Len(t, input, size)

				require.NotPanics(t, func() {
					_, err := ParseExpr(input)
					require.Error(t, err)
				}, tail)
			}
		}
	})
}
