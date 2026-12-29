package iter

import (
	"slices"
	"sort"
	"time"

	"github.com/grafana/loki/v3/pkg/logline"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// HintTimeRange is the half-open time range [Start, End). Both bounds count
// nanoseconds since the Unix epoch.
type HintTimeRange struct {
	Start int64
	End   int64
}

// HintTimeRanges distinguishes an absent hint list from a supplied list whose
// ranges do not overlap the query. An absent or empty list is passthrough; a
// supplied list with no effective ranges matches nothing.
type HintTimeRanges struct {
	enabled bool
	// ranges is the time union of every document shard's ranges.
	ranges []HintTimeRange
	// documentShards is set when a hint has a document shard:
	// documentShards[s] holds the ranges that cover the streams of document
	// shard s at documentShardBits.
	documentShardBits uint
	documentShards    [][]HintTimeRange
}

// NewHintTimeRanges clips, sorts, and merges query hint ranges without
// modifying the input.
func NewHintTimeRanges(hints []logproto.HintTimeRange, from, through time.Time) HintTimeRanges {
	result := HintTimeRanges{enabled: len(hints) > 0}
	if !result.enabled {
		return result
	}

	for _, hint := range hints {
		_, bits := documentShard(hint)
		result.documentShardBits = max(result.documentShardBits, bits)
	}
	if result.documentShardBits > 0 {
		result.documentShards = make([][]HintTimeRange, 1<<result.documentShardBits)
	}

	result.ranges = make([]HintTimeRange, 0, len(hints))
	for _, hint := range hints {
		clipped, ok := clipHintRange(hint.Start, hint.End, from, through)
		if !ok {
			continue
		}
		result.ranges = append(result.ranges, clipped)
		if result.documentShards != nil {
			// At documentShardBits, the hint covers the document shards whose top
			// bits are its shard.
			shard, bits := documentShard(hint)
			first := int(shard) << (result.documentShardBits - bits)
			for s := first; s < first+1<<(result.documentShardBits-bits); s++ {
				result.documentShards[s] = append(result.documentShards[s], clipped)
			}
		}
	}

	result.ranges = mergeHintRanges(result.ranges)
	for s := range result.documentShards {
		result.documentShards[s] = mergeHintRanges(result.documentShards[s])
	}
	return result
}

// documentShard returns the document shard and shard bits of hint. A hint
// whose shard does not fit in valid bits covers every stream, like one with
// zero bits.
func documentShard(hint logproto.HintTimeRange) (uint32, uint) {
	if hint.DocumentShardBits > logline.MaxDocumentShardBits || uint64(hint.DocumentShard) >= 1<<hint.DocumentShardBits {
		return 0, 0
	}
	return hint.DocumentShard, uint(hint.DocumentShardBits)
}

// mergeHintRanges sorts ranges and merges the ones that overlap or touch, in
// place.
func mergeHintRanges(ranges []HintTimeRange) []HintTimeRange {
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].Start == ranges[j].Start {
			return ranges[i].End < ranges[j].End
		}
		return ranges[i].Start < ranges[j].Start
	})

	merged := ranges[:0]
	for _, current := range ranges {
		if len(merged) == 0 || current.Start > merged[len(merged)-1].End {
			merged = append(merged, current)
			continue
		}
		merged[len(merged)-1].End = max(merged[len(merged)-1].End, current.End)
	}
	return merged
}

// ForFingerprint returns the ranges that cover the stream with chunk
// fingerprint fp. Without document shards, that is every range, and so it is
// for a fingerprint the ingester may have remapped, whose document shard is
// unknown (logline.MaxMappedFingerprint).
func (r HintTimeRanges) ForFingerprint(fp uint64) HintTimeRanges {
	if r.documentShards == nil || fp <= logline.MaxMappedFingerprint {
		return r
	}
	return HintTimeRanges{enabled: true, ranges: r.documentShards[logline.DocumentShard(fp, r.documentShardBits)]}
}

// Ranges returns the normalized ranges: sorted, non-overlapping, not touching
// and clipped to the query. For the result of NewHintTimeRanges with document
// shards, it returns the time union of the ranges of every shard. For the
// result of ForFingerprint, it returns the ranges that cover that stream.
//
// An empty result means either no hints or hints that match nothing. Enabled
// tells the two cases apart.
//
// Ranges returns a copy. Changing it does not affect r.
func (r HintTimeRanges) Ranges() []HintTimeRange {
	return slices.Clone(r.ranges)
}

// NewHintTimeRangeSet is NewHintTimeRanges for a hint set. Unlike a list, a
// set distinguishes no hints (nil, passthrough) from an empty set, which
// matches nothing.
func NewHintTimeRangeSet(hints *logproto.HintTimeRanges, from, through time.Time) HintTimeRanges {
	if hints == nil {
		return HintTimeRanges{}
	}
	result := NewHintTimeRanges(hints.Ranges, from, through)
	result.enabled = true
	return result
}

