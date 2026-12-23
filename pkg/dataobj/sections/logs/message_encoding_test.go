package logs

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseMessageEncoding(t *testing.T) {
	for _, tc := range []struct {
		name string
		want MessageEncoding
	}{
		{name: "plain", want: MessageEncodingPlain},
		{name: "fsst", want: MessageEncodingFSST},
		{name: "onpair", want: MessageEncodingOnPair},
	} {
		t.Run("parses "+tc.name+" and formats it back to the same name", func(t *testing.T) {
			got, err := ParseMessageEncoding(tc.name)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.name, got.String())
		})
	}

	for _, name := range []string{"", "FSST", "zstd", "snappy"} {
		t.Run(fmt.Sprintf("returns an error for %q", name), func(t *testing.T) {
			_, err := ParseMessageEncoding(name)
			require.ErrorContains(t, err, "unknown message encoding")
		})
	}
}
