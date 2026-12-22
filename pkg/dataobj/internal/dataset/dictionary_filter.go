package dataset

import (
	"fmt"

	"github.com/grafana/loki/v3/pkg/memory"
)

var _ filterPreparer = (*dictionaryDecoder)(nil)

func (dec *dictionaryDecoder) valuePosition() int { return dec.row }

func (dec *dictionaryDecoder) setValuePosition(row int) { dec.row = row }

func (dec *dictionaryDecoder) prepareFilter(leaf valuePredicate) (preparedFilter, error) {
	if err := dec.parse(); err != nil {
		return nil, err
	}
	return &dictionaryFilter{
		page:    &dec.page,
		leaf:    leaf,
		results: make([]entryResult, dec.page.size),
	}, nil
}

type entryResult uint8

const (
	untested entryResult = iota
	rejected
	accepted
)

// Earlier predicates can select few rows of a large dictionary. Test each
// entry on first use, and keep null separate from the empty binary entry.
type dictionaryFilter struct {
	page    *dictionaryPage
	leaf    valuePredicate
	results []entryResult
	null    entryResult
}

func (filter *dictionaryFilter) test(value Value) entryResult {
	if filter.leaf.evalValue(value) {
		return accepted
	}
	return rejected
}

func (page *dictionaryPage) checkRange(presence memory.Bitmap, selected selection, valueRow int) error {
	if valueRow < 0 || presence.SetCount() > page.count-valueRow {
		return fmt.Errorf("dictionary: not enough values at position %d for %d present rows", valueRow, presence.SetCount())
	}
	if selected.n != presence.Len() || (!selected.isAllRows() && selected.bits.Len() != selected.n) {
		return fmt.Errorf("dictionary: selection has %d rows, want %d", selected.n, presence.Len())
	}
	return nil
}

func (filter *dictionaryFilter) eval(presence memory.Bitmap, valueRow int, rows filterRows, out *memory.Bitmap) (int64, error) {
	page := filter.page
	if err := page.checkRange(presence, rows.selected, valueRow); err != nil {
		return 0, err
	}
	var size int64
	all := rows.selected.isAllRows()
	out.AppendCount(false, presence.Len())
	for i := range presence.Len() {
		present := presence.Get(i)
		switch {
		case !all && !rows.selected.bits.Get(i):
		case !present:
			if filter.null == untested {
				filter.null = filter.test(Value{})
			}
			if filter.null == accepted {
				out.Set(i, true)
			}
		default:
			index := page.index(valueRow)
			if index >= uint32(len(filter.results)) {
				return 0, fmt.Errorf("dictionary: value %d has index %d outside %d entries", valueRow, index, page.size)
			}
			if rows.uncounted(i) {
				bounds := page.bounds[index]
				size += int64(bounds[1] - bounds[0])
			}
			result := filter.results[index]
			if result == untested {
				result = filter.test(BinaryValue(page.entry(index)))
				filter.results[index] = result
			}
			if result == accepted {
				out.Set(i, true)
			}
		}
		if present {
			valueRow++
		}
	}
	return size, nil
}
