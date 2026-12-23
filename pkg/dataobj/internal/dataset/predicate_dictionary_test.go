package dataset

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/memory"
)

func Test_pageReader_readFilter(t *testing.T) {
	dictionaryOpts := BuilderOptions{
		PageSizeHint: 1024,
		Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "label"},
		Compression:  datasetmd.COMPRESSION_TYPE_NONE,
		Encoding:     datasetmd.ENCODING_TYPE_DICTIONARY,
	}
	onPairOpts := BuilderOptions{
		PageSizeHint: 4096,
		Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "message"},
		Compression:  datasetmd.COMPRESSION_TYPE_NONE,
		Encoding:     datasetmd.ENCODING_TYPE_ONPAIR,
	}
	equalA := &compiledEqualPredicate{value: BinaryValue([]byte("a"))}
	onPairRows := nullableStrings("GET /api 200", nil, "GET /api 500", "POST /api 200", "GET /api 204", "")
	getNot500 := &compiledFuncPredicate{contains: []ContainsFilter{{Pattern: []byte("GET /")}, {Pattern: []byte("500"), Negate: true}}}
	onPairMatches := []bool{true, false, false, false, true, false}

	for _, tc := range []struct {
		opts       BuilderOptions
		rows       []*string
		predicate  valuePredicate
		want       []bool
		filterType preparedFilter
	}{
		{dictionaryOpts, nullableStrings("a", nil, "b", "a", ""), equalA, []bool{true, false, false, true, false}, &dictionaryFilter{}},
		{onPairOpts, onPairRows, getNot500, onPairMatches, &onPairFilter{}},
	} {
		t.Run(tc.opts.Encoding.String()+" loads the page again to filter after a backwards seek from the end of the page", func(t *testing.T) {
			page := &countingPage{MemPage: buildNullablePage(t, format.ColumnarVersionPageChecksum, tc.opts, tc.rows)}
			reader := newPageReader(page, tc.opts.Type.Physical, tc.opts.Compression)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			var alloc memory.Allocator
			defer alloc.Free()
			arr, err := reader.Read(t.Context(), &alloc, len(tc.rows))
			require.NoError(t, err)
			require.Equal(t, tc.rows, readNullableStrings(arr))
			_, err = reader.Read(t.Context(), &alloc, 1)
			require.ErrorIs(t, err, io.EOF)

			require.Equal(t, tc.want, readMatches(t, &alloc, reader, 0, len(tc.rows), tc.predicate))
			require.Equal(t, 2, page.loads)
			require.IsType(t, tc.filterType, reader.filters[tc.predicate])
		})
	}

	t.Run("dictionary evaluates each distinct value once to filter the rows after the mark", func(t *testing.T) {
		r := newCountingDictionaryReader(t)
		r.filter(t, 3, 6)
		require.Equal(t, 4, r.calls)
	})

	t.Run("dictionary projects the matched rows after a seek back to the mark", func(t *testing.T) {
		r := newCountingDictionaryReader(t)
		matches := r.filter(t, 3, 6)
		require.Equal(t, nullableStrings(nil, "b", "", "b"), r.project(t, 3, matches))
		require.Equal(t, int64(9), r.reader.nextRow)
		require.Equal(t, nullableStrings(nil, "b", "a"), r.read(t, 3))
	})

	t.Run("dictionary filters rows before the mark and after a new mark without a page load or a predicate call", func(t *testing.T) {
		r := newCountingDictionaryReader(t)
		r.project(t, 3, r.filter(t, 3, 6))
		r.read(t, 3)
		require.Equal(t, []bool{true, true, false, true, true, true}, r.filter(t, 1, 6), "rows before the mark")
		require.Equal(t, []bool{true, true}, r.filter(t, 5, 2), "rows after the new mark")
		require.Equal(t, 1, r.page.loads)
		require.Equal(t, 4, r.calls)
	})

	t.Run("dictionary prepares a new filter after Reset", func(t *testing.T) {
		r := newCountingDictionaryReader(t)
		r.project(t, 3, r.filter(t, 3, 6))
		r.read(t, 3)
		r.reader.Reset(buildNullablePage(t, format.ColumnarVersionPageChecksum, r.opts, nullableStrings("b")), r.opts.Type.Physical, r.opts.Compression)
		require.Equal(t, []bool{true}, r.filter(t, 0, 1))
		require.Equal(t, 5, r.calls)
	})

	for _, tc := range []struct {
		name    string
		corrupt func(t *testing.T, body []byte) []byte
	}{
		{
			name:    "dictionary retries the same rows after a missing index stops preparation",
			corrupt: func(_ *testing.T, body []byte) []byte { return body[:len(body)-1] },
		},
		{
			name:    "dictionary retries the same rows after an invalid index stops evaluation",
			corrupt: func(t *testing.T, body []byte) []byte { return withDictionaryIndex(t, body, 2, 1, 2) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := buildNullablePage(t, format.ColumnarVersionPageChecksum, dictionaryOpts, nullableStrings("a", nil, "b"))
			body := bytes.Clone(pageBody(page))
			require.NotEmpty(t, body)
			setPageBody(page, tc.corrupt(t, body))
			reader := newPageReader(page, dictionaryOpts.Type.Physical, dictionaryOpts.Compression)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			var alloc memory.Allocator
			defer alloc.Free()

			filter := &pageFilter{predicate: equalA, rows: filterRows{selected: newSelectionAllRows(4)}}
			arr, err := reader.read(t.Context(), &alloc, 4, filter)
			require.Error(t, err)
			require.NotErrorIs(t, err, io.EOF)
			require.Nil(t, arr)
			require.Empty(t, reader.filters)
			require.Zero(t, reader.nextRow)

			setPageBody(page, body)
			arr, err = reader.read(t.Context(), &alloc, 4, filter)
			require.NoError(t, err)
			require.Equal(t, []bool{true, false, false}, boolValues(t, arr))
		})
	}

	t.Run("OnPair reuses token queries across batches and releases them on close", func(t *testing.T) {
		page := buildNullablePage(t, format.ColumnarVersionPageChecksum, onPairOpts, onPairRows)
		reader := newPageReader(page, onPairOpts.Type.Physical, onPairOpts.Compression)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		var alloc memory.Allocator
		defer alloc.Free()

		var cached *onPairFilter
		var got []bool
		for row := int64(0); row < int64(len(onPairRows)); row += 2 {
			alloc.Reclaim()
			got = append(got, readMatches(t, &alloc, reader, row, 2, getNot500)...)
			query, ok := reader.filters[getNot500].(*onPairFilter)
			require.True(t, ok)
			if cached != nil {
				require.Same(t, cached, query)
			}
			cached = query
		}
		require.Equal(t, onPairMatches, got)
		require.NotNil(t, cached)
		require.Len(t, cached.queries, 2)
		require.NoError(t, reader.Close())
		require.Empty(t, cached.queries)
	})

	t.Run("OnPair rejects an invalid token ID before the first search", func(t *testing.T) {
		page := buildNullablePage(t, format.ColumnarVersionPageChecksum, onPairOpts, onPairRows)
		body := bytes.Clone(pageBody(page))
		require.GreaterOrEqual(t, len(body), 2)
		binary.LittleEndian.PutUint16(body[len(body)-2:], 0xffff)
		setPageBody(page, body)
		reader := newPageReader(page, onPairOpts.Type.Physical, onPairOpts.Compression)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		var alloc memory.Allocator
		defer alloc.Free()

		filter := &pageFilter{predicate: getNot500, rows: filterRows{selected: newSelectionAllRows(len(onPairRows))}}
		_, err := reader.read(t.Context(), &alloc, len(onPairRows), filter)
		require.ErrorContains(t, err, "preparing search")
		require.Empty(t, reader.filters)
		require.Zero(t, reader.nextRow)
	})
}

