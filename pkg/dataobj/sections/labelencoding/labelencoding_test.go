package labelencoding

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		name string
		want Encoding
	}{
		{name: "plain", want: Plain},
		{name: "dictionary", want: Dictionary},
		{name: "dictionary_uncompressed", want: DictionaryUncompressed},
	} {
		t.Run("parses "+tc.name+" and formats it back to the same name", func(t *testing.T) {
			got, err := Parse(tc.name)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.name, got.String())
		})
	}

	for _, name := range []string{"", "Dictionary", "dict", "fsst"} {
		t.Run(fmt.Sprintf("returns an error for %q", name), func(t *testing.T) {
			_, err := Parse(name)
			require.ErrorContains(t, err, "unknown label encoding")
		})
	}
}

func TestEncoding_columnOptions(t *testing.T) {
	for _, tc := range []struct {
		name                string
		encoding            Encoding
		distinct, populated int
		wantEncoding        datasetmd.EncodingType
		wantCompression     datasetmd.CompressionType
	}{
		{"plain keeps a low-cardinality column plain", Plain, 4, 1000, datasetmd.ENCODING_TYPE_PLAIN, datasetmd.COMPRESSION_TYPE_ZSTD},
		{"dictionary encodes a column whose values repeat at least four times", Dictionary, 250, 1000, datasetmd.ENCODING_TYPE_DICTIONARY, datasetmd.COMPRESSION_TYPE_ZSTD},
		{"dictionary keeps a column whose values repeat fewer than four times plain", Dictionary, 251, 1000, datasetmd.ENCODING_TYPE_PLAIN, datasetmd.COMPRESSION_TYPE_ZSTD},
		{"a two-byte index can reference 65536 entries", Dictionary, 65536, 1 << 30, datasetmd.ENCODING_TYPE_DICTIONARY, datasetmd.COMPRESSION_TYPE_ZSTD},
		{"a column with 65537 entries stays plain", Dictionary, 65537, 1 << 30, datasetmd.ENCODING_TYPE_PLAIN, datasetmd.COMPRESSION_TYPE_ZSTD},
		{"dictionary_uncompressed encodes without compression", DictionaryUncompressed, 4, 1000, datasetmd.ENCODING_TYPE_DICTIONARY, datasetmd.COMPRESSION_TYPE_NONE},
		{"dictionary_uncompressed keeps a high-cardinality column plain and compressed", DictionaryUncompressed, 1000, 1000, datasetmd.ENCODING_TYPE_PLAIN, datasetmd.COMPRESSION_TYPE_ZSTD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoding, compression := tc.encoding.columnOptions(tc.distinct, tc.populated)
			require.Equal(t, tc.wantEncoding, encoding)
			require.Equal(t, tc.wantCompression, compression)
		})
	}
}

func TestCardinality(t *testing.T) {
	count := func(rows int, values ...string) *Cardinality {
		c := NewCardinality(rows)
		for _, value := range values {
			c.Add(value)
		}
		return c
	}
	plainEncoding, plainCompression := PlainOptions()

	t.Run("selects a dictionary when four non-null rows share each value", func(t *testing.T) {
		encoding, _ := count(8, "a", "a", "a", "a").Options(Dictionary)
		require.Equal(t, datasetmd.ENCODING_TYPE_DICTIONARY, encoding)
	})
	t.Run("returns false from Add and stays plain once the distinct values exceed the limit", func(t *testing.T) {
		c := NewCardinality(8)
		require.True(t, c.Add("a"))
		require.True(t, c.Add("b"))
		require.False(t, c.Add("c"))
		require.False(t, c.Add("a"), "a later repeat must not undo the overflow")
		encoding, compression := c.Options(DictionaryUncompressed)
		require.Equal(t, plainEncoding, encoding)
		require.Equal(t, plainCompression, compression)
	})
	t.Run("keeps a column with no non-null values plain", func(t *testing.T) {
		encoding, _ := count(100).Options(Dictionary)
		require.Equal(t, plainEncoding, encoding)
	})
}
