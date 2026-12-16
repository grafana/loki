package logs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"
	"strconv"
	"unsafe"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/rangeset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/slicegrow"
)

// StreamRowRange is the half-open range [Start, End) of section rows that belong to one stream.
type StreamRowRange struct {
	StreamID   int64
	Start, End int64
}

// StreamRowRanges is a list of [StreamRowRange] values.
type StreamRowRanges []StreamRowRange

// ToRangeSet returns the rows of the ranges as a set of dataset row numbers.
func (r StreamRowRanges) ToRangeSet() rangeset.Set {
	rows := make([]rangeset.Range, len(r))
	for i, rng := range r {
		rows[i] = rangeset.Range{Start: uint64(rng.Start), End: uint64(rng.End)}
	}
	return rangeset.From(rows...)
}

// ToValuedRowRanges returns the ranges as dataset ranges that hold the stream ID as value.
func (r StreamRowRanges) ToValuedRowRanges() []dataset.ValuedRowRange {
	values := make([]dataset.ValuedRowRange, len(r))
	for i, rng := range r {
		values[i] = dataset.ValuedRowRange{Start: rng.Start, End: rng.End, Value: rng.StreamID}
	}
	return values
}

// RowReader reads the set of logs from an [Object].
//
// [RowReader.Read] returns the logs as [Record] values. [RowReader.ReadRecordBatch] returns them
// as a [RecordBatch], with one array for each column. Calls of the two methods can follow each
// other. With stream row ranges, only ReadRecordBatch works.
type RowReader struct {
	sec   *Section
	ready bool

	matchIDs   map[int64]struct{}
	predicates []RowPredicate

	// streamRowRanges are the rows to read, set by SetStreamRowRanges. When the projection holds
	// the stream ID, the reader does not read the stream-ID column and sets RecordBatch.StreamID
	// from these ranges.
	streamRowRanges StreamRowRanges

	// Column projection. When projected is false, every recognized column is read.
	projected    bool
	projTypes    map[ColumnType]struct{}
	projMetadata map[string]struct{}

	buf []dataset.Row

	reader *dataset.RowReader

	// projSectionColumns are the projected columns, in the same order as the dataset columns
	// given to the reader. Read and ReadRecordBatch match the values of a row, or the arrays of a
	// record batch, to these columns by position, so the two must stay aligned. It holds every
	// recognized column when no projection is set.
	//
	// With stream row ranges, it still holds the stream-ID column. The reader does not read that
	// column, but the record batch holds an array for it.
	projSectionColumns []*Column

	// projMetadataColumns is the number of projected metadata columns. newRecordBatch uses it to size
	// RecordBatch.Metadata.
	projMetadataColumns int
}

var errRowReaderNotOpen = errors.New("row reader not opened")

// NewRowReader creates a new RowReader that reads from the provided [Section].
//
// Call [RowReader.Open] before calling [RowReader.Read] or [RowReader.ReadRecordBatch].
func NewRowReader(sec *Section) *RowReader {
	var lr RowReader
	lr.Reset(sec)
	return &lr
}

// Open initializes RowReader resources.
//
// Open must be called before [RowReader.Read] or [RowReader.ReadRecordBatch]. Open is safe to
// call multiple times. Open is a no-op when the reader has no section.
func (r *RowReader) Open(ctx context.Context) error {
	if r.sec == nil || r.ready {
		return nil
	}

	if err := r.initReader(ctx); err != nil {
		_ = r.Close()
		return fmt.Errorf("initializing row reader: %w", err)
	}
	return nil
}

// MatchStreams provides a sequence of stream IDs for the logs reader to match.
// [RowReader.Read] will only return logs for the provided stream IDs.
//
// MatchStreams may be called multiple times to match multiple sets of streams.
//
// MatchStreams may only be called before reading begins or after a call to
// [RowReader.Reset].
func (r *RowReader) MatchStreams(ids iter.Seq[int64]) error {
	if r.ready {
		return fmt.Errorf("cannot change matched streams after reading has started")
	}
	if r.streamRowRanges != nil {
		return errors.New("cannot match streams after matching stream row ranges")
	}

	if r.matchIDs == nil {
		r.matchIDs = make(map[int64]struct{})
	}
	for id := range ids {
		r.matchIDs[id] = struct{}{}
	}
	return nil
}