// countingDictionaryReader reads a dictionary page of 12 rows. It counts the
// loads of the page and the calls of its predicate, which keeps every value
// except "a".
type countingDictionaryReader struct {
	opts      BuilderOptions
	page      *countingPage
	reader    *pageReader
	predicate *compiledFuncPredicate
	calls     int
	scratch   memory.Allocator
}

func newCountingDictionaryReader(t *testing.T) *countingDictionaryReader {
	t.Helper()

	r := &countingDictionaryReader{opts: BuilderOptions{
		PageSizeHint: 1024,
		Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "label"},
		Compression:  datasetmd.COMPRESSION_TYPE_ZSTD,
		Encoding:     datasetmd.ENCODING_TYPE_DICTIONARY,
	}}
	rows := nullableStrings("a", nil, "b", "a", nil, "b", "", "b", "a", nil, "b", "a")
	r.page = &countingPage{MemPage: buildNullablePage(t, format.ColumnarVersionPageChecksum, r.opts, rows)}
	r.reader = newPageReader(r.page, r.opts.Type.Physical, r.opts.Compression)
	r.predicate = &compiledFuncPredicate{keep: func(_ Column, value Value) bool {
		r.calls++
		return value.IsNil() || string(value.Binary()) != "a"
	}}
	t.Cleanup(func() {
		require.NoError(t, r.reader.Close())
		r.scratch.Free()
	})
	return r
}

