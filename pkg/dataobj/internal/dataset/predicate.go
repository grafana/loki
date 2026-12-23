package dataset

import (
	"cmp"
	"fmt"
	"iter"
	"math"
	"slices"
	"unsafe"

	"github.com/grafana/loki/v3/pkg/columnar"
)

// Predicate is an expression used to filter rows in a [RowReader].
type Predicate interface{ isPredicate() }

// Suppported predicates..
type (
	// An AndPredicate is a [Predicate] which asserts that a row may only be
	// included if both the Left and Right Predicate are true.
	AndPredicate struct{ Left, Right Predicate }

	// An OrPredicate is a [Predicate] which asserts that a row may only be
	// included if either the Left or Right Predicate are true.
	OrPredicate struct{ Left, Right Predicate }

	// A NotePredicate is a [Predicate] which asserts that a row may only be
	// included if the inner Predicate is false.
	NotPredicate struct{ Inner Predicate }

	// TruePredicate is a [Predicate] which always returns true.
	TruePredicate struct{}

	// FalsePredicate is a [Predicate] which always returns false.
	FalsePredicate struct{}

	// An EqualPredicate is a [Predicate] which asserts that a row may only be
	// included if the Value of the Column is equal to the Value.
	EqualPredicate struct {
		Column Column // Column to check.
		Value  Value  // Value to check equality for.
	}

	// An InPredicate is a [Predicate] which asserts that a row may only be
	// included if the Value of the Column is present in the provided Values.
	InPredicate struct {
		Column Column   // Column to check.
		Values ValueSet // Set of values to check.
	}

	// An InInt64RangesPredicate is a [Predicate] which asserts that a row may only be
	// included if the int64 Value of the Column lies in one of the Ranges. A
	// null never lies in a range.
	//
	// The Column must have the int64 physical type.
	InInt64RangesPredicate struct {
		Column Column        // Column to check.
		Ranges Int64RangeSet // Ranges the value must lie in.
	}

	// A GreaterThanPredicate is a [Predicate] which asserts that a row may only
	// be included if the Value of the Column is greater than the provided Value.
	GreaterThanPredicate struct {
		Column Column // Column to check.
		Value  Value  // Value for which rows in Column must be greater than.
	}

	// A LessThanPredicate is a [Predicate] which asserts that a row may only be
	// included if the Value of the Column is less than the provided Value.
	LessThanPredicate struct {
		Column Column // Column to check.
		Value  Value  // Value for which rows in Column must be less than.
	}

	// A GreaterThanOrEqualPredicate is a [Predicate] which asserts that a row may
	// only be included if the Value of the Column is greater than or equal to the
	// provided Value.
	//
	// A null in Column passes this predicate only when Value is nil or an empty
	// binary value.
	GreaterThanOrEqualPredicate struct {
		Column Column // Column to check.
		Value  Value  // Value for which rows in Column must be greater than or equal to.
	}

	// A LessThanOrEqualPredicate is a [Predicate] which asserts that a row may
	// only be included if the Value of the Column is less than or equal to the
	// provided Value.
	//
	// A null in Column is less than every Value, except nil and an empty binary
	// Value, which it equals. So a null passes this predicate for every Value.
	LessThanOrEqualPredicate struct {
		Column Column // Column to check.
		Value  Value  // Value for which rows in Column must be less than or equal to.
	}

	// ContainsFilter describes a case-sensitive byte search. Negate inverts its result.
	// A null value has the same result as an empty value.
	ContainsFilter struct {
		Pattern []byte
		Negate  bool
	}

	// FuncPredicate is a [Predicate] which asserts that a row may only be
	// included if the Value of the Column passes the Keep function.
	//
	// Instances of FuncPredicate are ineligible for page filtering and should
	// only be used when there isn't a more explicit Predicate implementation.
	FuncPredicate struct {
		Column Column // Column to check.

		// Contains is optional. When set, the conjunction of these filters must
		// give the same answer as Keep. Encodings can use it to skip decoding.
		Contains []ContainsFilter

		// Keep is invoked with the column and value pair to check. Keep is given
		// the Column instance to allow for reusing the same function across
		// multiple columns, if necessary.
		//
		// Keep must give the same answer for equal inputs. A page can reuse the
		// result for repeated values. Keep must not modify or retain the value.
		//
		// Keep gets a nil Value for a null value. If KeepBatch is set, Keep must treat a nil and
		// an empty value alike, because KeepBatch sees a null value as an empty value.
		Keep func(column Column, value Value) bool

		// KeepBatch is optional. It tests an array of values of a binary column at once.
		// It appends to dstIndexes the index in values of every value that Keep keeps, in ascending
		// order with no repeat, and returns the result. values holds a null value as an empty
		// value.
		//
		// KeepBatch must give the same result as Keep on every value that the reader needs to test.
		//
		// [RowReader.ReadRecordBatch] can use KeepBatch on decoded binary arrays.
		// [RowReader.Read], the decoded fallback and some encoded filters use Keep,
		// so Keep must always be set. Other encoded filters use Contains instead.
		//
		// values can also hold values that the reader does not need to test. KeepBatch can keep or
		// drop them. The reader drops their indexes, but all indexes must still be in range and
		// ascending with no repeat.
		//
		// KeepBatch must not retain values or dstIndexes after the call, and must not modify
		// values. It must be safe for concurrent use.
		KeepBatch func(column Column, values *columnar.UTF8, dstIndexes []int32) []int32
	}
)

