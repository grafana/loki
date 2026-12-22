package dataset

import (
	"bytes"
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

func Test_pageReader_DictionaryFilter(t *testing.T) {
	opts := BuilderOptions{
		PageSizeHint: 1024,
		Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "label"},
		Compression:  datasetmd.COMPRESSION_TYPE_NONE,
		Encoding:     datasetmd.ENCODING_TYPE_DICTIONARY,
	}
	leaf := &compiledEqualPredicate{value: BinaryValue([]byte("a"))}
	t.Run("reuses the open page and filter at the mark and before it", func(t *testing.T) {
		opts := opts
		opts.Compression = datasetmd.COMPRESSION_TYPE_ZSTD
		rows := nullableStrings("a", nil, "b", "a", nil, "b", "", "b", "a", nil, "b", "a")
		page := &countingPage{MemPage: buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, rows)}
		reader := newPageReader(page, opts.Type.Physical, opts.Compression)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		var scratch, output memory.Allocator
		defer scratch.Free()
		defer output.Free()
		var calls int
		predicate := &compiledFuncPredicate{keep: func(_ Column, value Value) bool {
			calls++
			return value.IsNil() || string(value.Binary()) != "a"
		}}
		seek := func(row int64) {
			t.Helper()
			_, err := reader.Seek(row, io.SeekStart)
			require.NoError(t, err)
		}
		seek(3)
		filter := &pageFilter{leaf: predicate, rows: filterRows{selected: newSelectionAllRows(6)}}
		arr, err := reader.read(t.Context(), &scratch, 6, filter)
		require.NoError(t, err)
		matches, ok := arr.(*columnar.Bool)
		require.True(t, ok)
		require.Equal(t, 4, calls)
		seek(3)
		projection := &pageProjection{selected: selection{bits: matches.Values(), n: matches.Len()}, output: &output}
		projected, err := reader.read(t.Context(), &scratch, 6, projection)
		require.NoError(t, err)
		require.Equal(t, int64(9), reader.nextRow)
		scratch.Reclaim()
		tail, err := reader.Read(t.Context(), &scratch, 3)
		require.NoError(t, err)
		require.Equal(t, nullableStrings(nil, "b", "a"), readNullableStrings(tail))
		seek(1)
		_, err = reader.read(t.Context(), &scratch, 6, filter)
		require.NoError(t, err)
		require.Equal(t, 1, page.loads)
		require.Equal(t, 4, calls)
		reader.Reset(buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, nullableStrings("b")), opts.Type.Physical, opts.Compression)
		_, err = reader.read(t.Context(), &scratch, 1, filter)
		require.NoError(t, err)
		require.Equal(t, 5, calls)
		require.Equal(t, nullableStrings(nil, "b", "", "b"), readNullableStrings(projected))
	})
	t.Run("skips invalid indices outside the projection and retries at a selected invalid index", func(t *testing.T) {
		page := buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, nullableStrings("a", "b", "a", "b"))
		body := bytes.Clone(pageBody(page))
		require.GreaterOrEqual(t, len(body), 4)
		corrupt := bytes.Clone(body)
		corrupt[len(corrupt)-4] = 99
		corrupt[len(corrupt)-1] = 99
		setPageBody(page, corrupt)
		reader := newPageReader(page, opts.Type.Physical, opts.Compression)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		var scratch, output memory.Allocator
		defer scratch.Free()
		defer output.Free()
		selected := newSelection(&scratch, 2, false)
		selected.set(1)
		project := &pageProjection{selected: selected, output: &output}
		arr, err := reader.read(t.Context(), &scratch, 2, project)
		require.NoError(t, err)
		require.Equal(t, nullableStrings("b"), readNullableStrings(arr))
		_, err = reader.read(t.Context(), &scratch, 2, project)
		require.ErrorContains(t, err, "index 99")
		require.Equal(t, int64(2), reader.nextRow)
		setPageBody(page, body)
		arr, err = reader.read(t.Context(), &scratch, 2, project)
		require.NoError(t, err)
		require.Equal(t, nullableStrings("b"), readNullableStrings(arr))
		require.Equal(t, int64(4), reader.nextRow)
	})
	for _, tc := range []struct {
		name  string
		index int
	}{
		{"retries the same rows after a missing index stops preparation", -1},
		{"retries the same rows after an invalid index stops evaluation", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, nullableStrings("a", nil, "b"))
			body := bytes.Clone(pageBody(page))
			require.NotEmpty(t, body)
			broken := bytes.Clone(body[:len(body)-1])
			if tc.index >= 0 {
				broken = append(broken, byte(tc.index))
			}
			setPageBody(page, broken)
			reader := newPageReader(page, opts.Type.Physical, opts.Compression)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			var alloc memory.Allocator
			defer alloc.Free()
			filter := &pageFilter{leaf: leaf, rows: filterRows{selected: newSelectionAllRows(4)}}
			arr, err := reader.read(t.Context(), &alloc, 4, filter)
			require.Error(t, err)
			require.NotErrorIs(t, err, io.EOF)
			require.Nil(t, arr)
			require.Empty(t, reader.filters)
			setPageBody(page, body)
			arr, err = reader.read(t.Context(), &alloc, 4, filter)
			require.NoError(t, err)
			matches, ok := arr.(*columnar.Bool)
			require.True(t, ok)
			require.Equal(t, 3, matches.Len())
			require.True(t, matches.Get(0))
			require.False(t, matches.Get(1))
			require.False(t, matches.Get(2))
		})
	}
}