// filter returns whether each of the n rows from row matches the predicate.
func (r *countingDictionaryReader) filter(t *testing.T, row int64, n int) []bool {
	t.Helper()
	return readMatches(t, &r.scratch, r.reader, row, n, r.predicate)
}

// project seeks to row and returns the rows of the next len(matches) rows
// that matches selects.
func (r *countingDictionaryReader) project(t *testing.T, row int64, matches []bool) []*string {
	t.Helper()

	_, err := r.reader.Seek(row, io.SeekStart)
	require.NoError(t, err)
	var output memory.Allocator
	defer output.Free()
	selected := selection{bits: bitmapOf(&r.scratch, matches...), n: len(matches)}
	arr, err := r.reader.read(t.Context(), &r.scratch, len(matches), &pageProjection{selected: selected, output: &output})
	require.NoError(t, err)
	return readNullableStrings(arr)
}

// read returns the next n rows. It reclaims the scratch memory of earlier
// reads first, so the reader must not depend on it.
func (r *countingDictionaryReader) read(t *testing.T, n int) []*string {
	t.Helper()

	r.scratch.Reclaim()
	arr, err := r.reader.Read(t.Context(), &r.scratch, n)
	require.NoError(t, err)
	return readNullableStrings(arr)
}

// readMatches seeks reader to row and returns whether each of the next n rows
// matches predicate.
func readMatches(t *testing.T, alloc *memory.Allocator, reader *pageReader, row int64, n int, predicate valuePredicate) []bool {
	t.Helper()

	_, err := reader.Seek(row, io.SeekStart)
	require.NoError(t, err)
	filter := &pageFilter{predicate: predicate, rows: filterRows{selected: newSelectionAllRows(n)}}
	arr, err := reader.read(t.Context(), alloc, n, filter)
	require.NoError(t, err)
	return boolValues(t, arr)
}

// boolValues returns the values of arr, which must be a [columnar.Bool].
func boolValues(t *testing.T, arr columnar.Array) []bool {
	t.Helper()

	bits, ok := arr.(*columnar.Bool)
	require.True(t, ok)
	values := make([]bool, bits.Len())
	for i := range values {
		values[i] = bits.Get(i)
	}
	return values
}

// withDictionaryIndex returns a copy of body, the body of a dictionary page of
// count values with 1-byte indices, where value i has the given index. The
// page stores the index of each value at its end.
func withDictionaryIndex(t *testing.T, body []byte, count, i int, index byte) []byte {
	t.Helper()

	require.Less(t, i, count)
	require.LessOrEqual(t, count, len(body))
	corrupt := bytes.Clone(body)
	corrupt[len(body)-count+i] = index
	return corrupt
}

