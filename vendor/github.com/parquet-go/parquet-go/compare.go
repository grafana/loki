package parquet

import (
	"bytes"
	"encoding/binary"

	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/internal/memory"
)

// CompareDescending constructs a comparison function which inverses the order
// of values.
//
//go:noinline
func CompareDescending(cmp func(Value, Value) int) func(Value, Value) int {
	return func(a, b Value) int { return -cmp(a, b) }
}

// CompareNullsFirst constructs a comparison function which assumes that null
// values are smaller than all other values.
//
//go:noinline
func CompareNullsFirst(cmp func(Value, Value) int) func(Value, Value) int {
	return func(a, b Value) int {
		switch {
		case a.IsNull():
			if b.IsNull() {
				return 0
			}
			return -1
		case b.IsNull():
			return +1
		default:
			return cmp(a, b)
		}
	}
}

// CompareNullsLast constructs a comparison function which assumes that null
// values are greater than all other values.
//
//go:noinline
func CompareNullsLast(cmp func(Value, Value) int) func(Value, Value) int {
	return func(a, b Value) int {
		switch {
		case a.IsNull():
			if b.IsNull() {
				return 0
			}
			return +1
		case b.IsNull():
			return -1
		default:
			return cmp(a, b)
		}
	}
}

func compareBool(v1, v2 bool) int {
	switch {
	case !v1 && v2:
		return -1
	case v1 && !v2:
		return +1
	default:
		return 0
	}
}

func compareInt32(v1, v2 int32) int {
	switch {
	case v1 < v2:
		return -1
	case v1 > v2:
		return +1
	default:
		return 0
	}
}

func compareInt64(v1, v2 int64) int {
	switch {
	case v1 < v2:
		return -1
	case v1 > v2:
		return +1
	default:
		return 0
	}
}

func compareInt96(v1, v2 deprecated.Int96) int {
	switch {
	case v1.Less(v2):
		return -1
	case v2.Less(v1):
		return +1
	default:
		return 0
	}
}

func compareFloat32(v1, v2 float32) int {
	switch {
	case v1 < v2:
		return -1
	case v1 > v2:
		return +1
	default:
		return 0
	}
}

func compareFloat64(v1, v2 float64) int {
	switch {
	case v1 < v2:
		return -1
	case v1 > v2:
		return +1
	default:
		return 0
	}
}

func compareUint32(v1, v2 uint32) int {
	switch {
	case v1 < v2:
		return -1
	case v1 > v2:
		return +1
	default:
		return 0
	}
}

func compareUint64(v1, v2 uint64) int {
	switch {
	case v1 < v2:
		return -1
	case v1 > v2:
		return +1
	default:
		return 0
	}
}

func compareBE128(v1, v2 *[16]byte) int {
	x := binary.BigEndian.Uint64(v1[:8])
	y := binary.BigEndian.Uint64(v2[:8])
	switch {
	case x < y:
		return -1
	case x > y:
		return +1
	}
	x = binary.BigEndian.Uint64(v1[8:])
	y = binary.BigEndian.Uint64(v2[8:])
	switch {
	case x < y:
		return -1
	case x > y:
		return +1
	default:
		return 0
	}
}

func lessBE128(v1, v2 *[16]byte) bool {
	x := binary.BigEndian.Uint64(v1[:8])
	y := binary.BigEndian.Uint64(v2[:8])
	switch {
	case x < y:
		return true
	case x > y:
		return false
	}
	x = binary.BigEndian.Uint64(v1[8:])
	y = binary.BigEndian.Uint64(v2[8:])
	return x < y
}