// Int64Range is the half-open interval [Start, End) of int64 values.
type Int64Range struct{ Start, End int64 }

// An Int64RangeSet is a set of int64 values, held as sorted half-open ranges
// that do not overlap or touch. The zero value is the empty set.
//
// An Int64RangeSet is immutable, so predicates and readers can share one.
type Int64RangeSet struct {
	ranges []Int64Range // Sorted by start. No range is empty.
}

// NewInt64RangeSet returns the set of the values that lie in any of ranges. It
// sorts the ranges, merges the ones that overlap or touch, and drops the empty
// or inverted ones. It does not modify ranges.
func NewInt64RangeSet(ranges []Int64Range) Int64RangeSet {
	sorted := make([]Int64Range, 0, len(ranges))
	for _, r := range ranges {
		if r.Start < r.End {
			sorted = append(sorted, r)
		}
	}
	slices.SortFunc(sorted, func(a, b Int64Range) int {
		if a.Start != b.Start {
			return cmp.Compare(a.Start, b.Start)
		}
		return cmp.Compare(a.End, b.End)
	})

	merged := sorted[:0]
	for _, r := range sorted {
		if last := len(merged) - 1; last >= 0 && r.Start <= merged[last].End {
			merged[last].End = max(merged[last].End, r.End)
			continue
		}
		merged = append(merged, r)
	}
	return Int64RangeSet{ranges: merged}
}

// Len returns the number of ranges in the set.
func (s Int64RangeSet) Len() int { return len(s.ranges) }

// Iter returns the ranges of the set in ascending order.
func (s Int64RangeSet) Iter() iter.Seq[Int64Range] { return slices.Values(s.ranges) }

