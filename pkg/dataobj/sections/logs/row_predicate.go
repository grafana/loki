package logs

import (
	"math"
	"time"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
)

// RowPredicate is an expression used to filter rows in a data object.
type RowPredicate interface {
	isRowPredicate()
}

// Supported predicates.
type (
	// An AndRowPredicate is a RowPredicate which requires both its Left and
	// Right predicate to be true.
	AndRowPredicate struct{ Left, Right RowPredicate }

	// An OrRowPredicate is a RowPredicate which requires either its Left or
	// Right predicate to be true.
	OrRowPredicate struct{ Left, Right RowPredicate }

	// A NotRowPredicate is a RowPredicate which requires its Inner predicate to
	// be false.
	NotRowPredicate struct{ Inner RowPredicate }

	// A TimeRangeRowPredicate is a RowPredicate which requires the timestamp of
	// the entry to be within the range of StartTime and EndTime.
	TimeRangeRowPredicate struct {
		StartTime, EndTime time.Time
		IncludeStart       bool // Whether StartTime is inclusive.
		IncludeEnd         bool // Whether EndTime is inclusive.
	}

	// A TimeRangesRowPredicate is a RowPredicate which requires the timestamp of
	// the entry to lie in one of several half-open time ranges. Build it with
	// [NewTimeRangesRowPredicate].
	//
	// A predicate with no range keeps no entry. That differs from having no
	// predicate, which keeps every entry.
	//
	// Readers share the normalized ranges and never modify them, so one
	// predicate can serve every reader of a query.
	TimeRangesRowPredicate struct {
		ranges dataset.Int64RangeSet // Unix nanoseconds.
	}

	// A LogMessageFilterRowPredicate is a RowPredicate that requires the log
	// message of the entry to pass a Keep function.
	LogMessageFilterRowPredicate struct {
		// Keep receives a nil line when the entry has no message value. The slice
		// belongs to the reader and is valid only during the call, so Keep must not
		// retain, modify, or append to it. Reads of one query can call the same Keep
		// at the same time, so it must be safe for concurrent use.
		Keep func(line []byte) bool

		// KeepBatch is optional. It tests a batch of lines at once. This saves a Keep call for each
		// row. [RowReader.ReadRecordBatch] can call KeepBatch. [RowReader.Read] calls only Keep. The
		// reader also calls Keep when the section has no message column, so Keep must always be set.
		//
		// Line i is data[offsets[i]:offsets[i+1]]. An entry with no message is an empty line, and
		// Keep gets a nil line for it, so Keep must treat a nil and an empty line alike. Lines have
		// no separator, offsets can start after 0, and data can hold bytes that belong to no line.
		//
		// KeepBatch appends to dstIndexes the index of every line that Keep keeps, in ascending
		// order with no repeat, and returns the result. It must give the same result as Keep on
		// every line.
		//
		// The arguments belong to the reader and are valid only during the call. KeepBatch must
		// not retain data, offsets or dstIndexes, and must not modify data or offsets. Like Keep,
		// it must be safe for concurrent use.
		KeepBatch func(data []byte, offsets []int32, dstIndexes []int32) []int32

		// Contains is optional. When set, a line passes Keep exactly when it
		// passes every filter in Contains. A reader can then test an encoded line
		// without decoding it, and trusts Contains instead of Keep. Leave it nil
		// when Keep is not such a conjunction.
		Contains []LogMessageContains
	}

	// LogMessageContains tests a case-sensitive byte pattern, optionally negated.
	LogMessageContains = dataset.ContainsFilter

	// A MetadataMatcherRowPredicate is a RowPredicate that requires a metadata
	// key named Key to exist with a value of Value.
	MetadataMatcherRowPredicate struct{ Key, Value string }

	// A MetadataFilterRowPredicate is a RowPredicate that requires that metadata
	// with the provided key pass a Keep function.
	//
	// The key is provided to the keep function to allow the same function to be
	// used for multiple filter predicates.
	//
	// Uses of MetadataFilterRowPredicate are not eligible for page filtering and
	// should only be used when a condition cannot be expressed by other basic
	// predicates.
	MetadataFilterRowPredicate struct {
		Key  string
		Keep func(key, value string) bool
	}
)

func (AndRowPredicate) isRowPredicate()              {}
func (OrRowPredicate) isRowPredicate()               {}
func (NotRowPredicate) isRowPredicate()              {}
func (TimeRangeRowPredicate) isRowPredicate()        {}
func (TimeRangesRowPredicate) isRowPredicate()       {}
func (MetadataMatcherRowPredicate) isRowPredicate()  {}
func (MetadataFilterRowPredicate) isRowPredicate()   {}
func (LogMessageFilterRowPredicate) isRowPredicate() {}

// TimeRange is the half-open time range [Start, End).
type TimeRange struct{ Start, End time.Time }

// NewTimeRangesRowPredicate returns a [TimeRangesRowPredicate] for ranges.
//
// A time that int64 nanoseconds cannot represent (before the year 1678 or
// after the year 2262) clamps to the nearest representable time.
func NewTimeRangesRowPredicate(ranges []TimeRange) TimeRangesRowPredicate {
	nanos := make([]dataset.Int64Range, len(ranges))
	for i, r := range ranges {
		nanos[i] = dataset.Int64Range{Start: clampedUnixNano(r.Start), End: clampedUnixNano(r.End)}
	}
	return TimeRangesRowPredicate{ranges: dataset.NewInt64RangeSet(nanos)}
}

// clampedUnixNano is like [time.Time.UnixNano], but returns the nearest int64
// bound for a time outside the int64 nanosecond range, where UnixNano is
// undefined.
func clampedUnixNano(t time.Time) int64 {
	switch {
	case t.Before(time.Unix(0, math.MinInt64)):
		return math.MinInt64
	case t.After(time.Unix(0, math.MaxInt64)):
		return math.MaxInt64
	default:
		return t.UnixNano()
	}
}
