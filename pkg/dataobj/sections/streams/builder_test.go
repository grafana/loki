package streams_test

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/result"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

func Test(t *testing.T) {
	type ent struct {
		Labels labels.Labels
		Time   time.Time
		Size   int64
	}

	tt := []ent{
		{labels.FromStrings("cluster", "test", "app", "foo"), time.Unix(10, 0).UTC(), 10},
		{labels.FromStrings("cluster", "test", "app", "bar", "special", "yes"), time.Unix(100, 0).UTC(), 20},
		{labels.FromStrings("cluster", "test", "app", "foo"), time.Unix(15, 0).UTC(), 15},
		{labels.FromStrings("cluster", "test", "app", "foo"), time.Unix(9, 0).UTC(), 5},
		// Zero uncompressed size must survive decode into a reused Stream;
		// decodeRow skips zero cells, so it has to Reset first.
		{labels.FromStrings("cluster", "test", "app", "empty"), time.Unix(1, 0), 0},
	}

	tracker := streams.NewBuilder(nil, 1024, 0, streams.DefaultShardLayout())
	tracker.SetLayout(streams.NewLayout(streams.DefaultShardLayout(), nil))
	for _, tc := range tt {
		tracker.Record(tc.Labels, tc.Time, tc.Size)
	}

	obj, closer, err := buildObject(tracker)
	require.NoError(t, err)
	defer closer.Close()

	expect := []streams.Stream{
		{
			ID:               1,
			Labels:           labels.FromStrings("cluster", "test", "app", "foo"),
			MinTimestamp:     time.Unix(9, 0).UTC(),
			MaxTimestamp:     time.Unix(15, 0).UTC(),
			Rows:             3,
			UncompressedSize: 30,
			ShardBucket:      int64(streams.DefaultShardLayout().BucketFromLabels(labels.FromStrings("cluster", "test", "app", "foo"))),
		},
		{
			ID:               2,
			Labels:           labels.FromStrings("cluster", "test", "app", "bar", "special", "yes"),
			MinTimestamp:     time.Unix(100, 0).UTC(),
			MaxTimestamp:     time.Unix(100, 0).UTC(),
			Rows:             1,
			StartRow:         3,
			UncompressedSize: 20,
			ShardBucket:      int64(streams.DefaultShardLayout().BucketFromLabels(labels.FromStrings("cluster", "test", "app", "bar", "special", "yes"))),
		},
		{
			ID:               3,
			Labels:           labels.FromStrings("cluster", "test", "app", "empty"),
			MinTimestamp:     time.Unix(1, 0).UTC(),
			MaxTimestamp:     time.Unix(1, 0).UTC(),
			Rows:             1,
			StartRow:         4,
			UncompressedSize: 0,
			ShardBucket:      int64(streams.DefaultShardLayout().BucketFromLabels(labels.FromStrings("cluster", "test", "app", "empty"))),
		},
	}

	var actual []streams.Stream
	for result := range streams.Iter(context.Background(), obj) {
		stream, err := result.Value()
		require.NoError(t, err)
		actual = append(actual, stream)
	}

	require.Equal(t, expect, actual)

	var types []streams.ColumnType
	for _, column := range openSection(t, obj).Columns() {
		types = append(types, column.Type)
	}
	rowsIdx := slices.Index(types, streams.ColumnTypeRows)
	require.Greater(t, rowsIdx, 0)
	require.Equal(t, streams.ColumnTypeStartRow, types[rowsIdx-1], "start_row must precede rows so that readers fetch both in one request")

	// test with reuse labels buffer
	actual = actual[:0]
	for result := range streams.Iter(context.Background(), obj, streams.WithReuseLabelsBuffer()) {
		stream, err := result.Value()
		require.NoError(t, err)
		stream.Labels = copyLabels(stream.Labels) // copy labels since the underlying labels buffer is reused
		actual = append(actual, stream)
	}

	require.Equal(t, expect, actual)
}

