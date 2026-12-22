package dataset

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/memory"
)

var dictionaryTestValues = []string{"error", "info", "", "error", "warn", "info", "error", string([]byte{0, 255, 1}), "hello 世界", "info"}

func encodeDictionary(t testing.TB, values []string) []byte {
	t.Helper()

	var buf bytes.Buffer
	enc := newDictionaryEncoder(&buf)
	for _, v := range values {
		require.NoError(t, enc.Encode(BinaryValue([]byte(v))))
	}
	require.NoError(t, enc.Flush())
	return buf.Bytes()
}

func decodeAllDictionary(t *testing.T, data []byte) []string {
	t.Helper()

	var alloc memory.Allocator
	defer alloc.Free()
	arr, err := newDictionaryDecoder(data).Decode(&alloc, 1<<30)
	require.ErrorIs(t, err, io.EOF)
	require.NotNil(t, arr)
	return convertToStrings(t, arr)
}

func Test_dictionaryEncoder(t *testing.T) {
	t.Run("keeps the wire ID and the entry order of the first occurrence", func(t *testing.T) {
		require.Equal(t, datasetmd.EncodingType(5), datasetmd.ENCODING_TYPE_DICTIONARY)
		encoded := []byte{4, 3, 1, 'b', 0, 1, 'a', 0, 1, 0, 2}
		values := []string{"b", "", "b", "a"}
		require.Equal(t, encoded, encodeDictionary(t, values))
		require.Equal(t, values, decodeAllDictionary(t, encoded))
	})

	t.Run("stores each distinct value once", func(t *testing.T) {
		data := encodeDictionary(t, dictionaryTestValues)
		var page dictionaryPage
		require.NoError(t, page.parse(data))
		require.Equal(t, len(dictionaryTestValues), page.count)
		require.Equal(t, 6, page.size)
		require.Equal(t, 1, page.width)
	})

	for _, tc := range []struct {
		distinct  int
		wantWidth int
	}{
		{distinct: 256, wantWidth: 1},
		{distinct: 257, wantWidth: 2},
		{distinct: 1 << 16, wantWidth: 2},
		{distinct: 1<<16 + 1, wantWidth: 4},
	} {
		t.Run(fmt.Sprintf("uses %d-byte indices for %d distinct values and decodes every value", tc.wantWidth, tc.distinct), func(t *testing.T) {
			values := make([]string, tc.distinct)
			for i := range values {
				values[i] = strconv.Itoa(i)
			}
			data := encodeDictionary(t, values)

			var page dictionaryPage
			require.NoError(t, page.parse(data))
			require.Equal(t, tc.wantWidth, page.width)
			require.Equal(t, values, decodeAllDictionary(t, data))
		})
	}

	t.Run("counts long length prefixes and the wider indices of earlier values", func(t *testing.T) {
		var buf bytes.Buffer
		enc := newDictionaryEncoder(&buf)
		require.Zero(t, enc.BufferedSize())
		for i := range 257 {
			require.NoError(t, enc.Encode(BinaryValue([]byte(fmt.Sprintf("%0130d", i)))))
		}
		estimate := enc.BufferedSize()
		require.NoError(t, enc.Flush())
		require.Equal(t, estimate, buf.Len())
		require.Zero(t, enc.BufferedSize())
	})

	t.Run("copies values so later changes to the input do not change the page", func(t *testing.T) {
		var buf bytes.Buffer
		enc := newDictionaryEncoder(&buf)
		input := []byte("error")
		require.NoError(t, enc.Encode(BinaryValue(input)))
		require.NotEmpty(t, input)
		input[0] = 'X'
		require.NoError(t, enc.Encode(BinaryValue([]byte("error"))))
		require.NoError(t, enc.Flush())
		require.Equal(t, []string{"error", "error"}, decodeAllDictionary(t, buf.Bytes()))
	})

	t.Run("writes nothing when it holds no values", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, newDictionaryEncoder(&buf).Flush())
		require.Zero(t, buf.Len())
	})

	t.Run("starts a new dictionary for each page", func(t *testing.T) {
		var buf bytes.Buffer
		enc := newDictionaryEncoder(&buf)
		require.NoError(t, enc.Encode(BinaryValue([]byte("first page"))))
		require.NoError(t, enc.Flush())

		buf.Reset()
		enc.Reset(&buf)
		require.NoError(t, enc.Encode(BinaryValue([]byte("second page"))))
		require.NoError(t, enc.Flush())

		var page dictionaryPage
		require.NoError(t, page.parse(buf.Bytes()))
		require.Equal(t, 1, page.size)
		require.Equal(t, []string{"second page"}, decodeAllDictionary(t, buf.Bytes()))
	})
}

// malformedDictionaryPages returns dictionary pages of three values, each with
// one kind of corruption, by the name of the corruption.
func malformedDictionaryPages(t *testing.T) map[string][]byte {
	t.Helper()

	data := encodeDictionary(t, []string{"a", "bb", "a"})
	require.Len(t, data, 10)
	indicesPos := len(data) - 3
	withByte := func(pos int, v byte) []byte {
		corrupt := bytes.Clone(data)
		require.GreaterOrEqual(t, pos, 0)
		require.Less(t, pos, len(corrupt))
		corrupt[pos] = v
		return corrupt
	}

	return map[string][]byte{
		"a zero count with trailing bytes":    {0, 1, 0},
		"more entries than values":            {1, 2, 0, 0, 0},
		"an excessive count":                  binary.AppendUvarint(binary.AppendUvarint(nil, ^uint64(0)), 1),
		"a malformed value count":             {0x80},
		"a malformed dictionary size":         {3, 0x80},
		"values but an empty dictionary":      {3, 0},
		"a value count larger than the page":  binary.AppendUvarint(binary.AppendUvarint(nil, 1<<20), 1),
		"an entry that runs past the page":    withByte(2, 100),
		"missing indices":                     data[:len(data)-1],
		"extra bytes after the indices":       append(bytes.Clone(data), 0),
		"an index outside the dictionary":     withByte(indicesPos, 2),
		"a dictionary size larger than given": withByte(1, 3),
	}
}

