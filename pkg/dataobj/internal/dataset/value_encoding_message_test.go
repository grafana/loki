package dataset

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/streamio"
	"github.com/grafana/loki/v3/pkg/memory"
)

var messageTestValues = []string{
	"level=info msg=\"request served\" path=/api/v1/push status=200",
	"",
	"level=warn msg=\"slow request\" path=/api/v1/query status=200",
	"hello 世界",
	string([]byte{0, 255, 1}),
	"level=info msg=\"request served\" path=/api/v1/push status=204",
}

// messageEncoding is a value encoding for log messages. Every message
// encoding must pass the tests that run over messageEncodings.
type messageEncoding struct {
	encoding datasetmd.EncodingType
	encode   func(t testing.TB, values []string) []byte

	// malformedPages returns pages of three values, each with one kind of
	// corruption, by the name of the corruption.
	malformedPages func(t *testing.T) map[string][]byte

	// skipErrorPages names the malformed pages that Skip must reject.
	skipErrorPages []string

	// maxValuesPerKiB is the most values of 100 bytes that a page with a
	// size hint of 1 KiB accepts. FSST holds one less because of its symbol
	// table.
	maxValuesPerKiB int
}

var messageEncodings = []messageEncoding{
	{
		encoding:        datasetmd.ENCODING_TYPE_FSST,
		encode:          encodeFSST,
		malformedPages:  malformedFSSTPages,
		skipErrorPages:  []string{"a truncated directory", "a decreasing offset"},
		maxValuesPerKiB: 9,
	},
	{
		encoding:        datasetmd.ENCODING_TYPE_ONPAIR,
		encode:          encodeOnPair,
		malformedPages:  malformedOnPairPages,
		skipErrorPages:  []string{"truncated code counts", "a malformed code count"},
		maxValuesPerKiB: 10,
	},
}

func (e messageEncoding) newEncoder(t testing.TB, w streamio.Writer) valueEncoder {
	t.Helper()
	enc, ok := newValueEncoder(datasetmd.PHYSICAL_TYPE_BINARY, e.encoding, w)
	require.True(t, ok)
	return enc
}

func (e messageEncoding) newDecoder(t testing.TB, data []byte) valueDecoder {
	t.Helper()
	dec, ok := newValueDecoder(datasetmd.PHYSICAL_TYPE_BINARY, e.encoding, data)
	require.True(t, ok)
	return dec
}

func Test_messageEncoder(t *testing.T) {
	for _, e := range messageEncodings {
		t.Run(e.encoding.String(), func(t *testing.T) {
			t.Run("BufferedSize grows with held values and drops to 0 after Flush", func(t *testing.T) {
				var buf bytes.Buffer
				enc := e.newEncoder(t, &buf)
				require.Zero(t, enc.BufferedSize())

				require.NoError(t, enc.Encode(BinaryValue([]byte("hello"))))
				first := enc.BufferedSize()
				require.Greater(t, first, len("hello"))

				require.NoError(t, enc.Encode(BinaryValue([]byte("world"))))
				require.Greater(t, enc.BufferedSize(), first)

				require.NoError(t, enc.Flush())
				require.Zero(t, enc.BufferedSize())
			})

			t.Run("copies values so later changes to the input do not change the page", func(t *testing.T) {
				var buf bytes.Buffer
				enc := e.newEncoder(t, &buf)
				input := []byte("hello world")
				require.NoError(t, enc.Encode(BinaryValue(input)))
				require.NotEmpty(t, input)
				input[0] = 'X'
				require.NoError(t, enc.Flush())

				var alloc memory.Allocator
				defer alloc.Free()
				arr, err := e.newDecoder(t, buf.Bytes()).Decode(&alloc, 1)
				require.NoError(t, err)
				require.Equal(t, []string{"hello world"}, convertToStrings(t, arr))
			})

			t.Run("writes nothing when it holds no values", func(t *testing.T) {
				var buf bytes.Buffer
				require.NoError(t, e.newEncoder(t, &buf).Flush())
				require.Zero(t, buf.Len())
			})

			t.Run("writes only the values since the last Reset", func(t *testing.T) {
				var buf bytes.Buffer
				enc := e.newEncoder(t, &buf)
				require.NoError(t, enc.Encode(BinaryValue([]byte("discarded"))))

				buf.Reset()
				enc.Reset(&buf)
				require.NoError(t, enc.Encode(BinaryValue([]byte("kept"))))
				require.NoError(t, enc.Flush())

				var alloc memory.Allocator
				defer alloc.Free()
				arr, err := e.newDecoder(t, buf.Bytes()).Decode(&alloc, 2)
				require.ErrorIs(t, err, io.EOF)
				require.Equal(t, []string{"kept"}, convertToStrings(t, arr))
			})
		})
	}
}

