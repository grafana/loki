package dataset

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
)

func TestCompilePredicate(t *testing.T) {
	t.Run("evaluates each predicate shape against a row", func(t *testing.T) {
		colA := testColumn(datasetmd.PHYSICAL_TYPE_INT64)
		colB := testColumn(datasetmd.PHYSICAL_TYPE_INT64)
		lookup := map[Column]int{colA: 0, colB: 1}

		row := func(a, b Value) []Value { return []Value{a, b} }
		i := Int64Value
		nilV := Value{}
		ranges := NewInt64RangeSet([]Int64Range{{Start: 10, End: 20}, {Start: 30, End: 40}})

		tests := []struct {
			name   string
			pred   Predicate
			values []Value
			want   bool
		}{
			{"equal matches", EqualPredicate{Column: colA, Value: i(5)}, row(i(5), nilV), true},
			{"equal does not match", EqualPredicate{Column: colA, Value: i(5)}, row(i(6), nilV), false},
			{"equal matches nil column against nil value", EqualPredicate{Column: colA, Value: nilV}, row(nilV, nilV), true},
			{"equal does not match non-nil column against nil value", EqualPredicate{Column: colA, Value: nilV}, row(i(5), nilV), false},

			{"in matches a present value", InPredicate{Column: colA, Values: NewInt64ValueSetOf(1, 5)}, row(i(5), nilV), true},
			{"in does not match an absent value", InPredicate{Column: colA, Values: NewInt64ValueSetOf(1, 5)}, row(i(9), nilV), false},
			{"in does not match a nil value", InPredicate{Column: colA, Values: NewInt64ValueSetOf(1)}, row(nilV, nilV), false},
			{"in does not match a value of a different type", InPredicate{Column: colA, Values: NewInt64ValueSetOf(1)}, row(BinaryValue([]byte("x")), nilV), false},

			{"in int64 ranges matches a value at a range start", InInt64RangesPredicate{Column: colA, Ranges: ranges}, row(i(10), nilV), true},
			{"in int64 ranges does not match a value at a range end", InInt64RangesPredicate{Column: colA, Ranges: ranges}, row(i(20), nilV), false},
			{"in int64 ranges matches the last value before a range end", InInt64RangesPredicate{Column: colA, Ranges: ranges}, row(i(19), nilV), true},
			{"in int64 ranges does not match a value between two ranges", InInt64RangesPredicate{Column: colA, Ranges: ranges}, row(i(25), nilV), false},
			{"in int64 ranges matches a value in the last range", InInt64RangesPredicate{Column: colA, Ranges: ranges}, row(i(35), nilV), true},
			{"in int64 ranges does not match a value below every range", InInt64RangesPredicate{Column: colA, Ranges: ranges}, row(i(-5), nilV), false},
			{"in int64 ranges does not match a value above every range", InInt64RangesPredicate{Column: colA, Ranges: ranges}, row(i(40), nilV), false},
			{"in int64 ranges does not match a nil value", InInt64RangesPredicate{Column: colA, Ranges: ranges}, row(nilV, nilV), false},
			{"in int64 ranges with no range matches no value", InInt64RangesPredicate{Column: colA}, row(i(10), nilV), false},
			{"in int64 ranges reads its own column", InInt64RangesPredicate{Column: colB, Ranges: ranges}, row(i(0), i(12)), true},

			{"greater than matches a larger value", GreaterThanPredicate{Column: colA, Value: i(5)}, row(i(6), nilV), true},
			{"greater than does not match an equal value", GreaterThanPredicate{Column: colA, Value: i(5)}, row(i(5), nilV), false},
			{"greater than does not match a smaller value", GreaterThanPredicate{Column: colA, Value: i(5)}, row(i(4), nilV), false},

			{"less than matches a smaller value", LessThanPredicate{Column: colA, Value: i(5)}, row(i(4), nilV), true},
			{"less than does not match an equal value", LessThanPredicate{Column: colA, Value: i(5)}, row(i(5), nilV), false},
			{"less than does not match a larger value", LessThanPredicate{Column: colA, Value: i(5)}, row(i(6), nilV), false},

			{"greater than or equal reads its own column", GreaterThanOrEqualPredicate{Column: colB, Value: i(5)}, row(i(1), i(5)), true},
			{"greater than or equal ignores the other column", GreaterThanOrEqualPredicate{Column: colB, Value: i(5)}, row(i(9), i(1)), false},
			{"greater than or equal matches a nil column against an empty binary value", GreaterThanOrEqualPredicate{Column: colA, Value: BinaryValue(nil)}, row(nilV, nilV), true},
			{"greater than or equal does not match a nil column against a binary value", GreaterThanOrEqualPredicate{Column: colA, Value: BinaryValue([]byte("a"))}, row(nilV, nilV), false},
			{"greater than or equal matches a larger value", GreaterThanOrEqualPredicate{Column: colA, Value: i(5)}, row(i(6), nilV), true},
			{"greater than or equal matches an equal value", GreaterThanOrEqualPredicate{Column: colA, Value: i(5)}, row(i(5), nilV), true},
			{"greater than or equal does not match a smaller value", GreaterThanOrEqualPredicate{Column: colA, Value: i(5)}, row(i(4), nilV), false},
			{"greater than or equal does not match a nil column against a value", GreaterThanOrEqualPredicate{Column: colA, Value: i(5)}, row(nilV, nilV), false},
			{"greater than or equal matches a nil column against a nil value", GreaterThanOrEqualPredicate{Column: colA, Value: nilV}, row(nilV, nilV), true},

			{"less than or equal reads its own column", LessThanOrEqualPredicate{Column: colB, Value: i(5)}, row(i(9), i(5)), true},
			{"less than or equal ignores the other column", LessThanOrEqualPredicate{Column: colB, Value: i(5)}, row(i(1), i(9)), false},
			{"less than or equal matches a nil column against an empty binary value", LessThanOrEqualPredicate{Column: colA, Value: BinaryValue(nil)}, row(nilV, nilV), true},
			{"less than or equal matches a nil column against a binary value", LessThanOrEqualPredicate{Column: colA, Value: BinaryValue([]byte("a"))}, row(nilV, nilV), true},
			{"less than or equal matches a smaller value", LessThanOrEqualPredicate{Column: colA, Value: i(5)}, row(i(4), nilV), true},
			{"less than or equal matches an equal value", LessThanOrEqualPredicate{Column: colA, Value: i(5)}, row(i(5), nilV), true},
			{"less than or equal does not match a larger value", LessThanOrEqualPredicate{Column: colA, Value: i(5)}, row(i(6), nilV), false},
			{"less than or equal matches a nil column against a value", LessThanOrEqualPredicate{Column: colA, Value: i(5)}, row(nilV, nilV), true},
			{"less than or equal matches a nil column against a nil value", LessThanOrEqualPredicate{Column: colA, Value: nilV}, row(nilV, nilV), true},

			{"and matches when both sides match", AndPredicate{Left: GreaterThanPredicate{Column: colA, Value: i(0)}, Right: LessThanPredicate{Column: colB, Value: i(100)}}, row(i(5), i(50)), true},
			{"and does not match when the right side fails", AndPredicate{Left: GreaterThanPredicate{Column: colA, Value: i(0)}, Right: LessThanPredicate{Column: colB, Value: i(100)}}, row(i(5), i(150)), false},
			{"and does not match when the left side fails", AndPredicate{Left: GreaterThanPredicate{Column: colA, Value: i(0)}, Right: LessThanPredicate{Column: colB, Value: i(100)}}, row(i(-1), i(50)), false},

			{"or matches when only the left side matches", OrPredicate{Left: EqualPredicate{Column: colA, Value: i(5)}, Right: EqualPredicate{Column: colB, Value: i(99)}}, row(i(5), i(1)), true},
			{"or matches when only the right side matches", OrPredicate{Left: EqualPredicate{Column: colA, Value: i(5)}, Right: EqualPredicate{Column: colB, Value: i(99)}}, row(i(1), i(99)), true},
			{"or does not match when neither side matches", OrPredicate{Left: EqualPredicate{Column: colA, Value: i(5)}, Right: EqualPredicate{Column: colB, Value: i(99)}}, row(i(1), i(1)), false},

			{"not inverts a matching inner predicate", NotPredicate{Inner: EqualPredicate{Column: colA, Value: i(5)}}, row(i(5), nilV), false},
			{"not inverts a non-matching inner predicate", NotPredicate{Inner: EqualPredicate{Column: colA, Value: i(5)}}, row(i(6), nilV), true},

			{"true always matches", TruePredicate{}, row(i(0), nilV), true},
			{"false never matches", FalsePredicate{}, row(i(0), nilV), false},
			{"nil always matches", nil, row(i(0), nilV), true},

			{"nested and/or/not matches when the or branch matches and the not inner fails", AndPredicate{
				Left:  OrPredicate{Left: EqualPredicate{Column: colA, Value: i(5)}, Right: EqualPredicate{Column: colA, Value: i(6)}},
				Right: NotPredicate{Inner: GreaterThanPredicate{Column: colB, Value: i(100)}},
			}, row(i(6), i(50)), true},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				row := Row{Values: tc.values}

				cp, err := compilePredicate(tc.pred, lookup)
				require.NoError(t, err)
				require.Equal(t, tc.want, cp.evalRow(row))
			})
		}
	})

	t.Run("passes FuncPredicate its resolved column and value", func(t *testing.T) {
		colA := testColumn(datasetmd.PHYSICAL_TYPE_INT64)
		lookup := map[Column]int{colA: 0}

		var gotColumn Column
		var gotValue Value
		cp, err := compilePredicate(FuncPredicate{
			Column: colA,
			Keep: func(column Column, value Value) bool {
				gotColumn = column
				gotValue = value
				return value.Int64() > 3
			},
		}, lookup)
		require.NoError(t, err)

		require.True(t, cp.evalRow(Row{Values: []Value{Int64Value(5)}}))
		require.Same(t, colA.(*MemColumn), gotColumn.(*MemColumn))
		require.Equal(t, int64(5), gotValue.Int64())

		require.False(t, cp.evalRow(Row{Values: []Value{Int64Value(2)}}))
	})

	t.Run("returns an error when a predicate references a column outside the lookup", func(t *testing.T) {
		known := testColumn(datasetmd.PHYSICAL_TYPE_INT64)
		missing := testColumn(datasetmd.PHYSICAL_TYPE_INT64)
		lookup := map[Column]int{known: 0}

		tests := []struct {
			name string
			pred Predicate
		}{
			{"the missing column is an equal leaf", EqualPredicate{Column: missing, Value: Int64Value(1)}},
			{"the missing column is an in leaf", InPredicate{Column: missing, Values: NewInt64ValueSetOf(1)}},
			{"the missing column is a greater than or equal leaf", GreaterThanOrEqualPredicate{Column: missing, Value: Int64Value(1)}},
			{"the missing column is a less than or equal leaf", LessThanOrEqualPredicate{Column: missing, Value: Int64Value(1)}},
			{"the missing column is an int64 ranges leaf", InInt64RangesPredicate{Column: missing, Ranges: NewInt64RangeSet([]Int64Range{{Start: 0, End: 1}})}},
			{"the missing column is a func leaf", FuncPredicate{Column: missing, Keep: func(Column, Value) bool { return true }}},
			{"the missing column is the left side of an and", AndPredicate{Left: EqualPredicate{Column: missing, Value: Int64Value(1)}, Right: TruePredicate{}}},
			{"the missing column is the right side of an or", OrPredicate{Left: TruePredicate{}, Right: LessThanPredicate{Column: missing, Value: Int64Value(1)}}},
			{"the missing column is inside a not", NotPredicate{Inner: GreaterThanPredicate{Column: missing, Value: Int64Value(1)}}},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, err := compilePredicate(tc.pred, lookup)
				require.ErrorContains(t, err, "not found in RowReader columns")
			})
		}
	})

	t.Run("returns an error when an int64 ranges predicate reads a column that is not int64", func(t *testing.T) {
		tests := []struct {
			name     string
			physical datasetmd.PhysicalType
			wantErr  string
		}{
			{"the column is uint64", datasetmd.PHYSICAL_TYPE_UINT64, `int64 ranges predicate on column "" has physical type PHYSICAL_TYPE_UINT64, want PHYSICAL_TYPE_INT64`},
			{"the column is binary", datasetmd.PHYSICAL_TYPE_BINARY, `int64 ranges predicate on column "" has physical type PHYSICAL_TYPE_BINARY, want PHYSICAL_TYPE_INT64`},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				column := testColumn(tc.physical)

				_, err := compilePredicate(InInt64RangesPredicate{Column: column, Ranges: NewInt64RangeSet([]Int64Range{{Start: 0, End: 1}})}, map[Column]int{column: 0})
				require.EqualError(t, err, tc.wantErr)
			})
		}
	})

	t.Run("returns an error when a func predicate has no Keep function", func(t *testing.T) {
		column := testColumn(datasetmd.PHYSICAL_TYPE_INT64)

		_, err := compilePredicate(FuncPredicate{Column: column}, map[Column]int{column: 0})
		require.EqualError(t, err, `func predicate on column "" has no Keep function`)
	})

	t.Run("panics on an unsupported predicate type", func(t *testing.T) {
		require.Panics(t, func() {
			_, _ = compilePredicate(unknownPredicate{}, map[Column]int{})
		})
	})
}