func TestRowReader_ReadRecordBatch_DictionaryFilters(t *testing.T) {
	alpha, beta, empty := "alpha", "beta", ""
	values := []*string{&alpha, nil, &empty, &alpha, &beta, nil, &beta, &alpha, &beta}
	ids, err := NewColumnBuilder("id", BuilderOptions{
		PageSizeHint: 1024,
		Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_INT64, Logical: "number"},
		Compression:  datasetmd.COMPRESSION_TYPE_NONE,
		Encoding:     datasetmd.ENCODING_TYPE_DELTA,
	})
	require.NoError(t, err)
	for i := range values {
		require.NoError(t, ids.Append(i, Int64Value(int64(i))))
	}
	id, err := ids.Flush()
	require.NoError(t, err)
	labelType := ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "label"}
	page := func(encoding datasetmd.EncodingType, rows []*string) *MemPage {
		return buildNullablePage(t, format.ColumnarVersionPageChecksum, BuilderOptions{
			PageSizeHint: 1024,
			Type:         labelType,
			Compression:  datasetmd.COMPRESSION_TYPE_ZSTD,
			Encoding:     encoding,
		}, rows)
	}
	makeOptions := func(pages ...*MemPage) (RowReaderOptions, Column) {
		label := &MemColumn{Desc: ColumnDesc{Tag: "label", Type: labelType, Compression: datasetmd.COMPRESSION_TYPE_ZSTD, PagesCount: len(pages)}, Pages: pages}
		for _, page := range pages {
			require.NotNil(t, page)
			label.Desc.RowsCount += page.Desc.RowCount
			label.Desc.CompressedSize += page.Desc.CompressedSize
			label.Desc.UncompressedSize += page.Desc.UncompressedSize
		}
		return RowReaderOptions{Dataset: FromMemory([]*MemColumn{id, label}), ProjectedColumns: []Column{id}}, label
	}
	dictionary := datasetmd.ENCODING_TYPE_DICTIONARY
	t.Run("filters a projected column once per distinct value across batches", func(t *testing.T) {
		opts, label := makeOptions(page(dictionary, values))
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
	t.Run("projects sparse rows across byte boundaries with nulls and empty values", func(t *testing.T) {
		var scratch, output memory.Allocator
		defer scratch.Free()
		defer output.Free()
		var rows []*string
		for range 12 {
			rows = append(rows, values...)
		}
		reader := newPageReader(page(dictionary, rows), labelType.Physical, datasetmd.COMPRESSION_TYPE_ZSTD)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		selected := newSelection(&scratch, len(rows)+3, false)
		for _, i := range []int{0, 1, 2, 9, 17, 64, 65, 107} {
			require.Less(t, i, len(rows))
			selected.set(i + 3)
		}
		projection := &pageProjection{selected: selected.slice(3, selected.n), output: &output}
		arr, err := reader.read(t.Context(), &scratch, len(rows), projection)
		require.NoError(t, err)
		require.Equal(t, nullableStrings(alpha, nil, empty, alpha, beta, nil, empty, beta), readNullableStrings(arr))
	})
	t.Run("matches the row reader across mixed pages and nested selections", func(t *testing.T) {
		require.Len(t, values, 9)
		opts, label := makeOptions(page(dictionary, values[:4]), page(datasetmd.ENCODING_TYPE_PLAIN, values[4:6]), page(dictionary, values[6:]))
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
		require.Len(t, values, 9)
		opts, label := makeOptions(page(dictionary, values[:4]), page(datasetmd.ENCODING_TYPE_PLAIN, values[4:6]), page(dictionary, values[6:]))
		opts.ProjectedColumns = []Column{id, label}
		opts.Predicates = []Predicate{OrPredicate{
			Left: LessThanPredicate{Column: id, Value: Int64Value(2)},
			Right: AndPredicate{
				Left:  GreaterThanPredicate{Column: label, Value: BinaryValue([]byte{})},
				Right: EqualPredicate{Column: label, Value: BinaryValue([]byte(alpha))},
			},
		}}
		for _, batchSize := range recordBatchTestSizes {
			stats := readStats(t, opts, batchSize, true)
			stat := dataobj.StatDatasetPrimaryRowBytes.Name()
			require.Contains(t, stats, stat)
			require.Equal(t, int64(8*len(values)+3*len(alpha)+3*len(beta)), stats[stat], "batch size %d", batchSize)
		}
	})
	t.Run("projects a short dictionary column with null padding for selected tail rows", func(t *testing.T) {
		opts, label := makeOptions(page(dictionary, nullableStrings(alpha, nil, beta)))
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
		opts, label := makeOptions(page(dictionary, values))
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
		opts, label := makeOptions(page(dictionary, []*string{nil, nil, nil}))
		opts.Predicates = []Predicate{
			GreaterThanPredicate{Column: id, Value: Int64Value(0)},
			FuncPredicate{Column: label, Keep: func(_ Column, value Value) bool { return value.IsNil() }},
		}
		require.Len(t, readAllRecordBatches(t.Context(), t, opts, 4), len(values)-1)
	})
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