// newIDAndColumnDataset returns options to read a dataset of two columns. The
// id column holds the numbers 0 to ids-1. The other column holds pages and has
// the type and compression of opts. The options project only the id column.
func newIDAndColumnDataset(t *testing.T, ids int, opts BuilderOptions, pages ...*MemPage) (readOpts RowReaderOptions, id, column Column) {
	t.Helper()

	idBuilder, err := NewColumnBuilder("id", BuilderOptions{
		PageSizeHint: 1024,
		Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_INT64, Logical: "number"},
		Compression:  datasetmd.COMPRESSION_TYPE_NONE,
		Encoding:     datasetmd.ENCODING_TYPE_DELTA,
	})
	require.NoError(t, err)
	for i := range ids {
		require.NoError(t, idBuilder.Append(i, Int64Value(int64(i))))
	}
	idColumn, err := idBuilder.Flush()
	require.NoError(t, err)

	memColumn := &MemColumn{
		Desc:  ColumnDesc{Tag: opts.Type.Logical, Type: opts.Type, Compression: opts.Compression, PagesCount: len(pages)},
		Pages: pages,
	}
	for _, page := range pages {
		require.NotNil(t, page)
		memColumn.Desc.RowsCount += page.Desc.RowCount
		memColumn.Desc.CompressedSize += page.Desc.CompressedSize
		memColumn.Desc.UncompressedSize += page.Desc.UncompressedSize
	}
	readOpts = RowReaderOptions{Dataset: FromMemory([]*MemColumn{idColumn, memColumn}), ProjectedColumns: []Column{idColumn}}
	return readOpts, idColumn, memColumn
}

