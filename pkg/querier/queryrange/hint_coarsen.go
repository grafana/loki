package queryrange

import (
	"math"
	"sort"
	"time"

	"github.com/grafana/loki/v3/pkg/logproto"
)

// hintSpan is the [lo, hi) index range of one document shard's hint ranges
// that overlap a sub-request.
type hintSpan struct {
	lo, hi int
}

// AttachedHintRanges returns the hint ranges the logline filter attaches to a
// sub-request that reads [start, end). maxRanges is the cap on that
// sub-request. Zero means no cap. The bool reports whether any gap was merged.
//
// Over the cap, the smallest gaps within one document shard merge until the
// cap is met. The wider ranges still cover every match, and the querier reads
// the merged gaps. Ranges of different document shards never merge.
func AttachedHintRanges(ranges []logproto.HintTimeRange, start, end time.Time, maxRanges int) ([]logproto.HintTimeRange, bool) {
	if len(ranges) == 0 || !end.After(start) {
		return []logproto.HintTimeRange{}, false
	}
	sorted := append([]logproto.HintTimeRange(nil), ranges...)
	sort.Slice(sorted, func(i, j int) bool {
		if ki, kj := hintShardKey(sorted[i]), hintShardKey(sorted[j]); ki != kj {
			return ki < kj
		}
		if sorted[i].Start.Equal(sorted[j].Start) {
			return sorted[i].End.Before(sorted[j].End)
		}
		return sorted[i].Start.Before(sorted[j].Start)
	})

	var spans []hintSpan
	for i := 0; i < len(sorted); {
		j := i + 1
		key := hintShardKey(sorted[i])
		for j < len(sorted) && hintShardKey(sorted[j]) == key {
			j++
		}
		group := sorted[i:j]
		first := sort.Search(len(group), func(k int) bool { return !group[k].End.Before(start) })
		last := sort.Search(len(group), func(k int) bool { return group[k].Start.After(end) })
		if first < last {
			spans = append(spans, hintSpan{lo: i + first, hi: i + last})
		}
		i = j
	}
	if len(spans) == 0 {
		return []logproto.HintTimeRange{}, false
	}
	if maxRanges <= 0 || hintSpanLen(spans) <= maxRanges {
		return clipHintRanges(sorted, spans, start, end), false
	}
	return coarsenHintRanges(sorted, spans, start, end, maxRanges)
}

func hintSpanLen(spans []hintSpan) int {
	n := 0
	for _, s := range spans {
		n += s.hi - s.lo
	}
	return n
}

func hintShardKey(r logproto.HintTimeRange) uint64 {
	return uint64(r.DocumentShardBits)<<32 | uint64(r.DocumentShard)
}

// clipHintRanges clips the ranges in spans to [start, end), then sorts and
// merges each document shard. Touching ranges merge.
func clipHintRanges(ranges []logproto.HintTimeRange, spans []hintSpan, start, end time.Time) []logproto.HintTimeRange {
	selected := spanHintRanges(ranges, spans)
	clipped := make([]logproto.HintTimeRange, 0, len(selected))
	for _, r := range selected {
		if c, ok := clipOneHintRange(r, start, end); ok {
			clipped = append(clipped, c)
		}
	}
	sort.Slice(clipped, func(i, j int) bool {
		if ki, kj := hintShardKey(clipped[i]), hintShardKey(clipped[j]); ki != kj {
			return ki < kj
		}
		if clipped[i].Start.Equal(clipped[j].Start) {
			return clipped[i].End.Before(clipped[j].End)
		}
		return clipped[i].Start.Before(clipped[j].Start)
	})
	merged := clipped[:0]
	for _, current := range clipped {
		if len(merged) == 0 || hintShardKey(current) != hintShardKey(merged[len(merged)-1]) || current.Start.After(merged[len(merged)-1].End) {
			merged = append(merged, current)
			continue
		}
		if current.End.After(merged[len(merged)-1].End) {
			merged[len(merged)-1].End = current.End
		}
	}
	return merged
}

func spanHintRanges(ranges []logproto.HintTimeRange, spans []hintSpan) []logproto.HintTimeRange {
	if len(spans) == 1 {
		return ranges[spans[0].lo:spans[0].hi]
	}
	out := make([]logproto.HintTimeRange, 0, hintSpanLen(spans))
	for _, s := range spans {
		out = append(out, ranges[s.lo:s.hi]...)
	}
	return out
}

