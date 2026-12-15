package dataobjread

import (
	"context"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"

	"github.com/go-kit/log/level"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	util_server "github.com/grafana/loki/v3/pkg/util/server"
)

// The outcomes of planning the row ranges of one logs section. They are the values of the outcome
// metric label. Every outcome except rangesUsed means the reader matches stream IDs.
const (
	rangesUsed              = "used"
	rangesScanFailed        = "scan_failed"
	rangesStreamsUnreadable = "streams_unreadable"
	rangesSortOrder         = "sort_order"
	rangesNoStreamIDs       = "no_stream_id_stats"
	rangesNoLayout          = "no_layout"
	rangesSectionOrder      = "section_order"
	rangesRowCount          = "row_count_mismatch"
	rangesSectionBounds     = "section_bounds"
	rangesStreamMissing     = "stream_missing"
	rangesStreamNoRows      = "stream_without_rows"
)

var rangesOutcomes = []string{
	rangesUsed, rangesScanFailed, rangesStreamsUnreadable, rangesSortOrder, rangesNoStreamIDs,
	rangesNoLayout, rangesSectionOrder, rangesRowCount, rangesSectionBounds, rangesStreamMissing,
	rangesStreamNoRows,
}

const scanConcurrency = 16

// sectionScan is what the metadata of one logs section tells about its rows.
type sectionScan struct {
	idx            int
	sortedByStream bool // The primary sort order is the stream ID, ascending.
	streamIDs      logs.StreamIDInfo
	hasStreamIDs   bool
}

// sectionPlace is where one logs section sits in the row sequence of the tenant in an object.
type sectionPlace struct {
	start, rows int64
}

// rowLayout locates the logs sections and the streams in the row sequence of a tenant in an object.
//
// The sequence is sorted by stream ID, and the logs sections are consecutive slices of it. The rows
// of a stream start after the rows of all streams with a smaller ID. The streams section holds the
// row count of each stream. It also records a layout, which means the logs sections sort their rows
// by its stream IDs. buildRowLayout checks these assumptions.
type rowLayout struct {
	places map[int]sectionPlace
	spans  map[int64]streams.RowSpan
}

// scanLogsSections opens every logs section of the tenant and reads what the layout checks need.
// It opens sections the query does not read, because the rows of a section start after the rows
// of all earlier sections. The result is in ascending section order.
func (o *openObject) scanLogsSections(ctx context.Context) ([]sectionScan, error) {
	indexes := slices.Sorted(maps.Keys(o.tenant.Logs))
	scans := make([]sectionScan, len(indexes))

	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(scanConcurrency)
	for i, idx := range indexes {
		group.Go(func() (err error) {
			defer o.recoverScanPanic(&err)

			section, err := o.logsSection(ctx, idx)
			if err != nil {
				return err
			}

			scan := sectionScan{idx: idx}
			if column, direction, err := section.PrimarySortOrder(); err == nil {
				scan.sortedByStream = column == logs.ColumnTypeStreamID && direction == logs.SortDirectionAscending
			}
			scan.streamIDs, scan.hasStreamIDs = section.StreamIDInfo()
			scans[i] = scan
			return nil
		})
	}
	return scans, group.Wait()
}

// recoverScanPanic turns a panic into *err. Defer it directly. Nothing above a planner goroutine
// can recover its panic, and an unrecovered one crashes the querier.
func (o *openObject) recoverScanPanic(err *error) {
	if panicked := recover(); panicked != nil {
		util_server.RecordPanic()
		level.Error(util_log.Logger).Log(
			"msg", "panic scanning the logs sections of a data object",
			"object", o.path,
			"panic", panicked,
			"stack", string(debug.Stack()),
		)
		*err = fmt.Errorf("scanning the logs sections of data object %q: %v", o.path, panicked)
	}
}

// buildRowLayout returns the layout of the object. It returns a nil layout and an outcome when the
// object breaks the assumptions of rowLayout, or the planner cannot check them. It returns an error
// only when ctx ends.
//
// scans and scanErr come from scanLogsSections. listed are the stream IDs that the metastore lists
// for the sections.
func (o *openObject) buildRowLayout(ctx context.Context, scans []sectionScan, scanErr error, listed []int64) (*rowLayout, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if scanErr != nil {
		logFallback(ctx, rangesScanFailed, o.path, "err", scanErr)
		return nil, rangesScanFailed, nil
	}
	if o.tenant.Streams == nil {
		logFallback(ctx, rangesStreamsUnreadable, o.path, "err", "the object holds no streams section for the tenant")
		return nil, rangesStreamsUnreadable, nil
	}

	places, sectionRows, outcome := placeSections(scans)
	if outcome != "" {
		logFallback(ctx, outcome, o.path)
		return nil, outcome, nil
	}

	// The bounds check needs the spans of the first and the last stream of every section.
	want := slices.Clone(listed)
	for _, scan := range scans {
		want = append(want, scan.streamIDs.Min, scan.streamIDs.Max)
	}

	var (
		spans      map[int64]streams.RowSpan
		streamRows int64
		hasLayout  bool
	)
	section, err := o.openStreamsSection(ctx)
	if err == nil {
		// Only a recorded layout guarantees that the logs sections sort their rows by the stream IDs
		// of the streams section.
		_, hasLayout, err = section.Layout()
	}
	if err == nil && hasLayout {
		spans, streamRows, err = section.ReadRowSpans(ctx, want)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, "", ctxErr
		}
		logFallback(ctx, rangesStreamsUnreadable, o.path, "err", err)
		return nil, rangesStreamsUnreadable, nil
	}
	if !hasLayout {
		logFallback(ctx, rangesNoLayout, o.path)
		return nil, rangesNoLayout, nil
	}

	if outcome := checkLayout(scans, places, spans, sectionRows, streamRows); outcome != "" {
		logFallback(ctx, outcome, o.path)
		return nil, outcome, nil
	}
	return &rowLayout{places: places, spans: spans}, rangesUsed, nil
}