// SetStreamRowRanges makes [RowReader.ReadRecordBatch] return only the rows in ranges.
//
// When the projection holds the stream ID, the reader does not read the stream-ID column. It sets
// the stream ID of each record from the range that holds its row. The reader does not check that
// the rows belong to the stream of their range. A projection of only the stream ID makes
// [RowReader.Open] return an error, because the reader needs one more column to read.
//
// [RowReader.Read] returns an error when ranges are set.
//
// ranges must hold at least one range. Each range must hold at least one row and start at row 0 or
// later. The ranges must be sorted by Start and must not overlap. The reader keeps the slice and
// never changes it, so the caller must not change it before the next [RowReader.Reset].
//
// SetStreamRowRanges returns an error when the reader already has stream row ranges or matched
// streams. It may only be called before reading begins or after a call to [RowReader.Reset].
func (r *RowReader) SetStreamRowRanges(ranges StreamRowRanges) error {
	if r.ready {
		return errors.New("cannot change matched stream row ranges after reading has started")
	}
	if len(r.matchIDs) > 0 {
		return errors.New("cannot match stream row ranges after matching streams")
	}
	if r.streamRowRanges != nil {
		return errors.New("stream row ranges are already matched")
	}
	if len(ranges) == 0 {
		return errors.New("stream row ranges must not be empty")
	}
	for i, rng := range ranges {
		if rng.Start < 0 || rng.End <= rng.Start {
			return fmt.Errorf("invalid stream row range [%d, %d)", rng.Start, rng.End)
		}
		if i > 0 && rng.Start < ranges[i-1].End {
			return fmt.Errorf("stream row range [%d, %d) is not after the range before it", rng.Start, rng.End)
		}
	}

	r.streamRowRanges = ranges
	return nil
}

// SetPredicate sets the predicates to use for filtering logs. [RowReader.Read]
// will only return logs for which the predicate passes.
//
// Predicates may only be set before reading begins or after a call to
// [RowReader.Reset].
func (r *RowReader) SetPredicates(p []RowPredicate) error {
	if r.ready {
		return fmt.Errorf("cannot change predicate after reading has started")
	}

	r.predicates = p
	return nil
}

// SetProjectedColumns restricts the [Record] and the [RecordBatch] to the given column types plus
// the metadata columns named in metadataNames. A [ColumnTypeMetadata] entry in types selects all
// metadata columns instead.
//
// The field of a column that is not projected comes back as its zero value in a [Record], and
// as nil in a [RecordBatch].
//
// The reader reads the columns a match of stream IDs or a predicate needs, even when the caller
// does not list them. It does not decode them into the [Record] or the [RecordBatch].
//
// When the section holds no such column, a metadata or message predicate evaluates against the
// empty value.
//
// When the section holds none of the projected columns, Open returns an error.
//
// When SetProjectedColumns is not called, every recognized column is projected.
//
// SetProjectedColumns may only be called before reading begins or after a call to
// [RowReader.Reset].
func (r *RowReader) SetProjectedColumns(types []ColumnType, metadataNames []string) error {
	if r.ready {
		return fmt.Errorf("cannot change projected columns after reading has started")
	}

	if len(types) == 0 && len(metadataNames) == 0 {
		return fmt.Errorf("projection must select at least one column")
	}

	r.projTypes = make(map[ColumnType]struct{}, len(types))
	for _, t := range types {
		r.projTypes[t] = struct{}{}
	}
	r.projMetadata = make(map[string]struct{}, len(metadataNames))
	for _, name := range metadataNames {
		r.projMetadata[name] = struct{}{}
	}
	r.projected = true
	return nil
}

// Read reads up to the next len(s) records from the reader and stores them
// into s. It returns the number of records read and any error encountered. At
// the end of the logs section, Read returns 0, io.EOF.
func (r *RowReader) Read(ctx context.Context, s []Record) (int, error) {
	if r.sec == nil {
		return 0, io.EOF
	}

	if !r.ready {
		return 0, errRowReaderNotOpen
	}
	if r.streamRowRanges != nil {
		return 0, errors.New("reading rows does not support stream row ranges, use ReadRecordBatch")
	}

	r.buf = slicegrow.GrowToCap(r.buf, len(s))
	r.buf = r.buf[:len(s)]

	n, err := r.reader.Read(ctx, r.buf)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, fmt.Errorf("reading rows: %w", err)
	} else if n == 0 && errors.Is(err, io.EOF) {
		return 0, io.EOF
	}

	for i := range r.buf[:n] {
		err := DecodeRow(r.projSectionColumns, r.buf[i], &s[i])
		if err != nil {
			return i, fmt.Errorf("decoding record: %w", err)
		}
	}

	return n, nil
}

