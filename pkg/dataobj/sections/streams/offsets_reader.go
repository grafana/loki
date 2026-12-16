package streams

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/util"
)

// OffsetsReadBatchSize is how many stream rows an [OffsetsReader] reads in one call.
const OffsetsReadBatchSize = 4096

// OffsetsReader reads where the rows of each stream start in the row sequence of a tenant. It
// reads the stream-ID and rows columns of a [Section], and no other column.
type OffsetsReader struct {
	sec *Section
}

// NewOffsetsReader creates an OffsetsReader that reads from sec.
func NewOffsetsReader(sec *Section) *OffsetsReader {
	return &OffsetsReader{sec: sec}
}

// ReadOffsets returns where the rows of each stream start in the row sequence of a tenant. The
// sequence is sorted by stream ID, and the logs sections of the tenant split it between them.
//
// Element i is the first row of stream i+1, and the last element is the total number of rows. So
// stream id holds the rows from offsets[id-1] up to, not including, offsets[id].
//
// It returns an error when:
//   - the section has no stream-ID column or no rows column
//   - a stream ID or a row count is null or not an int64
//   - a row count is negative
//   - the stream IDs are not 1, 2, 3 and so on, in this order
//   - the section cannot be opened or read
func (r *OffsetsReader) ReadOffsets(ctx context.Context) (offsets []int64, err error) {
	dset, err := r.sec.makeDataset()
	if err != nil {
		return nil, fmt.Errorf("creating section dataset: %w", err)
	}

	var (
		idColumn, rowsColumn dataset.Column
		datasetColumns       = dset.Columns()
	)
	for i, col := range r.sec.Columns() {
		switch col.Type {
		case ColumnTypeStreamID:
			idColumn = datasetColumns[i]
		case ColumnTypeRows:
			rowsColumn = datasetColumns[i]
		}
	}
	if idColumn == nil || rowsColumn == nil {
		return nil, errors.New("streams section has no stream-ID or no rows column")
	}

	reader := dataset.NewRowReader(dataset.RowReaderOptions{
		Dataset:           dset,
		ProjectedColumns:  []dataset.Column{idColumn, rowsColumn},
		PrefetchAllOnOpen: true,
	})
	defer util.CloseAndHandleError(reader, &err)
	if err := reader.Open(ctx); err != nil {
		return nil, fmt.Errorf("opening row reader: %w", err)
	}

	offsets = make([]int64, 1, r.sec.NumRows()+1)
	buf := make([]dataset.Row, OffsetsReadBatchSize)
	for {
		n, err := reader.Read(ctx, buf)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("reading rows: %w", err)
		}

		for _, row := range buf[:n] {
			id, err := int64Value(row.Values[0])
			if err != nil {
				return nil, fmt.Errorf("decoding stream ID: %w", err)
			}
			rows, err := int64Value(row.Values[1])
			if err != nil {
				return nil, fmt.Errorf("decoding rows of stream %d: %w", id, err)
			}
			if next := int64(len(offsets)); id != next {
				return nil, fmt.Errorf("stream ID %d where %d is next", id, next)
			}
			if rows < 0 {
				return nil, fmt.Errorf("stream %d has %d rows", id, rows)
			}
			offsets = append(offsets, offsets[len(offsets)-1]+rows)
		}

		if n == 0 && errors.Is(err, io.EOF) {
			return offsets, nil
		}
	}
}

func int64Value(v dataset.Value) (int64, error) {
	if v.IsNil() || v.Type() != datasetmd.PHYSICAL_TYPE_INT64 {
		return 0, fmt.Errorf("value is not an int64, type %s", v.Type())
	}
	return v.Int64(), nil
}
