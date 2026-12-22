package streams

import (
	"time"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
)

type (
	// RowPredicate is an expression used to filter rows in a data object.
	RowPredicate interface{ isRowPredicate() }
)

// Supported predicates.
type (
	// An AndRowPredicate is a RowPredicate which requires both its Left and
	// Right
	// predicate to be true.
	AndRowPredicate struct{ Left, Right RowPredicate }

	// An OrRowPredicate is a RowPredicate which requires either its Left or
	// Right predicate to be true.
	OrRowPredicate struct{ Left, Right RowPredicate }

	// A NotRowPredicate is a RowPredicate which requires its Inner predicate to be
	// false.
	NotRowPredicate struct{ Inner RowPredicate }

	// A TimeRangeRowPredicate is a RowPredicate which requires the timestamp of
	// the entry to be within the range of StartTime and EndTime.
	TimeRangeRowPredicate struct {
		StartTime, EndTime time.Time
		IncludeStart       bool // Whether StartTime is inclusive.
		IncludeEnd         bool // Whether EndTime is inclusive.
	}

	// A ShardBucketRangeRowPredicate is a RowPredicate which requires a stream's shard
	// bucket to be within the range [From, To], both ends inclusive.
	//
	// A section that carries no shard-bucket column matches no stream, as for any other
	// predicate whose column is absent.
	ShardBucketRangeRowPredicate struct{ From, To uint64 }

	// A ShardBucketRangesRowPredicate is a RowPredicate which requires a stream's shard
	// bucket to be within one of its ranges. A range includes both its ends.
	//
	// It matches no stream when no range holds a bucket or when the section carries no
	// shard-bucket column.
	ShardBucketRangesRowPredicate struct{ ranges dataset.Int64RangeSet }

	// A LabelMatcherRowPredicate is a RowPredicate which requires a label named
	// Name to exist with a value of Value.
	LabelMatcherRowPredicate struct{ Name, Value string }

	// A LabelFilterRowPredicate is a RowPredicate that requires that labels with
	// the provided name pass a Keep function.
	//
	// The name is provided to the keep function to allow the same function to
	// be used for multiple filter predicates.
	//
	// Uses of LabelFilterRowPredicate are not eligible for page filtering and
	// should only be used when a condition cannot be expressed by other basic
	// predicates.
	LabelFilterRowPredicate struct {
		Name string
		Keep func(name, value string) bool
	}
)

func (AndRowPredicate) isRowPredicate()               {}
func (OrRowPredicate) isRowPredicate()                {}
func (NotRowPredicate) isRowPredicate()               {}
func (TimeRangeRowPredicate) isRowPredicate()         {}
func (ShardBucketRangeRowPredicate) isRowPredicate()  {}
func (ShardBucketRangesRowPredicate) isRowPredicate() {}
func (LabelMatcherRowPredicate) isRowPredicate()      {}
func (LabelFilterRowPredicate) isRowPredicate()       {}

// BucketRange is the inclusive range [From, To] of shard buckets. A range with From
// above To holds no bucket.
type BucketRange struct{ From, To uint32 }

// NewShardBucketRangesRowPredicate returns a [ShardBucketRangesRowPredicate] that matches
// the streams whose shard bucket lies in any of ranges. The ranges can overlap and come in
// any order.
func NewShardBucketRangesRowPredicate(ranges []BucketRange) ShardBucketRangesRowPredicate {
	buckets := make([]dataset.Int64Range, len(ranges))
	for i, r := range ranges {
		// Int64Range is half-open, so End is To+1. The sum cannot overflow an int64
		// because To is a uint32.
		buckets[i] = dataset.Int64Range{Start: int64(r.From), End: int64(r.To) + 1}
	}
	return ShardBucketRangesRowPredicate{ranges: dataset.NewInt64RangeSet(buckets)}
}