func TestRowReader_ReadRecordBatch_DictionaryFilters(t *testing.T) {
	alpha, beta, empty := "alpha", "beta", ""
	values := nullableStrings(alpha, nil, empty, alpha, beta, nil, beta, alpha, beta)
	labelOpts := BuilderOptions{
		PageSizeHint: 1024,
		Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "label"},
		Compression:  datasetmd.COMPRESSION_TYPE_ZSTD,
	}
	page := func(encoding datasetmd.EncodingType, rows []*string) *MemPage {
		opts := labelOpts
		opts.Encoding = encoding
		return buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, rows)
	}
	dictionaryDataset := func(rows []*string) (RowReaderOptions, Column, Column) {
		return newIDAndColumnDataset(t, len(values), labelOpts, page(datasetmd.ENCODING_TYPE_DICTIONARY, rows))
	}
	mixedDataset := func() (RowReaderOptions, Column, Column) {
		require.Len(t, values, 9)
		return newIDAndColumnDataset(t, len(values), labelOpts,
			page(datasetmd.ENCODING_TYPE_DICTIONARY, values[:4]),
			page(datasetmd.ENCODING_TYPE_PLAIN, values[4:6]),
			page(datasetmd.ENCODING_TYPE_DICTIONARY, values[6:]),
		)
	}

	t.Run("filters a projected column once per distinct value across batches", func(t *testing.T) {
		opts, id, label := dictionaryDataset(values)
		opts.ProjectedColumns = []Column{id, label}
		calls := 0
		opts.Predicates = []Predicate{FuncPredicate{Column: label, Keep: func(_ Column, value Value) bool {
			calls++
			return !value.IsNil() && string(value.Binary()) == alpha
		}}}
		got := readAllRecordBatches(t.Context(), t, opts, 3)
		require.Len(t, got, 3)
		require.Equal(t, 4, calls, "alpha, beta, empty and null")
	})

	t.Run("matches the row reader across mixed pages and nested selections", func(t *testing.T) {
		opts, id, label := mixedDataset()
		constant := BinaryValue([]byte(alpha))
		for name, predicate := range map[string]Predicate{
			"equal to null":    EqualPredicate{Column: label, Value: Value{}},
			"less":             LessThanPredicate{Column: label, Value: constant},
			"less or equal":    LessThanOrEqualPredicate{Column: label, Value: constant},
			"greater":          GreaterThanPredicate{Column: label, Value: constant},
			"greater or equal": GreaterThanOrEqualPredicate{Column: label, Value: constant},
			"in":               InPredicate{Column: label, Values: NewBinaryValueSet([]Value{constant, BinaryValue([]byte{})})},
			"nested": OrPredicate{
				Left: AndPredicate{
					Left:  GreaterThanPredicate{Column: id, Value: Int64Value(2)},
					Right: EqualPredicate{Column: label, Value: constant},
				},
				Right: NotPredicate{Inner: EqualPredicate{Column: label, Value: BinaryValue([]byte(beta))}},
			},
		} {
			t.Run("matches the same row IDs for "+name, func(t *testing.T) {
				options := opts
				options.Predicates = []Predicate{predicate}
				requireSameRows(t, options)
				options.ProjectedColumns = []Column{id, label}
				requireSameRows(t, options)
			})
		}
	})

	t.Run("counts each label once across two predicates and projection on mixed pages", func(t *testing.T) {
		opts, id, label := mixedDataset()
		opts.ProjectedColumns = []Column{id, label}
		opts.Predicates = []Predicate{OrPredicate{
			Left: LessThanPredicate{Column: id, Value: Int64Value(2)},
			Right: AndPredicate{
				Left:  GreaterThanPredicate{Column: label, Value: BinaryValue([]byte{})},
				Right: EqualPredicate{Column: label, Value: BinaryValue([]byte(alpha))},
			},
		}}
		stat := dataobj.StatDatasetPrimaryRowBytes.Name()
		for _, batchSize := range recordBatchTestSizes {
			stats := readStats(t, opts, batchSize, true)
			require.Contains(t, stats, stat)
			require.Equal(t, int64(8*len(values)+3*len(alpha)+3*len(beta)), stats[stat], "batch size %d", batchSize)
		}
	})

	t.Run("projects a short dictionary column with null padding for selected tail rows", func(t *testing.T) {
		opts, id, label := dictionaryDataset(nullableStrings(alpha, nil, beta))
		opts.ProjectedColumns = []Column{id, label}
		opts.Predicates = []Predicate{GreaterThanPredicate{Column: id, Value: Int64Value(0)}}
		got := readAllRecordBatches(t.Context(), t, opts, 10)
		require.Len(t, got, len(values)-1)
		for i, row := range got {
			want := Value{}
			if i == 1 {
				want = BinaryValue([]byte(beta))
			}
			require.Equal(t, []string{valueText(Int64Value(int64(i + 1))), valueText(want)}, row)
		}
	})

	t.Run("tests only selected entries once across batches and distinguishes null from empty", func(t *testing.T) {
		opts, id, label := dictionaryDataset(values)
		var calls []string
		opts.Predicates = []Predicate{
			LessThanPredicate{Column: id, Value: Int64Value(4)},
			FuncPredicate{Column: label, Keep: func(_ Column, value Value) bool {
				if value.IsNil() {
					calls = append(calls, "null")
					return true
				}
				calls = append(calls, string(value.Binary()))
				return false
			}},
		}
		got := readAllRecordBatches(t.Context(), t, opts, 2)
		require.Equal(t, [][]string{{valueText(Int64Value(1))}}, got)
		require.Equal(t, []string{alpha, "null", empty}, calls)
	})

	t.Run("returns selected nulls from an all-null page and past the end of a short column", func(t *testing.T) {
		opts, id, label := dictionaryDataset(nullableStrings(nil, nil, nil))
		opts.Predicates = []Predicate{
			GreaterThanPredicate{Column: id, Value: Int64Value(0)},
			FuncPredicate{Column: label, Keep: func(_ Column, value Value) bool { return value.IsNil() }},
		}
		require.Len(t, readAllRecordBatches(t.Context(), t, opts, 4), len(values)-1)
	})
}