func unsafeSlice(data string, capacity int) []byte {
	if capacity <= 0 {
		capacity = len(data)
	}
	return unsafe.Slice(unsafe.StringData(data), capacity)
}

func unsafeString(data []byte) string {
	return unsafe.String(unsafe.SliceData(data), len(data))
}

func (r *RowReader) initReader(ctx context.Context) error {
	dset, err := r.sec.makeDataset()
	if err != nil {
		return fmt.Errorf("creating section dataset: %w", err)
	}

	// datasetColumns and sectionColumns are parallel: datasetColumns[i] describes the same
	// column as sectionColumns[i]. The projection below filters both together so they stay
	// that way, because the reader addresses a row's values by position.
	datasetColumns, sectionColumns := dset.Columns(), r.sec.Columns()

	// The stream match and the predicates look their columns up among all the columns. So they
	// work whether or not the projection lists those columns. Only the projected columns go
	// into the records.
	projectedDatasetColumns, projectedSectionColumns := datasetColumns, sectionColumns
	if r.projected {
		projectedDatasetColumns, projectedSectionColumns = projectColumns(datasetColumns, sectionColumns, r.projTypes, r.projMetadata)

		// The section holds none of the projected columns, so every record would be empty. Report
		// it here instead of reading rows that hold nothing.
		if len(projectedDatasetColumns) == 0 {
			return fmt.Errorf("none of the projected columns are present in the section")
		}
	}

	// The matched stream IDs are not part of r.predicates, so build them as a separate
	// predicate; RowReaderOptions.Predicates are ANDed together.
	var predicates []dataset.Predicate
	if p := streamIDPredicate(maps.Keys(r.matchIDs), datasetColumns, sectionColumns); p != nil {
		predicates = append(predicates, p)
	}

	// Row ranges replace the stream-ID predicate. The dataset reader computes a projected stream-ID
	// column from the ranges, so it does not read that column.
	var (
		rowRanges      *rangeset.Set
		streamIDColumn *dataset.ValuedRowRangeColumn
	)
	if r.streamRowRanges != nil {
		set := r.streamRowRanges.ToRangeSet()
		rowRanges = &set

		if i := slices.IndexFunc(projectedSectionColumns, func(col *Column) bool { return col.Type == ColumnTypeStreamID }); i >= 0 {
			if len(projectedSectionColumns) == 1 {
				return errors.New("stream row ranges need a second projected column besides the stream ID")
			}

			// Copy before the delete. slices.Delete shifts the elements in place and, with no
			// projection, the slice is the one that dset.Columns returns.
			projectedDatasetColumns = slices.Delete(slices.Clone(projectedDatasetColumns), i, i+1)
			streamIDColumn = &dataset.ValuedRowRangeColumn{Index: i, Ranges: r.streamRowRanges.ToValuedRowRanges()}
		}
	}

	for _, predicate := range r.predicates {
		p := translateLogsPredicate(predicate, datasetColumns, sectionColumns)

		// A constant predicate that keeps every row constrains nothing, so drop it. One that
		// drops every row stays: the dataset reader prunes it to an empty row range, so the
		// read ends cleanly without touching object storage.
		if keep, ok := dataset.IsConstPredicate(p); ok && keep {
			continue
		}

		predicates = append(predicates, p)
	}

	readerOpts := dataset.RowReaderOptions{
		Dataset:              dset,
		ProjectedColumns:     projectedDatasetColumns,
		Predicates:           predicates,
		RowRanges:            rowRanges,
		ValuedRowRangeColumn: streamIDColumn,
		PrefetchAllOnOpen:    true,
	}

	if r.reader == nil {
		r.reader = dataset.NewRowReader(readerOpts)
	} else {
		r.reader.Reset(readerOpts)
	}
	if err := r.reader.Open(ctx); err != nil {
		return fmt.Errorf("opening row reader: %w", err)
	}

	r.projSectionColumns = projectedSectionColumns
	r.projMetadataColumns = 0
	for _, column := range projectedSectionColumns {
		if column.Type == ColumnTypeMetadata {
			r.projMetadataColumns++
		}
	}
	r.ready = true
	return nil
}

