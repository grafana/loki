package indexpointers

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/columnar/columnartest"
	"github.com/grafana/loki/v3/pkg/columnar/types"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/memory"
)

func TestNewRecordBatch(t *testing.T) {
	var (
		paths    = columnartest.Array(t, types.KindUTF8, nil, "path1", nil, "path3")
		numbers  = columnartest.Array(t, types.KindInt64, nil, 10, nil, 30)
		bounds   = columnartest.Array(t, types.KindUTF8, nil, "min", "max", nil)
		uint64s  = columnartest.Array(t, types.KindUint64, nil, 1, 2, 3)
		shorter  = columnartest.Array(t, types.KindInt64, nil, 10, 20)
		newBatch = func(rows int64, arrays ...columnar.Array) *columnar.RecordBatch {
			return columnar.NewRecordBatch(nil, rows, arrays)
		}
	)

	t.Run("sets the field of every column type to the array of that column", func(t *testing.T) {
		columns := []*Column{
			{Type: ColumnTypePath},
			{Type: ColumnTypeMinTimestamp},
			{Type: ColumnTypeMaxTimestamp},
			{Type: ColumnTypeRunID},
			{Type: ColumnTypeShardBuckets},
			{Type: ColumnTypeRunLength},
			{Type: ColumnTypeMinPostingKey},
			{Type: ColumnTypeMaxPostingKey},
		}
		arrays := []columnar.Array{
			columnartest.Array(t, types.KindUTF8, nil, "path1", "path2", "path3"),
			columnartest.Array(t, types.KindInt64, nil, 11, 12, 13),
			columnartest.Array(t, types.KindInt64, nil, 21, 22, 23),
			columnartest.Array(t, types.KindInt64, nil, 31, 32, 33),
			columnartest.Array(t, types.KindInt64, nil, 41, 42, 43),
			columnartest.Array(t, types.KindInt64, nil, 51, 52, 53),
			columnartest.Array(t, types.KindUTF8, nil, "min1", "min2", "min3"),
			columnartest.Array(t, types.KindUTF8, nil, "max1", "max2", "max3"),
		}

		batch, err := newRecordBatch(columns, newBatch(3, arrays...))
		require.NoError(t, err)
		require.Equal(t, 3, batch.Rows)
		require.Same(t, arrays[0], batch.Path)
		require.Same(t, arrays[1], batch.MinTimestamp)
		require.Same(t, arrays[2], batch.MaxTimestamp)
		require.Same(t, arrays[3], batch.RunID)
		require.Same(t, arrays[4], batch.ShardBuckets)
		require.Same(t, arrays[5], batch.RunLength)
		require.Same(t, arrays[6], batch.MinPostingKey)
		require.Same(t, arrays[7], batch.MaxPostingKey)
	})

	t.Run("keeps the null elements of an array", func(t *testing.T) {
		batch, err := newRecordBatch([]*Column{{Type: ColumnTypePath}}, newBatch(3, paths))
		require.NoError(t, err)
		require.False(t, batch.Path.IsNull(0))
		require.True(t, batch.Path.IsNull(1))
		require.False(t, batch.Path.IsNull(2))
	})

	t.Run("leaves the field of a column that is not projected nil", func(t *testing.T) {
		batch, err := newRecordBatch([]*Column{{Type: ColumnTypeMinTimestamp}}, newBatch(3, numbers))
		require.NoError(t, err)
		require.NotNil(t, batch.MinTimestamp)
		require.Nil(t, batch.Path)
		require.Nil(t, batch.MaxTimestamp)
		require.Nil(t, batch.RunID)
		require.Nil(t, batch.ShardBuckets)
		require.Nil(t, batch.RunLength)
		require.Nil(t, batch.MinPostingKey)
		require.Nil(t, batch.MaxPostingKey)
	})

	for _, tt := range []struct {
		name    string
		columns []*Column
		batch   *columnar.RecordBatch
		wantErr string
	}{
		{
			name:    "returns an error when the batch has no row",
			columns: []*Column{{Type: ColumnTypePath}},
			batch:   newBatch(0, columnartest.Array(t, types.KindUTF8, nil)),
			wantErr: "record batch has no row",
		},
		{
			name:    "returns an error when the batch has more arrays than columns",
			columns: []*Column{{Type: ColumnTypePath}},
			batch:   newBatch(3, paths, numbers),
			wantErr: "record batch has 2 columns, want 1",
		},
		{
			name:    "returns an error when an array has a different length than the batch",
			columns: []*Column{{Type: ColumnTypePath}, {Type: ColumnTypeMinTimestamp}},
			batch:   newBatch(3, paths, shorter),
			wantErr: "array of min_timestamp has 2 elements, want 3",
		},
		{
			name:    "returns an error when the array of a string column is not a string array",
			columns: []*Column{{Type: ColumnTypePath}},
			batch:   newBatch(3, numbers),
			wantErr: "invalid array type *columnar.Number[int64] for path",
		},
		{
			name:    "returns an error when the array of a number column is not an int64 array",
			columns: []*Column{{Type: ColumnTypeRunID}},
			batch:   newBatch(3, uint64s),
			wantErr: "invalid array type *columnar.Number[uint64] for run_id",
		},
		{
			name:    "returns an error when two columns of strings have the same type",
			columns: []*Column{{Type: ColumnTypeMinPostingKey}, {Type: ColumnTypeMinPostingKey}},
			batch:   newBatch(3, bounds, bounds),
			wantErr: "more than one min_posting_key column",
		},
		{
			name:    "returns an error when two columns of numbers have the same type",
			columns: []*Column{{Type: ColumnTypeMinTimestamp}, {Type: ColumnTypeMinTimestamp}},
			batch:   newBatch(3, numbers, numbers),
			wantErr: "more than one min_timestamp column",
		},
		{
			name:    "returns an error when a column type is not supported",
			columns: []*Column{{Type: ColumnTypeInvalid}},
			batch:   newBatch(3, numbers),
			wantErr: "unsupported column type invalid",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			batch, err := newRecordBatch(tt.columns, tt.batch)
			require.Nil(t, batch)
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestRecordBatch_DecodePointers(t *testing.T) {
	buckets := NewShardBuckets(streams.MustShardLayoutFromBuckets(64))
	keys, err := postings.NewKeyRange(
		postings.Key{Kind: postings.KindLabel, ColumnName: "app", LabelValue: "a"},
		postings.Key{Kind: postings.KindLabel, ColumnName: "app", LabelValue: "b"},
	)
	require.NoError(t, err)
	minKey, maxKey := keys.Encode()

	// validBatch returns a batch of two rows with every column that DecodePointers
	// reads.
	validBatch := func() *RecordBatch {
		return &RecordBatch{
			Rows:          2,
			Path:          pointerStrings(nil, []byte("first"), []byte("second")),
			MinTimestamp:  pointerNumbers(nil, 1, 3),
			MaxTimestamp:  pointerNumbers(nil, 2, 4),
			RunID:         pointerNumbers(nil, 5, 6),
			RunLength:     pointerNumbers(nil, 2, 3),
			ShardBuckets:  pointerNumbers(nil, 64, 64),
			MinPostingKey: pointerStrings(nil, minKey, minKey),
			MaxPostingKey: pointerStrings(nil, maxKey, maxKey),
		}
	}
	wantValid := []IndexPointer{
		{Path: "first", StartTs: time.Unix(0, 1), EndTs: time.Unix(0, 2), RunID: 5, RunLength: 2, ShardBuckets: buckets, PostingKeys: keys},
		{Path: "second", StartTs: time.Unix(0, 3), EndTs: time.Unix(0, 4), RunID: 6, RunLength: 3, ShardBuckets: buckets, PostingKeys: keys},
	}

	t.Run("decodes every field of every row", func(t *testing.T) {
		buf := make([]IndexPointer, 2)

		require.NoError(t, validBatch().DecodePointers(buf))
		require.Equal(t, wantValid, buf)
	})

	t.Run("leaves the fields of a null element at their zero value when its slot holds other data", func(t *testing.T) {
		batch := &RecordBatch{
			Rows:          2,
			Path:          pointerStrings([]bool{false, true}, []byte("junk"), []byte("ok")),
			MinTimestamp:  pointerNumbers([]bool{false, true}, 111, 5),
			MaxTimestamp:  pointerNumbers([]bool{false, true}, 222, 6),
			RunID:         pointerNumbers([]bool{false, true}, 9, 3),
			RunLength:     pointerNumbers([]bool{false, true}, 8, 4),
			ShardBuckets:  pointerNumbers([]bool{false, true}, 7, 64),
			MinPostingKey: pointerStrings([]bool{false, true}, []byte("junk"), minKey),
			MaxPostingKey: pointerStrings([]bool{false, true}, []byte("junk"), maxKey),
		}
		buf := []IndexPointer{{Path: "stale", RunID: 99}, {Path: "stale", RunID: 99}}

		require.NoError(t, batch.DecodePointers(buf))
		require.Equal(t, IndexPointer{}, buf[0])
		require.Equal(t, IndexPointer{
			Path:         "ok",
			StartTs:      time.Unix(0, 5),
			EndTs:        time.Unix(0, 6),
			RunID:        3,
			RunLength:    4,
			ShardBuckets: buckets,
			PostingKeys:  keys,
		}, buf[1])
	})

	t.Run("leaves the fields of a column that the batch does not hold at their zero value", func(t *testing.T) {
		batch := &RecordBatch{Rows: 1, Path: pointerStrings(nil, []byte("only"))}
		buf := []IndexPointer{{Path: "stale", RunID: 99}}

		require.NoError(t, batch.DecodePointers(buf))
		require.Equal(t, []IndexPointer{{Path: "only"}}, buf)
	})

	t.Run("returns pointers that stay valid after the memory of the batch changes", func(t *testing.T) {
		batch := validBatch()
		buf := make([]IndexPointer, 2)
		require.NoError(t, batch.DecodePointers(buf))

		zeroPointerArrays(batch)

		require.Equal(t, wantValid, buf)
	})

	for _, tc := range []struct {
		name  string
		batch *RecordBatch
		want  string
	}{
		{
			name:  "returns an error for a run ID that is not positive",
			batch: &RecordBatch{Rows: 1, RunID: pointerNumbers(nil, 0)},
			want:  "decoding index pointer 0: invalid run_id value 0",
		},
		{
			name:  "returns an error for a run length that is not positive",
			batch: &RecordBatch{Rows: 1, RunLength: pointerNumbers(nil, 0)},
			want:  "decoding index pointer 0: invalid run_length value 0",
		},
		{
			name:  "returns an error for a shard bucket count that is not valid",
			batch: &RecordBatch{Rows: 1, ShardBuckets: pointerNumbers(nil, 0)},
			want:  "decoding index pointer 0: invalid shard_buckets value 0",
		},
		{
			name: "returns an error for a posting key range with only one bound",
			batch: &RecordBatch{
				Rows:          1,
				MinPostingKey: pointerStrings(nil, minKey),
				MaxPostingKey: pointerStrings([]bool{false}, []byte("junk")),
			},
			want: "decoding index pointer 0: posting key range has only one bound: min=true max=false",
		},
		{
			name: "returns an error for a posting key range with empty bounds",
			batch: &RecordBatch{
				Rows:          1,
				MinPostingKey: pointerStrings(nil, []byte{}),
				MaxPostingKey: pointerStrings(nil, []byte{}),
			},
			want: "decoding index pointer 0: decoding min_posting_key and max_posting_key: decoding min bound: invalid posting key encoding: no kind",
		},
		{
			name:  "returns the position of the row that does not decode",
			batch: &RecordBatch{Rows: 2, RunID: pointerNumbers(nil, 1, -1)},
			want:  "decoding index pointer 1: invalid run_id value -1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.EqualError(t, tc.batch.DecodePointers(make([]IndexPointer, tc.batch.Rows)), tc.want)
		})
	}
}

func TestBinaryValue(t *testing.T) {
	var (
		values = columnartest.Array(t, types.KindUTF8, nil, "bound", nil).(*columnar.UTF8)

		// The only value is empty and data is nil, so Get returns a nil slice.
		empty = columnar.NewUTF8(nil, []int32{0, 0}, memory.Bitmap{})
	)

	t.Run("returns nil when the array is nil", func(t *testing.T) {
		require.Nil(t, binaryValue(nil, 0))
	})

	t.Run("returns nil when the value is null", func(t *testing.T) {
		require.Nil(t, binaryValue(values, 1))
	})

	t.Run("returns the bytes of the value", func(t *testing.T) {
		require.Equal(t, []byte("bound"), binaryValue(values, 0))
	})

	t.Run("returns an empty slice that is not nil when the value is empty", func(t *testing.T) {
		got := binaryValue(empty, 0)
		require.NotNil(t, got)
		require.Empty(t, got)
	})
}

// pointerNumbers returns an array of the values. The elements for which valid is
// false are null, but they keep their values in the array. A nil valid means
// that no element is null.
func pointerNumbers(valid []bool, values ...int64) *columnar.Number[int64] {
	return columnar.NewNumber(values, pointerValidity(valid))
}

// pointerStrings returns an array of the values. The elements for which valid is
// false are null, but they keep their bytes in the array. A nil valid means
// that no element is null.
func pointerStrings(valid []bool, values ...[]byte) *columnar.UTF8 {
	var data []byte
	offsets := []int32{0}
	for _, value := range values {
		data = append(data, value...)
		offsets = append(offsets, int32(len(data)))
	}
	return columnar.NewUTF8(data, offsets, pointerValidity(valid))
}

func pointerValidity(valid []bool) memory.Bitmap {
	validity := memory.NewBitmap(nil, len(valid))
	validity.AppendValues(valid...)
	return validity
}

// zeroPointerArrays zeroes the data, the offsets and the values of every array
// of batch. It models the reuse of that memory by the allocator after Reclaim.
func zeroPointerArrays(batch *RecordBatch) {
	for _, values := range []*columnar.UTF8{batch.Path, batch.MinPostingKey, batch.MaxPostingKey} {
		if values != nil {
			clear(values.Data())
			clear(values.Offsets())
		}
	}
	for _, numbers := range []*columnar.Number[int64]{batch.MinTimestamp, batch.MaxTimestamp, batch.RunID, batch.ShardBuckets, batch.RunLength} {
		if numbers != nil {
			clear(numbers.Values())
		}
	}
}
