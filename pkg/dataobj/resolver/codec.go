package resolver

import (
	"fmt"
	"math"
	"math/bits"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/resolver/resolverpb"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

// protocolVersion is the version of the matching rules that the client and the service share. Change
// it when the rules change, so a service never answers with rules that the client does not expect.
const protocolVersion = 1

// protocolMismatchTrailer is the trailer key that the service sets when it rejects a request of
// another protocol version. The client tells this rejection from other FAILED_PRECONDITION errors,
// such as the cluster validation of a gRPC middleware.
const protocolMismatchTrailer = "x-dataobj-resolver-protocol-mismatch"

// maxResponseBytes is the estimated size at which the service starts a new response message. It
// stays below the 4 MiB default message limit of gRPC.
const maxResponseBytes = 1 << 20

// newRequest returns the request of the runs at indices of runs.
func newRequest(req metastore.SectionsRequest, runs [][]metastore.IndexEntry, indices []int) (*resolverpb.ResolveRunsRequest, error) {
	matchers, err := newMatchers(req.Matchers)
	if err != nil {
		return nil, err
	}
	predicates, err := newMatchers(req.Predicates)
	if err != nil {
		return nil, err
	}

	out := &resolverpb.ResolveRunsRequest{
		ProtocolVersion: protocolVersion,
		StartUnixNanos:  unixNanos(req.Start),
		EndUnixNanos:    unixNanos(req.End),
		Matchers:        matchers,
		Predicates:      predicates,
		Runs:            make([]*resolverpb.Run, 0, len(indices)),
	}
	if req.StreamHashRange != nil {
		out.StreamHashRange = &resolverpb.HashRange{From: req.StreamHashRange.From, To: req.StreamHashRange.To}
	}
	for _, i := range indices {
		run := &resolverpb.Run{Entries: make([]*resolverpb.IndexEntry, 0, len(runs[i]))}
		for _, entry := range runs[i] {
			run.Entries = append(run.Entries, &resolverpb.IndexEntry{
				Path:         entry.Path,
				ShardBuckets: shardBucketsOf(entry.ShardBuckets),
			})
		}
		out.Runs = append(out.Runs, run)
	}
	return out, nil
}

// unixNanos returns the Unix nanoseconds of t, or zero when t is the zero time.
func unixNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// timeOf is the inverse of unixNanos.
func timeOf(nanos int64) time.Time {
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos)
}

func shardBucketsOf(b indexpointers.ShardBuckets) uint32 {
	layout, ok := b.Layout()
	if !ok {
		return 0
	}
	return layout.Buckets()
}

func newMatchers(matchers []*labels.Matcher) ([]*resolverpb.Matcher, error) {
	out := make([]*resolverpb.Matcher, 0, len(matchers))
	for _, m := range matchers {
		if m == nil {
			continue
		}
		matchType, err := matchTypeOf(m.Type)
		if err != nil {
			return nil, err
		}
		out = append(out, &resolverpb.Matcher{Type: matchType, Name: m.Name, Value: m.Value})
	}
	return out, nil
}

func matchTypeOf(t labels.MatchType) (resolverpb.MatchType, error) {
	switch t {
	case labels.MatchEqual:
		return resolverpb.MATCH_TYPE_EQUAL, nil
	case labels.MatchNotEqual:
		return resolverpb.MATCH_TYPE_NOT_EQUAL, nil
	case labels.MatchRegexp:
		return resolverpb.MATCH_TYPE_REGEXP, nil
	case labels.MatchNotRegexp:
		return resolverpb.MATCH_TYPE_NOT_REGEXP, nil
	default:
		return 0, fmt.Errorf("match type %d has no protobuf equivalent", t)
	}
}

func parseMatchers(matchers []*resolverpb.Matcher) ([]*labels.Matcher, error) {
	out := make([]*labels.Matcher, 0, len(matchers))
	for _, m := range matchers {
		var t labels.MatchType
		switch m.Type {
		case resolverpb.MATCH_TYPE_EQUAL:
			t = labels.MatchEqual
		case resolverpb.MATCH_TYPE_NOT_EQUAL:
			t = labels.MatchNotEqual
		case resolverpb.MATCH_TYPE_REGEXP:
			t = labels.MatchRegexp
		case resolverpb.MATCH_TYPE_NOT_REGEXP:
			t = labels.MatchNotRegexp
		default:
			return nil, fmt.Errorf("unknown match type %d", m.Type)
		}
		matcher, err := labels.NewMatcher(t, m.Name, m.Value)
		if err != nil {
			return nil, fmt.Errorf("matcher %s%s%q: %w", m.Name, t, m.Value, err)
		}
		out = append(out, matcher)
	}
	return out, nil
}

