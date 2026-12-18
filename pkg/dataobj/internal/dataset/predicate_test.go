package dataset_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
)

// namedPredicate stands in for any predicate that names a column.
var namedPredicate = dataset.EqualPredicate{Value: dataset.Int64Value(1)}

func TestIsConstPredicate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		predicate dataset.Predicate
		wantKeep  bool
		wantOK    bool
	}{
		{"true", dataset.TruePredicate{}, true, true},
		{"false", dataset.FalsePredicate{}, false, true},
		{"nil keeps every row", nil, true, true},
		{"a column predicate is not constant", namedPredicate, false, false},
		{"a composite is not constant", dataset.AndPredicate{Left: namedPredicate, Right: namedPredicate}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keep, ok := dataset.IsConstPredicate(tc.predicate)
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.wantKeep, keep)
		})
	}
}

func TestWalkPredicateColumn(t *testing.T) {
	var (
		a   = &dataset.MemColumn{}
		b   = &dataset.MemColumn{}
		onA = dataset.EqualPredicate{Column: a, Value: dataset.Int64Value(1)}
		onB = dataset.FuncPredicate{Column: b}
	)

	collect := func(p dataset.Predicate) []dataset.Column {
		var got []dataset.Column
		dataset.WalkPredicateColumn(p, func(c dataset.Column) { got = append(got, c) })
		return got
	}

	for _, tc := range []struct {
		name      string
		predicate dataset.Predicate
		want      []dataset.Column
	}{
		{"visits the column of an equal predicate", onA, []dataset.Column{a}},
		{"visits the column of a func predicate", onB, []dataset.Column{b}},
		{"visits the column of an in predicate", dataset.InPredicate{Column: a}, []dataset.Column{a}},
		{"visits the column of an in int64 ranges predicate", dataset.InInt64RangesPredicate{Column: a}, []dataset.Column{a}},
		{"visits the column of a greater than predicate", dataset.GreaterThanPredicate{Column: a}, []dataset.Column{a}},
		{"visits the column of a less than predicate", dataset.LessThanPredicate{Column: a}, []dataset.Column{a}},
		{"visits the column of a greater than or equal predicate", dataset.GreaterThanOrEqualPredicate{Column: a}, []dataset.Column{a}},
		{"visits the column of a less than or equal predicate", dataset.LessThanOrEqualPredicate{Column: a}, []dataset.Column{a}},
		{"visits both sides of an and and the inside of a not in depth-first order", dataset.AndPredicate{Left: onA, Right: dataset.NotPredicate{Inner: onB}}, []dataset.Column{a, b}},
		{"visits both sides of an or", dataset.OrPredicate{Left: onB, Right: onA}, []dataset.Column{b, a}},
		{"visits a column once for each leaf that reads it", dataset.AndPredicate{Left: onA, Right: onA}, []dataset.Column{a, a}},
		{"visits no column for a true predicate", dataset.TruePredicate{}, nil},
		{"visits no column for a false predicate", dataset.FalsePredicate{}, nil},
		{"visits no column for a nil predicate", nil, nil},
		{"skips a nil side of an and", dataset.AndPredicate{Right: onA}, []dataset.Column{a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, collect(tc.predicate))
		})
	}

	t.Run("panics on an unsupported predicate type", func(t *testing.T) {
		// Embedding gives the type the unexported method of the interface without being one of
		// the predicate types the walker knows.
		type unsupportedPredicate struct{ dataset.TruePredicate }

		require.Panics(t, func() { collect(unsupportedPredicate{}) })
	})
}

func TestNewInt64RangeSet(t *testing.T) {
	r := func(start, end int64) dataset.Int64Range { return dataset.Int64Range{Start: start, End: end} }

	for _, tc := range []struct {
		name string
		in   []dataset.Int64Range
		want []dataset.Int64Range
	}{
		{"returns no range for no range", nil, nil},
		{"sorts the ranges by start", []dataset.Int64Range{r(30, 40), r(10, 20)}, []dataset.Int64Range{r(10, 20), r(30, 40)}},
		{"merges overlapping ranges", []dataset.Int64Range{r(10, 25), r(20, 30)}, []dataset.Int64Range{r(10, 30)}},
		{"merges touching ranges", []dataset.Int64Range{r(10, 20), r(20, 30)}, []dataset.Int64Range{r(10, 30)}},
		{"merges a range that contains another", []dataset.Int64Range{r(10, 50), r(20, 30)}, []dataset.Int64Range{r(10, 50)}},
		{"keeps ranges that leave a gap", []dataset.Int64Range{r(10, 20), r(21, 30)}, []dataset.Int64Range{r(10, 20), r(21, 30)}},
		{"drops empty and inverted ranges", []dataset.Int64Range{r(10, 10), r(30, 20), r(40, 50)}, []dataset.Int64Range{r(40, 50)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, slices.Collect(dataset.NewInt64RangeSet(tc.in).Iter()))
		})
	}

	t.Run("leaves the caller's slice unchanged", func(t *testing.T) {
		in := []dataset.Int64Range{r(30, 40), r(10, 35)}
		dataset.NewInt64RangeSet(in)
		require.Equal(t, []dataset.Int64Range{r(30, 40), r(10, 35)}, in)
	})

	t.Run("holds no range in the zero value", func(t *testing.T) {
		require.Zero(t, dataset.Int64RangeSet{}.Len())
	})
}

