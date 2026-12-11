package metastore

import "time"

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
func (r selectorResult) sectionStreamsInTimeWindow(window requestTimeWindow) []SectionStreams {
	var sections []SectionStreams
	for i := range r.selectorMatches {
		match := &r.selectorMatches[i]

		if !r.predicateAdmissions.admitSection(match.section) {
			continue
		}
		streams, startNS, endNS, ok := match.streamsInTimeWindow(window)
		if !ok {
			continue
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