func compareRowsFuncOf(schema *Schema, sortingColumns []SortingColumn) func(Row, Row) int {
	leafColumns := make([]leafColumn, len(sortingColumns))
	canCompareRows := true
	repeated := false

	forEachLeafColumnOf(schema, func(leaf leafColumn) {
		repeated = repeated || leaf.maxRepetitionLevel > 0

		if sortingIndex := searchSortingColumn(sortingColumns, leaf.path); sortingIndex < len(sortingColumns) {
			leafColumns[sortingIndex] = leaf
			if repeated {
				canCompareRows = false
			}
		}
	})

	// Each non-repeated column contributes exactly one value, including nulls.
	// Until the first repeated column, row indexes therefore match column
	// indexes. Repeated columns after the sorting columns do not affect this.
	if canCompareRows {
		return compareRowsFuncOfColumnIndexes(leafColumns, sortingColumns)
	}

	return compareRowsFuncOfColumnValues(leafColumns, sortingColumns)
}

func compareRowsUnordered(Row, Row) int { return 0 }

//go:noinline
func compareRowsFuncOfIndexColumns(compareFuncs []func(Row, Row) int) func(Row, Row) int {
	return func(row1, row2 Row) int {
		for _, compare := range compareFuncs {
			if cmp := compare(row1, row2); cmp != 0 {
				return cmp
			}
		}
		return 0
	}
}

//go:noinline
func compareRowsFuncOfIndexAscending(columnIndex uint16, typ Type) func(Row, Row) int {
	switch t := typ.(type) {
	case int32Type:
		return func(row1, row2 Row) int {
			return compareInt32(row1[columnIndex].int32(), row2[columnIndex].int32())
		}
	case uint32Type:
		return func(row1, row2 Row) int {
			return compareUint32(row1[columnIndex].uint32(), row2[columnIndex].uint32())
		}
	case int64Type:
		return func(row1, row2 Row) int {
			return compareInt64(row1[columnIndex].int64(), row2[columnIndex].int64())
		}
	case uint64Type:
		return func(row1, row2 Row) int {
			return compareUint64(row1[columnIndex].uint64(), row2[columnIndex].uint64())
		}
	case floatType:
		return func(row1, row2 Row) int {
			return compareFloat32(row1[columnIndex].float(), row2[columnIndex].float())
		}
	case doubleType:
		return func(row1, row2 Row) int {
			return compareFloat64(row1[columnIndex].double(), row2[columnIndex].double())
		}
	case booleanType:
		return func(row1, row2 Row) int {
			return compareBool(row1[columnIndex].boolean(), row2[columnIndex].boolean())
		}
	case byteArrayType, *stringType, fixedLenByteArrayType, *enumType, *geographyType, *bsonType, *geometryType, *jsonType:
		return func(row1, row2 Row) int {
			return bytes.Compare(row1[columnIndex].byteArray(), row2[columnIndex].byteArray())
		}
	case be128Type, *uuidType:
		return func(row1, row2 Row) int {
			return compareBE128(row1[columnIndex].be128(), row2[columnIndex].be128())
		}
	case *dateType:
		return func(row1, row2 Row) int {
			return compareInt32(row1[columnIndex].int32(), row2[columnIndex].int32())
		}
	case *timestampType:
		return func(row1, row2 Row) int {
			return compareInt64(row1[columnIndex].int64(), row2[columnIndex].int64())
		}
	case *timeType:
		if t.useInt32() {
			return func(row1, row2 Row) int {
				return compareInt32(row1[columnIndex].int32(), row2[columnIndex].int32())
			}
		} else {
			return func(row1, row2 Row) int {
				return compareInt64(row1[columnIndex].int64(), row2[columnIndex].int64())
			}
		}
	case *intType:
		if t.BitWidth == 64 {
			if t.IsSigned {
				return func(row1, row2 Row) int {
					return compareInt64(row1[columnIndex].int64(), row2[columnIndex].int64())
				}
			} else {
				return func(row1, row2 Row) int {
					return compareUint64(row1[columnIndex].uint64(), row2[columnIndex].uint64())
				}
			}
		} else {
			if t.IsSigned {
				return func(row1, row2 Row) int {
					return compareInt32(row1[columnIndex].int32(), row2[columnIndex].int32())
				}
			} else {
				return func(row1, row2 Row) int {
					return compareUint32(row1[columnIndex].uint32(), row2[columnIndex].uint32())
				}
			}
		}
	default:
		return func(row1, row2 Row) int { return typ.Compare(row1[columnIndex], row2[columnIndex]) }
	}
}