func TestInt64RangeSetOverlaps(t *testing.T) {
	set := dataset.NewInt64RangeSet([]dataset.Int64Range{{Start: 10, End: 20}, {Start: 30, End: 40}})

	tests := []struct {
		name   string
		lo, hi int64
		want   bool
	}{
		{"an interval inside a range overlaps", 12, 15, true},
		{"an interval that starts below a range and ends inside it overlaps", 5, 12, true},
		{"an interval that starts inside a range and ends above it overlaps", 15, 25, true},
		{"an interval that holds two ranges overlaps", 0, 100, true},
		{"an interval that spans a gap between two ranges overlaps", 15, 35, true},
		{"an interval whose upper bound is the start of a range overlaps", 0, 10, true},
		{"an interval whose lower bound is the last value of a range overlaps", 19, 25, true},
		{"an interval whose upper bound is the start of the next range overlaps", 25, 30, true},
		{"a single value at the last value of a range overlaps", 39, 39, true},
		{"an interval whose lower bound is the end of a range does not overlap", 20, 25, false},
		{"an interval whose upper bound is just below a range does not overlap", 25, 29, false},
		{"an interval inside a gap does not overlap", 21, 29, false},
		{"an interval below every range does not overlap", 0, 9, false},
		{"an interval above every range does not overlap", 40, 50, false},
		{"a single value at the end of a range does not overlap", 40, 40, false},
		{"an interval that spans every int64 overlaps", math.MinInt64, math.MaxInt64, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, set.Overlaps(tc.lo, tc.hi))
		})
	}

	t.Run("an empty set overlaps no interval", func(t *testing.T) {
		require.False(t, dataset.Int64RangeSet{}.Overlaps(math.MinInt64, math.MaxInt64))
	})

	t.Run("agrees with a linear scan for seeded random ranges and intervals", func(t *testing.T) {
		const low, high = int64(-5), int64(65)

		for seed := uint64(1); seed <= 20; seed++ {
			rng := rand.New(rand.NewPCG(seed, seed))

			raw := make([]dataset.Int64Range, rng.IntN(8))
			for i := range raw {
				start := rng.Int64N(60)
				raw[i] = dataset.Int64Range{Start: start, End: start + rng.Int64N(12)}
			}
			set := dataset.NewInt64RangeSet(raw)

			for lo := low; lo < high; lo++ {
				for hi := lo; hi < high; hi++ {
					want := false
					for v := lo; v <= hi && !want; v++ {
						for _, r := range raw {
							want = want || (r.Start <= v && v < r.End)
						}
					}
					require.Equal(t, want, set.Overlaps(lo, hi), "seed %d, interval [%d, %d]", seed, lo, hi)
				}
			}
		}
	})
}

