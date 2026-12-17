package logs_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/scratch"
)

func TestRecordCopyIsDeepCopy(t *testing.T) {
	original := logs.Record{
		StreamID:    42,
		Timestamp:   time.Unix(10, 20),
		Metadata:    labels.FromStrings("cluster", "prod"),
		Line:        []byte("original line"),
		SchemaKey:   "schema-key",
		ShardBucket: 3,
		StreamHash:  99,
	}

	copied := original.Copy()
	require.Equal(t, original, copied)

	// Change the copy and expect the original to be unchanged.
	copied.Metadata.CopyFrom(labels.FromStrings("cluster", "staging"))
	copied.Line[0] = 'X'
	require.Equal(t, "prod", original.Metadata.Get("cluster"))
	require.Equal(t, []byte("original line"), original.Line)

	// Change the original and expect the copy to be unchanged.
	original.Metadata.CopyFrom(labels.FromStrings("cluster", "dev"))
	original.Line[1] = 'Y'
	require.Equal(t, "staging", copied.Metadata.Get("cluster"))
	require.Equal(t, []byte("Xriginal line"), copied.Line)
}

func TestRecord_UncompressedSize(t *testing.T) {
	t.Run("returns the line length when there is no metadata", func(t *testing.T) {
		rec := logs.Record{Line: []byte("hello")}
		require.Equal(t, int64(5), rec.UncompressedSize())
	})

	t.Run("adds metadata value bytes but not metadata name bytes", func(t *testing.T) {
		rec := logs.Record{Line: []byte("hello"), Metadata: labels.FromStrings("trace_id", "abc", "user", "z")}
		require.Equal(t, int64(5+3+1), rec.UncompressedSize())
	})

	t.Run("returns zero for an empty record", func(t *testing.T) {
		var rec logs.Record
		require.Equal(t, int64(0), rec.UncompressedSize())
	})
}

func TestBuilder_Type(t *testing.T) {
	for _, sortOrder := range []struct {
		name  string
		order logs.SortOrder
	}{
		{"SortStreamASC", logs.SortStreamASC},
		{"SortTimestampDESC", logs.SortTimestampDESC},
		{"SortSchemaASC", logs.SortSchemaASC},
	} {
		t.Run(fmt.Sprintf("writes a section of version 4 when the sort order is %s", sortOrder.name), func(t *testing.T) {
			builder := logs.NewBuilder(nil, logs.BuilderOptions{
				PageSizeHint: 1024,
				SortOrder:    sortOrder.order,
			})
			builder.Append(logs.Record{StreamID: 1, Timestamp: time.Unix(10, 0), Metadata: labels.EmptyLabels(), Line: []byte("hello")})

			obj, closer, err := buildObject(builder)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, closer.Close()) })

			require.Equal(t, uint32(4), obj.Sections()[0].Type.Version)
		})
	}
}

func TestBuilder_Flush(t *testing.T) {
	t.Run("writes rows sorted by stream ID ascending and timestamp descending", func(t *testing.T) {
		records := []logs.Record{
			{
				StreamID:  2,
				Timestamp: time.Unix(10, 0),
				Metadata:  labels.New(labels.Label{Name: "cluster", Value: "test"}, labels.Label{Name: "app", Value: "foo"}),
				Line:      []byte("foo bar"),
			},
			{
				StreamID:  1,
				Timestamp: time.Unix(10, 0),
				Metadata:  labels.EmptyLabels(),
				Line:      []byte("hello world"),
			},
			{
				StreamID:  2,
				Timestamp: time.Unix(100, 0),
				Metadata:  labels.New(labels.Label{Name: "cluster", Value: "test"}, labels.Label{Name: "app", Value: "bar"}),
				Line:      []byte("goodbye world"),
			},
		}

		opts := logs.BuilderOptions{
			PageSizeHint: 1024,
			SortOrder:    logs.SortStreamASC,
		}

		tracker := logs.NewBuilder(nil, opts)
		for _, record := range records {
			tracker.Append(record)
		}

		obj, closer, err := buildObject(tracker)
		require.NoError(t, err)
		defer closer.Close()

		expect := []logs.Record{
			{
				StreamID:  1,
				Timestamp: time.Unix(10, 0).UTC(),
				Metadata:  labels.EmptyLabels(),
				Line:      []byte("hello world"),
			},
			{
				StreamID:  2,
				Timestamp: time.Unix(100, 0).UTC(),
				Metadata:  labels.New(labels.Label{Name: "app", Value: "bar"}, labels.Label{Name: "cluster", Value: "test"}),
				Line:      []byte("goodbye world"),
			},
			{
				StreamID:  2,
				Timestamp: time.Unix(10, 0).UTC(),
				Metadata:  labels.New(labels.Label{Name: "app", Value: "foo"}, labels.Label{Name: "cluster", Value: "test"}),
				Line:      []byte("foo bar"),
			},
		}

		i := 0
		for result := range logs.Iter(context.Background(), obj) {
			record, err := result.Value()
			require.NoError(t, err)
			require.Equal(t, expect[i], record)
			i++
		}
		require.Equal(t, len(expect), i)
	})

	t.Run("keeps the sort order when the section holds many records", func(t *testing.T) {
		var records []logs.Record
		for i := range 500 {
			records = append(records, logs.Record{
				StreamID:  int64(i%5 + 1),
				Timestamp: time.Unix(int64(500-i), 0),
				Metadata:  labels.EmptyLabels(),
				Line:      []byte(fmt.Sprintf("line-%04d", i)),
			})
		}

		opts := logs.BuilderOptions{
			PageSizeHint: 4096,
			SortOrder:    logs.SortStreamASC,
		}

		builder := logs.NewBuilder(nil, opts)
		for _, r := range records {
			builder.Append(r)
		}

		obj, closer, err := buildObject(builder)
		require.NoError(t, err)
		defer closer.Close()

		var got []logs.Record
		for result := range logs.Iter(context.Background(), obj) {
			record, err := result.Value()
			require.NoError(t, err)
			got = append(got, record)
		}

		require.Len(t, got, 500)

		// Verify sort order: streamID ASC, then timestamp DESC within each stream.
		for i := 1; i < len(got); i++ {
			prev, cur := got[i-1], got[i]
			if prev.StreamID == cur.StreamID {
				require.GreaterOrEqual(t, prev.Timestamp, cur.Timestamp,
					"timestamps not DESC within stream %d at index %d", cur.StreamID, i)
			} else {
				require.Less(t, prev.StreamID, cur.StreamID,
					"stream IDs not ASC at index %d", i)
			}
		}
	})
}

