package dataset

import (
	"fmt"
	"math"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/memory"
)

var _ selectiveDecoder = (*dictionaryDecoder)(nil)

func (dec *dictionaryDecoder) decodeSelected(output, scratch *memory.Allocator, presence memory.Bitmap, selected selection) (columnar.Array, error) {
	if err := dec.parse(); err != nil {
		return nil, err
	}
	return dec.page.decodeSelected(output, scratch, presence, selected, dec.row)
}

// Keep the indices of selected rows in scratch. This avoids a second scan of
// the presence bitmap and lets the output use exactly the bytes it needs.
func (page *dictionaryPage) decodeSelected(output, scratch *memory.Allocator, presence memory.Bitmap, selected selection, valueRow int) (columnar.Array, error) {
	if err := page.checkRange(presence, selected, valueRow); err != nil {
		return nil, err
	}
	rows := selected.count()
	indices := memory.NewBuffer[uint32](scratch, rows)
	const nullIndex = math.MaxUint32 // Entry counts fit in int32.
	var size uint64
	hasNulls := false
	collect := func(row int, present bool) error {
		if !present {
			hasNulls = true
			indices.Push(nullIndex)
			return nil
		}
		index := page.index(row)
		if index >= uint32(page.size) {
			return fmt.Errorf("dictionary: value %d has index %d outside %d entries", row, index, page.size)
		}
		size += uint64(len(page.entry(index)))
		indices.Push(index)
		return nil
	}
	// Counting whole gaps costs less than a per-row scan for sparse selections.
	if rows <= selected.n/8 && !selected.isAllRows() {
		previous := 0
		for i := range selected.bits.IterValues(true) {
			valueRow += presence.Slice(previous, i).SetCount()
			previous = i
			if err := collect(valueRow, presence.Get(i)); err != nil {
				return nil, err
			}
		}
	} else {
		all := selected.isAllRows()
		for i := range presence.Len() {
			present := presence.Get(i)
			if all || selected.bits.Get(i) {
				if err := collect(valueRow, present); err != nil {
					return nil, err
				}
			}
			if present {
				valueRow++
			}
		}
	}
	if size > math.MaxInt32 {
		return nil, fmt.Errorf("dictionary: decoded size %d exceeds the array limit", size)
	}
	var validity memory.Bitmap
	if hasNulls {
		validity = memory.NewBitmap(output, rows)
	}
	values := memory.NewBuffer[byte](output, int(size))
	offsets := memory.NewBuffer[int32](output, rows+1)
	offsets.Push(0)
	for _, index := range indices.Data() {
		if index != nullIndex {
			values.Append(page.entry(index)...)
		}
		if hasNulls {
			validity.Append(index != nullIndex)
		}
		offsets.Push(int32(values.Len()))
	}
	return columnar.NewUTF8(values.Data(), offsets.Data(), validity), nil
}