// logFallback logs why the planner reads a data object, or one of its logs sections, by stream ID.
// The outcomes that show an inconsistent object or index log at warn level. The others come from
// objects that older writers produced, or from reads that failed, and log at debug level.
func logFallback(ctx context.Context, outcome, object string, keyvals ...any) {
	logger := util_log.WithContext(ctx, util_log.Logger)
	keyvals = append([]any{"msg", "reading data object by stream ID, its row layout does not allow row ranges", "outcome", outcome, "object", object}, keyvals...)
	switch outcome {
	case rangesSectionBounds, rangesStreamMissing, rangesStreamNoRows:
		level.Warn(logger).Log(keyvals...)
	default:
		level.Debug(logger).Log(keyvals...)
	}
}

// placeSections gives each logs section its place in the row sequence, in section order, and
// returns the rows of all sections. The outcome is empty when every section:
//   - is sorted by stream ID
//   - has a stream ID range
//   - has no stream ID below the highest stream ID of the section before it
func placeSections(scans []sectionScan) (map[int]sectionPlace, int64, string) {
	var (
		places = make(map[int]sectionPlace, len(scans))
		start  int64
	)
	for i, scan := range scans {
		switch {
		case !scan.sortedByStream:
			return nil, 0, rangesSortOrder
		case !scan.hasStreamIDs:
			return nil, 0, rangesNoStreamIDs
		case i > 0 && scan.streamIDs.Min < scans[i-1].streamIDs.Max:
			return nil, 0, rangesSectionOrder
		}
		places[scan.idx] = sectionPlace{start: start, rows: scan.streamIDs.Rows}
		start += scan.streamIDs.Rows
	}
	return places, start, ""
}

// checkLayout returns the outcome of the first failed check, or an empty string.
func checkLayout(scans []sectionScan, places map[int]sectionPlace, spans map[int64]streams.RowSpan, sectionRows, streamRows int64) string {
	// Older builders counted a duplicate in the streams section, then dropped it from the logs
	// section. Objects they wrote still exist, and their streams section has too many rows.
	if sectionRows != streamRows {
		return rangesRowCount
	}
	for _, scan := range scans {
		first, ok := spans[scan.streamIDs.Min]
		last, lastOK := spans[scan.streamIDs.Max]
		if !ok || !lastOK {
			return rangesStreamMissing
		}

		// The first stream of a section must hold its first row, and the last stream its last row.
		place := places[scan.idx]
		if place.start < first.Start || place.start >= first.Start+first.Rows ||
			place.start+place.rows <= last.Start || place.start+place.rows > last.Start+last.Rows {
			return rangesSectionBounds
		}
	}
	return ""
}

// rangesFor returns the row ranges of the streams in read that lie in one logs section, sorted by
// stream ID. It returns no ranges and an outcome when the layout cannot give them.
func (l *rowLayout) rangesFor(section int, read []int64) ([]logs.StreamRowRange, string) {
	place, ok := l.places[section]
	if !ok {
		return nil, rangesScanFailed
	}

	var ranges []logs.StreamRowRange
	for _, id := range slices.Sorted(slices.Values(read)) {
		span, ok := l.spans[id]
		if !ok {
			return nil, rangesStreamMissing
		}
		// The index lists each stream in read for this section. A stream with no rows here means the
		// index and the object disagree.
		start, end, ok := place.overlap(span)
		if !ok {
			return nil, rangesStreamNoRows
		}
		ranges = append(ranges, logs.StreamRowRange{StreamID: id, Start: start, End: end})
	}
	if len(ranges) == 0 {
		return nil, rangesStreamNoRows
	}
	return ranges, rangesUsed
}

// overlap returns the rows of span that lie in the section, as rows of the section. ok is false
// when there is none.
func (p sectionPlace) overlap(span streams.RowSpan) (start, end int64, ok bool) {
	start = max(span.Start, p.start) - p.start
	end = min(span.Start+span.Rows, p.start+p.rows) - p.start
	return start, end, end > start
}