func TestMemoizedInt64RangeSet(t *testing.T) {
	orders := []struct {
		name    string
		reorder func(rng *rand.Rand, values []int64)
	}{
		{"agrees with a linear scan for ascending values", func(*rand.Rand, []int64) {}},
		{"agrees with a linear scan for descending values", func(_ *rand.Rand, values []int64) { slices.Reverse(values) }},
		{"agrees with a linear scan for shuffled values", func(rng *rand.Rand, values []int64) {
			rng.Shuffle(len(values), func(i, j int) { values[i], values[j] = values[j], values[i] })
		}},
	}
	for _, tc := range orders {
		t.Run(tc.name, func(t *testing.T) {
			for seed := uint64(1); seed <= 50; seed++ {
				rng := rand.New(rand.NewPCG(seed, seed))

				raw := make([]dataset.Int64Range, rng.IntN(40))
				for i := range raw {
					start := rng.Int64N(1000)
					raw[i] = dataset.Int64Range{Start: start, End: start + rng.Int64N(30)}
				}
				ranges := dataset.NewMemoizedInt64RangeSet(dataset.NewInt64RangeSet(raw))

				values := make([]int64, 0, 1045)
				for v := int64(-5); v < 1040; v++ {
					values = append(values, v)
				}
				tc.reorder(rng, values)

				for _, v := range values {
					want := false
					for _, r := range raw {
						want = want || (r.Start <= v && v < r.End)
					}
					require.Equal(t, want, ranges.Contains(v), "seed %d, value %d", seed, v)
				}
			}
		})
	}

	t.Run("gives the right answer at the lowest and highest int64 values", func(t *testing.T) {
		ranges := dataset.NewMemoizedInt64RangeSet(dataset.NewInt64RangeSet([]dataset.Int64Range{
			{Start: math.MinInt64, End: -10},
			{Start: 0, End: 10},
			{Start: math.MaxInt64 - 10, End: math.MaxInt64},
		}))

		tests := []struct {
			name  string
			value int64
			want  bool
		}{
			{"the lowest int64 lies in the first range", math.MinInt64, true},
			{"the last value of the first range lies in it", -11, true},
			{"the end of the first range lies outside it", -10, false},
			{"a value in the first gap lies outside every range", -1, false},
			{"the start of the second range lies in it", 0, true},
			{"the end of the second range lies outside it", 10, false},
			{"a value below the last range lies outside every range", math.MaxInt64 - 11, false},
			{"the start of the last range lies in it", math.MaxInt64 - 10, true},
			{"the last value of the last range lies in it", math.MaxInt64 - 1, true},
			{"the highest int64 lies outside every range", math.MaxInt64, false},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				// The second lookup of the same value hits the memo.
				for range 2 {
					require.Equal(t, tc.want, ranges.Contains(tc.value))
				}
			})
		}
	})
}

func TestNewConstPredicate(t *testing.T) {
	require.Equal(t, dataset.TruePredicate{}, dataset.NewConstPredicate(true))
	require.Equal(t, dataset.FalsePredicate{}, dataset.NewConstPredicate(false))
}

func TestInt64ValueSet(t *testing.T) {
	implementations := []struct {
		name   string
		newSet func(members ...int64) dataset.ValueSet
	}{
		{"plain", func(members ...int64) dataset.ValueSet { return dataset.NewInt64ValueSetOf(members...) }},
		{"memoized", func(members ...int64) dataset.ValueSet { return dataset.NewMemoizedInt64ValueSetOf(members...) }},
	}

	for _, impl := range implementations {
		t.Run(impl.name, func(t *testing.T) {
			t.Run("Size() counts a duplicate member once", func(t *testing.T) {
				set := impl.newSet(1, 3, 3, 7)
				require.Equal(t, 3, set.Size())
			})

			t.Run("Contains() returns true for every member, including the extreme values", func(t *testing.T) {
				members := []int64{math.MinInt64, -1, 0, 1, 3, math.MaxInt64}
				set := impl.newSet(members...)
				for _, member := range members {
					require.True(t, set.Contains(dataset.Int64Value(member)), "member %d", member)
				}
			})

			t.Run("Contains() returns false for a value that is not a member", func(t *testing.T) {
				set := impl.newSet(1, 3, 7)
				for _, value := range []int64{math.MinInt64, -1, 0, 2, 4, 8, math.MaxInt64} {
					require.False(t, set.Contains(dataset.Int64Value(value)), "non-member %d", value)
				}
			})

			t.Run("ContainsInt64() gives the same answer as Contains() for members, non-members and the extreme values", func(t *testing.T) {
				set := impl.newSet(math.MinInt64, 0, 3, math.MaxInt64)
				lookup, ok := set.(interface{ ContainsInt64(v int64) bool })
				require.True(t, ok)

				for _, key := range []int64{math.MinInt64, -1, 0, 0, 3, 4, 4, math.MaxInt64, 3} {
					require.Equal(t, set.Contains(dataset.Int64Value(key)), lookup.ContainsInt64(key), "key %d", key)
				}
			})

			t.Run("Iter() yields every member once", func(t *testing.T) {
				set := impl.newSet(7, 1, 3, 3)

				var got []int64
				for value := range set.Iter() {
					got = append(got, value.Int64())
				}
				slices.Sort(got)
				require.Equal(t, []int64{1, 3, 7}, got)
			})

			t.Run("Size() is 0 and Contains() returns false on an empty set, zero included", func(t *testing.T) {
				set := impl.newSet()
				require.Equal(t, 0, set.Size())
				require.False(t, set.Contains(dataset.Int64Value(0)))
				require.False(t, set.Contains(dataset.Int64Value(5)))
			})

			t.Run("Contains() returns true for zero on the first lookup when the set holds zero", func(t *testing.T) {
				set := impl.newSet(0)
				require.True(t, set.Contains(dataset.Int64Value(0)))
			})

			t.Run("Contains() returns false for zero on the first lookup when the set lacks zero", func(t *testing.T) {
				set := impl.newSet(5)
				require.False(t, set.Contains(dataset.Int64Value(0)))
			})
		})
	}
}

