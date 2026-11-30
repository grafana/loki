package metastore

import (
	"time"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
)

// indexLookupResult is what a stream selector finds in postings sections: the sections whose
// streams match the stream matchers, and the answer to each equality predicate. It does not depend
// on the time range of a request.
type indexLookupResult struct {
	selectorMatches     indexSelectorMatches
	predicateAdmissions predicateAdmissions
}

// requestTimeWindow is the time range of a request, in Unix nanoseconds.
type requestTimeWindow struct {
	startUnixNanos, endUnixNanos int64
}

func newRequestTimeWindow(start, end time.Time) requestTimeWindow {
	return requestTimeWindow{startUnixNanos: start.UnixNano(), endUnixNanos: end.UnixNano()}
}

// isUnbounded reports whether the window prunes nothing, which is the case for a request with no
// time range.
func (w requestTimeWindow) isUnbounded() bool {
	return w.startUnixNanos <= 0 && w.endUnixNanos <= 0
}

// sectionStreamsInTimeWindow returns the sections that pass the predicate admissions and the time
// window, with the streams that the window keeps. The result does not share memory with r.
func (r indexLookupResult) sectionStreamsInTimeWindow(window requestTimeWindow) []SectionStreams {
	var sections []SectionStreams
	for i := range r.selectorMatches.sections {
		match := &r.selectorMatches.sections[i]

		ambiguousNames, admitted := r.predicateAdmissions.admitSection(match)
		if !admitted {
			continue
		}
		streamIDs, startUnixNanos, endUnixNanos, ok := match.streamsInTimeWindow(window)
		if !ok {
			continue
		}

		sections = append(sections, SectionStreams{
			Section:        postings.SectionRef{ObjectPath: match.dataObjectPath, SectionIndex: match.logsSectionIndex},
			StreamBitmap:   streamBitsetOf(streamIDs),
			MinTimestamp:   startUnixNanos,
			MaxTimestamp:   endUnixNanos,
			AmbiguousNames: ambiguousNames,
		})
	}
	return sections
}
