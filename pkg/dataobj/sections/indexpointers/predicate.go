package indexpointers

import (
	"time"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
)

// Predicate is an expression used to filter column values in a [Reader].
//
// A [dataset.Value] in a predicate must have the physical type of its Column.
// The min and max timestamp columns hold an int64 in Unix nanoseconds.
type Predicate interface{ isPredicate() }

// Supported predicates.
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
		Column *Column       // Column to check.
		Value  dataset.Value // Value to check equality for.
	}

	// An InPredicate is a [Predicate] which asserts that a row may only be
	// included if the Value of the Column is present in the provided Values.
	InPredicate struct {
		Column *Column         // Column to check.
		Values []dataset.Value // Values to check for inclusion.
	}

	// A GreaterThanPredicate is a [Predicate] which asserts that a row may only
	// be included if the Value of the Column is greater than the provided Value.
	GreaterThanPredicate struct {
		Column *Column       // Column to check.
		Value  dataset.Value // Value for which rows in Column must be greater than.
	}

	// A LessThanPredicate is a [Predicate] which asserts that a row may only be
	// included if the Value of the Column is less than the provided Value.
	LessThanPredicate struct {
		Column *Column       // Column to check.
		Value  dataset.Value // Value for which rows in Column must be less than.
	}

	// FuncPredicate is a [Predicate] which asserts that a row may only be
	// included if the Value of the Column passes the Keep function.
	//
	// Instances of FuncPredicate are ineligible for page filtering and should
	// only be used when there isn't a more explicit Predicate implementation.
	FuncPredicate struct {
		Column *Column // Column to check.

		// Keep is invoked with the column and value pair to check. Keep is given
		// the Column instance to allow for reusing the same function across
		// multiple columns, if necessary.
		//
		// value has the physical type of Column. It is nil when the row holds a null.
		// The typed accessors of [dataset.Value] panic on a nil Value.
		//
		// If Keep returns true, the row is kept.
		Keep func(column *Column, value dataset.Value) bool
	}
)

func (AndPredicate) isPredicate()         {}
func (OrPredicate) isPredicate()          {}
func (NotPredicate) isPredicate()         {}
func (TruePredicate) isPredicate()        {}
func (FalsePredicate) isPredicate()       {}
func (EqualPredicate) isPredicate()       {}
func (InPredicate) isPredicate()          {}
func (GreaterThanPredicate) isPredicate() {}
func (LessThanPredicate) isPredicate()    {}
func (FuncPredicate) isPredicate()        {}

// walkPredicate traverses a predicate in depth-first order: it starts by
// calling fn(p). If fn(p) returns true, walkPredicate is invoked recursively
// with fn for each of the non-nil children of p, followed by a call of
// fn(nil).
func walkPredicate(p Predicate, fn func(Predicate) bool) {
	if p == nil || !fn(p) {
		return
	}

	switch p := p.(type) {
	case AndPredicate:
		walkPredicate(p.Left, fn)
		walkPredicate(p.Right, fn)

	case OrPredicate:
		walkPredicate(p.Left, fn)
		walkPredicate(p.Right, fn)

	case NotPredicate:
		walkPredicate(p.Inner, fn)

	case TruePredicate: // No children.
	case FalsePredicate: // No children.
	case EqualPredicate: // No children.
	case InPredicate: // No children.
	case GreaterThanPredicate: // No children.
	case LessThanPredicate: // No children.
	case FuncPredicate: // No children.

	default:
		panic("streams.walkPredicate: unsupported predicate type")
	}

	fn(nil)
}

// WhereTimeRangeOverlapsWith returns a [Predicate] that keeps a row when its
// time range [colMinTimestamp, colMaxTimestamp] overlaps [start, end]. Both
// ranges are closed: a row whose maximum equals start, or whose minimum equals
// end, is kept.
//
// start and end must be between the years 1678 and 2262. An int64 count of
// Unix nanoseconds cannot hold a time outside this range.
func WhereTimeRangeOverlapsWith(
	colMinTimestamp *Column,
	colMaxTimestamp *Column,
	start time.Time,
	end time.Time,
) Predicate {
	startValue := dataset.Int64Value(start.UnixNano())
	endValue := dataset.Int64Value(end.UnixNano())

	return AndPredicate{
		Left: OrPredicate{
			Left: EqualPredicate{
				Column: colMaxTimestamp,
				Value:  startValue,
			},
			Right: GreaterThanPredicate{
				Column: colMaxTimestamp,
				Value:  startValue,
			},
		},
		Right: OrPredicate{
			Left: EqualPredicate{
				Column: colMinTimestamp,
				Value:  endValue,
			},
			Right: LessThanPredicate{
				Column: colMinTimestamp,
				Value:  endValue,
			},
		},
	}
}
