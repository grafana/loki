package logs

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/result"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/labelencoding"
)

var (
	pageSize = 1024
	pageRows = 0
)

func Test_table_metadataCleanup(t *testing.T) {
	var buf tableBuffer
	initBuffer(&buf)

	_ = buf.Metadata("foo", nil, pageSize, pageRows, nil)
	_ = buf.Metadata("bar", nil, pageSize, pageRows, nil)

	table, err := buf.Flush()
	require.NoError(t, err)
	require.Equal(t, 2, len(table.Metadatas))

	initBuffer(&buf)
	_ = buf.Metadata("bar", nil, pageSize, pageRows, nil)

	table, err = buf.Flush()
	require.NoError(t, err)
	require.Equal(t, 1, len(table.Metadatas))
	require.Equal(t, "bar", table.Metadatas[0].Desc.Tag)
}

func Test_tableBuffer_Metadata(t *testing.T) {
	type columnOptions struct {
		encoding    datasetmd.EncodingType
		compression datasetmd.CompressionType
	}
	var (
		dictionary = columnOptions{datasetmd.ENCODING_TYPE_DICTIONARY, datasetmd.COMPRESSION_TYPE_NONE}
		plain      = columnOptions{datasetmd.ENCODING_TYPE_PLAIN, datasetmd.COMPRESSION_TYPE_ZSTD}
	)
	// flush writes values as one metadata column and returns its options.
	flush := func(t *testing.T, buf *tableBuffer, values ...string) columnOptions {
		t.Helper()
		initBuffer(buf)
		var cells []metadataCell
		for i, value := range values {
			cells = append(cells, metadataCell{row: i * 10, value: value})
		}
		builder := buf.Metadata("key", cells, pageSize, pageRows, nil)
		for _, cell := range cells {
			require.NoError(t, builder.Append(cell.row, dataset.BinaryValue([]byte(cell.value))))
		}
		section, err := buf.Flush()
		require.NoError(t, err)
		require.Len(t, section.Metadatas, 1)
		column := section.Metadatas[0]
		require.Len(t, column.Pages, 1)
		return columnOptions{column.Pages[0].Desc.Encoding, column.Desc.Compression}
	}
	newBuffer := func() *tableBuffer {
		return &tableBuffer{metadataEncoding: labelencoding.DictionaryUncompressed}
	}

	for _, tc := range []struct {
		name   string
		values []string
		want   columnOptions
	}{
		{"four copies use an uncompressed dictionary", []string{"a", "a", "a", "a"}, dictionary},
		{"four distinct values stay plain with Zstd", []string{"a", "b", "c", "d"}, plain},
		{"three populated rows among many nulls stay plain", []string{"a", "a", "a"}, plain},
		{"a repeated empty value uses a dictionary", []string{"", "", "", ""}, dictionary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, flush(t, newBuffer(), tc.values...))
		})
	}

	t.Run("a reused buffer switches encoding when the cardinality changes between flushes", func(t *testing.T) {
		buf := newBuffer()
		require.Equal(t, dictionary, flush(t, buf, "a", "a", "a", "a"))
		require.Equal(t, plain, flush(t, buf, "a", "b", "c", "d"))
		require.Equal(t, dictionary, flush(t, buf, "a", "a", "a", "a"))
	})
}

func initBuffer(buf *tableBuffer) {
	buf.StreamID(pageSize, pageRows)
	buf.Timestamp(pageSize, pageRows)
	buf.Message(pageSize, pageRows, nil)
}

