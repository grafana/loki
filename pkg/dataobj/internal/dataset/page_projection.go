package dataset

import (
	"fmt"
	"math"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/memory"
)

// A selectiveDecoder copies selected values to output without advancing its cursor.
// It can use scratch for temporary storage only.
type selectiveDecoder interface {
	decodeSelected(output, scratch *memory.Allocator, presence memory.Bitmap, selected selection) (columnar.Array, error)
}

// A messagePage can size a value without decoding the preceding values.
//
// decodeValue can write up to decodeSlack bytes past the end of dst, inside
// the capacity of dst.
type messagePage interface {
	messageSize(row int) uint64
	decodeSlack() int
	decodeValue(dst []byte, row int) error
}

func decodeSelectedMessages(output, scratch *memory.Allocator, presence memory.Bitmap, selected selection, first, count int, page messagePage) (columnar.Array, error) {
	if err := selected.checkValues(presence, first, count); err != nil {
		return nil, err
	}
	slack := page.decodeSlack()
	rows := selected.count()
	indices := memory.NewBuffer[int](scratch, rows)
	offsets := memory.NewBuffer[int32](output, rows+1)
	offsets.Push(0)
	var total uint64
	var validity memory.Bitmap
	err := selected.visitValues(presence, first, rows, func(row int, present bool) error {
		if present {
			total += page.messageSize(row)
			if total > uint64(math.MaxInt32-slack) {
				return fmt.Errorf("decoded messages exceed the array limit")
			}
		} else {
			if validity.Len() == 0 {
				validity = memory.NewBitmap(output, rows)
				validity.AppendCount(true, rows)
			}
			validity.Set(indices.Len(), false)
			row = -1
		}
		indices.Push(row)
		offsets.Push(int32(total))
		return nil
	})
	if err != nil {
		return nil, err
	}
	values := memory.NewBuffer[byte](output, int(total)+slack)
	values.Resize(int(total))
	for i, row := range indices.Data() {
		if row < 0 {
			continue
		}
		// Each collected row contributes one end offset after the initial zero.
		if err := page.decodeValue(values.Data()[offsets.Get(i):offsets.Get(i+1)], row); err != nil {
			return nil, err
		}
	}
	return columnar.NewUTF8(values.Data(), offsets.Data(), validity), nil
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