func TestMemoizedInt64ValueSet(t *testing.T) {
	t.Run("Contains() returns the same answers as the plain set for lookups with runs, alternation and absent keys", func(t *testing.T) {
		plain := dataset.NewInt64ValueSetOf(1, 3, 7)
		memoized := dataset.NewMemoizedInt64ValueSetOf(1, 3, 7)

		for i, key := range []int64{7, 7, 7, 2, 2, 2, 1, 3, 1, 3, 0, 0, 7, 9, 9, 7, 7} {
			value := dataset.Int64Value(key)
			require.Equal(t, plain.Contains(value), memoized.Contains(value), "lookup %d of key %d", i, key)
		}
	})

	t.Run("Contains() returns the same answers as the plain set for random lookups in runs of 1 to 100", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(1, 2))

		var members []int64
		for range 200 {
			members = append(members, rng.Int64N(500))
		}
		plain := dataset.NewInt64ValueSetOf(members...)
		memoized := dataset.NewMemoizedInt64ValueSetOf(members...)

		for lookups := 0; lookups < 100_000; {
			value := dataset.Int64Value(rng.Int64N(1000) - 250)
			for range 1 + rng.IntN(100) {
				require.Equal(t, plain.Contains(value), memoized.Contains(value), "lookup %d of key %d", lookups, value.Int64())
				lookups++
			}
		}
	})

	t.Run("Contains() repeats a negative answer for a repeated absent key", func(t *testing.T) {
		set := dataset.NewMemoizedInt64ValueSetOf(1, 3)
		for range 3 {
			require.False(t, set.Contains(dataset.Int64Value(2)))
		}
	})

	t.Run("Contains() replaces the cached answer when the key changes between a member and a non-member", func(t *testing.T) {
		set := dataset.NewMemoizedInt64ValueSetOf(1, 3)
		require.True(t, set.Contains(dataset.Int64Value(1)))
		require.False(t, set.Contains(dataset.Int64Value(2)))
		require.True(t, set.Contains(dataset.Int64Value(3)))
		require.True(t, set.Contains(dataset.Int64Value(1)))
	})

	t.Run("Iter() and Size() keep every member after Contains() lookups", func(t *testing.T) {
		set := dataset.NewMemoizedInt64ValueSetOf(1, 3)
		set.Contains(dataset.Int64Value(1))
		set.Contains(dataset.Int64Value(2))

		var got []int64
		for value := range set.Iter() {
			got = append(got, value.Int64())
		}
		slices.Sort(got)
		require.Equal(t, []int64{1, 3}, got)
		require.Equal(t, 2, set.Size())
	})
}

func BenchmarkInt64ValueSet_Contains(b *testing.B) {
	const (
		setSize     = 200
		lookupCount = 4096
	)

	// The members are the even numbers below twice the set size. Lookups cover every number
	// below that bound, so half of them hit.
	members := make([]int64, 0, setSize)
	for i := range setSize {
		members = append(members, int64(2*i))
	}

	sets := []struct {
		name string
		set  dataset.ValueSet
	}{
		{"plain", dataset.NewInt64ValueSetOf(members...)},
		{"memoized", dataset.NewMemoizedInt64ValueSetOf(members...)},
	}

	for _, runLength := range []int{1, 2, 8, 64, 1000} {
		lookups := make([]dataset.Value, lookupCount)
		for i := range lookups {
			lookups[i] = dataset.Int64Value(int64((i / runLength) % (2 * setSize)))
		}

		for _, s := range sets {
			b.Run(fmt.Sprintf("%s/run=%d", s.name, runLength), func(b *testing.B) {
				var hits int
				for b.Loop() {
					for _, value := range lookups {
						if s.set.Contains(value) {
							hits++
						}
					}
				}
				b.ReportMetric(float64(hits)/float64(b.N), "hits/op")
			})
		}
	}
}