func BenchmarkCompiledInInt64RangesPredicate(b *testing.B) {
	column := testColumn(datasetmd.PHYSICAL_TYPE_INT64)
	lookup := map[Column]int{column: 0}

	const batchSize = 1024

	for _, count := range []int{1, 16, 100, 256, 2048, 100_000} {
		// Each range is 10 wide and the next one starts 20 later, so half the values match.
		ranges := make([]Int64Range, count)
		for i := range ranges {
			ranges[i] = Int64Range{Start: int64(i) * 20, End: int64(i)*20 + 10}
		}

		rng := rand.New(rand.NewSource(1))
		random := make([]int64, batchSize)
		for i := range random {
			random[i] = rng.Int63n(int64(count) * 20)
		}
		sorted := slices.Clone(random)
		slices.Sort(sorted)

		for _, pattern := range []struct {
			name   string
			values []int64
		}{{"random", random}, {"sorted", sorted}} {
			b.Run(fmt.Sprintf("ranges=%d/%s", count, pattern.name), func(b *testing.B) {
				compiled, err := compilePredicate(InInt64RangesPredicate{Column: column, Ranges: NewInt64RangeSet(ranges)}, lookup)
				require.NoError(b, err)

				rows := make([]Row, batchSize)
				for i := range rows {
					rows[i] = Row{Values: []Value{Int64Value(pattern.values[i])}}
				}

				i := 0
				for b.Loop() {
					compiled.evalRow(rows[i%batchSize])
					i++
				}
			})
		}
	}
}

// testColumn returns a minimal Column for predicate tests. Predicate evaluation
// only needs the physical type (for InPredicate) and the column's identity as a
// lookup key; it never reads pages.
func testColumn(physical datasetmd.PhysicalType) Column {
	return &MemColumn{Desc: ColumnDesc{Type: ColumnType{Physical: physical}}}
}

type unknownPredicate struct{}

func (unknownPredicate) isPredicate() {}
