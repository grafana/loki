package logs

import (
	"cmp"
	"context"
	"errors"
	"io"
	"math"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/result"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

func NewDatasetSequence(r *dataset.RowReader, bufferSize int) DatasetSequence {
	return DatasetSequence{
		r:   r,
		buf: make([]dataset.Row, bufferSize),
	}
}

type DatasetSequence struct {
	curValue result.Result[dataset.Row]

	r *dataset.RowReader

	buf  []dataset.Row
	off  int // Offset into buf
	size int // Number of valid values in buf
}

func (seq *DatasetSequence) Next() bool {
	if seq.off < seq.size {
		seq.curValue = result.Value(seq.buf[seq.off])
		seq.off++
		return true
	}

ReadBatch:
	n, err := seq.r.Read(context.Background(), seq.buf)
	if err != nil && !errors.Is(err, io.EOF) {
		seq.curValue = result.Error[dataset.Row](err)
		return true
	} else if n == 0 && errors.Is(err, io.EOF) {
		return false
	} else if n == 0 {
		// Re-read if we got an empty batch without hitting EOF.
		goto ReadBatch
	}

	seq.curValue = result.Value(seq.buf[0])

	seq.off = 1
	seq.size = n
	return true
}

func (seq *DatasetSequence) At() result.Result[dataset.Row] {
	return seq.curValue
}

func (seq *DatasetSequence) Close() {
	_ = seq.r.Close()
}

// CompareByStreamSchema returns a comparison function for k-way merge of log lines using
// schema key ordering: [shard bucket ASC, schemaKey ASC, stream hash ASC, streamID ASC, timestamp DESC].
// sortKeys map stream IDs to the corresponding schema information (0th element is unused).
// math.MaxInt64 is treated as a sentinel (loser-tree maxValue) and always compares greater.
func CompareByStreamSchema(sortKeys []streams.SortKey) func(result.Result[dataset.Row], result.Result[dataset.Row]) bool {
	return func(a, b result.Result[dataset.Row]) bool {
		aVal, aErr := a.Value()
		bVal, bErr := b.Value()

		// Put errors first so we return errors early.
		if aErr != nil {
			return true
		} else if bErr != nil {
			return false
		}

		aStreamID := aVal.Values[0].Int64()
		bStreamID := bVal.Values[0].Int64()

		// Guard against the loser-tree sentinel (MaxInt64 means sequence exhausted).
		// The sentinel must never "win" the tournament.
		if aStreamID == math.MaxInt64 {
			return false
		}
		if bStreamID == math.MaxInt64 {
			return true
		}

		aSort := sortKeys[aStreamID]
		bSort := sortKeys[bStreamID]
		// No need to compare labels for tie-breaks
		if res := aSort.Compare(bSort); res != 0 {
			return res < 0
		}

		if res := cmp.Compare(aStreamID, bStreamID); res != 0 {
			return res < 0
		}
		aTS := aVal.Values[1].Int64()
		bTS := bVal.Values[1].Int64()
		return bTS < aTS
	}
}

// CompareForSortOrder returns a comparison function for result rows for the given sort order.
func CompareForSortOrder(sort SortOrder) func(result.Result[dataset.Row], result.Result[dataset.Row]) bool {
	switch sort {
	case SortStreamASC:
		return func(a, b result.Result[dataset.Row]) bool {
			return result.Compare(a, b, compareRowsStreamID) < 0
		}
	case SortTimestampDESC:
		return func(a, b result.Result[dataset.Row]) bool {
			return result.Compare(a, b, compareRowsTimestamp) < 0
		}
	case SortSchemaASC:
		panic("CompareForSortOrder does not support SortSchemaASC: use CompareByStreamSchema instead")
	default:
		panic("invalid sort order")
	}
}

// compareRowsStreamID compares two dataset rows based on sort order [streamID ASC, timestamp DESC].
func compareRowsStreamID(a, b dataset.Row) int {
	aStreamID, bStreamID, aTimestamp, bTimestamp := valuesForRows(a, b)
	if res := cmp.Compare(aStreamID, bStreamID); res != 0 {
		return res
	}
	return cmp.Compare(bTimestamp, aTimestamp)
}

// compareRowsStreamID compares two dataset rows based on sort order [timestamp DESC, streamID ASC].
func compareRowsTimestamp(a, b dataset.Row) int {
	aStreamID, bStreamID, aTimestamp, bTimestamp := valuesForRows(a, b)
	if res := cmp.Compare(bTimestamp, aTimestamp); res != 0 {
		return res
	}
	return cmp.Compare(aStreamID, bStreamID)
}

// valuesForRows returns the streamID and timestamp values from rows a and b.
func valuesForRows(a, b dataset.Row) (aStreamID int64, bStreamID int64, aTimestamp int64, bTimestamp int64) {
	aStreamID = a.Values[0].Int64()
	bStreamID = b.Values[0].Int64()
	aTimestamp = a.Values[1].Int64()
	bTimestamp = b.Values[1].Int64()
	return
}