func TestBuilder_Flush(t *testing.T) {
	t.Run("writes a section of version 4 whose page descriptors have no checksum", func(t *testing.T) {
		builder := streams.NewBuilder(nil, 1024, 0, streams.DefaultShardLayout())
		builder.SetLayout(streams.NewLayout(streams.DefaultShardLayout(), nil))
		builder.Record(labels.FromStrings("cluster", "test", "app", "foo"), time.Unix(10, 0), 10)

		obj, closer, err := buildObject(builder)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		section := obj.Sections()[0]
		require.Equal(t, uint32(4), section.Type.Version)

		dec, err := columnar.NewDecoder(section.Reader, section.Type.Version)
		require.NoError(t, err)
		md, err := dec.SectionMetadata(t.Context())
		require.NoError(t, err)
		pageSets, err := result.Collect(dec.Pages(t.Context(), md.Columns))
		require.NoError(t, err)
		require.NotEmpty(t, pageSets)
		for _, descs := range pageSets {
			require.NotEmpty(t, descs)
			for _, desc := range descs {
				require.Zero(t, desc.DeprecatedCrc32)
			}
		}
	})

	t.Run("writes the sum of the rows of the streams before each stream and ignores the copied start rows", func(t *testing.T) {
		builder := streams.NewBuilder(nil, 1024, 0, streams.DefaultShardLayout())
		builder.SetLayout(streams.NewLayout(streams.DefaultShardLayout(), nil))
		for _, stream := range []streams.Stream{
			{ID: 1, Labels: labels.FromStrings("app", "foo"), MinTimestamp: time.Unix(10, 0), MaxTimestamp: time.Unix(20, 0), Rows: 2, StartRow: 50},
			{ID: 2, Labels: labels.FromStrings("app", "bar"), MinTimestamp: time.Unix(10, 0), MaxTimestamp: time.Unix(20, 0), Rows: 5, StartRow: 70},
		} {
			require.NoError(t, builder.AppendValue(stream))
		}

		obj, closer, err := buildObject(builder)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		startRows, rows := readStartRowsAndRows(t, obj)
		require.Equal(t, []int64{0, 2}, startRows)
		require.Equal(t, []int64{2, 5}, rows)
	})

	t.Run("writes no start row column when the builder has no layout", func(t *testing.T) {
		builder := streams.NewBuilder(nil, 1024, 0, streams.DefaultShardLayout())
		builder.Record(labels.FromStrings("app", "foo"), time.Unix(10, 0), 1)
		builder.Record(labels.FromStrings("app", "bar"), time.Unix(10, 0), 1)

		obj, closer, err := buildObject(builder)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		require.False(t, openSection(t, obj).HasColumn(streams.ColumnTypeStartRow))
	})
}

func TestBuilder_AppendValue(t *testing.T) {
	t.Run("returns an error when the ID is lower than the ID of the previous stream", func(t *testing.T) {
		builder := streams.NewBuilder(nil, 1024, 0, streams.DefaultShardLayout())
		require.NoError(t, builder.AppendValue(streams.Stream{ID: 1, Labels: labels.FromStrings("app", "foo"), Rows: 1}))
		require.NoError(t, builder.AppendValue(streams.Stream{ID: 3, Labels: labels.FromStrings("app", "bar"), Rows: 2}))

		err := builder.AppendValue(streams.Stream{ID: 2, Labels: labels.FromStrings("app", "baz"), Rows: 4})
		require.EqualError(t, err, "stream ID 2 is not greater than the ID 3 of the previous stream")

		obj, closer, err := buildObject(builder)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		_, rows := readStartRowsAndRows(t, obj)
		require.Equal(t, []int64{1, 2}, rows)
	})

	t.Run("returns an error when the ID equals the ID of the previous stream", func(t *testing.T) {
		builder := streams.NewBuilder(nil, 1024, 0, streams.DefaultShardLayout())
		require.NoError(t, builder.AppendValue(streams.Stream{ID: 1, Labels: labels.FromStrings("app", "foo")}))

		err := builder.AppendValue(streams.Stream{ID: 1, Labels: labels.FromStrings("app", "bar")})
		require.EqualError(t, err, "stream ID 1 is not greater than the ID 1 of the previous stream")
	})
}