func TestLogsBuilder_10000Columns(t *testing.T) {
	records := getRecords()

	opts := logs.BuilderOptions{
		PageSizeHint: 2 * 1024 * 1024,
		SortOrder:    logs.SortStreamASC,
	}

	dataobj := dataobj.NewBuilder(scratch.NewMemory())

	builder := logs.NewBuilder(nil, opts)
	for _, record := range records {
		builder.Append(record)
	}

	err := dataobj.Append(builder)
	require.NoError(t, err)

	_, closer, err := dataobj.Flush()
	require.NoError(t, err)
	require.NoError(t, closer.Close())
}

func BenchmarkLogsBuilder_10000Columns(b *testing.B) {
	records := getRecords()

	opts := logs.BuilderOptions{
		PageSizeHint: 2 * 1024 * 1024,
		SortOrder:    logs.SortStreamASC,
	}

	b.ReportAllocs()
	for b.Loop() {
		dataobj := dataobj.NewBuilder(scratch.NewMemory())

		builder := logs.NewBuilder(nil, opts)
		for _, record := range records {
			builder.Append(record)
		}

		err := dataobj.Append(builder)
		require.NoError(b, err)

		_, closer, err := dataobj.Flush()
		require.NoError(b, err)
		require.NoError(b, closer.Close())
	}
}

type failingSectionWriter struct{}

func (failingSectionWriter) WriteSection(*dataobj.WriteSectionOptions, []byte, []byte) (int64, error) {
	return 0, errors.New("write failed")
}

func newHeapTestBuilder() *logs.Builder {
	return logs.NewBuilder(nil, logs.BuilderOptions{
		PageSizeHint:    2 << 20,
		PageMaxRowCount: 10000,
		SortOrder:       logs.SortSchemaASC,
	})
}

func appendHeapTestRecords(b *logs.Builder, n, lineSize int, metadata func(i int) labels.Labels) {
	base := time.Unix(0, 0)
	for i := 0; i < n; i++ {
		rec := logs.Record{
			StreamID:  int64(i % 8),
			Timestamp: base.Add(time.Duration(i)),
			Line:      make([]byte, lineSize),
		}
		if metadata != nil {
			rec.Metadata = metadata(i)
		}
		b.Append(rec)
	}
}