// parseRequest returns the metastore request of a protobuf request, and the runs of the request.
func parseRequest(req *resolverpb.ResolveRunsRequest) (metastore.SectionsRequest, [][]metastore.IndexEntry, error) {
	matchers, err := parseMatchers(req.Matchers)
	if err != nil {
		return metastore.SectionsRequest{}, nil, err
	}
	predicates, err := parseMatchers(req.Predicates)
	if err != nil {
		return metastore.SectionsRequest{}, nil, err
	}

	out := metastore.SectionsRequest{
		Start:      timeOf(req.StartUnixNanos),
		End:        timeOf(req.EndUnixNanos),
		Matchers:   matchers,
		Predicates: predicates,
	}
	if req.StreamHashRange != nil {
		out.StreamHashRange = &streams.HashRange{From: req.StreamHashRange.From, To: req.StreamHashRange.To}
	}

	runs := make([][]metastore.IndexEntry, len(req.Runs))
	for i, run := range req.Runs {
		for _, entry := range run.Entries {
			indexEntry := metastore.IndexEntry{Path: entry.Path}
			if entry.ShardBuckets != 0 {
				buckets, err := indexpointers.ShardBucketsFromCount(int64(entry.ShardBuckets))
				if err != nil {
					return metastore.SectionsRequest{}, nil, fmt.Errorf("index object %q: %w", entry.Path, err)
				}
				indexEntry.ShardBuckets = buckets
			}
			runs[i] = append(runs[i], indexEntry)
		}
	}
	return out, runs, nil
}

// newResponses returns the messages that carry the sections of one run. Each message has its own
// dictionaries, and none exceeds maxResponseBytes by more than one section. The first message holds
// the statistics of the run. A run without a section still gets one message.
func newResponses(runIndex int, resolution metastore.RunResolution) []*resolverpb.ResolveRunsResponse {
	var (
		responses []*resolverpb.ResolveRunsResponse
		current   *resolverpb.ResolveRunsResponse
		size      int

		pathPosition map[string]uint32
		namePosition map[string]uint32
	)
	start := func() {
		current = &resolverpb.ResolveRunsResponse{RunIndex: uint32(runIndex)}
		if len(responses) == 0 {
			current.ReadRows = uint64(resolution.ReadRows)
			current.CacheResult = cacheResultOf(resolution.CacheResult)
		}
		responses = append(responses, current)
		pathPosition, namePosition, size = map[string]uint32{}, map[string]uint32{}, 0
	}
	start()

	for _, section := range resolution.Sections {
		if size >= maxResponseBytes {
			start()
		}

		path, ok := pathPosition[section.Section.ObjectPath]
		if !ok {
			path = uint32(len(current.DataObjectPaths))
			pathPosition[section.Section.ObjectPath] = path
			current.DataObjectPaths = append(current.DataObjectPaths, section.Section.ObjectPath)
			size += len(section.Section.ObjectPath)
		}

		encoded := &resolverpb.SectionStreams{
			DataObjectPath:   path,
			LogsSectionIndex: section.Section.SectionIndex,
			StreamIdDeltas:   streamIDDeltasOf(section.StreamBitmap),
			MinUnixNanos:     section.MinTimestamp,
			MaxUnixNanos:     section.MaxTimestamp,
		}
		for _, name := range section.AmbiguousNames {
			position, ok := namePosition[name]
			if !ok {
				position = uint32(len(current.AmbiguousNames))
				namePosition[name] = position
				current.AmbiguousNames = append(current.AmbiguousNames, name)
				size += len(name)
			}
			encoded.AmbiguousNames = append(encoded.AmbiguousNames, position)
		}
		current.Sections = append(current.Sections, encoded)

		// A delta takes one or two bytes in most sections. The fixed part of a section takes about
		// 20 bytes.
		size += 20 + 2*len(encoded.StreamIdDeltas)
	}
	return responses
}