// projectColumns keeps the columns the projection selects, returning the dataset and
// section slices still aligned by position.
func projectColumns(datasetColumns []dataset.Column, sectionColumns []*Column, types map[ColumnType]struct{}, metadataNames map[string]struct{}) ([]dataset.Column, []*Column) {
	_, allMetadata := types[ColumnTypeMetadata]

	outDataset := make([]dataset.Column, 0, len(datasetColumns))
	outSection := make([]*Column, 0, len(sectionColumns))
	for i, col := range sectionColumns {
		var keep bool
		if col.Type == ColumnTypeMetadata {
			_, named := metadataNames[col.Name]
			keep = allMetadata || named
		} else {
			_, keep = types[col.Type]
		}
		if keep {
			outDataset = append(outDataset, datasetColumns[i])
			outSection = append(outSection, col)
		}
	}
	return outDataset, outSection
}

// Reset resets the RowReader with a new Section to read from. Reset allows
// reusing a RowReader without allocating a new one.
//
// Any set predicate, stream match and column projection are cleared when Reset is called.
//
// Reset may be called with a nil section to clear the RowReader without needing a new one.
func (r *RowReader) Reset(sec *Section) {
	r.sec = sec
	r.ready = false

	clear(r.matchIDs)
	r.predicates = nil
	r.streamRowRanges = nil

	r.projected = false
	clear(r.projTypes)
	clear(r.projMetadata)
	r.projSectionColumns = nil
	r.projMetadataColumns = 0

	// We leave r.reader as-is to avoid reallocating; it'll be reset on the first
	// call to Open.
}

// Close closes the RowReader and releases any resources it holds. Closed
// RowReaders can be reused by calling [RowReader.Reset].
func (r *RowReader) Close() error {
	if r.reader != nil {
		return r.reader.Close()
	}
	return nil
}

func streamIDPredicate(ids iter.Seq[int64], columns []dataset.Column, columnDesc []*Column) dataset.Predicate {
	members := slices.Collect(ids)

	// No IDs means no stream filter at all. Decide that before looking the column up, so an
	// unmatched read does not depend on whether the column was projected: reading the whole
	// section without projecting the stream ID would otherwise drop every row.
	if len(members) == 0 {
		return nil
	}

	streamIDColumn := findDatasetColumn(columns, columnDesc, func(col *Column) bool {
		return col.Type == ColumnTypeStreamID
	})
	if streamIDColumn == nil {
		return dataset.FalsePredicate{}
	}

	// A logs section keeps the rows of one stream together, so consecutive rows usually share
	// a stream ID and the memoized set skips most map lookups.
	//
	// A memoized set is not safe for concurrent use. Each call builds a new set, and the
	// reader that owns the predicate uses it on one goroutine.
	return dataset.InPredicate{
		Column: streamIDColumn,
		Values: dataset.NewMemoizedInt64ValueSetOf(members...),
	}
}