func TestSortRecords_SortSchemaASC(t *testing.T) {
	type testCase struct {
		name              string
		sortOrder         SortOrder
		input             []Record
		expectedLineOrder []string
	}

	t1 := time.Unix(1, 0)
	t2 := time.Unix(2, 0)
	t3 := time.Unix(3, 0)

	testCases := []testCase{
		{
			// SortSchemaASC basic case
			name:      "SortSchemaASC_basic",
			sortOrder: SortSchemaASC,
			input: []Record{
				{Timestamp: t1, SchemaKey: "app-a", Line: []byte("A")},
				{Timestamp: t2, SchemaKey: "app-b", Line: []byte("B")},
				{Timestamp: t3, SchemaKey: "app-c", Line: []byte("C")},
			},
			expectedLineOrder: []string{"A", "B", "C"},
		},
		{
			// SortSchemaASC with equal sort keys falls back to timestamp DESC
			name:      "SortSchemaASC_equalSortKeys",
			sortOrder: SortSchemaASC,
			input: []Record{
				{Timestamp: t1, SchemaKey: "app-a", Line: []byte("A")},
				{Timestamp: t2, SchemaKey: "app-a", Line: []byte("B")},
				{Timestamp: t3, SchemaKey: "app-a", Line: []byte("C")},
			},
			expectedLineOrder: []string{"C", "B", "A"},
		},
		{
			// SortSchemaASC with equal sort keys falls back to streamID ASC before timestamp DESC
			name:      "SortSchemaASC_equalSortKeysUsesStreamID",
			sortOrder: SortSchemaASC,
			input: []Record{
				{StreamID: 15, Timestamp: t1, SchemaKey: "app-b", Line: []byte("A")},
				{StreamID: 15, Timestamp: t3, SchemaKey: "app-a", Line: []byte("B")},
				{StreamID: 15, Timestamp: t1, SchemaKey: "app-a", Line: []byte("C")},
				{StreamID: 10, Timestamp: t2, SchemaKey: "app-a", Line: []byte("D")},
				{StreamID: 20, Timestamp: t1, SchemaKey: "app-b", Line: []byte("E")},
				{StreamID: 20, Timestamp: t1, SchemaKey: "app-a", Line: []byte("F")},
			},
			expectedLineOrder: []string{"D", "B", "C", "F", "A", "E"},
		},
		{
			// Shard bucket precedes the tenant sort-schema key.
			name:      "SortSchemaASC_shardPrecedesSortKey",
			sortOrder: SortSchemaASC,
			input: []Record{
				{ShardBucket: 1, SchemaKey: "app-a", Line: []byte("A")},
				{ShardBucket: 0, SchemaKey: "app-z", Line: []byte("Z")},
			},
			expectedLineOrder: []string{"Z", "A"},
		},
		{
			// Stream hash precedes stream ID within the same shard and sort key.
			name:      "SortSchemaASC_hashPrecedesStreamID",
			sortOrder: SortSchemaASC,
			input: []Record{
				{ShardBucket: 0, SchemaKey: "app-a", StreamHash: 2, StreamID: 1, Timestamp: t1, Line: []byte("later-hash")},
				{ShardBucket: 0, SchemaKey: "app-a", StreamHash: 1, StreamID: 9, Timestamp: t1, Line: []byte("earlier-hash")},
			},
			expectedLineOrder: []string{"earlier-hash", "later-hash"},
		},
		{
			// SortSchemaASC with equal timestamps uses primary ordering
			name:      "SortSchemaASC_equalTimestamps",
			sortOrder: SortSchemaASC,
			input: []Record{
				{Timestamp: t1, SchemaKey: "app-a", Line: []byte("A")},
				{Timestamp: t1, SchemaKey: "app-b", Line: []byte("B")},
				{Timestamp: t1, SchemaKey: "app-c", Line: []byte("C")},
			},
			expectedLineOrder: []string{"A", "B", "C"},
		},
		{
			// SortSchemaASC with equal sort keys and equal timestamps falls back to reverse input ordering
			name:      "SortSchemaASC_equalSortKeysAndTimestamps",
			sortOrder: SortSchemaASC,
			input: []Record{
				{Timestamp: t1, SchemaKey: "app-a", Line: []byte("A")},
				{Timestamp: t1, SchemaKey: "app-a", Line: []byte("B")},
				{Timestamp: t1, SchemaKey: "app-a", Line: []byte("C")},
			},
			expectedLineOrder: []string{"C", "B", "A"},
		},
		{
			// SortStreamASC basic case
			name:      "SortStreamASC_basic",
			sortOrder: SortStreamASC,
			input: []Record{
				{StreamID: 10, Timestamp: t1, Line: []byte("A")},
				{StreamID: 20, Timestamp: t2, Line: []byte("B")},
				{StreamID: 30, Timestamp: t3, Line: []byte("C")},
			},
			expectedLineOrder: []string{"A", "B", "C"},
		},
		{
			// SortStreamASC with equal stream IDs falls back to timestamp DESC
			name:      "SortStreamASC_equalStreamIDs",
			sortOrder: SortStreamASC,
			input: []Record{
				{StreamID: 10, Timestamp: t1, Line: []byte("A")},
				{StreamID: 10, Timestamp: t2, Line: []byte("B")},
				{StreamID: 10, Timestamp: t3, Line: []byte("C")},
			},
			expectedLineOrder: []string{"C", "B", "A"},
		},
		{
			// SortStreamASC with equal timestamps uses primary ordering
			name:      "SortStreamASC_equalTimestamps",
			sortOrder: SortStreamASC,
			input: []Record{
				{StreamID: 10, Timestamp: t1, Line: []byte("A")},
				{StreamID: 20, Timestamp: t1, Line: []byte("B")},
				{StreamID: 30, Timestamp: t1, Line: []byte("C")},
			},
			expectedLineOrder: []string{"A", "B", "C"},
		},
		{
			// SortStreamASC with equal stream IDs and equal timestamps falls back to reverse input ordering
			name:      "SortStreamASC_equalStreamIDsAndTimestamps",
			sortOrder: SortStreamASC,
			input: []Record{
				{StreamID: 10, Timestamp: t1, Line: []byte("A")},
				{StreamID: 10, Timestamp: t1, Line: []byte("B")},
				{StreamID: 10, Timestamp: t1, Line: []byte("C")},
				{StreamID: 10, Timestamp: t2, Line: []byte("D")},
				{StreamID: 10, Timestamp: t2, Line: []byte("E")},
				{StreamID: 10, Timestamp: t3, Line: []byte("F")},
				{StreamID: 10, Timestamp: t3, Line: []byte("G")},
			},
			expectedLineOrder: []string{"G", "F", "E", "D", "C", "B", "A"},
		},
		{
			// SortTimestampDESC basic case
			name:      "SortTimestampDESC_basic",
			sortOrder: SortTimestampDESC,
			input: []Record{
				{StreamID: 10, Timestamp: t1, Line: []byte("A")},
				{StreamID: 20, Timestamp: t2, Line: []byte("B")},
				{StreamID: 30, Timestamp: t3, Line: []byte("C")},
			},
			expectedLineOrder: []string{"C", "B", "A"},
		},
		{
			// SortTimestampDESC with equal stream IDs
			name:      "SortTimestampDESC_equalStreamIDs",
			sortOrder: SortTimestampDESC,
			input: []Record{
				{StreamID: 10, Timestamp: t1, Line: []byte("A")},
				{StreamID: 10, Timestamp: t2, Line: []byte("B")},
				{StreamID: 10, Timestamp: t3, Line: []byte("C")},
			},
			expectedLineOrder: []string{"C", "B", "A"},
		},
		{
			// SortTimestampDESC with equal timestamps falls back to stream ID ASC
			name:      "SortTimestampDESC_equalTimestamps",
			sortOrder: SortTimestampDESC,
			input: []Record{
				{StreamID: 10, Timestamp: t1, Line: []byte("A")},
				{StreamID: 20, Timestamp: t1, Line: []byte("B")},
				{StreamID: 30, Timestamp: t1, Line: []byte("C")},
			},
			expectedLineOrder: []string{"A", "B", "C"},
		},
		{
			// SortTimestampDESC with equal timestamps and equal stream IDs falls back to reverse input ordering
			name:      "SortTimestampDESC_equalTimestampsAndStreamIDs",
			sortOrder: SortTimestampDESC,
			input: []Record{
				{StreamID: 10, Timestamp: t1, Line: []byte("A")},
				{StreamID: 10, Timestamp: t1, Line: []byte("B")},
				{StreamID: 10, Timestamp: t1, Line: []byte("C")},
			},
			expectedLineOrder: []string{"C", "B", "A"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			sortRecords(testCase.input, testCase.sortOrder)
			var lines []string
			for _, r := range testCase.input {
				lines = append(lines, string(r.Line))
			}
			require.Equal(t, testCase.expectedLineOrder, lines)
		})
	}
}

