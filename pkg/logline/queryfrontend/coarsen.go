package queryfrontend

import (
	"sort"
	"time"

	"github.com/grafana/loki/v3/pkg/logline/hintprovider"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/querier/queryrange"
)

// hintSpan is the [lo, hi) index range of one document shard's normalized hint
// ranges that overlap a sub-request's read window.
type hintSpan struct {
	lo, hi int
}

// overlappingSpans returns, for each document shard whose ranges
//   - can hold a stream in one of queryShards, or any stream when the request
//     is not sharded, and
//   - overlap the queried [start, end],
//
// the span of those ranges. It does not copy them.
//
// ranges must be normalized: grouped by document shard, each group sorted by
// Start.
func overlappingSpans(ranges []hintprovider.HintTimeRange, queryShards logql.Shards, start, end time.Time) []hintSpan {
	var spans []hintSpan
	for rest := ranges; len(rest) > 0; {
		group, next := nextDocumentShardGroup(rest)
		offset := len(ranges) - len(rest)
		rest = next
		if !overlapsQueryShards(group[0], queryShards) {
			continue
		}
		// A group has no overlaps, so End is sorted like Start.
		first := sort.Search(len(group), func(i int) bool { return !group[i].End.Before(start) })
		last := sort.Search(len(group), func(i int) bool { return group[i].Start.After(end) })
		if first < last {
			spans = append(spans, hintSpan{lo: offset + first, hi: offset + last})
		}
	}
	return spans
}

// spanLen returns the number of ranges in spans.
func spanLen(spans []hintSpan) int {
	n := 0
	for _, s := range spans {
		n += s.hi - s.lo
	}
	return n
}

// spanRanges returns the ranges in spans. One span is returned without a copy.
func spanRanges(ranges []hintprovider.HintTimeRange, spans []hintSpan) []hintprovider.HintTimeRange {
	if len(spans) == 1 {
		return ranges[spans[0].lo:spans[0].hi]
	}
	out := make([]hintprovider.HintTimeRange, 0, spanLen(spans))
	for _, s := range spans {
		out = append(out, ranges[s.lo:s.hi]...)
	}
	return out
}

// hintRangesForSpans clips the ranges in spans to [start, end). When there are
// more than maxRanges, it coarsens them instead and reports whether any gap
// was merged. A maxRanges of 0 is no cap.
func hintRangesForSpans(ranges []hintprovider.HintTimeRange, spans []hintSpan, start, end time.Time, maxRanges int) ([]logproto.HintTimeRange, bool) {
	return queryrange.AttachedHintRanges(hintprovider.ToProtoRanges(spanRanges(ranges, spans)), start, end, maxRanges)
}

// coarsenHintRanges clips the ranges in spans to [start, end) and merges gaps
// the same way as hintRangesForSpans. Callers that already know the cap is
// exceeded use it directly.
func coarsenHintRanges(ranges []hintprovider.HintTimeRange, spans []hintSpan, start, end time.Time, maxRanges int) ([]logproto.HintTimeRange, bool) {
	return hintRangesForSpans(ranges, spans, start, end, maxRanges)
}
