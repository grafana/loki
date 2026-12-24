package dataobjread

import (
	"time"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// QueryTimeRange is the time range a query reads. Without hints, it is the window of the query.
// With hints, it is the hint ranges inside the window.
//
// The Logline index finds the hint ranges. A log line outside them cannot match the query, so the
// reader skips it.
//
// A hint range can belong to a document shard, which is the top bits of the stream fingerprint. The
// reader ignores the shard and reads the time union of the ranges of every shard. The union never
// holds less than a stream needs.
//
// A QueryTimeRange is immutable and safe for concurrent use.
type QueryTimeRange struct {
	// start and end are the half-open window [start, end) of the query.
	start, end time.Time

	// hints is disabled when the query has no hints.
	hints iter.HintTimeRanges

	// predicate keeps the rows in the time range of the query. Without hints it is the half-open
	// window [start, end). With hints it is the hint ranges.
	//
	// Every task of a query shares it, so a query that reads many sections builds it once.
	predicate logs.RowPredicate
}

// NewQueryTimeRange returns the time range of a query over the half-open window [start, end). It
// clips the hint ranges to the window, so no hint range reaches outside it.
//
// An empty hints list means the query has no hints. A non-empty list whose ranges all lie outside
// the window, or are empty, matches nothing. The query reads no row then.
func NewQueryTimeRange(start, end time.Time, hints []logproto.HintTimeRange) QueryTimeRange {
	timeRange := QueryTimeRange{start: start, end: end, hints: iter.NewHintTimeRanges(hints, start, end)}

	if timeRange.hasHints() {
		hinted := timeRange.hints.Ranges()
		ranges := make([]logs.TimeRange, len(hinted))
		for i, r := range hinted {
			ranges[i] = logs.TimeRange{Start: time.Unix(0, r.Start), End: time.Unix(0, r.End)}
		}
		timeRange.predicate = logs.NewTimeRangesRowPredicate(ranges)
	} else {
		// The window is half-open to match the chunk path. That path drops a row whose timestamp is
		// below start or at or above end. The engine adds one nanosecond to its own end to
		// compensate, because its range-vector iterator treats the end as inclusive.
		timeRange.predicate = logs.TimeRangeRowPredicate{
			StartTime:    start,
			EndTime:      end,
			IncludeStart: true,
			IncludeEnd:   false,
		}
	}

	return timeRange
}

// hasHints reports whether the query has hints. A hint list that matches nothing counts as hints.
func (t QueryTimeRange) hasHints() bool {
	return t.hints.Enabled()
}

// window returns the time range that the metastore must cover. Without hints it is [start, end).
// With hints it is the bounds of the hint ranges: the start of the first range to the end of the
// last. It is one range, not one for each hint range.
//
// ok is false when the query has hints but no hint range lies inside the window. No log line can
// match then, so the query reads nothing. The returned times carry no meaning in that case.
func (t QueryTimeRange) window() (start, end time.Time, ok bool) {
	if !t.hasHints() {
		return t.start, t.end, true
	}

	from, through, ok := t.hints.Bounds()
	if !ok {
		return time.Time{}, time.Time{}, false
	}

	// The metastore treats the end of its window as inclusive. The end of a hint range is
	// exclusive, so the bounds are a superset of what the hints need.
	return from, through, true
}

// admitsSection reports whether a hint range can overlap the section. It admits every section when
// the query has no hints, and every section with an unknown time range.
func (t QueryTimeRange) admitsSection(descriptor *metastore.DataobjSectionDescriptor) bool {
	if !t.hasHints() {
		return true
	}

	// The metastore reports an unknown time range as the Unix epoch. This should never happen,
	// because the query window is always bounded. The check is defensive: read as [epoch, epoch],
	// an unknown range overlaps no hint range, so the section would be skipped by mistake.
	if descriptor.End.UnixNano() <= 0 {
		return true
	}

	// The time range of a section is closed and the hint ranges are half-open. So the check admits
	// a section that ends at the start of a hint range.
	return t.hints.OverlapsClosed(descriptor.Start, descriptor.End)
}

// admittedSections returns the sections of batch that admitsSection admits, in their order. It
// returns batch itself when the query has no hints.
func (t QueryTimeRange) admittedSections(batch metastore.DataobjSectionDescriptors) metastore.DataobjSectionDescriptors {
	if !t.hasHints() {
		return batch
	}

	admitted := make(metastore.DataobjSectionDescriptors, 0, len(batch))
	for _, descriptor := range batch {
		if t.admitsSection(descriptor) {
			admitted = append(admitted, descriptor)
		}
	}
	return admitted
}