func Test_table_backfillMetadata(t *testing.T) {
	records := []Record{
		{StreamID: 1, Timestamp: time.Unix(1, 0), Line: []byte("msg1"), Metadata: labels.FromStrings("env", "prod", "service", "api")},
		{StreamID: 2, Timestamp: time.Unix(2, 0), Line: []byte("msg2"), Metadata: labels.FromStrings("env", "prod", "service", "api", "version", "v1")},
		{StreamID: 3, Timestamp: time.Unix(3, 0), Line: []byte("msg3"), Metadata: labels.FromStrings("env", "prod")}, // Missing service and version
		{StreamID: 4, Timestamp: time.Unix(4, 0), Line: []byte("msg4"), Metadata: labels.FromStrings("env", "dev")},  // Missing service and version
	}
	table := buildTable(&tableBuffer{}, pageSize, pageRows, nil, records, SortTimestampDESC, true)

	// All metadata columns should have the same row count due to backfill
	expectedRows := len(records)
	for _, metadata := range table.Metadatas {
		require.Equal(t, expectedRows, metadata.Desc.RowsCount, "Metadata column %s should have %d rows after backfill, got %d", metadata.Desc.Tag, expectedRows, metadata.Desc.RowsCount)
	}

	columns, err := result.Collect(table.ListColumns(context.Background()))
	require.NoError(t, err)

	r := dataset.NewRowReader(dataset.RowReaderOptions{
		Dataset:          table,
		ProjectedColumns: columns,
	})
	t.Cleanup(func() { _ = r.Close() })
	require.NoError(t, r.Open(context.Background()))

	rows := make([]dataset.Row, expectedRows)
	n, err := r.Read(context.Background(), rows)
	require.NoError(t, err)
	require.Equal(t, expectedRows, n)

	expected := []dataset.Row{
		{
			Index: 0,
			Values: []dataset.Value{
				dataset.Int64Value(4),
				dataset.Int64Value(4e9),
				dataset.BinaryValue([]byte("dev")),
				{},
				{},
				dataset.BinaryValue([]byte("msg4")),
			},
		},
		{
			Index: 1,
			Values: []dataset.Value{
				dataset.Int64Value(3),
				dataset.Int64Value(3e9),
				dataset.BinaryValue([]byte("prod")),
				{},
				{},
				dataset.BinaryValue([]byte("msg3")),
			},
		},
		{
			Index: 2,
			Values: []dataset.Value{
				dataset.Int64Value(2),
				dataset.Int64Value(2e9),
				dataset.BinaryValue([]byte("prod")),
				dataset.BinaryValue([]byte("api")),
				dataset.BinaryValue([]byte("v1")),
				dataset.BinaryValue([]byte("msg2")),
			},
		},
		{
			Index: 3,
			Values: []dataset.Value{
				dataset.Int64Value(1),
				dataset.Int64Value(1e9),
				dataset.BinaryValue([]byte("prod")),
				dataset.BinaryValue([]byte("api")),
				{},
				dataset.BinaryValue([]byte("msg1")),
			},
		},
	}

	require.Equal(t, expected, rows, "Rows should match expected data with proper backfill")
}