// clipOneHintRange clips r to the half-open interval [start, end). A
// pre-min-date sentinel, whose start is zero, becomes the part of the interval
// before its end.
func clipOneHintRange(r logproto.HintTimeRange, start, end time.Time) (logproto.HintTimeRange, bool) {
	rangeStart := r.Start
	if r.Start.IsZero() || rangeStart.Before(start) {
		rangeStart = start
	}
	rangeEnd := r.End
	if rangeEnd.After(end) {
		rangeEnd = end
	}
	if !rangeStart.Before(rangeEnd) {
		return logproto.HintTimeRange{}, false
	}
	return logproto.HintTimeRange{Start: rangeStart, End: rangeEnd, DocumentShard: r.DocumentShard, DocumentShardBits: r.DocumentShardBits}, true
}

// coarsenHintRanges merges the smallest gaps between the clipped ranges of one
// document shard until at most maxRanges are left. Each span keeps at least
// one range, so the result has more than maxRanges when there are more spans.
func coarsenHintRanges(ranges []logproto.HintTimeRange, spans []hintSpan, start, end time.Time, maxRanges int) ([]logproto.HintTimeRange, bool) {
	cut, coarsened := selectHintGaps(ranges, spans, start, end, maxRanges-len(spans))
	out := make([]logproto.HintTimeRange, 0, max(maxRanges, len(spans)))
	forEachHintRun(ranges, spans, start, end, func(run logproto.HintTimeRange, gap time.Duration) {
		if gap == 0 || cut.keep(gap) {
			out = append(out, run)
			return
		}
		out[len(out)-1].End = run.End
	})
	return out, coarsened
}

func selectHintGaps(ranges []logproto.HintTimeRange, spans []hintSpan, start, end time.Time, keep int) (hintGapCut, bool) {
	var (
		gaps    int
		largest hintGapHeap
	)
	if keep > 0 {
		largest = make(hintGapHeap, 0, min(keep, hintSpanLen(spans)))
	}
	forEachHintRun(ranges, spans, start, end, func(_ logproto.HintTimeRange, gap time.Duration) {
		if gap == 0 {
			return
		}
		gaps++
		switch {
		case keep <= 0:
		case len(largest) < keep:
			largest = append(largest, gap)
			if len(largest) == keep {
				largest.init()
			}
		case gap > largest[0]:
			largest[0] = gap
			largest.down(0)
		}
	})
	if gaps <= max(keep, 0) {
		return hintGapCut{}, false
	}
	if keep <= 0 {
		return hintGapCut{threshold: math.MaxInt64}, true
	}

	cut := hintGapCut{threshold: largest[0]}
	for _, gap := range largest {
		if gap == cut.threshold {
			cut.keepTies++
		}
	}
	forEachHintRun(ranges, spans, start, end, func(_ logproto.HintTimeRange, gap time.Duration) {
		if gap == cut.threshold {
			cut.ties++
		}
	})
	return cut, true
}

// hintGapCut keeps the gaps above threshold, merges the ones below it, and
// keeps keepTies of the ties. The kept ties are spread evenly in scan order.
type hintGapCut struct {
	threshold      time.Duration
	ties, keepTies int64
	seen           int64
}

func (c *hintGapCut) keep(gap time.Duration) bool {
	switch {
	case gap > c.threshold:
		return true
	case gap < c.threshold || c.ties == 0:
		return false
	}
	i := c.seen
	c.seen++
	return (i+1)*c.keepTies/c.ties > i*c.keepTies/c.ties
}

func forEachHintRun(ranges []logproto.HintTimeRange, spans []hintSpan, start, end time.Time, fn func(run logproto.HintTimeRange, gap time.Duration)) {
	for _, s := range spans {
		var (
			run  logproto.HintTimeRange
			gap  time.Duration
			open bool
		)
		for _, r := range ranges[s.lo:s.hi] {
			clipped, ok := clipOneHintRange(r, start, end)
			switch {
			case !ok:
			case !open:
				run, open = clipped, true
			case !clipped.Start.After(run.End):
				if clipped.End.After(run.End) {
					run.End = clipped.End
				}
			default:
				fn(run, gap)
				gap = clipped.Start.Sub(run.End)
				run = clipped
			}
		}
		if open {
			fn(run, gap)
		}
	}
}

type hintGapHeap []time.Duration

func (h hintGapHeap) init() {
	for i := len(h)/2 - 1; i >= 0; i-- {
		h.down(i)
	}
}

func (h hintGapHeap) down(i int) {
	for {
		smallest := 2*i + 1
		if smallest >= len(h) {
			return
		}
		if right := smallest + 1; right < len(h) && h[right] < h[smallest] {
			smallest = right
		}
		if h[i] <= h[smallest] {
			return
		}
		h[i], h[smallest] = h[smallest], h[i]
		i = smallest
	}
}