func Test_dictionaryDecoder_Decode(t *testing.T) {
	data := encodeDictionary(t, dictionaryTestValues)

	t.Run("decodes all values in batches", func(t *testing.T) {
		var alloc memory.Allocator
		defer alloc.Free()

		dec := newDictionaryDecoder(data)
		var got []string
		for {
			arr, err := dec.Decode(&alloc, 4)
			if arr != nil {
				got = append(got, convertToStrings(t, arr)...)
			}
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
		}
		require.Equal(t, dictionaryTestValues, got)
	})

	t.Run("returns io.EOF and no values for an empty page", func(t *testing.T) {
		var alloc memory.Allocator
		defer alloc.Free()

		arr, err := newDictionaryDecoder(nil).Decode(&alloc, 1)
		require.ErrorIs(t, err, io.EOF)
		require.Nil(t, arr)
	})

	t.Run("reads from the start of the new data after Reset", func(t *testing.T) {
		var alloc memory.Allocator
		defer alloc.Free()

		dec := newDictionaryDecoder(data)
		_, err := dec.Decode(&alloc, 2)
		require.NoError(t, err)

		dec.Reset(encodeDictionary(t, []string{"x", "y"}))
		arr, err := dec.Decode(&alloc, 2)
		require.NoError(t, err)
		require.Equal(t, []string{"x", "y"}, convertToStrings(t, arr))
	})

	for name, corrupt := range malformedDictionaryPages(t) {
		t.Run("returns an error and no values for a page with "+name, func(t *testing.T) {
			var alloc memory.Allocator
			defer alloc.Free()

			arr, err := newDictionaryDecoder(corrupt).Decode(&alloc, 3)
			require.Error(t, err)
			require.NotErrorIs(t, err, io.EOF)
			require.Nil(t, arr)
		})
	}
}

func Test_dictionaryDecoder_Skip(t *testing.T) {
	data := encodeDictionary(t, dictionaryTestValues)

	t.Run("decodes the value after the skipped values", func(t *testing.T) {
		var alloc memory.Allocator
		defer alloc.Free()

		dec := newDictionaryDecoder(data)
		n, err := dec.Skip(4)
		require.NoError(t, err)
		require.Equal(t, 4, n)

		arr, err := dec.Decode(&alloc, 1)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(dictionaryTestValues), 5)
		require.Equal(t, dictionaryTestValues[4:5], convertToStrings(t, arr))
	})

	t.Run("returns the number of remaining values when count exceeds them", func(t *testing.T) {
		dec := newDictionaryDecoder(data)
		n, err := dec.Skip(len(dictionaryTestValues) + 10)
		require.NoError(t, err)
		require.Equal(t, len(dictionaryTestValues), n)
	})

	t.Run("returns an error for a page with missing indices", func(t *testing.T) {
		pages := malformedDictionaryPages(t)
		require.Contains(t, pages, "missing indices")
		_, err := newDictionaryDecoder(pages["missing indices"]).Skip(1)
		require.Error(t, err)
	})
}

func Test_pageBuilder_Dictionary(t *testing.T) {
	t.Run("stops at the page size hint before the first flush", func(t *testing.T) {
		builder, err := newPageBuilder(BuilderOptions{
			PageSizeHint: 16,
			Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY},
			Compression:  datasetmd.COMPRESSION_TYPE_NONE,
			Encoding:     datasetmd.ENCODING_TYPE_DICTIONARY,
		})
		require.NoError(t, err)
		value := BinaryValue([]byte("label"))
		require.True(t, builder.Append(value))
		require.Equal(t, 9, builder.EstimatedSize())
		for range 16 {
			if !builder.Append(value) {
				return
			}
		}
		t.Fatal("builder accepted more indices than fit in the page")
	})

	for _, compression := range []datasetmd.CompressionType{datasetmd.COMPRESSION_TYPE_NONE, datasetmd.COMPRESSION_TYPE_ZSTD} {
		opts := BuilderOptions{
			PageSizeHint: 1024,
			Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "data"},
			Compression:  compression,
			Encoding:     datasetmd.ENCODING_TYPE_DICTIONARY,
		}

		t.Run(fmt.Sprintf("reads every value and NULL written to a page with %s", compression), func(t *testing.T) {
			rows := make([]*string, 0, 2*len(dictionaryTestValues))
			for i := range dictionaryTestValues {
				rows = append(rows, &dictionaryTestValues[i], nil)
			}

			page := buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, rows)
			require.Equal(t, datasetmd.ENCODING_TYPE_DICTIONARY, page.Desc.Encoding)

			var alloc memory.Allocator
			defer alloc.Free()
			r := newPageReader(page, opts.Type.Physical, opts.Compression)
			t.Cleanup(func() { require.NoError(t, r.Close()) })
			arr, err := r.Read(t.Context(), &alloc, len(rows))
			require.NoError(t, err)
			values, ok := arr.(*columnar.UTF8)
			require.True(t, ok)
			require.Equal(t, len(rows), arr.Len())
			for i, want := range rows {
				if want == nil {
					require.True(t, arr.IsNull(i), "row %d", i)
					continue
				}
				require.False(t, values.IsNull(i), "row %d", i)
				require.Equal(t, *want, string(values.Get(i)), "row %d", i)
			}
		})
	}
}