// find returns the index of the first range that ends after v. ok is true
// when that range also starts at or before v, so it holds v. index is s.Len()
// when every range ends at or before v.
func (s Int64RangeSet) find(v int64) (index int, ok bool) {
	lo, hi := 0, len(s.ranges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if s.ranges[mid].End > v {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo, lo < len(s.ranges) && s.ranges[lo].Start <= v
}

// Overlaps reports whether the set holds a value in the closed interval
// [lo, hi].
func (s Int64RangeSet) Overlaps(lo, hi int64) bool {
	// The first range that ends after lo is the earliest one that can overlap
	// the interval. The ranges after it start later, so they overlap the
	// interval only if this one does.
	index, ok := s.find(lo)
	if ok {
		return true
	}
	return index < len(s.ranges) && s.ranges[index].Start <= hi
}

// MemoizedInt64RangeSet tests int64 values against an [Int64RangeSet]. It
// remembers the interval around the last value it tested. Every value in that
// interval has the same answer, because the interval is either one range or the
// gap between two ranges.
//
// Rows that come in timestamp order stay in one interval for a run of rows.
// The memo lets such a run skip the binary search. A value outside the memo
// interval pays for the search and the memo update.
//
// A MemoizedInt64RangeSet is not safe for concurrent use.
type MemoizedInt64RangeSet struct {
	set Int64RangeSet

	// A value v lies in the memo interval when uint64(v)-memoStart < memoWidth.
	// One unsigned comparison covers both bounds, and it also works for an
	// interval that spans most of the int64 values. The zero values are an
	// empty interval, so the first lookup always misses.
	memoStart  uint64
	memoWidth  uint64
	memoResult bool // Whether the values in the memo interval lie in a range.
}

// NewMemoizedInt64RangeSet returns a [MemoizedInt64RangeSet] that tests values
// against set.
func NewMemoizedInt64RangeSet(set Int64RangeSet) *MemoizedInt64RangeSet {
	return &MemoizedInt64RangeSet{set: set}
}

// Contains reports whether v lies in one of the ranges of the set.
func (m *MemoizedInt64RangeSet) Contains(v int64) bool {
	if uint64(v)-m.memoStart < m.memoWidth {
		return m.memoResult
	}
	return m.search(v)
}

// search looks for v in the set and remembers the interval that holds v.
//
// The first and last gap reach math.MinInt64 and math.MaxInt64. The interval
// excludes its upper bound, so math.MaxInt64 never hits the memo. It still gets
// the right answer from the search.
func (m *MemoizedInt64RangeSet) search(v int64) bool {
	ranges := m.set.ranges
	index, ok := m.set.find(v)

	var start, end int64
	if ok {
		start, end = ranges[index].Start, ranges[index].End
	} else {
		start, end = math.MinInt64, math.MaxInt64
		if index > 0 {
			start = ranges[index-1].End
		}
		if index < len(ranges) {
			end = ranges[index].Start
		}
	}

	m.memoStart, m.memoWidth, m.memoResult = uint64(start), uint64(end)-uint64(start), ok
	return ok
}

// NewConstPredicate returns a [TruePredicate] when keep is true and a [FalsePredicate]
// otherwise.
func NewConstPredicate(keep bool) Predicate {
	if keep {
		return TruePredicate{}
	}
	return FalsePredicate{}
}

// IsConstPredicate reports whether p always evaluates the same way, and what it evaluates
// to. A nil predicate keeps every row.
func IsConstPredicate(p Predicate) (keep, ok bool) {
	switch p.(type) {
	case nil, TruePredicate:
		return true, true
	case FalsePredicate:
		return false, true
	}
	return false, false
}

func (AndPredicate) isPredicate()                {}
func (OrPredicate) isPredicate()                 {}
func (NotPredicate) isPredicate()                {}
func (TruePredicate) isPredicate()               {}
func (FalsePredicate) isPredicate()              {}
func (EqualPredicate) isPredicate()              {}
func (InPredicate) isPredicate()                 {}
func (InInt64RangesPredicate) isPredicate()      {}
func (GreaterThanPredicate) isPredicate()        {}
func (LessThanPredicate) isPredicate()           {}
func (GreaterThanOrEqualPredicate) isPredicate() {}
func (LessThanOrEqualPredicate) isPredicate()    {}
func (FuncPredicate) isPredicate()               {}

// WalkPredicate traverses a predicate in depth-first order: it starts by
// calling fn(p). If fn(p) returns true, WalkPredicate is invoked recursively
// with fn for each of the non-nil children of p, followed by a call of
// fn(nil).
func WalkPredicate(p Predicate, fn func(p Predicate) bool) {
	if p == nil || !fn(p) {
		return
	}

	switch p := p.(type) {
	case AndPredicate:
		WalkPredicate(p.Left, fn)
		WalkPredicate(p.Right, fn)

	case OrPredicate:
		WalkPredicate(p.Left, fn)
		WalkPredicate(p.Right, fn)

	case NotPredicate:
		WalkPredicate(p.Inner, fn)

	case TruePredicate: // No children.
	case FalsePredicate: // No children.
	case EqualPredicate: // No children.
	case InPredicate: // No children.
	case InInt64RangesPredicate: // No children.
	case GreaterThanPredicate: // No children.
	case LessThanPredicate: // No children.
	case GreaterThanOrEqualPredicate: // No children.
	case LessThanOrEqualPredicate: // No children.
	case FuncPredicate: // No children.

	default:
		panic(fmt.Sprintf("dataset.WalkPredicate: unsupported predicate type %T", p))
	}

	fn(nil)
}

// WalkPredicateColumn calls fn with the column of every leaf predicate in p, in the depth-first
// order of [WalkPredicate]. A column that several leaves read comes up once for each of them.
//
// WalkPredicateColumn panics on a predicate type it does not support.
func WalkPredicateColumn(p Predicate, fn func(Column)) {
	WalkPredicate(p, func(p Predicate) bool {
		switch p := p.(type) {
		case EqualPredicate:
			fn(p.Column)
		case InPredicate:
			fn(p.Column)
		case InInt64RangesPredicate:
			fn(p.Column)
		case GreaterThanPredicate:
			fn(p.Column)
		case LessThanPredicate:
			fn(p.Column)
		case GreaterThanOrEqualPredicate:
			fn(p.Column)
		case LessThanOrEqualPredicate:
			fn(p.Column)
		case FuncPredicate:
			fn(p.Column)
		case AndPredicate, OrPredicate, NotPredicate, TruePredicate, FalsePredicate, nil:
			// No columns to process.
		default:
			panic(fmt.Sprintf("dataset.WalkPredicateColumn: unsupported predicate type %T", p))
		}
		return true
	})
}

// ValueSet is a set of [Value]s of one physical type.
//
// The methods of a ValueSet are safe for concurrent use, unless the
// implementation says otherwise. [MemoizedInt64Set] is not.
type ValueSet interface {
	Contains(value Value) bool
	Iter() iter.Seq[Value]
	Size() int
}

type Int64Set struct {
	values map[int64]Value
}

func NewInt64ValueSet(values []Value) Int64Set {
	valuesMap := make(map[int64]Value, len(values))
	for _, v := range values {
		valuesMap[v.Int64()] = v
	}
	return Int64Set{
		values: valuesMap,
	}
}

// NewInt64ValueSetOf returns an [Int64Set] that holds the given members. It is
// [NewInt64ValueSet] for callers that have plain int64 values.
func NewInt64ValueSetOf(members ...int64) Int64Set {
	valuesMap := make(map[int64]Value, len(members))
	for _, m := range members {
		valuesMap[m] = Int64Value(m)
	}
	return Int64Set{
		values: valuesMap,
	}
}

func (s Int64Set) Contains(value Value) bool {
	return s.ContainsInt64(value.Int64())
}

// ContainsInt64 reports whether the set holds v. It tests an int64 without a
// [Value].
func (s Int64Set) ContainsInt64(v int64) bool {
	_, ok := s.values[v]
	return ok
}

func (s Int64Set) Iter() iter.Seq[Value] {
	return func(yield func(v Value) bool) {
		for _, v := range s.values {
			ok := yield(v)
			if !ok {
				return
			}
		}
	}
}

func (s Int64Set) Size() int {
	return len(s.values)
}

// MemoizedInt64Set is an int64 [ValueSet] that caches the result of its last
// Contains call.
//
// A lookup of the same value as the previous one skips the map access. This
// pays off when lookups come in runs, as in the stream ID column of a logs
// section, which keeps the rows of one stream together. A lookup that changes
// the value costs one extra comparison.
//
// Contains writes the cache without synchronization, so a MemoizedInt64Set is
// not safe for concurrent use. Use one set per reader.
type MemoizedInt64Set struct {
	set Int64Set

	// lastKey and lastResult hold the last answer: lastResult reports whether
	// set contains lastKey. The constructor seeds the pair, so it is a true
	// answer before the first lookup too.
	lastKey    int64
	lastResult bool
}

// NewMemoizedInt64ValueSet returns a [MemoizedInt64Set] that holds values. Use
// [NewInt64ValueSet] when the value set is accessed concurrently or lookups
// rarely repeat.
func NewMemoizedInt64ValueSet(values []Value) *MemoizedInt64Set {
	return newMemoizedInt64Set(NewInt64ValueSet(values))
}

// NewMemoizedInt64ValueSetOf returns a [MemoizedInt64Set] that holds the given
// members. It is [NewMemoizedInt64ValueSet] for callers that have plain int64
// values.
func NewMemoizedInt64ValueSetOf(members ...int64) *MemoizedInt64Set {
	return newMemoizedInt64Set(NewInt64ValueSetOf(members...))
}

func newMemoizedInt64Set(set Int64Set) *MemoizedInt64Set {
	_, seedResult := set.values[0]
	return &MemoizedInt64Set{set: set, lastResult: seedResult}
}

func (s *MemoizedInt64Set) Contains(value Value) bool {
	return s.ContainsInt64(value.Int64())
}

// ContainsInt64 reports whether the set holds key. It tests an int64 without a
// [Value]. It remembers the last key and its result, so it is not safe for
// concurrent use.
func (s *MemoizedInt64Set) ContainsInt64(key int64) bool {
	if key != s.lastKey {
		_, s.lastResult = s.set.values[key]
		s.lastKey = key
	}
	return s.lastResult
}

func (s *MemoizedInt64Set) Iter() iter.Seq[Value] {
	return s.set.Iter()
}

func (s *MemoizedInt64Set) Size() int {
	return s.set.Size()
}

type Uint64ValueSet struct {
	values map[uint64]Value
}

func NewUint64ValueSet(values []Value) Uint64ValueSet {
	valuesMap := make(map[uint64]Value, len(values))
	for _, v := range values {
		valuesMap[v.Uint64()] = v
	}
	return Uint64ValueSet{
		values: valuesMap,
	}
}

func (s Uint64ValueSet) Contains(value Value) bool {
	_, ok := s.values[value.Uint64()]
	return ok
}

func (s Uint64ValueSet) Iter() iter.Seq[Value] {
	return func(yield func(v Value) bool) {
		for _, v := range s.values {
			ok := yield(v)
			if !ok {
				return
			}
		}
	}
}

func (s Uint64ValueSet) Size() int {
	return len(s.values)
}

type BinaryValueSet struct {
	values map[string]Value
}

func NewBinaryValueSet(values []Value) BinaryValueSet {
	valuesMap := make(map[string]Value, len(values))
	for _, v := range values {
		valuesMap[unsafeString(v.Binary())] = v
	}
	return BinaryValueSet{
		values: valuesMap,
	}
}

func (s BinaryValueSet) Contains(value Value) bool {
	_, ok := s.values[unsafeString(value.Binary())]
	return ok
}

func (s BinaryValueSet) Iter() iter.Seq[Value] {
	return func(yield func(v Value) bool) {
		for _, v := range s.values {
			ok := yield(v)
			if !ok {
				return
			}
		}
	}
}

func (s BinaryValueSet) Size() int {
	return len(s.values)
}

func unsafeString(in []byte) string {
	return unsafe.String(unsafe.SliceData(in), len(in))
}
