package metastore

import (
	"time"
)

// selectorResult is what a stream selector finds in postings sections. It holds the sections
// whose streams match the stream selector, and the answer to each equality predicate. It does not
// depend on the time window of a request.
//
// [selectorResult.sectionStreamsInTimeWindow] turns it into the SectionStreams of a request.
type selectorResult struct {
	selectorMatches     selectorSectionMatches
	predicateAdmissions predicateAdmissions
}

// newSelectorResult returns the result of a stream selector from the sections whose streams match
// it and the admissions of its equality predicates.
func newSelectorResult(selectorMatches selectorSectionMatches, predicateAdmissions predicateAdmissions) selectorResult {
	return selectorResult{
		selectorMatches:     selectorMatches,
		predicateAdmissions: predicateAdmissions,
	}
}

// sectionStreamsInTimeWindow returns the sections that pass the predicate admissions and the time
// window, with the streams that the window keeps. The result does not share memory with r.
//
// When r has admissions, bloomStats counts the sections that the window keeps and the admissions
// remove. It also counts the returned sections that have an ambiguous predicate. bloomStats must
// not be nil.
func (r selectorResult) sectionStreamsInTimeWindow(window requestTimeWindow, bloomStats *bloomLookupStats) []SectionStreams {
	var sections []SectionStreams
	for i := range r.selectorMatches {
		match := &r.selectorMatches[i]

		admission := r.admitInTimeWindow(match, window, bloomStats)
		if admission == sectionNotAdmitted {
			continue
		}

		streams, startNS, endNS, ok := match.streamsInTimeWindow(window)
		if !ok {
			continue
		}
		if admission == sectionAdmittedByAmbiguity {
			bloomStats.ambiguous.add(match.sectionHash)
		}

		sections = append(sections, SectionStreams{
			Section:      match.section,
			StreamBitmap: streams,
			MinTimestamp: startNS,
			MaxTimestamp: endNS,
		})
	}
	return sections
}

// admitInTimeWindow returns the answer of the admissions for the section of match. It returns
// [sectionNotAdmitted] when the section stays out of the result, because the time window drops it
// or the admissions remove it. It adds a section that the admissions remove to bloomStats.pruned.
//
// Without admissions, it returns [sectionAdmittedByBloom] and does not test the time window.
func (r selectorResult) admitInTimeWindow(match *selectorSectionMatch, window requestTimeWindow, bloomStats *bloomLookupStats) sectionAdmissionResult {
	// Skip the window test. [selectorSectionMatch.streamsInTimeWindow] applies the window anyway,
	// and a test here would walk the time terms a second time.
	if len(r.predicateAdmissions) == 0 {
		return sectionAdmittedByBloom
	}

	// Test the window before the admissions, so bloomStats counts only the sections that the
	// window keeps. Use hasStreamsInTimeWindow, because streamsInTimeWindow allocates.
	if !match.hasStreamsInTimeWindow(window) {
		return sectionNotAdmitted
	}

	admission := r.predicateAdmissions.checkAdmission(match.section)
	if admission == sectionNotAdmitted {
		bloomStats.pruned.add(match.sectionHash)
	}
	return admission
}

// requestTimeWindow is the time window of a request, in Unix nanoseconds.
type requestTimeWindow struct {
	startNS, endNS int64
}

func newRequestTimeWindow(start, end time.Time) requestTimeWindow {
	return requestTimeWindow{startNS: start.UnixNano(), endNS: end.UnixNano()}
}

// isUnbounded reports whether neither bound of the window is after the Unix epoch. Such a window
// prunes nothing.
func (w requestTimeWindow) isUnbounded() bool {
	return w.startNS <= 0 && w.endNS <= 0
}