// decodeSections returns the sections that a message holds.
func decodeSections(resp *resolverpb.ResolveRunsResponse) ([]metastore.SectionStreams, error) {
	sections := make([]metastore.SectionStreams, 0, len(resp.Sections))
	for _, section := range resp.Sections {
		if int(section.DataObjectPath) >= len(resp.DataObjectPaths) {
			return nil, fmt.Errorf("section refers to path %d of %d", section.DataObjectPath, len(resp.DataObjectPaths))
		}

		var names []string
		for _, position := range section.AmbiguousNames {
			if int(position) >= len(resp.AmbiguousNames) {
				return nil, fmt.Errorf("section refers to ambiguous name %d of %d", position, len(resp.AmbiguousNames))
			}
			names = append(names, resp.AmbiguousNames[position])
		}

		bitmap, err := bitmapOfDeltas(section.StreamIdDeltas)
		if err != nil {
			return nil, err
		}
		sections = append(sections, metastore.SectionStreams{
			Section:        postings.SectionRef{ObjectPath: resp.DataObjectPaths[section.DataObjectPath], SectionIndex: section.LogsSectionIndex},
			StreamBitmap:   bitmap,
			MinTimestamp:   section.MinUnixNanos,
			MaxTimestamp:   section.MaxUnixNanos,
			AmbiguousNames: names,
		})
	}
	return sections, nil
}

// streamIDDeltasOf returns the stream IDs of a bitmap as differences between neighbours.
func streamIDDeltasOf(bitmap []byte) []uint64 {
	var (
		deltas []uint64
		last   uint64
	)
	for i, b := range bitmap {
		for ; b != 0; b &= b - 1 {
			id := uint64(i*8 + bits.TrailingZeros8(b))
			deltas = append(deltas, id-last)
			last = id
		}
	}
	return deltas
}

// bitmapOfDeltas is the inverse of streamIDDeltasOf. It returns an error for an ID that no logs
// section can hold, so a corrupt message cannot make the client allocate without bound.
func bitmapOfDeltas(deltas []uint64) ([]byte, error) {
	var (
		ids  = make([]uint64, 0, len(deltas))
		last uint64
	)
	for _, delta := range deltas {
		if delta > math.MaxInt32-last {
			return nil, fmt.Errorf("stream ID after %d with delta %d is out of range", last, delta)
		}
		last += delta
		ids = append(ids, last)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	bitmap := make([]byte, ids[len(ids)-1]/8+1)
	for _, id := range ids {
		bitmap[id/8] |= 1 << (id % 8)
	}
	return bitmap, nil
}

func cacheResultOf(r metastore.CacheResult) resolverpb.CacheResult {
	switch r {
	case metastore.CacheResultHit:
		return resolverpb.CACHE_RESULT_HIT
	case metastore.CacheResultMissJoined:
		return resolverpb.CACHE_RESULT_MISS_JOINED
	case metastore.CacheResultMissFilled:
		return resolverpb.CACHE_RESULT_MISS_FILLED
	default:
		return resolverpb.CACHE_RESULT_UNCACHED
	}
}

// cacheResultLabel returns the label of a cache result in metrics. A value that the client does not
// know gets the label unknown.
func cacheResultLabel(r resolverpb.CacheResult) string {
	switch r {
	case resolverpb.CACHE_RESULT_HIT:
		return metastore.CacheResultHit.String()
	case resolverpb.CACHE_RESULT_MISS_JOINED:
		return metastore.CacheResultMissJoined.String()
	case resolverpb.CACHE_RESULT_MISS_FILLED:
		return metastore.CacheResultMissFilled.String()
	case resolverpb.CACHE_RESULT_UNCACHED:
		return metastore.CacheResultUncached.String()
	default:
		return "unknown"
	}
}

// answeredFromCache reports whether a result says that the component answered from the entries of its
// cache. A value that the client does not know counts as a read without the cache, which the
// deduplicator checks strictly.
func answeredFromCache(r resolverpb.CacheResult) bool {
	switch r {
	case resolverpb.CACHE_RESULT_HIT, resolverpb.CACHE_RESULT_MISS_JOINED, resolverpb.CACHE_RESULT_MISS_FILLED:
		return true
	default:
		return false
	}
}