// translateLogsPredicate converts p into the equivalent dataset predicate.
func translateLogsPredicate(p RowPredicate, dsetColumns []dataset.Column, actualColumns []*Column) dataset.Predicate {
	if p == nil {
		return nil
	}

	switch p := p.(type) {
	case AndRowPredicate:
		return dataset.FoldAndPredicate(
			translateLogsPredicate(p.Left, dsetColumns, actualColumns),
			translateLogsPredicate(p.Right, dsetColumns, actualColumns),
		)

	case OrRowPredicate:
		return dataset.FoldOrPredicate(
			translateLogsPredicate(p.Left, dsetColumns, actualColumns),
			translateLogsPredicate(p.Right, dsetColumns, actualColumns),
		)

	case NotRowPredicate:
		return dataset.FoldNotPredicate(translateLogsPredicate(p.Inner, dsetColumns, actualColumns))

	case TimeRangeRowPredicate:
		timeColumn := findDatasetColumn(dsetColumns, actualColumns, func(col *Column) bool {
			return col.Type == ColumnTypeTimestamp
		})
		if timeColumn == nil {
			return dataset.FalsePredicate{}
		}
		return convertLogsTimePredicate(p, timeColumn)

	case LogMessageFilterRowPredicate:
		messageColumn := findDatasetColumn(dsetColumns, actualColumns, func(col *Column) bool {
			return col.Type == ColumnTypeMessage
		})
		if messageColumn == nil {
			// The section holds no message column, so every row reads as an empty line.
			return dataset.NewConstPredicate(p.Keep(nil))
		}

		fp := dataset.FuncPredicate{
			Column: messageColumn,
			Keep: func(_ dataset.Column, value dataset.Value) bool {
				// A nil value reads as an empty line.
				if value.IsNil() {
					return p.Keep(nil)
				}
				return p.Keep(value.Binary())
			},
		}
		if p.KeepBatch != nil {
			fp.KeepBatch = func(_ dataset.Column, values *columnar.UTF8, dstIndexes []int32) []int32 {
				return p.KeepBatch(values.Data(), values.Offsets(), dstIndexes)
			}
		}
		return fp

	case MetadataMatcherRowPredicate:
		metadataColumn := findDatasetColumn(dsetColumns, actualColumns, func(col *Column) bool {
			return col.Type == ColumnTypeMetadata && col.Name == p.Key
		})
		if metadataColumn == nil {
			// The section holds no column for the key, so every row reads as an empty value
			// for it. Keep the whole section when the empty value matches, drop it otherwise.
			return dataset.NewConstPredicate(p.Value == "")
		}
		return dataset.EqualPredicate{
			Column: metadataColumn,
			Value:  dataset.BinaryValue(unsafeSlice(p.Value, 0)),
		}

	case MetadataFilterRowPredicate:
		metadataColumn := findDatasetColumn(dsetColumns, actualColumns, func(col *Column) bool {
			return col.Type == ColumnTypeMetadata && col.Name == p.Key
		})
		if metadataColumn == nil {
			// The section holds no column for the key, so every row reads as an empty value
			// for it. A negation such as key!="v" therefore keeps the whole section.
			return dataset.NewConstPredicate(p.Keep(p.Key, ""))
		}
		return dataset.FuncPredicate{
			Column: metadataColumn,
			Keep: func(_ dataset.Column, value dataset.Value) bool {
				return p.Keep(p.Key, valueToString(value))
			},
		}

	default:
		panic(fmt.Sprintf("unsupported predicate type %T", p))
	}
}

func convertLogsTimePredicate(p TimeRangeRowPredicate, column dataset.Column) dataset.Predicate {
	var (
		startTime = dataset.Int64Value(p.StartTime.UnixNano())
		endTime   = dataset.Int64Value(p.EndTime.UnixNano())

		start dataset.Predicate = dataset.GreaterThanPredicate{Column: column, Value: startTime}
		end   dataset.Predicate = dataset.LessThanPredicate{Column: column, Value: endTime}
	)
	if p.IncludeStart {
		start = dataset.GreaterThanOrEqualPredicate{Column: column, Value: startTime}
	}
	if p.IncludeEnd {
		end = dataset.LessThanOrEqualPredicate{Column: column, Value: endTime}
	}

	return dataset.AndPredicate{
		Left:  start,
		Right: end,
	}
}

func findDatasetColumn(columns []dataset.Column, actual []*Column, check func(*Column) bool) dataset.Column {
	for i, desc := range actual {
		if check(desc) {
			return columns[i]
		}
	}
	return nil
}

func valueToString(value dataset.Value) string {
	switch value.Type() {
	case datasetmd.PHYSICAL_TYPE_UNSPECIFIED:
		return ""
	case datasetmd.PHYSICAL_TYPE_INT64:
		return strconv.FormatInt(value.Int64(), 10)
	case datasetmd.PHYSICAL_TYPE_UINT64:
		return strconv.FormatUint(value.Uint64(), 10)
	case datasetmd.PHYSICAL_TYPE_BINARY:
		return unsafeString(value.Binary())
	default:
		panic(fmt.Sprintf("unsupported value type %s", value.Type()))
	}
}
