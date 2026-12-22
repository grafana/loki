package dataset

import (
	"context"
	"fmt"
	"io"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/memory"
)

// A valuePredicate tests one value. Its implementations are pointers to
// compiled leaves. Each pointer stays valid across batches until the reader resets.
type valuePredicate interface {
	evalValue(Value) bool
}

type compiledValuePredicate interface {
	compiledPredicate
	valuePredicate
}

// A filterPreparer returns nil, nil for an unsupported predicate.
// The filter borrows the parsed page but does not move the decoder.
type filterPreparer interface {
	prepareFilter(valuePredicate) (preparedFilter, error)
	valuePosition() int
}

// A preparedFilter returns exact matches and the logical size of the values
// that earlier predicates did not count. The first present value is at valueRow.
type preparedFilter interface {
	eval(presence memory.Bitmap, valueRow int, rows filterRows, out *memory.Bitmap) (int64, error)
}

type pageFilter struct {
	leaf valuePredicate
	rows filterRows
	size int64
}

type filterRows struct {
	selected selection
	counted  selection // Zero rows means that this is the first predicate on this column.
}

func (rows filterRows) uncounted(i int) bool {
	return rows.counted.n == 0 || (!rows.counted.isAllRows() && !rows.counted.bits.Get(i))
}

func (filter *pageFilter) readEncoded(pr *pageReader, alloc *memory.Allocator, presence memory.Bitmap) (columnar.Array, error) {
	prepared, position, err := pr.prepareFilter(filter.leaf)
	if err != nil || prepared == nil {
		return nil, err
	}
	n := presence.Len()
	rows := filter.rows
	if rows.selected.n < n {
		return nil, fmt.Errorf("selection covers %d of %d rows", rows.selected.n, n)
	}
	rows.selected = rows.selected.slice(0, n)
	bits := memory.NewBitmap(alloc, n)
	filter.size, err = prepared.eval(presence, position, rows, &bits)
	if err != nil {
		return nil, err
	}
	if bits.Len() != n {
		return nil, fmt.Errorf("filter returned %d bits for %d rows", bits.Len(), n)
	}
	return columnar.NewBool(bits, memory.Bitmap{}), nil
}

// The cache lives as long as the open page. Batch scratch expires before
// the next read and cannot hold the prepared state.
func (pr *pageReader) prepareFilter(leaf valuePredicate) (preparedFilter, int, error) {
	decoder, ok := pr.valuesDec.(filterPreparer)
	if !ok {
		return nil, 0, nil
	}
	filter, cached := pr.filters[leaf]
	if !cached {
		var err error
		filter, err = decoder.prepareFilter(leaf)
		if err != nil {
			return nil, 0, fmt.Errorf("preparing filter: %w", err)
		}
		if pr.filters == nil {
			pr.filters = make(map[valuePredicate]preparedFilter)
		}
		pr.filters[leaf] = filter
	}
	return filter, decoder.valuePosition(), nil
}

func (rb *recordBatch) filterColumn(ctx context.Context, idx int, leaf valuePredicate, sel selection) (selection, bool, error) {
	if idx < 0 || idx >= len(rb.columns) {
		return sel, false, fmt.Errorf("invalid predicate column index %d", idx)
	}
	if rb.columns[idx].arr != nil {
		return sel, false, nil
	}
	return rb.reader.filterColumn(ctx, idx, rb.row, leaf, sel, &rb.columns[idx])
}

// Leave the column undecoded so projection can read just the rows that pass.
func (r *RowReader) filterColumn(ctx context.Context, idx int, row int64, leaf valuePredicate, sel selection, column *recordBatchColumn) (selection, bool, error) {
	if idx < 0 || idx >= len(r.inner.readers) || idx >= len(r.columns) {
		return sel, false, fmt.Errorf("invalid predicate column index %d", idx)
	}
	reader := r.inner.readers[idx]
	if _, err := reader.PageRanges(ctx); err != nil {
		return sel, false, fmt.Errorf("listing pages of column %d: %w", idx, withoutEOF(err))
	}
	if !reader.canFilter {
		return sel, false, nil
	}

	var out selection
	var size int64
	scratch := &r.recordBatchScratch
	err := r.columnSegments(ctx, idx, row, sel.n, func(start, end int64) error {
		first, last := int(start-row), int(end-row)
		selected := sel.slice(first, last)
		if selected.empty() {
			return nil
		}
		if _, err := reader.Seek(start, io.SeekStart); err != nil {
			return err
		}
		filter := pageFilter{leaf: leaf, rows: filterRows{selected: selected}}
		if column.filled.n > 0 {
			filter.rows.counted = column.filled.slice(first, last)
		}
		arr, err := reader.readPage(ctx, scratch, selected.n, &filter)
		if err != nil && err != io.EOF {
			return withoutEOF(err)
		}
		var matches selection
		if err == io.EOF {
			if start < int64(r.columns[idx].ColumnDesc().RowsCount) {
				return fmt.Errorf("column ends before row %d: %w", start, io.ErrUnexpectedEOF)
			}
			// A sparse column can omit trailing nulls.
			matches = selected
			if !leaf.evalValue(Value{}) {
				matches = newSelection(scratch, selected.n, false)
			}
		} else {
			bits, ok := arr.(*columnar.Bool)
			if !ok || bits == nil || bits.Len() != selected.n {
				return fmt.Errorf("invalid matches at row %d: %w", start, io.ErrUnexpectedEOF)
			}
			matches = selection{bits: bits.Values(), n: bits.Len()}
			size += filter.size
		}
		if selected.n == sel.n {
			out = matches
		} else {
			if out.n == 0 {
				out = newSelection(scratch, sel.n, false)
			}
			matches.forEach(func(i int) { out.set(first + i) })
		}
		return nil
	})
	if err != nil {
		return sel, false, fmt.Errorf("filtering column %d: %w", idx, err)
	}
	column.filledBytes += size
	if column.filled.n == 0 {
		column.filled = sel
	} else {
		column.filled = column.filled.or(scratch, sel)
	}
	return out, true, nil
}

// A mixed column can include pages without a prepared filter.
func (filter *pageFilter) readDecoded(alloc *memory.Allocator, arr columnar.Array) (columnar.Array, error) {
	if arr.Len() > filter.rows.selected.n {
		return nil, fmt.Errorf("selection covers %d of %d rows", filter.rows.selected.n, arr.Len())
	}
	out := newSelection(alloc, arr.Len(), false)
	filter.rows.selected.slice(0, arr.Len()).forEach(func(i int) {
		value := valueAt(arr, i)
		if filter.rows.uncounted(i) {
			filter.size += int64(value.Size())
		}
		if filter.leaf.evalValue(value) {
			out.set(i)
		}
	})
	return columnar.NewBool(out.bits, memory.Bitmap{}), nil
}
