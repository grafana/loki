package columnar

import (
	"errors"
	"fmt"

	arrays "github.com/grafana/loki/v3/pkg/columnar"
)

// BatchRows returns the number of rows of rb. It returns an error when rb has no
// rows, or when the number of arrays in rb is not columns.
func BatchRows(rb *arrays.RecordBatch, columns int) (int, error) {
	rows := int(rb.NumRows())
	if rows == 0 {
		return 0, errors.New("record batch has no row")
	}
	if int(rb.NumCols()) != columns {
		return 0, fmt.Errorf("record batch has %d columns, want %d", rb.NumCols(), columns)
	}
	return rows, nil
}

// CheckArrayLen returns an error when arr does not hold rows elements. typ
// names the column type in the error.
func CheckArrayLen[T fmt.Stringer](arr arrays.Array, rows int, typ T) error {
	if arr.Len() != rows {
		return fmt.Errorf("array of %s has %d elements, want %d", typ, arr.Len(), rows)
	}
	return nil
}

// FillNumber stores arr in *dst. It returns an error when *dst is set already,
// because two columns have the type typ. It also returns an error when arr is
// not an int64 array. On an error, *dst does not change.
func FillNumber[T fmt.Stringer](dst **arrays.Number[int64], arr arrays.Array, typ T) error {
	if *dst != nil {
		return fmt.Errorf("more than one %s column", typ)
	}
	values, ok := arr.(*arrays.Number[int64])
	if !ok {
		return fmt.Errorf("invalid array type %T for %s", arr, typ)
	}
	*dst = values
	return nil
}

// FillUTF8 stores arr in *dst. It returns an error when *dst is set already,
// because two columns have the type typ. It also returns an error when arr is
// not a UTF8 array. On an error, *dst does not change.
func FillUTF8[T fmt.Stringer](dst **arrays.UTF8, arr arrays.Array, typ T) error {
	if *dst != nil {
		return fmt.Errorf("more than one %s column", typ)
	}
	values, ok := arr.(*arrays.UTF8)
	if !ok {
		return fmt.Errorf("invalid array type %T for %s", arr, typ)
	}
	*dst = values
	return nil
}