//go:noinline
func compareRowsFuncOfIndexDescending(columnIndex uint16, typ Type) func(Row, Row) int {
	switch t := typ.(type) {
	case int32Type:
		return func(row1, row2 Row) int {
			return -compareInt32(row1[columnIndex].int32(), row2[columnIndex].int32())
		}
	case uint32Type:
		return func(row1, row2 Row) int {
			return -compareUint32(row1[columnIndex].uint32(), row2[columnIndex].uint32())
		}
	case int64Type:
		return func(row1, row2 Row) int {
			return -compareInt64(row1[columnIndex].int64(), row2[columnIndex].int64())
		}
	case uint64Type:
		return func(row1, row2 Row) int {
			return -compareUint64(row1[columnIndex].uint64(), row2[columnIndex].uint64())
		}
	case floatType:
		return func(row1, row2 Row) int {
			return -compareFloat32(row1[columnIndex].float(), row2[columnIndex].float())
		}
	case doubleType:
		return func(row1, row2 Row) int {
			return -compareFloat64(row1[columnIndex].double(), row2[columnIndex].double())
		}
	case booleanType:
		return func(row1, row2 Row) int {
			return -compareBool(row1[columnIndex].boolean(), row2[columnIndex].boolean())
		}
	case byteArrayType, *stringType, fixedLenByteArrayType, *enumType, *geographyType, *bsonType, *geometryType, *jsonType:
		return func(row1, row2 Row) int {
			return -bytes.Compare(row1[columnIndex].byteArray(), row2[columnIndex].byteArray())
		}
	case be128Type, *uuidType:
		return func(row1, row2 Row) int {
			return -compareBE128(row1[columnIndex].be128(), row2[columnIndex].be128())
		}
	case *dateType:
		return func(row1, row2 Row) int {
			return -compareInt32(row1[columnIndex].int32(), row2[columnIndex].int32())
		}
	case *timestampType:
		return func(row1, row2 Row) int {
			return -compareInt64(row1[columnIndex].int64(), row2[columnIndex].int64())
		}
	case *timeType:
		if t.useInt32() {
			return func(row1, row2 Row) int {
				return -compareInt32(row1[columnIndex].int32(), row2[columnIndex].int32())
			}
		} else {
			return func(row1, row2 Row) int {
				return -compareInt64(row1[columnIndex].int64(), row2[columnIndex].int64())
			}
		}
	case *intType:
		if t.BitWidth == 64 {
			if t.IsSigned {
				return func(row1, row2 Row) int {
					return -compareInt64(row1[columnIndex].int64(), row2[columnIndex].int64())
				}
			} else {
				return func(row1, row2 Row) int {
					return -compareUint64(row1[columnIndex].uint64(), row2[columnIndex].uint64())
				}
			}
		} else {
			if t.IsSigned {
				return func(row1, row2 Row) int {
					return -compareInt32(row1[columnIndex].int32(), row2[columnIndex].int32())
				}
			} else {
				return func(row1, row2 Row) int {
					return -compareUint32(row1[columnIndex].uint32(), row2[columnIndex].uint32())
				}
			}
		}
	default:
		return func(row1, row2 Row) int { return -typ.Compare(row1[columnIndex], row2[columnIndex]) }
	}
}

//go:noinline
func compareRowsFuncOfColumnIndexes(leafColumns []leafColumn, sortingColumns []SortingColumn) func(Row, Row) int {
	compareFuncs := make([]func(Row, Row) int, len(sortingColumns))

	for sortingIndex, sortingColumn := range sortingColumns {
		leaf := leafColumns[sortingIndex]
		typ := leaf.node.Type()

		if sortingColumn.Descending() {
			compareFuncs[sortingIndex] = compareRowsFuncOfIndexDescending(leaf.columnIndex, typ)
		} else {
			compareFuncs[sortingIndex] = compareRowsFuncOfIndexAscending(leaf.columnIndex, typ)
		}

		if leaf.maxDefinitionLevel > 0 {
			compareFuncs[sortingIndex] = compareRowsFuncOfIndexOptional(leaf.columnIndex, sortingColumn.NullsFirst(), compareFuncs[sortingIndex])
		}
	}

	switch len(compareFuncs) {
	case 0:
		return compareRowsUnordered
	case 1:
		return compareFuncs[0]
	default:
		return compareRowsFuncOfIndexColumns(compareFuncs)
	}
}

