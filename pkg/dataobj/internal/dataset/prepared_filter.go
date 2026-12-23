package dataset

import (
	"fmt"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/memory"
)

// A valuePredicate is a compiled predicate that reads one column, such as an
// equality or a substring search. It tests one value of that column.
//
// Implementations are pointers that live until the reader resets. Page readers
// use them as keys for state that they prepare once per page.
type valuePredicate interface {
	evalValue(Value) bool
}

type compiledValuePredicate interface {
	compiledPredicate
	valuePredicate
}

// A filterPreparer returns nil, nil for an unsupported predicate.
// The filter borrows the parsed page but does not move the decoder.
//
// supportsFilter reports whether some page of the encoding can prepare a
// filter for the predicate. It must not use the decoder state, because the
// registry shares one decoder of no page between all readers.
type filterPreparer interface {
	supportsFilter(valuePredicate) bool
	prepareFilter(valuePredicate) (preparedFilter, error)
	valuePosition() int
}

// A preparedFilter returns exact matches and the logical size of the values
// that earlier predicates did not count. The first present value is at valueRow.
//
// release returns pooled resources. The page reader calls it before it drops
// the page that the filter borrows.
type preparedFilter interface {
	eval(presence memory.Bitmap, valueRow int, rows filterRows, out *memory.Bitmap) (int64, error)
	release()
}

// A pageFilter is the [pageOperation] that tests one predicate on one page
// segment.
type pageFilter struct {
	predicate valuePredicate
	rows      filterRows
	size      int64 // Size of the uncounted values that the read tested.
}

func (filter *pageFilter) readEncoded(pr *pageReader, alloc *memory.Allocator, presence memory.Bitmap) (columnar.Array, error) {
	prepared, position, err := pr.prepareFilter(filter.predicate)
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

// A mixed column can include pages without a prepared filter.
func (filter *pageFilter) readDecoded(alloc *memory.Allocator, arr columnar.Array) (columnar.Array, error) {
	if arr.Len() > filter.rows.selected.n {
		return nil, fmt.Errorf("selection covers %d of %d rows", filter.rows.selected.n, arr.Len())
	}
	out := newSelection(alloc, arr.Len(), false)
	var size int64
	filter.rows.selected.slice(0, arr.Len()).forEach(func(i int) {
		value := valueAt(arr, i)
		if filter.rows.uncounted(i) {
			size += int64(value.Size())
		}
		if filter.predicate.evalValue(value) {
			out.set(i)
		}
	})
	filter.size = size
	return columnar.NewBool(out.bits, memory.Bitmap{}), nil
}

type filterRows struct {
	selected selection
	counted  selection // Zero rows means that this is the first predicate on this column.
}

func (rows filterRows) uncounted(i int) bool {
	return rows.counted.n == 0 || (!rows.counted.isAllRows() && !rows.counted.bits.Get(i))
}