func TestBuilder_EstimatedHeapSize(t *testing.T) {
	newBuilder := func() *streams.Builder {
		return streams.NewBuilder(nil, 1024, 0, streams.DefaultShardLayout())
	}

	t.Run("returns zero for a builder without streams", func(t *testing.T) {
		require.Zero(t, newBuilder().EstimatedHeapSize())
	})

	t.Run("adds the byte size of the labels for each new stream", func(t *testing.T) {
		short := labels.FromStrings("app", "a")
		long := labels.FromStrings("app", "a", "pod", strings.Repeat("p", 100))
		onlyShort, onlyLong := newBuilder(), newBuilder()
		onlyShort.Record(short, time.Unix(1, 0), 1)
		onlyLong.Record(long, time.Unix(1, 0), 1)

		require.Equal(t, int(long.ByteSize()-short.ByteSize()), onlyLong.EstimatedHeapSize()-onlyShort.EstimatedHeapSize())
	})

	t.Run("counts a stream once when it is recorded again", func(t *testing.T) {
		b := newBuilder()
		ls := labels.FromStrings("app", "a")
		b.Record(ls, time.Unix(1, 0), 1)
		want := b.EstimatedHeapSize()

		b.Record(ls, time.Unix(2, 0), 1)

		require.Equal(t, want, b.EstimatedHeapSize())
	})

	t.Run("returns zero after Reset", func(t *testing.T) {
		b := newBuilder()
		b.Record(labels.FromStrings("app", "a"), time.Unix(1, 0), 1)

		b.Reset()

		require.Zero(t, b.EstimatedHeapSize())
	})

	t.Run("stays within 20 percent of the heap that 20000 streams hold", func(t *testing.T) {
		runtime.GC()
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		b := newBuilder()
		for i := range 20000 {
			ls := labels.FromStrings("app", "service-name", "cluster", "cluster-a", "namespace", "ns-prod", "pod", fmt.Sprintf("pod-%08d", i))
			b.Record(ls, time.Unix(int64(i), 0), 10)
		}

		runtime.GC()
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(b)

		held := float64(after.HeapAlloc) - float64(before.HeapAlloc)
		require.InEpsilon(t, held, float64(b.EstimatedHeapSize()), 0.2)
	})
}

func copyLabels(in labels.Labels) labels.Labels {
	builder := labels.NewScratchBuilder(in.Len())

	in.Range(func(l labels.Label) {
		builder.Add(strings.Clone(l.Name), strings.Clone(l.Value))
	})

	builder.Sort()
	return builder.Labels()
}

func openSection(t *testing.T, obj *dataobj.Object) *streams.Section {
	t.Helper()
	section, err := streams.Open(t.Context(), obj.Sections()[0])
	require.NoError(t, err)
	return section
}

// readStartRowsAndRows returns the start row column and the rows column of the
// streams, in section order.
func readStartRowsAndRows(t *testing.T, obj *dataobj.Object) (startRows, rows []int64) {
	t.Helper()
	for res := range streams.Iter(t.Context(), obj) {
		stream, err := res.Value()
		require.NoError(t, err)
		startRows = append(startRows, stream.StartRow)
		rows = append(rows, int64(stream.Rows))
	}
	return startRows, rows
}

func buildObject(st *streams.Builder) (*dataobj.Object, io.Closer, error) {
	builder := dataobj.NewBuilder(nil)
	if err := builder.Append(st); err != nil {
		return nil, nil, err
	}
	return builder.Flush()
}