func TestSplitMetadata(t *testing.T) {
	t.Run("groups values by key in first-seen key order and row order", func(t *testing.T) {
		records := []Record{
			{Metadata: labels.FromStrings("b", "1")},
			{Metadata: labels.FromStrings("a", "1", "b", "2")},
			{Metadata: labels.EmptyLabels()},
			{Metadata: labels.FromStrings("a", "", "c", "1")},
		}
		keys, cells := splitMetadata(records)
		require.Equal(t, []string{"b", "a", "c"}, keys)
		require.Equal(t, [][]metadataCell{
			{{row: 0, value: "1"}, {row: 1, value: "2"}},
			{{row: 1, value: "1"}, {row: 3, value: ""}},
			{{row: 3, value: "1"}},
		}, cells)
	})

	t.Run("keeps only the last value when a record repeats a key", func(t *testing.T) {
		sb := labels.NewScratchBuilder(3)
		sb.Add("k", "a")
		sb.Add("k", "b")
		sb.Add("z", "1")
		keys, cells := splitMetadata([]Record{{Metadata: sb.Labels()}, {Metadata: labels.FromStrings("k", "c")}})
		require.Equal(t, []string{"k", "z"}, keys)
		require.Equal(t, [][]metadataCell{
			{{row: 0, value: "b"}, {row: 1, value: "c"}},
			{{row: 0, value: "1"}},
		}, cells)
	})

	t.Run("returns no keys when records have no metadata", func(t *testing.T) {
		keys, cells := splitMetadata([]Record{{}, {}})
		require.Empty(t, keys)
		require.Empty(t, cells)
	})
}
