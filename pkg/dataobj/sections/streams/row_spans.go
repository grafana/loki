package streams

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
)

// RowSpan is where the rows of one stream sit in the row sequence of a tenant. The sequence is
// sorted by stream ID, and the logs sections of the tenant split it between them. The stream holds
// Rows rows from row Start.
type RowSpan struct {
	Start, Rows int64
}

const readRowSpansBatchSize = 4096

// ReadRowSpans returns the span of each stream in want that the section holds, and the total rows
// of all streams. The span of a stream starts after the rows of all streams with a smaller ID.
//
// It returns an error when:
//   - the section has no stream-ID column or no rows column
//   - a row count is negative
//   - the stream IDs are not 1, 2, 3 and so on, in this order
func (s *Section) ReadRowSpans(ctx context.Context, want []int64) (spans map[int64]RowSpan, total int64, err error) {
	dset, err := s.makeDataset()
	if err != nil {
		return nil, 0, fmt.Errorf("creating section dataset: %w", err)
	}

	var (
		idColumn, rowsColumn dataset.Column
		datasetColumns       = dset.Columns()
	)
	for i, col := range s.Columns() {
		switch col.Type {
		case ColumnTypeStreamID:
			idColumn = datasetColumns[i]
		case ColumnTypeRows:
			rowsColumn = datasetColumns[i]
		}
	}
	if idColumn == nil || rowsColumn == nil {
		return nil, 0, errors.New("streams section has no stream-ID or no rows column")
	}

	wanted := make(map[int64]struct{}, len(want))
	for _, id := range want {
		wanted[id] = struct{}{}
	}

	reader := dataset.NewRowReader(dataset.RowReaderOptions{
		Dataset:           dset,
		ProjectedColumns:  []dataset.Column{idColumn, rowsColumn},
		PrefetchAllOnOpen: true,
	})
	defer func() {
		// Report a close failure only when nothing else failed, so the first error wins.
		if closeErr := reader.Close(); err == nil {
			err = closeErr
		}
	}()
	if err := reader.Open(ctx); err != nil {
		return nil, 0, fmt.Errorf("opening row reader: %w", err)
	}

	spans = make(map[int64]RowSpan, len(want))
	var (
		nextID = int64(1)
		buf    = make([]dataset.Row, readRowSpansBatchSize)
	)
	for {
		n, err := reader.Read(ctx, buf)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, fmt.Errorf("reading rows: %w", err)
		}

		for _, row := range buf[:n] {
			id, err := int64Value(row.Values[0])
			if err != nil {
				return nil, 0, fmt.Errorf("decoding stream ID: %w", err)
			}
			rows, err := int64Value(row.Values[1])
			if err != nil {
				return nil, 0, fmt.Errorf("decoding rows of stream %d: %w", id, err)
			}
			if id != nextID {
				return nil, 0, fmt.Errorf("stream ID %d where %d is next", id, nextID)
			}
			if rows < 0 {
				return nil, 0, fmt.Errorf("stream %d has %d rows", id, rows)
			}
			if _, ok := wanted[id]; ok {
				spans[id] = RowSpan{Start: total, Rows: rows}
			}
			nextID++
			total += rows
		}

		if n == 0 && errors.Is(err, io.EOF) {
			return spans, total, nil
		}
	}
}

func int64Value(v dataset.Value) (int64, error) {
	if v.IsNil() || v.Type() != datasetmd.PHYSICAL_TYPE_INT64 {
		return 0, fmt.Errorf("value is not an int64, type %s", v.Type())
	}
	return v.Int64(), nil
}