func Test_messageDecoder_Decode(t *testing.T) {
	for _, e := range messageEncodings {
		t.Run(e.encoding.String(), func(t *testing.T) {
			data := e.encode(t, messageTestValues)

			t.Run("decodes all values in batches", func(t *testing.T) {
				var alloc memory.Allocator
				defer alloc.Free()

				dec := e.newDecoder(t, data)
				var got []string
				for {
					arr, err := dec.Decode(&alloc, 4)
					if arr != nil {
						got = append(got, convertToStrings(t, arr)...)
					}
					if errors.Is(err, io.EOF) {
						break
					}
					require.NoError(t, err)
				}
				require.Equal(t, messageTestValues, got)
			})

			t.Run("returns the remaining values with io.EOF when count exceeds them", func(t *testing.T) {
				var alloc memory.Allocator
				defer alloc.Free()

				dec := e.newDecoder(t, data)
				arr, err := dec.Decode(&alloc, len(messageTestValues)+1)
				require.ErrorIs(t, err, io.EOF)
				require.Equal(t, messageTestValues, convertToStrings(t, arr))

				arr, err = dec.Decode(&alloc, 1)
				require.ErrorIs(t, err, io.EOF)
				require.Nil(t, arr)
			})

			t.Run("returns io.EOF and no values for an empty page", func(t *testing.T) {
				var alloc memory.Allocator
				defer alloc.Free()

				arr, err := e.newDecoder(t, nil).Decode(&alloc, 1)
				require.ErrorIs(t, err, io.EOF)
				require.Nil(t, arr)
			})

			t.Run("reads from the start of the new data after Reset", func(t *testing.T) {
				var alloc memory.Allocator
				defer alloc.Free()

				dec := e.newDecoder(t, data)
				_, err := dec.Decode(&alloc, 2)
				require.NoError(t, err)

				dec.Reset(e.encode(t, []string{"first", "second"}))
				arr, err := dec.Decode(&alloc, 2)
				require.NoError(t, err)
				require.Equal(t, []string{"first", "second"}, convertToStrings(t, arr))
			})

			for name, corrupt := range e.malformedPages(t) {
				t.Run("returns an error and no values for a page with "+name, func(t *testing.T) {
					var alloc memory.Allocator
					defer alloc.Free()

					arr, err := e.newDecoder(t, corrupt).Decode(&alloc, 3)
					require.Error(t, err)
					require.NotErrorIs(t, err, io.EOF)
					require.Nil(t, arr)
				})
			}
		})
	}
}

func Test_messageDecoder_Skip(t *testing.T) {
	for _, e := range messageEncodings {
		t.Run(e.encoding.String(), func(t *testing.T) {
			data := e.encode(t, messageTestValues)

			t.Run("skips no values when count is 0 or less", func(t *testing.T) {
				dec := e.newDecoder(t, data)
				for _, count := range []int{-1, 0} {
					n, err := dec.Skip(count)
					require.NoError(t, err)
					require.Zero(t, n)
				}
			})

			t.Run("decodes the value after the skipped values", func(t *testing.T) {
				var alloc memory.Allocator
				defer alloc.Free()

				dec := e.newDecoder(t, data)
				n, err := dec.Skip(3)
				require.NoError(t, err)
				require.Equal(t, 3, n)

				arr, err := dec.Decode(&alloc, 1)
				require.NoError(t, err)
				require.GreaterOrEqual(t, len(messageTestValues), 4)
				require.Equal(t, messageTestValues[3:4], convertToStrings(t, arr))
			})

			t.Run("returns the number of remaining values when count exceeds them", func(t *testing.T) {
				dec := e.newDecoder(t, data)
				n, err := dec.Skip(len(messageTestValues) + 10)
				require.NoError(t, err)
				require.Equal(t, len(messageTestValues), n)

				n, err = dec.Skip(1)
				require.NoError(t, err)
				require.Zero(t, n)
			})

			for _, name := range e.skipErrorPages {
				t.Run("returns an error for a page with "+name, func(t *testing.T) {
					corrupt, ok := e.malformedPages(t)[name]
					require.True(t, ok)
					_, err := e.newDecoder(t, corrupt).Skip(1)
					require.Error(t, err)
				})
			}
		})
	}
}