func TestRowReader_ReadRecordBatch_OnPairFilters(t *testing.T) {
	values := nullableStrings("GET /api 200", nil, "", "POST /api 500", "GET /metrics 200", "", nil, "GET /api 500", "PUT /api 204", "")
	pageRows := [][]*string{values[:4], values[4:6], values[6:], nullableStrings(nil, nil, nil)}
	messageOpts := BuilderOptions{
		PageSizeHint: 1024,
		Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "message"},
		Compression:  datasetmd.COMPRESSION_TYPE_NONE,
	}
	// messageDataset returns a dataset of pageRows, where page i uses encodings[i].
	messageDataset := func(encodings ...datasetmd.EncodingType) (RowReaderOptions, Column, Column) {
		require.Len(t, encodings, len(pageRows))
		var pages []*MemPage
		var ids int
		for i, rows := range pageRows {
			opts := messageOpts
			opts.Encoding = encodings[i]
			pages = append(pages, buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, rows))
			ids += len(rows)
		}
		return newIDAndColumnDataset(t, ids, messageOpts, pages...)
	}
	onPair, plain := datasetmd.ENCODING_TYPE_ONPAIR, datasetmd.ENCODING_TYPE_PLAIN
	mixed, mixedID, mixedMessage := messageDataset(onPair, plain, onPair, onPair)
	allPlain, plainID, plainMessage := messageDataset(plain, plain, plain, plain)

	contains := func(column Column, filters []ContainsFilter) Predicate {
		return FuncPredicate{Column: column, Contains: filters, Keep: func(_ Column, value Value) bool {
			var line []byte
			if !value.IsNil() {
				line = value.Binary()
			}
			for _, filter := range filters {
				if bytes.Contains(line, filter.Pattern) == filter.Negate {
					return false
				}
			}
			return true
		}}
	}
	requireSameRowBytes := func(t *testing.T, got, want RowReaderOptions) {
		t.Helper()
		stat := dataobj.StatDatasetPrimaryRowBytes.Name()
		for _, batchSize := range recordBatchTestSizes {
			wantStats := readStats(t, want, batchSize, true)
			gotStats := readStats(t, got, batchSize, true)
			require.Contains(t, wantStats, stat)
			require.Equal(t, wantStats[stat], gotStats[stat], "batch size %d", batchSize)
		}
	}

	for _, tc := range []struct {
		name    string
		filters []ContainsFilter
	}{
		{"a positive pattern", []ContainsFilter{{Pattern: []byte("/api")}}},
		{"a negated pattern", []ContainsFilter{{Pattern: []byte("500"), Negate: true}}},
		{"a positive and a negated pattern", []ContainsFilter{{Pattern: []byte("GET")}, {Pattern: []byte("500"), Negate: true}}},
	} {
		t.Run("matches Read on mixed pages for "+tc.name, func(t *testing.T) {
			options := mixed
			options.Predicates = []Predicate{contains(mixedMessage, tc.filters)}
			requireSameRows(t, options)
			options.ProjectedColumns = []Column{mixedID, mixedMessage}
			requireSameRows(t, options)
		})

		t.Run("counts the same primary row bytes as plain pages for "+tc.name, func(t *testing.T) {
			options, reference := mixed, allPlain
			options.Predicates = []Predicate{contains(mixedMessage, tc.filters)}
			reference.Predicates = []Predicate{contains(plainMessage, tc.filters)}
			requireSameRowBytes(t, options, reference)

			options.ProjectedColumns = []Column{mixedID, mixedMessage}
			reference.ProjectedColumns = []Column{plainID, plainMessage}
			requireSameRowBytes(t, options, reference)
		})
	}

	endsWith200 := func(column Column) Predicate {
		return FuncPredicate{Column: column, Keep: func(_ Column, value Value) bool {
			return value.IsNil() || bytes.HasSuffix(value.Binary(), []byte("200"))
		}}
	}
	for name, combine := range map[string]func(left, right Predicate) Predicate{
		"and": func(left, right Predicate) Predicate { return AndPredicate{Left: left, Right: right} },
		"or":  func(left, right Predicate) Predicate { return OrPredicate{Left: left, Right: right} },
	} {
		t.Run("matches plain rows and bytes when a decoded predicate follows an encoded one in an "+name, func(t *testing.T) {
			filters := []ContainsFilter{{Pattern: []byte("GET")}}
			options, reference := mixed, allPlain
			options.Predicates = []Predicate{combine(contains(mixedMessage, filters), endsWith200(mixedMessage))}
			reference.Predicates = []Predicate{combine(contains(plainMessage, filters), endsWith200(plainMessage))}
			requireSameRows(t, options)
			requireSameRowBytes(t, options, reference)
		})
	}
}