func TestBuilder_EstimatedHeapSize(t *testing.T) {
	structSize := int(unsafe.Sizeof(logs.Record{}))

	heapOf := func(build func() *logs.Builder) (b *logs.Builder, held int64) {
		runtime.GC()
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		b = build()

		runtime.GC()
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(b)
		return b, int64(after.HeapAlloc) - int64(before.HeapAlloc)
	}

	exactCases := []struct {
		name     string
		line     string
		metadata labels.Labels
		want     int
	}{
		{name: "counts only the struct for an empty record", want: structSize},
		{name: "adds the line length", line: "0123456789", want: structSize + 10},
		{
			name:     "adds the byte size of the labels",
			metadata: labels.FromStrings("a", "1", "trace_id", "0123456789abcdef"),
			want:     structSize + int(labels.FromStrings("a", "1", "trace_id", "0123456789abcdef").ByteSize()),
		},
	}
	for _, tc := range exactCases {
		t.Run(tc.name, func(t *testing.T) {
			b := newHeapTestBuilder()

			b.Append(logs.Record{Line: []byte(tc.line), Metadata: tc.metadata})

			require.Equal(t, tc.want, b.RecordsHeapSize())
		})
	}

	oneLabel := func(i int) labels.Labels { return labels.FromStrings("trace_id", fmt.Sprintf("%016x", i)) }
	fiveLabels := func(i int) labels.Labels {
		return labels.FromStrings("a", "value-a", "b", "value-b", "c", "value-c", "d", "value-d", "trace_id", fmt.Sprintf("%016x", i))
	}
	heapCases := []struct {
		name     string
		records  int
		lineSize int
		metadata func(i int) labels.Labels
	}{
		{name: "stays within 20 percent under the heap for 1000 byte lines", records: 16000, lineSize: 1000},
		{name: "stays within 20 percent under the heap for 100 byte lines", records: 100000, lineSize: 100},
		{name: "stays within 20 percent under the heap for 10 byte lines", records: 200000, lineSize: 10},
		{name: "stays within 20 percent under the heap for 10 byte lines with one metadata label", records: 200000, lineSize: 10, metadata: oneLabel},
		{name: "stays within 20 percent under the heap for 10 byte lines with five metadata labels", records: 200000, lineSize: 10, metadata: fiveLabels},
	}
	for _, tc := range heapCases {
		t.Run(tc.name, func(t *testing.T) {
			b, held := heapOf(func() *logs.Builder {
				b := newHeapTestBuilder()
				appendHeapTestRecords(b, tc.records, tc.lineSize, tc.metadata)
				return b
			})

			estimated := int64(b.EstimatedHeapSize())
			require.LessOrEqual(t, estimated, held)
			require.GreaterOrEqual(t, estimated, held*4/5)
		})
	}

	t.Run("adds the unused capacity of the records slice to the heap of the records", func(t *testing.T) {
		b := newHeapTestBuilder()

		appendHeapTestRecords(b, 3, 10, nil)

		unused := b.EstimatedHeapSize() - b.RecordsHeapSize()
		require.Positive(t, unused)
		require.Zero(t, unused%structSize)
		require.Equal(t, 3*structSize+3*10, b.RecordsHeapSize())
	})

	t.Run("keeps the capacity of the records slice after Reset", func(t *testing.T) {
		b := newHeapTestBuilder()
		appendHeapTestRecords(b, 100, 10, nil)

		b.Reset()

		require.GreaterOrEqual(t, b.EstimatedHeapSize(), 100*structSize)
	})

	t.Run("keeps the capacity of the records slice after Flush", func(t *testing.T) {
		b := newHeapTestBuilder()
		appendHeapTestRecords(b, 100, 10, nil)

		_, closer, err := buildObject(b)
		require.NoError(t, err)
		require.NoError(t, closer.Close())

		require.GreaterOrEqual(t, b.EstimatedHeapSize(), 100*structSize)
	})

	t.Run("stops counting the records after a Flush that fails to write", func(t *testing.T) {
		b := newHeapTestBuilder()
		appendHeapTestRecords(b, 100, 1000, nil)
		before := b.EstimatedHeapSize()

		_, err := b.Flush(failingSectionWriter{})
		require.Error(t, err)

		require.Equal(t, before-100*1000, b.EstimatedHeapSize())
	})

	t.Run("stops counting the records after Reset", func(t *testing.T) {
		b := newHeapTestBuilder()
		appendHeapTestRecords(b, 100, 1000, nil)
		before := b.EstimatedHeapSize()

		b.Reset()

		require.Equal(t, before-100*1000, b.EstimatedHeapSize())
	})
}

func buildObject(lt *logs.Builder) (*dataobj.Object, io.Closer, error) {
	builder := dataobj.NewBuilder(nil)
	if err := builder.Append(lt); err != nil {
		return nil, nil, err
	}
	return builder.Flush()
}

func getRecords() []logs.Record {
	// Make a dataset of 100 records, each with 100 unique metadata labels, each with a single 256 byte value.
	var records []logs.Record
	for i := range 100 {
		megaRecord := logs.Record{
			StreamID:  2,
			Timestamp: time.Unix(10, 0),
			Line:      []byte("foo bar"),
		}
		lbb := labels.NewScratchBuilder(100)
		for j := range 100 {
			lbb.Add(fmt.Sprintf("key%d-%d", i, j), fmt.Sprintf("value%d-%d-%s", i, j, strings.Repeat("A", 256)))
		}
		megaRecord.Metadata = lbb.Labels()
		records = append(records, megaRecord)
	}
	return records
}