// clipHintRange clips the half-open interval [start, end) to [from, through)
// before converting to unix nanoseconds. ok is false when the clipped interval
// is empty. Clipping happens first so extreme wire timestamps are not passed to
// UnixNano.
func clipHintRange(start, end, from, through time.Time) (HintTimeRange, bool) {
	if start.Before(from) {
		start = from
	}
	if end.After(through) {
		end = through
	}
	if !start.Before(end) {
		return HintTimeRange{}, false
	}
	return HintTimeRange{
		Start: start.UnixNano(),
		End:   end.UnixNano(),
	}, true
}

// Enabled reports whether hints were supplied.
func (r HintTimeRanges) Enabled() bool {
	return r.enabled
}

// Bounds returns the envelope around the normalized ranges.
func (r HintTimeRanges) Bounds() (time.Time, time.Time, bool) {
	if len(r.ranges) == 0 {
		return time.Time{}, time.Time{}, false
	}
	return time.Unix(0, r.ranges[0].Start), time.Unix(0, r.ranges[len(r.ranges)-1].End), true
}

// Overlaps reports whether the half-open bounds [from, through) intersect any
// hint range.
func (r HintTimeRanges) Overlaps(from, through time.Time) bool {
	if !r.enabled {
		return true
	}
	return r.overlaps(from.UnixNano(), through.UnixNano(), false)
}

// OverlapsClosed reports whether the closed bounds [from, through] intersect
// any half-open hint range.
func (r HintTimeRanges) OverlapsClosed(from, through time.Time) bool {
	if !r.enabled {
		return true
	}
	return r.overlaps(from.UnixNano(), through.UnixNano(), true)
}

// Covers reports whether, for every stream, a single hint range contains the
// half-open bounds [from, through).
func (r HintTimeRanges) Covers(from, through time.Time) bool {
	return r.covers(from.UnixNano(), through.UnixNano(), false)
}

// CoversClosed reports whether, for every stream, a single hint range contains
// the closed bounds [from, through].
func (r HintTimeRanges) CoversClosed(from, through time.Time) bool {
	return r.covers(from.UnixNano(), through.UnixNano(), true)
}

func (r HintTimeRanges) covers(from, through int64, throughInclusive bool) bool {
	if !r.enabled {
		return true
	}
	for _, ranges := range r.documentShards {
		if !hintRangesCover(ranges, from, through, throughInclusive) {
			return false
		}
	}
	return hintRangesCover(r.ranges, from, through, throughInclusive)
}

func hintRangesCover(ranges []HintTimeRange, from, through int64, throughInclusive bool) bool {
	i := sort.Search(len(ranges), func(i int) bool {
		return ranges[i].End > from
	})
	if i == len(ranges) || ranges[i].Start > from {
		return false
	}
	if throughInclusive {
		return ranges[i].End > through
	}
	return ranges[i].End >= through
}

func (r HintTimeRanges) overlaps(from, through int64, throughInclusive bool) bool {
	i := sort.Search(len(r.ranges), func(i int) bool {
		return r.ranges[i].End > from
	})
	if i == len(r.ranges) {
		return false
	}
	if throughInclusive {
		return r.ranges[i].Start <= through
	}
	return r.ranges[i].Start < through
}

func (r HintTimeRanges) contains(ts int64) bool {
	if !r.enabled {
		return true
	}
	i := sort.Search(len(r.ranges), func(i int) bool {
		return r.ranges[i].End > ts
	})
	return i < len(r.ranges) && r.ranges[i].Start <= ts
}

type hintIterator[T logprotoType] struct {
	StreamIterator[T]
	ranges    HintTimeRanges
	timestamp func(T) int64

	current    T
	labels     string
	streamHash uint64
}

func newHintIterator[T logprotoType](it StreamIterator[T], ranges HintTimeRanges, timestamp func(T) int64) StreamIterator[T] {
	if !ranges.enabled {
		return it
	}
	return &hintIterator[T]{
		StreamIterator: it,
		ranges:         ranges,
		timestamp:      timestamp,
	}
}

func (i *hintIterator[T]) Next() bool {
	for i.StreamIterator.Next() {
		current := i.StreamIterator.At()
		if !i.ranges.contains(i.timestamp(current)) {
			continue
		}
		i.current = current
		i.labels = i.StreamIterator.Labels()
		i.streamHash = i.StreamIterator.StreamHash()
		return true
	}
	return false
}

func (i *hintIterator[T]) At() T {
	return i.current
}

func (i *hintIterator[T]) Labels() string {
	return i.labels
}

func (i *hintIterator[T]) StreamHash() uint64 {
	return i.streamHash
}

// NewHintEntryIterator filters entries to the supplied hint ranges.
func NewHintEntryIterator(it EntryIterator, ranges HintTimeRanges) EntryIterator {
	return newHintIterator(it, ranges, func(entry logproto.Entry) int64 {
		return entry.Timestamp.UnixNano()
	})
}

// NewHintSampleIterator filters samples to the supplied hint ranges.
func NewHintSampleIterator(it SampleIterator, ranges HintTimeRanges) SampleIterator {
	return newHintIterator(it, ranges, func(sample logproto.Sample) int64 {
		return sample.Timestamp
	})
}
