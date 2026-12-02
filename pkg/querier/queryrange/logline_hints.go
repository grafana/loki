package queryrange

import (
	"context"
	"time"

	"github.com/grafana/loki/v3/pkg/logproto"
)

type loglineHintLookupKey struct{}

// LoglineHintResult is what a live hint lookup tells the query size limiter.
// The limiter counts the bytes the filter will still let queriers read.
type LoglineHintResult struct {
	// Ranges filters index stats. Nil leaves the unfiltered estimate in place.
	// An empty set matches no stored chunk.
	Ranges *logproto.HintTimeRanges
	// IngesterCutoff is the filter's ingester boundary. A sub-request whose
	// read end is after it is scanned in full, including the store data before
	// it. The prefetch sets this to the query's read end when
	// query_ingesters_within is unset, so it is set whenever a lookup is published.
	IngesterCutoff time.Time
	// MinDate is the index min date. A sub-request whose read end is not after
	// it is scanned in full. The zero time means the index has no min date.
	MinDate time.Time
	// MaxRanges is the most hint ranges the filter attaches to one sub-request.
	// Zero means no cap. The limiter coarsens to the same cap, because the
	// querier reads the gaps that coarsening merges.
	MaxRanges int
}

// LoglineHintLookup returns the hint ranges that will narrow this query.
type LoglineHintLookup func(context.Context) (LoglineHintResult, error)

// WithLoglineHintLookup attaches lookup to ctx for the query size limiter.
// The limiter calls it only after the unfiltered estimate exceeds max_query_bytes_read.
func WithLoglineHintLookup(ctx context.Context, lookup LoglineHintLookup) context.Context {
	return context.WithValue(ctx, loglineHintLookupKey{}, lookup)
}

// LoglineHintLookupFromContext returns the lookup attached by WithLoglineHintLookup.
func LoglineHintLookupFromContext(ctx context.Context) LoglineHintLookup {
	lookup, _ := ctx.Value(loglineHintLookupKey{}).(LoglineHintLookup)
	if lookup == nil {
		return nil
	}
	return lookup
}
