package dataset

import (
	"context"
	"fmt"
	"io"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/memory"
)

// A selectiveDecoder copies selected values to output without advancing its cursor.
// It can use scratch for temporary storage only.
type selectiveDecoder interface {
	decodeSelected(output, scratch *memory.Allocator, presence memory.Bitmap, selected selection) (columnar.Array, error)
}

// pageProjection keeps the compact result separate from the batch scratch space.
type pageProjection struct {
	selected selection
	output   *memory.Allocator
}

func (projection *pageProjection) readEncoded(pr *pageReader, scratch *memory.Allocator, presence memory.Bitmap) (columnar.Array, error) {
	decoder, ok := pr.valuesDec.(selectiveDecoder)
	if !ok {
		return nil, nil
	}
	if presence.Len() > projection.selected.n {
		return nil, fmt.Errorf("projection covers %d of %d rows", projection.selected.n, presence.Len())
	}
	return decoder.decodeSelected(projection.output, scratch, presence, projection.selected.slice(0, presence.Len()))
}

func (projection *pageProjection) readDecoded(_ *memory.Allocator, arr columnar.Array) (columnar.Array, error) {
	if arr.Len() > projection.selected.n {
		return nil, fmt.Errorf("projection covers %d of %d rows", projection.selected.n, arr.Len())
	}
	return projection.selected.slice(0, arr.Len()).filterArray(projection.output, arr)
}

// projectSegment reads one nonempty selection from one page or the null tail
// after the column. columnSegments lists the pages before calling this method.
func (r *RowReader) projectSegment(ctx context.Context, output *memory.Allocator, idx int, start int64, selected selection) (columnar.Array, error) {
	if idx < 0 || idx >= len(r.inner.readers) || idx >= len(r.columns) {
		return nil, fmt.Errorf("invalid projection column index %d", idx)
	}
	reader := r.inner.readers[idx]
	scratch := &r.recordBatchScratch
	if !reader.canSelect {
		arr, err := r.readColumn(ctx, scratch, idx, start, selected.n)
		if err != nil {
			return nil, err
		}
		return selected.filterArray(output, arr)
	}
	if _, err := reader.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	projection := pageProjection{selected: selected, output: output}
	arr, err := reader.readPage(ctx, scratch, selected.n, &projection)
	if err == io.EOF && start >= int64(r.columns[idx].ColumnDesc().RowsCount) {
		return padWithNulls(output, r.columns[idx].ColumnDesc().Type.Physical, nil, selected.count())
	}
	if err != nil {
		return nil, withoutEOF(err)
	}
	if arr == nil || reader.nextRow != start+int64(selected.n) {
		return nil, io.ErrUnexpectedEOF
	}
	if arr.Len() != selected.count() {
		return nil, fmt.Errorf("projection returned %d values for %d selected rows", arr.Len(), selected.count())
	}
	return arr, nil
}