func compareRowsFuncOfIndexOptional(columnIndex uint16, nullsFirst bool, compare func(Row, Row) int) func(Row, Row) int {
	nullOrder := 1
	if nullsFirst {
		nullOrder = -1
	}
	return func(row1, row2 Row) int {
		null1 := row1[columnIndex].IsNull()
		null2 := row2[columnIndex].IsNull()
		switch {
		case null1 && null2:
			return 0
		case null1:
			return nullOrder
		case null2:
			return -nullOrder
		default:
			return compare(row1, row2)
		}
	}
}

var columnPool memory.Pool[[][2]int32]

//go:noinline
func compareRowsFuncOfColumnValues(leafColumns []leafColumn, sortingColumns []SortingColumn) func(Row, Row) int {
	highestColumnIndex := uint16(0)
	columnIndexes := make([]uint16, len(sortingColumns))
	descending := make([]bool, len(sortingColumns))
	compareFuncs := make([]func(Value, Value) int, len(sortingColumns))

	for sortingIndex, sortingColumn := range sortingColumns {
		leaf := leafColumns[sortingIndex]
		compare := leaf.node.Type().Compare

		descending[sortingIndex] = sortingColumn.Descending()
		if descending[sortingIndex] {
			compare = CompareDescending(compare)
		}

		if leaf.maxDefinitionLevel > 0 {
			if sortingColumn.NullsFirst() {
				compare = CompareNullsFirst(compare)
			} else {
				compare = CompareNullsLast(compare)
			}
		}

		columnIndexes[sortingIndex] = leaf.columnIndex
		compareFuncs[sortingIndex] = compare

		if leaf.columnIndex > highestColumnIndex {
			highestColumnIndex = leaf.columnIndex
		}
	}

	return func(row1, row2 Row) int {
		columns1 := columnPool.Get(compareColumnNew, compareColumnReset)
		columns2 := columnPool.Get(compareColumnNew, compareColumnReset)
		defer columnPool.Put(columns1)
		defer columnPool.Put(columns2)

		i1 := 0
		i2 := 0

		for columnIndex := uint16(0); columnIndex <= highestColumnIndex; columnIndex++ {
			j1 := i1 + 1
			j2 := i2 + 1

			for j1 < len(row1) && row1[j1].columnIndex == ^columnIndex {
				j1++
			}

			for j2 < len(row2) && row2[j2].columnIndex == ^columnIndex {
				j2++
			}

			*columns1 = append(*columns1, [2]int32{int32(i1), int32(j1)})
			*columns2 = append(*columns2, [2]int32{int32(i2), int32(j2)})
			i1 = j1
			i2 = j2
		}

		for i, compare := range compareFuncs {
			columnIndex := columnIndexes[i]
			offsets1 := (*columns1)[columnIndex]
			offsets2 := (*columns2)[columnIndex]
			values1 := row1[offsets1[0]:offsets1[1]:offsets1[1]]
			values2 := row2[offsets2[0]:offsets2[1]:offsets2[1]]
			i1 := 0
			i2 := 0

			for i1 < len(values1) && i2 < len(values2) {
				if cmp := compare(values1[i1], values2[i2]); cmp != 0 {
					return cmp
				}
				i1++
				i2++
			}

			if i1 < len(values1) {
				if descending[i] {
					return -1
				}
				return +1
			}
			if i2 < len(values2) {
				if descending[i] {
					return +1
				}
				return -1
			}
		}
		return 0
	}
}

func compareColumnNew() *[][2]int32 {
	s := make([][2]int32, 0, 128)
	return &s
}

func compareColumnReset(c *[][2]int32) {
	*c = (*c)[:0]
}
