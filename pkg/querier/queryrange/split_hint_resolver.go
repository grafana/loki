package queryrange

import (
	"context"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
)

// SplitHintResolver tells the query size limiter which hint ranges each split of a
// query will run with, once Logline narrowing that is already running is done.
type SplitHintResolver interface {
	// Resolve returns the hints of each split. ok is false when nothing narrows the
	// splits, so the estimate without hints stands. err is non-nil only when ctx is
	// done.
	//
	// The splits can also be those of a wider query limits context with the same
	// query. A split that the running lookup does not cover runs in full.
	Resolve(ctx context.Context, splits []queryrangebase.Request) (hints []SplitHints, ok bool, err error)
}

// SplitHints are the hint ranges one split runs with.
type SplitHints struct {
	// Full reports that the split runs without hint ranges, so the queriers read all
	// of it.
	Full bool
	// Ranges are the hint ranges the split runs with when it is not Full. No ranges
	// means the split is skipped.
	Ranges []logproto.HintTimeRange
}

type splitHintResolverKey struct{}

// WithSplitHintResolver attaches resolver to ctx for the query size limiter. The
// limiter asks it only when the estimate without hints is over max_query_bytes_read.
func WithSplitHintResolver(ctx context.Context, resolver SplitHintResolver) context.Context {
	return context.WithValue(ctx, splitHintResolverKey{}, resolver)
}

// SplitHintResolverFromContext returns the resolver attached by
// WithSplitHintResolver, or nil.
func SplitHintResolverFromContext(ctx context.Context) SplitHintResolver {
	resolver, _ := ctx.Value(splitHintResolverKey{}).(SplitHintResolver)
	return resolver
}