// BenchmarkRowReader_ReadRecordBatch_LabelPredicates uses the same seed for both
// encodings. A dictionary page spans several batches of 8192 rows.
func BenchmarkRowReader_ReadRecordBatch_LabelPredicates(b *testing.B) {
	pattern := regexp.MustCompile(`^[0-9]*[37]x+$`)
	for _, encoding := range []datasetmd.EncodingType{datasetmd.ENCODING_TYPE_PLAIN, datasetmd.ENCODING_TYPE_DICTIONARY} {
		for _, cardinality := range []int64{20, 40_000} {
			generator := DatasetGenerator{
				RowCount:     256_000,
				PageSizeHint: 2 << 20,
				Columns: []generatorColumnConfig{
					{
						Tag:               "timestamp",
						Type:              ColumnType{Physical: datasetmd.PHYSICAL_TYPE_INT64, Logical: "number"},
						Encoding:          datasetmd.ENCODING_TYPE_DELTA,
						Compression:       datasetmd.COMPRESSION_TYPE_NONE,
						CardinalityTarget: 100_000,
					},
					{
						Tag:               "label",
						Type:              ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "label"},
						Encoding:          encoding,
						Compression:       datasetmd.COMPRESSION_TYPE_ZSTD,
						AvgSize:           16,
						CardinalityTarget: cardinality,
						SparsityRate:      0.3,
					},
				},
			}
			dataset, columns := generator.Build(b, 1)
			require.Len(b, columns, 2)
			timestamp, label := columns[0], columns[1]
			first := firstBinaryValue(b, dataset, label)
			sparse := LessThanPredicate{Column: timestamp, Value: Int64Value(100)}
			match := FuncPredicate{Column: label, Keep: func(_ Column, value Value) bool {
				return !value.IsNil() && pattern.Match(value.Binary())
			}}
			for _, tc := range []struct {
				name       string
				predicates []Predicate
			}{
				{"equal", []Predicate{EqualPredicate{Column: label, Value: first}}},
				{"in", []Predicate{InPredicate{Column: label, Values: NewBinaryValueSet([]Value{first, BinaryValue([]byte("absent"))})}}},
				{"func", []Predicate{match}},
				{"sparse-func", []Predicate{sparse, match}},
			} {
				for _, projected := range [][]Column{{timestamp}, columns} {
					name := fmt.Sprintf("%s/distinct=%d/%s/project=%t", encoding, cardinality, tc.name, len(projected) == 2)
					b.Run(name, func(b *testing.B) {
						benchmarkLabelScan(b, RowReaderOptions{
							Dataset:           dataset,
							ProjectedColumns:  projected,
							Predicates:        tc.predicates,
							PrefetchAllOnOpen: true,
						})
					})
				}
			}
		}
	}
}

func benchmarkLabelScan(b *testing.B, opts RowReaderOptions) {
	want := countRows(b, opts)
	var alloc memory.Allocator
	defer alloc.Free()
	b.ReportAllocs()
	var total int64
	for b.Loop() {
		reader := NewRowReader(opts)
		require.NoError(b, reader.Open(b.Context()))
		total = 0
		for {
			alloc.Reclaim()
			batch, err := reader.ReadRecordBatch(b.Context(), &alloc, 8192)
			if err != nil && err != io.EOF {
				b.Fatal(err)
			}
			if batch == nil {
				b.Fatal("reader returned no batch")
			}
			total += batch.NumRows()
			if err == io.EOF {
				break
			}
		}
		require.NoError(b, reader.Close())
	}
	require.Equal(b, int64(want), total)
	b.ReportMetric(float64(total), "rows/op")
}
