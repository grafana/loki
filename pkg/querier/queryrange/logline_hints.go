package queryrange

import (
	"context"

	"github.com/grafana/loki/v3/pkg/logproto"
)

type loglineHintLookupKey struct{}

// LoglineHintLookup returns the hint ranges that will narrow this query.
// A non-nil result filters index stats. An empty set matches no stored chunk.
// A nil result leaves the unfiltered estimate in place.
type LoglineHintLookup func(context.Context) (*logproto.HintTimeRanges, error)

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