func Test_pageBuilder_MessageEncodings(t *testing.T) {
	for _, e := range messageEncodings {
		opts := BuilderOptions{
			PageSizeHint: 1024,
			Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "data"},
			Compression:  datasetmd.COMPRESSION_TYPE_NONE,
			Encoding:     e.encoding,
		}

		t.Run(e.encoding.String(), func(t *testing.T) {
			t.Run("reads every value and NULL written to a page", func(t *testing.T) {
				rows := make([]*string, 0, 2*len(messageTestValues))
				for i := range messageTestValues {
					rows = append(rows, &messageTestValues[i], nil)
				}

				for _, version := range readableFormatVersions {
					t.Run(fmt.Sprintf("in format version %d", version), func(t *testing.T) {
						page := buildNullablePage(t, version, opts, rows)
						require.Equal(t, e.encoding, page.Desc.Encoding)
						require.Equal(t, len(messageTestValues), page.Desc.ValuesCount)

						var alloc memory.Allocator
						defer alloc.Free()
						r := newPageReader(page, opts.Type.Physical, opts.Compression)
						t.Cleanup(func() { require.NoError(t, r.Close()) })
						arr, err := r.Read(t.Context(), &alloc, len(rows))
						require.NoError(t, err)
						require.Equal(t, rows, readNullableStrings(arr))
					})
				}
			})

			t.Run("reads a page of only NULLs", func(t *testing.T) {
				page := buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, []*string{nil, nil})

				var alloc memory.Allocator
				defer alloc.Free()
				r := newPageReader(page, opts.Type.Physical, opts.Compression)
				t.Cleanup(func() { require.NoError(t, r.Close()) })
				arr, err := r.Read(t.Context(), &alloc, 2)
				require.NoError(t, err)
				require.Equal(t, 2, arr.Len())
				require.Equal(t, 2, arr.Nulls())
			})

			t.Run("stops accepting values at the page size hint", func(t *testing.T) {
				b, err := newPageBuilder(opts)
				require.NoError(t, err)

				value := BinaryValue([]byte(strings.Repeat("x", 100)))
				var appended int
				for b.Append(value) {
					appended++
				}
				require.Positive(t, appended)
				require.LessOrEqual(t, appended, e.maxValuesPerKiB)

				page, err := b.Flush()
				require.NoError(t, err)
				require.Equal(t, page.Desc.UncompressedSize, page.Desc.CompressedSize)
			})
		})
	}
}

func Benchmark_messageDecoder_Decode(b *testing.B) {
	f, err := os.Open("testdata/access_logs.gz")
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, f.Close()) })
	r, err := gzip.NewReader(f)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, r.Close()) })
	raw, err := io.ReadAll(r)
	require.NoError(b, err)
	lines := strings.Split(string(raw), "\n")

	for _, e := range messageEncodings {
		b.Run(e.encoding.String(), func(b *testing.B) {
			data := e.encode(b, lines)
			b.ReportMetric(float64(len(raw))/float64(len(data)), "ratio")
			b.SetBytes(int64(len(raw)))

			dec := e.newDecoder(b, data)
			for b.Loop() {
				var alloc memory.Allocator
				dec.Reset(data)
				if _, err := dec.Decode(&alloc, len(lines)); err != nil && !errors.Is(err, io.EOF) {
					b.Fatal(err)
				}
				alloc.Free()
			}
		})
	}
}
