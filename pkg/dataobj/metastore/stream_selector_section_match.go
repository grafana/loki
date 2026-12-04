package metastore

import (
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/memory"
)

// selectorSectionMatches are the sections whose streams match a stream selector, in the index
// objects that the stream selector reads. They do not depend on the time window or on the equality
// predicates. They depend on those index objects, the stream selector and the shard bucket range of
// the scan.
type selectorSectionMatches []selectorSectionMatch

// selectorSectionMatch is the match of a stream selector in one logs section.
type selectorSectionMatch struct {
	// section is the logs section of the match.
	section postings.SectionRef

	// streams has bit i set for stream i when the stream matches the stream selector.
	streams memory.Bitmap

	// timeTerms has one term for each time range of each matcher or filter in this logs section.
	timeTerms []matcherTimeTerm
}

// matcherTimeTerm is what the label rows of one matcher or filter add to a logs section, for one
// time range. It counts only when the time window overlaps that time range.
type matcherTimeTerm struct {
	minNS, maxNS int64

	// keepsAllStreams is true when the term keeps every stream of the section. keptStreams is
	// empty then.
	keepsAllStreams bool

	// keptStreams has the streams that a term keeps when keepsAllStreams is false. They are a subset
	// of the streams of the section, and can be empty.
	keptStreams memory.Bitmap
}

// streamsInTimeWindow returns the streams of the section that the time window keeps. It also
// returns the time range that spans the terms that overlap the window. ok is false when the window
// drops the section.
//
// The time range is 0 when the window is unbounded. The caller owns the returned streams. They do
// not share memory with the section.
func (m *selectorSectionMatch) streamsInTimeWindow(window requestTimeWindow) (streams memory.Bitmap, startNS, endNS int64, ok bool) {
	// An unbounded window prunes nothing and reports no time range.
	if window.isUnbounded() {
		return *m.streams.Clone(nil), 0, 0, m.streams.SetCount() > 0
	}

	// A term counts when its time range overlaps the window. The section stays when at least one
	// term counts and the terms that count keep at least one stream. The streams that the window
	// keeps are the streams that those terms keep.
	//
	// A term whose range does not overlap the window adds neither streams nor time range. So a
	// filter whose label rows lie in another part of the day cannot keep a section alive.
	var (
		allStreams bool
		keptUnion  memory.Bitmap
	)
	for _, term := range m.timeTerms {
		if term.maxNS < window.startNS || term.minNS > window.endNS {
			continue
		}

		if !ok {
			startNS, endNS, ok = term.minNS, term.maxNS, true
		} else {
			startNS = min(startNS, term.minNS)
			endNS = max(endNS, term.maxNS)
		}

		switch {
		case term.keepsAllStreams:
			allStreams = true
		case !allStreams:
			keptUnion.Or(term.keptStreams)
		}
	}
	if !ok {
		return memory.Bitmap{}, 0, 0, false
	}
	if allStreams {
		return *m.streams.Clone(nil), startNS, endNS, m.streams.SetCount() > 0
	}
	return keptUnion, startNS, endNS, keptUnion.SetCount() > 0
}
