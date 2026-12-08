package dataset

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"

	"github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/bitmask"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/rangeset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/sliceclear"
	"github.com/grafana/loki/v3/pkg/memory"
	"github.com/grafana/loki/v3/pkg/xcap"
)

// RowReaderOptions configures how a [RowReader] will read [Row]s.
type RowReaderOptions struct {
	Dataset Dataset // Dataset to read from.

	// ProjectedColumns are the columns that a RowReader returns. Row.Values holds one Value per
	// projected column, in this order. A record batch from ReadRecordBatch holds one array per
	// projected column, in the same order. It is invalid to provide a Column that is not in Dataset.
	//
	// A predicate can read a column that is not projected. The reader reads that column to run
	// the predicate, and leaves it out of the rows and record batches it returns.
	ProjectedColumns []Column

	// Predicates filter the data returned by a RowReader. Predicates are
	// optional; if nil, all rows from ProjectedColumns are returned.
	//
	// Each column that a predicate reads must be in Dataset. It does not need to be in
	// ProjectedColumns.
	//
	// Holds a list of predicates that can be sequentially applied to the dataset.
	Predicates []Predicate

	// PrefetchAllOnOpen controls when pages are downloaded.
	//
	// If true, all pages are downloaded when the reader is opened.
	// If false, pages are downloaded lazily as they are read, targeting
	// [defaultTargetDownloadedBytes] bytes of cached pages at a time. Pages
	// required for the current read range are always downloaded even if they
	// exceed the target.
	PrefetchAllOnOpen bool

	// StatsTracker keeps track of the various reader internal stats.
	StatsTracker RowReaderStatsTracker
}

type RowReaderStatsTracker interface {
	OnColumnPredicateBuilt(column Column, stats ColumnReadPageStats)

	// OnPagesDownloaded receives the compressed and the uncompressed size of
	// each batch of pages that the reader downloads. The reader does not report
	// the pages that it prunes.
	OnPagesDownloaded(compressedBytes, uncompressedBytes int64)
}

type ColumnReadPageStats struct {
	Total    uint64
	Relevant uint64
}

// A RowReader reads rows from a [Dataset], as [Row]s with Read or as columnar
// record batches with ReadRecordBatch.
type RowReader struct {
	opts  RowReaderOptions
	ready bool // ready is true if the RowReader has been initialized.

	columns              []Column               // opts.ProjectedColumns, then the columns that only predicates read.
	projectedColumns     []Column               // Prefix of columns: the columns that Read keeps in Row.Values.
	columnsLookup        map[Column]int         // Find the index of a column in columns. The keys are the columns of the options, not the wrapped ones of the downloader.
	primaryColumnIndexes []int                  // Indexes of primary columns in columns.
	compiledPredicates   []compiledPredicate    // opts.Predicates with column indexes resolved, one per predicate.
	keepBatchPredicates  []*keepBatchPredicate  // One per predicate, nil for a row by row predicate.
	keepScratch          []int32                // Scratch for the indexes that KeepBatch returns.
	equalityPages        []*equalityPageTracker // One per predicate, nil for a predicate that is not a metadata equality.
	firstIsStreamID      bool                   // Whether the first predicate is a stream ID predicate.

	dl     *rowReaderDownloader // Bulk page download manager.
	row    int64                // The current row being read.
	inner  *basicRowReader      // Underlying reader that reads from columns.
	ranges rangeset.Set         // Valid ranges to read across the entire dataset.

	// The state of ReadRecordBatch.
	//
	// recordBatchScratch holds the memory that lives for one input record batch.
	// ReadRecordBatch reclaims it at the start of each input record batch. It holds:
	//   - the arrays that predicates test,
	//   - the pages that a read decodes before it copies the rows out,
	//   - the intermediate selections.
	recordBatchScratch    memory.Allocator
	currRecordBatch       recordBatch      // The input record batch that ReadRecordBatch is reading, or read last.
	recordBatchPageArrays []columnar.Array // Scratch for the page arrays that readColumnPages joins.
}

var errRowReaderNotOpen = errors.New("row reader not opened")

// NewRowReader creates a new RowReader from the provided options.
//
// Call [RowReader.Open] before calling [RowReader.Read] or [RowReader.ReadRecordBatch].
func NewRowReader(opts RowReaderOptions) *RowReader {
	var r RowReader
	r.Reset(opts)
	return &r
}

// Open initializes RowReader resources.
//
// Open must be called before [RowReader.Read] or [RowReader.ReadRecordBatch]. Open is
// safe to call multiple times.
func (r *RowReader) Open(ctx context.Context) error {
	if r.ready {
		return nil
	}

	if err := r.init(ctx); err != nil {
		_ = r.Close()
		return fmt.Errorf("initializing reader: %w", err)
	}
	return nil
}

// Read reads up to the next len(s) rows from r and stores them into s. It
// returns the number of rows read and any error encountered. At the end of the
// Dataset, Read returns 0, [io.EOF].
//
// Read returns an error if [RowReader.Open] was not called first.
func (r *RowReader) Read(ctx context.Context, s []Row) (passCount int, err error) {
	if len(s) == 0 {
		return 0, nil
	}

	if !r.ready {
		return 0, errRowReaderNotOpen
	}

	region := xcap.RegionFromContext(ctx)
	region.Record(dataobj.StatDatasetReadCalls.Observe(1))

	// Our Read implementation works by:
	//
	// 1. Determining the next row to read (aligned to a valid range),
	// 2. reading rows from primary columns up to len(s) or to the end of the
	//    range (whichever is lower),
	// 3. filtering those read rows based on the predicate, and finally
	// 4. filling the remaining secondary columns in the rows that pass the
	//    predicate.
	//
	// If a predicate is defined, primary columns are those used in the
	// predicate, and secondary columns are those not used in the predicate. If
	// there isn't a predicate, all columns are primary and no columns are
	// secondary. A column that only a predicate reads is primary, and Read cuts
	// it off the rows it returns.
	//
	// This approach means that one call to Read may return 0, nil if the
	// predicate filters out all rows, even if there are more rows in the dataset
	// that may pass the predicate.
	//
	// This *could* be improved by running the above steps in a loop until len(s)
	// rows have been read or we hit EOF. However, this would cause the remainder
	// of s to shrink each loop iteration, leading to more inner Reads (as the
	// buffer gets smaller and smaller).
	//
	// Improvements on this process must consider the trade-offs between less
	// calls to [RowReader.Read] while permitting the buffer to be as big as
	// possible on each call.

	// Trim the rows on every return path. The deferred call runs after the stats below, which
	// index Row.Values by position in r.columns.
	defer func() { r.trimToProjectedColumns(s[:passCount]) }()

	row, err := r.alignRow()
	if err != nil {
		return 0, err
	} else if _, err := r.inner.Seek(int64(row), io.SeekStart); err != nil {
		return 0, fmt.Errorf("failed to seek to row %d: %w", row, err)
	}

	currentRange := r.ranges.RangeFor(row)
	if !currentRange.IsValid() {
		// This should be unreachable; alignToRange already ensures that we're in a
		// range, or it returns io.EOF.
		return 0, fmt.Errorf("failed to find range for row %d", row)
	}

	readSize := min(len(s), int(currentRange.End-row))

	readRange := rangeset.Range{
		Start: row,
		End:   row + uint64(readSize),
	}
	r.dl.SetReadRange(readRange)

	var rowsRead int // tracks max rows accessed to move the [r.row] cursor

	// If there are no predicates, read all columns in the dataset
	if len(r.opts.Predicates) == 0 {
		count, err := r.inner.ReadColumns(ctx, r.primaryColumns(), s[:readSize])
		if err != nil && !errors.Is(err, io.EOF) {
			return count, err
		} else if count == 0 && errors.Is(err, io.EOF) {
			return 0, io.EOF
		}

		rowsRead = count
		passCount = count

		var primaryColumnBytes int64
		for i := range count {
			primaryColumnBytes += s[i].Size()
		}

		region.Record(dataobj.StatDatasetPrimaryRowsRead.Observe(int64(rowsRead)))
		region.Record(dataobj.StatDatasetPrimaryRowBytes.Observe(primaryColumnBytes))
	} else {
		rowsRead, passCount, err = r.readAndFilterPrimaryColumns(ctx, readSize, s[:readSize])
		if err != nil {
			return passCount, err
		}
	}

	if secondary := r.secondaryColumns(); len(secondary) > 0 && passCount > 0 {
		// Mask out any ranges that aren't in s[:passCount], so that filling in
		// secondary columns doesn't consider downloading pages not used for the
		// Fill.
		//
		// This mask is only needed for secondary filling in our read range, as the
		// next call to [RowReader.Read] will move the read range forward and these
		// rows will never be considered.
		for maskedRange := range buildMask(readRange, s[:passCount]) {
			r.dl.Mask(maskedRange)
		}

		count, err := r.inner.Fill(ctx, secondary, s[:passCount])
		if err != nil && !errors.Is(err, io.EOF) {
			return count, err
		} else if count != passCount {
			return count, fmt.Errorf("failed to fill rows: expected %d, got %d", passCount, count)
		}

		var totalBytesFilled int64
		for i := range count {
			totalBytesFilled += s[i].Size() - s[i].SizeOfColumns(r.primaryColumnIndexes)
		}

		region.Record(dataobj.StatDatasetSecondaryRowsRead.Observe(int64(count)))
		region.Record(dataobj.StatDatasetSecondaryRowBytes.Observe(totalBytesFilled))
	}

	// We only advance r.row after we successfully read and filled rows. This
	// allows the caller to retry reading rows if a sporadic error occurs.
	r.row += int64(rowsRead)
	return passCount, nil
}

// trimToProjectedColumns cuts the values of the columns that only predicates read off the end of
// Row.Values for each of rows. The capacity of Row.Values keeps them, so a Read into the same Row
// reuses their memory.
func (r *RowReader) trimToProjectedColumns(rows []Row) {
	if len(r.columns) == len(r.projectedColumns) {
		return
	}
	for i := range rows {
		rows[i].Values = rows[i].Values[:len(r.projectedColumns)]
	}
}

// readAndFilterPrimaryColumns reads the primary columns from the dataset
// and filters the rows by sequentially applying the predicates.
//
// For each predicate evaluation, only the required columns are loaded.
// Rows are filtered at each step with subsequent predicates only having to fill
// the columns on the reduced row range.
//
// It returns three values:
//   - the number of rows read, including the rows that fail a predicate, because the caller must
//     move past them,
//   - the number of rows that pass every predicate,
//   - an error.
//
// The rows that pass are at the front of s, in ascending Row.Index order. It returns io.EOF, with
// both counts zero, when every column of the first predicate has no more rows.
//
// r.opts.Predicates must not be empty, and the first predicate must reference at least one column.
func (r *RowReader) readAndFilterPrimaryColumns(ctx context.Context, readSize int, s []Row) (int, int, error) {
	var (
		passCount          int // number of rows that passed the predicate
		primaryColumnBytes int64
		// filledColumns lists the columns that every row in s[:readSize] already holds.
		filledColumns = make(map[Column]struct{}, len(r.primaryColumnIndexes))
		region        = xcap.RegionFromContext(ctx)
	)

	// Use ReadColumns for the first predicate, not Fill. ReadColumns sets Row.Index, which Fill
	// needs.
	columns, idxs := r.predicateColumns(r.opts.Predicates[0], func(Column) bool { return true })

	rowsRead, err := r.inner.ReadColumns(ctx, columns, s[:readSize])
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, err
	} else if rowsRead == 0 && errors.Is(err, io.EOF) {
		return 0, 0, io.EOF
	}
	for _, c := range columns {
		filledColumns[c] = struct{}{}
	}
	for j := range rowsRead {
		primaryColumnBytes += s[j].SizeOfColumns(idxs)
	}
	readSize = rowsRead

	// The first predicate finds its columns already filled, so it only filters.
	for i, p := range r.opts.Predicates {
		var readBytes int64
		if r.keepBatchPredicates[i] != nil {
			passCount, readBytes, err = r.evalKeepBatchPredicate(ctx, r.keepBatchPredicates[i], s[:readSize])
		} else {
			passCount, readBytes, err = r.evalPredicate(ctx, p, r.compiledPredicates[i], s[:readSize], filledColumns)
		}
		if err != nil {
			return rowsRead, 0, err
		}
		primaryColumnBytes += readBytes

		// Track rows that are relevant to the stream matchers.
		// This is updated only if the first predicate is streamID
		// any other applied predicates measure query selectivity.
		if i == 0 && isStreamIDPredicate(p) {
			region.Record(dataobj.StatStreamRelevantRows.Observe(int64(passCount)))
		}

		if passCount == 0 {
			// No rows passed the predicate, so we can stop early.
			break
		}

		readSize = passCount
	}

	region.Record(dataobj.StatDatasetPrimaryRowsRead.Observe(int64(rowsRead)))
	region.Record(dataobj.StatDatasetPrimaryRowBytes.Observe(primaryColumnBytes))

	return rowsRead, passCount, nil
}

// evalPredicate moves the rows that pass p to the front of rows and returns how many pass.
//
// compiled must be the compiled form of p. Every row must have Row.Index set to its dataset row,
// because Fill reads it. filledColumns lists the columns that every row already holds.
//
// evalPredicate fills the columns of p that filledColumns lacks and adds them to filledColumns. It
// returns the size in bytes of the values it filled, summed over rows. On error it returns zero
// values and leaves filledColumns unchanged. Rows can be partly filled but are not reordered.
//
// The rows that pass keep their relative order, so their Row.Index values stay ascending. Fill
// reads each column forward, and the page mask of the secondary columns needs ascending indexes.
// The order of the other rows is undefined.
func (r *RowReader) evalPredicate(ctx context.Context, p Predicate, compiled compiledPredicate, rows []Row, filledColumns map[Column]struct{}) (int, int64, error) {
	columns, idxs := r.predicateColumns(p, func(c Column) bool {
		// keep only columns that haven't been filled yet.
		_, ok := filledColumns[c]
		return !ok
	})

	if len(columns) > 0 {
		count, err := r.inner.Fill(ctx, columns, rows)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, 0, err
		} else if count != len(rows) {
			return 0, 0, fmt.Errorf("failed to fill rows: expected %d, got %d", len(rows), count)
		}
	}

	var (
		passCount   int
		filledBytes int64
	)
	for j := range rows {
		filledBytes += rows[j].SizeOfColumns(idxs)

		if !compiled.evalRow(rows[j]) {
			continue
		}
		// We move rows[j] to rows[passCount] by *swapping* the rows. Copying would
		// result in the Row.Values slice existing in two places in the buffer,
		// which causes memory corruption when filling in rows.
		rows[passCount], rows[j] = rows[j], rows[passCount]
		passCount++
	}

	for _, c := range columns {
		filledColumns[c] = struct{}{}
	}

	return passCount, filledBytes, nil
}

// evalKeepBatchPredicate reads the column of bp for rows and keeps the rows that pass. It moves the
// passing rows to the front of rows. It returns the number of passing rows and the size in
// bytes of the values it read. It copies the value of a passing row into the row only when the
// column is projected. On error it returns zero values.
func (r *RowReader) evalKeepBatchPredicate(ctx context.Context, bp *keepBatchPredicate, rows []Row) (int, int64, error) {
	var (
		pass      = 0
		readBytes int64
		keep      = r.keepScratch
	)
	_, err := r.inner.visitColumn(ctx, r.allColumns()[bp.index], rows, func(offset int, values *columnar.UTF8) error {
		readBytes += int64(values.DataLen())

		keep = bp.predicate.KeepBatch(bp.predicate.Column, values, keep[:0])
		prev := int32(-1)
		for _, k := range keep {
			if k <= prev || int(k) >= values.Len() {
				return fmt.Errorf("batch predicate kept index %d of %d values after index %d, want ascending indexes in range", k, values.Len(), prev)
			}
			prev = k

			// Ascending indexes guarantee pass <= j. We move rows[j] to rows[pass] by *swapping* the
			// rows. Copying would result in the Row.Values slice existing in two places in the
			// buffer, which causes memory corruption when filling in rows.
			j := offset + int(k)
			rows[pass], rows[j] = rows[j], rows[pass]
			if bp.projected {
				copyUTF8Value(&rows[pass].Values[bp.index], values, int(k))
			}
			pass++
		}
		return nil
	})
	r.keepScratch = keep[:0]
	if err != nil {
		return 0, 0, err
	}
	return pass, readBytes, nil
}

// alignRow returns r.row if it is a valid row in ranges, or adjusts r.row to
// the next valid row in ranges.
func (r *RowReader) alignRow() (uint64, error) {
	if r.ranges.IncludesValue(uint64(r.row)) {
		return uint64(r.row), nil
	}

	nextRow, ok := r.ranges.Next(uint64(r.row))
	if !ok {
		return 0, io.EOF
	}
	r.row = int64(nextRow)
	return nextRow, nil
}

// compilePredicates compiles each of r.opts.Predicates into a [compiledPredicate] with column
// references resolved to Row value indexes. It returns an error if a predicate column is missing
// from r.columnsLookup, or if a func predicate has no Keep function. initColumns adds every
// predicate column, so a missing column means a bug in the reader.
func (r *RowReader) compilePredicates() error {
	for _, p := range r.opts.Predicates {
		cp, err := compilePredicate(p, r.columnsLookup)
		if err != nil {
			return err
		}
		r.compiledPredicates = append(r.compiledPredicates, cp)
	}
	return nil
}

// initKeepBatchPredicates decides which predicates [RowReader.Read] runs on an array of values at
// once. Read calls KeepBatch only for a func predicate that sets KeepBatch and:
//   - is not the first predicate,
//   - is not inside And, Or or Not,
//   - reads a binary column,
//   - reads a column that no other predicate reads.
//
// Read calls Keep for every other predicate.
func (r *RowReader) initKeepBatchPredicates() {
	r.keepBatchPredicates = make([]*keepBatchPredicate, len(r.opts.Predicates))

	// predicatesPerColumn counts the leaf predicates that read each column.
	predicatesPerColumn := make(map[Column]int)
	for _, p := range r.opts.Predicates {
		WalkPredicateColumn(p, func(c Column) { predicatesPerColumn[c]++ })
	}

	for i, p := range r.opts.Predicates {
		// Only a FuncPredicate with a KeepBatch function can run on an array. A predicate inside
		// an And, Or or Not is not a FuncPredicate here, so it stays on the row path.
		fp, ok := p.(FuncPredicate)
		if !ok || fp.KeepBatch == nil {
			continue
		}

		// ReadColumns reads the columns of the first predicate into every row before the predicates
		// run. KeepBatch would have nothing left to skip there.
		if i == 0 {
			continue
		}

		// The KeepBatch path does not mark its column as filled. A second predicate on the same column
		// would read it again and count its bytes twice. So predicates that share a column stay on
		// the row path.
		if predicatesPerColumn[fp.Column] != 1 {
			continue
		}

		// KeepBatch tests an array of binary values.
		if fp.Column.ColumnDesc().Type.Physical != datasetmd.PHYSICAL_TYPE_BINARY {
			continue
		}

		index, ok := r.columnsLookup[fp.Column]
		if !ok {
			continue
		}
		r.keepBatchPredicates[i] = &keepBatchPredicate{
			predicate: fp,
			index:     index,
			projected: index < len(r.projectedColumns),
		}
	}
}

// initEqualityPageTrackers builds a tracker for each predicate that is an
// equality on a metadata column. It reads the columns of the downloader, so
// call initDownloader first.
func (r *RowReader) initEqualityPageTrackers(ctx context.Context) error {
	r.equalityPages = make([]*equalityPageTracker, len(r.opts.Predicates))
	for i, p := range r.opts.Predicates {
		column, ok := metadataEqualityColumn(p)
		if !ok {
			continue
		}
		idx, ok := r.columnsLookup[column]
		if !ok {
			return fmt.Errorf("column %q of predicate %d not found in RowReader columns", column.ColumnDesc().Tag, i)
		}
		tracker, err := newEqualityPageTracker(ctx, r.allColumns()[idx])
		if err != nil {
			return err
		}
		r.equalityPages[i] = tracker
	}
	return nil
}

// keepBatchPredicate is a predicate that the reader tests on an array of values at once.
type keepBatchPredicate struct {
	predicate FuncPredicate
	index     int  // Index of the column of predicate in the values of a Row.
	projected bool // Whether the column is projected, so the value goes into the rows that pass.
}

// buildMask returns an iterator that yields row ranges from full that are not
// present in s.
//
// buildMask will panic if any index in s is outside the range of full.
func buildMask(full rangeset.Range, s []Row) iter.Seq[rangeset.Range] {
	return func(yield func(rangeset.Range) bool) {
		// Rows in s are in ascending order, but there may be gaps between rows. We
		// need to return ranges of rows in full that are not in s.
		if len(s) == 0 {
			yield(full)
			return
		}

		start := full.Start

		for _, row := range s {
			if !full.Contains(uint64(row.Index)) {
				panic("buildMask: row index out of range")
			}

			if uint64(row.Index) != start {
				if !yield(rangeset.Range{Start: start, End: uint64(row.Index)}) {
					return
				}
			}

			start = uint64(row.Index) + 1
		}

		if start < full.End {
			if !yield(rangeset.Range{Start: start, End: full.End}) {
				return
			}
		}
	}
}

// Close closes the RowReader. Closed RowReaders can be reused by calling
// [RowReader.Reset].
//
// The record batches that [RowReader.ReadRecordBatch] returned stay valid,
// because they use memory from the caller.
func (r *RowReader) Close() error {
	r.recordBatchScratch.Free()
	clear(r.currRecordBatch.columns)

	if r.inner != nil {
		return r.inner.Close()
	}

	return nil
}

// Reset discards any state and resets the RowReader with a new set of options.
// This permits reusing a RowReader rather than allocating a new one.
func (r *RowReader) Reset(opts RowReaderOptions) {
	r.opts = opts

	// There's not much work Reset can do without a context, since it needs to
	// retrieve page info. We'll defer this work to an init function. This also
	// unfortunately means that we might not reset page readers until the first
	// call to Open.
	r.clearInitState()

	r.row = 0
	r.ranges.Reset()
	r.ready = false

	// The columns of the last input record batch point into scratch memory. Drop them, because Reclaim
	// lets later reads reuse that memory.
	clear(r.currRecordBatch.columns)
	r.recordBatchScratch.Reclaim()
}

// clearInitState clears the state that init builds from the options.
func (r *RowReader) clearInitState() {
	clear(r.columnsLookup)
	r.columns = sliceclear.Clear(r.columns)
	r.projectedColumns = nil
	r.primaryColumnIndexes = sliceclear.Clear(r.primaryColumnIndexes)
	r.compiledPredicates = sliceclear.Clear(r.compiledPredicates)
	r.keepBatchPredicates = sliceclear.Clear(r.keepBatchPredicates)
	r.equalityPages = sliceclear.Clear(r.equalityPages)
}

func (r *RowReader) init(ctx context.Context) error {
	// RowReader.init is kept close to the defition of RowReader.Reset to make it
	// easier to follow the correctness of resetting + initializing.

	// A failed Open leaves its state behind. Clear it, so that an Open that runs again starts clean.
	r.clearInitState()

	// r.compilePredicates reads the lookup that r.initColumns fills, so call r.initColumns first.
	if err := r.initColumns(); err != nil {
		return err
	}

	// Compile the predicates before any other step. Other functions assume that the predicates
	// are valid and can panic if they are not.
	if err := r.compilePredicates(); err != nil {
		return err
	}
	r.initKeepBatchPredicates()
	r.firstIsStreamID = len(r.opts.Predicates) > 0 && isStreamIDPredicate(r.opts.Predicates[0])

	if err := r.initDownloader(ctx); err != nil {
		return err
	}
	if err := r.initEqualityPageTrackers(ctx); err != nil {
		return err
	}
	if err := r.prefetchPages(ctx); err != nil {
		return fmt.Errorf("prefetching pages: %w", err)
	}

	if r.inner == nil {
		r.inner = newBasicRowReader(r.allColumns())
	} else {
		r.inner.Reset(r.allColumns())
	}

	r.ready = true
	return nil
}

// initColumns fills r.columns, r.projectedColumns and r.columnsLookup. It returns an error if a
// predicate reads a nil column.
//
// r.columns holds the projected columns, then the columns that only predicates read. The projected
// columns come first, so Read can drop the other values by cutting the end of Row.Values. A Row
// keeps the order of r.opts.ProjectedColumns.
func (r *RowReader) initColumns() error {
	if r.columnsLookup == nil {
		r.columnsLookup = make(map[Column]int, len(r.opts.ProjectedColumns))
	}

	for _, c := range r.opts.ProjectedColumns {
		r.columnsLookup[c] = len(r.columns)
		r.columns = append(r.columns, c)
	}
	projected := len(r.columns)

	var err error
	for _, p := range r.opts.Predicates {
		WalkPredicateColumn(p, func(c Column) {
			switch _, ok := r.columnsLookup[c]; {
			case c == nil:
				err = errors.New("predicate reads a nil column")
			case !ok:
				r.columnsLookup[c] = len(r.columns)
				r.columns = append(r.columns, c)
			}
		})
	}
	if err != nil {
		return err
	}

	r.projectedColumns = r.columns[:projected]
	return nil
}

func (r *RowReader) prefetchPages(ctx context.Context) error {
	if !r.opts.PrefetchAllOnOpen {
		return nil
	}
	return r.dl.Prefetch(ctx)
}

// allColumns returns the full set of columns to read.
func (r *RowReader) allColumns() []Column {
	return r.dl.AllColumns()
}

// primaryColumns returns the primary columns to read.
func (r *RowReader) primaryColumns() []Column {
	return r.dl.PrimaryColumns()
}

// secondaryColumns returns the secondary columns to read.
func (r *RowReader) secondaryColumns() []Column {
	return r.dl.SecondaryColumns()
}

// initDownloader initializes the reader's [rowReaderDownloader]. initDownloader is
// always used to reduce the number of conditions. It reads r.columns, so call initColumns first.
func (r *RowReader) initDownloader(ctx context.Context) error {
	// The downloader is initialized in three steps:
	//
	//   1. Give it the inner dataset.
	//   2. Add columns with a flag of whether a column is primary or secondary.
	//   3. Provide the overall dataset row ranges that will be valid to read.

	region := xcap.RegionFromContext(ctx)

	if r.dl == nil {
		r.dl = newRowReaderDownloader(r.opts.Dataset)
	} else {
		r.dl.Reset(r.opts.Dataset)
	}

	r.dl.statsTracker = r.opts.StatsTracker
	r.dl.targetCompressedBytes = defaultTargetDownloadedBytes
	if r.opts.PrefetchAllOnOpen {
		r.dl.targetCompressedBytes = 0
	}

	mask := bitmask.New(len(r.columns))
	r.fillPrimaryMask(mask)

	for i, column := range r.columns {
		primary := mask.Test(i)
		r.dl.AddColumn(column, primary)

		pageCount := int64(column.ColumnDesc().PagesCount)
		region.Record(dataobj.StatDatasetPagesTotal.Observe(pageCount))

		if primary {
			r.primaryColumnIndexes = append(r.primaryColumnIndexes, i)
			region.Record(dataobj.StatDatasetPrimaryColumns.Observe(1))
			region.Record(dataobj.StatDatasetPrimaryColumnPages.Observe(pageCount))
		} else {
			region.Record(dataobj.StatDatasetSecondaryColumns.Observe(1))
			region.Record(dataobj.StatDatasetSecondaryColumnPages.Observe(pageCount))
		}
	}

	var ranges rangeset.Set
	var err error
	if len(r.opts.Predicates) == 0 { // no predicates, build full range
		ranges, err = r.buildPredicateRanges(ctx, nil)
		if err != nil {
			return err
		}
	} else {
		for i, p := range r.opts.Predicates {
			rr, err := r.buildPredicateRanges(ctx, p)
			if err != nil {
				return err
			}

			if i == 0 {
				ranges = rr
			} else {
				ranges = rangeset.Intersect(ranges, rr)
			}
		}
	}

	r.dl.SetDatasetRanges(ranges)
	r.ranges = ranges

	var rowsCount uint64
	for _, column := range r.allColumns() {
		rowsCount = max(rowsCount, uint64(column.ColumnDesc().RowsCount))
	}

	region.Record(dataobj.StatDatasetMaxRows.Observe(int64(rowsCount)))
	region.Record(dataobj.StatDatasetRowsAfterPruning.Observe(int64(ranges.Len())))

	return nil
}

func (r *RowReader) fillPrimaryMask(mask *bitmask.Mask) {
	process := func(c Column) {
		idx, ok := r.columnsLookup[c]
		if !ok {
			// This shouldn't be reachable: initColumns adds every column that a predicate
			// reads to r.columns.
			panic("fillPrimaryMask: column not found")
		}
		mask.Set(idx)
	}

	// If there's no predicate, all columns are primary.
	if len(r.opts.Predicates) == 0 {
		for _, c := range r.columns {
			process(c)
		}
		return
	}

	// If there is a predicate, primary columns are those used in the predicate.
	for _, p := range r.opts.Predicates {
		WalkPredicateColumn(p, process)
	}
}

// buildPredicateRanges returns a set of rowRanges that are valid to read based
// on the provided predicate. If p is nil or the predicate is unsupported, the
// entire dataset range is valid.
//
// r.dl must be initialized before calling buildPredicateRanges.
func (r *RowReader) buildPredicateRanges(ctx context.Context, p Predicate) (rangeset.Set, error) {
	switch p := p.(type) {
	case AndPredicate:
		left, err := r.buildPredicateRanges(ctx, p.Left)
		if err != nil {
			return rangeset.Set{}, err
		}
		right, err := r.buildPredicateRanges(ctx, p.Right)
		if err != nil {
			return rangeset.Set{}, err
		}
		return rangeset.Intersect(left, right), nil

	case OrPredicate:
		left, err := r.buildPredicateRanges(ctx, p.Left)
		if err != nil {
			return rangeset.Set{}, err
		}
		right, err := r.buildPredicateRanges(ctx, p.Right)
		if err != nil {
			return rangeset.Set{}, err
		}
		return rangeset.Union(left, right), nil

	case NotPredicate:
		// Reduce the NotPredicate to predicates that page statistics can evaluate.
		//
		// See comment on [simplifyNotPredicate] for more information.
		simplified, err := simplifyNotPredicate(p)
		if err != nil {
			// Predicate can't be simplfied, so we permit the full range.
			var rowsCount uint64
			for _, column := range r.allColumns() {
				rowsCount = max(rowsCount, uint64(column.ColumnDesc().RowsCount))
			}
			return rangeset.From(rangeset.Range{Start: 0, End: rowsCount}), nil
		}
		return r.buildPredicateRanges(ctx, simplified)

	case FalsePredicate:
		return rangeset.Set{}, nil // No valid ranges.

	case EqualPredicate:
		return r.buildColumnPredicateRanges(ctx, p.Column, p)

	case InPredicate:
		return r.buildColumnPredicateRanges(ctx, p.Column, p)

	case GreaterThanPredicate:
		return r.buildColumnPredicateRanges(ctx, p.Column, p)

	case LessThanPredicate:
		return r.buildColumnPredicateRanges(ctx, p.Column, p)

	case GreaterThanOrEqualPredicate:
		return r.buildColumnPredicateRanges(ctx, p.Column, p)

	case LessThanOrEqualPredicate:
		return r.buildColumnPredicateRanges(ctx, p.Column, p)

	case TruePredicate, FuncPredicate, nil:
		// These predicates (and nil) don't support any filtering, so it maps to
		// the full range being valid.
		//
		// We use r.dl.AllColumns instead of r.columns because the downloader
		// will cache metadata.
		var rowsCount uint64
		for _, column := range r.allColumns() {
			rowsCount = max(rowsCount, uint64(column.ColumnDesc().RowsCount))
		}
		return rangeset.From(rangeset.Range{Start: 0, End: rowsCount}), nil

	default:
		panic(fmt.Sprintf("unsupported predicate type %T", p))
	}
}

// simplifyNotPredicate rewrites a NotPredicate into a predicate that page
// statistics can evaluate.
//
// While during evaluation, a NotPredicate inverts the result of the inner
// predicate, the same can't be done for page filtering. For example, imagine
// that a page is included from a rule "a > 10." If we inverted that inclusion,
// we may be incorrectly filtering out that page, as that page may also have
// values less than 10.
//
// To correctly apply page filtering to a NotPredicate, we reduce the
// NotPredicate to a set of predicates that can be applied to pages. This may
// result in other NotPredicates that also need to be simplified.
//
// The rewrite pushes the NotPredicate down with De Morgan's laws. It replaces a
// negated comparison with the opposite comparison. Each rewrite is exact for the
// rows, including a null, because CompareValues returns a negative, zero or
// positive result for every pair. Page statistics skip nulls, so pruning by a
// less than or less than or equal predicate can still drop a page whose null
// rows pass.
//
// If the NotPredicate can't be simplified, simplifyNotPredicate returns an
// error.
func simplifyNotPredicate(p NotPredicate) (Predicate, error) {
	switch inner := p.Inner.(type) {
	case AndPredicate: // De Morgan's law: !(A && B) == !A || !B
		return OrPredicate{
			Left:  NotPredicate{Inner: inner.Left},
			Right: NotPredicate{Inner: inner.Right},
		}, nil

	case OrPredicate: // De Morgan's law: !(A || B) == !A && !B
		return AndPredicate{
			Left:  NotPredicate{Inner: inner.Left},
			Right: NotPredicate{Inner: inner.Right},
		}, nil

	case NotPredicate: // Double negation: !!A == A
		return inner.Inner, nil

	case FalsePredicate:
		return TruePredicate{}, nil

	case TruePredicate, nil:
		// A nil predicate keeps every row, the same as a TruePredicate, so negating either
		// keeps none.
		return FalsePredicate{}, nil

	case EqualPredicate: // !(A == B) == A < B || A > B
		return OrPredicate{
			Left:  LessThanPredicate(inner),
			Right: GreaterThanPredicate(inner),
		}, nil

	case GreaterThanPredicate: // !(A > B) == A <= B
		return LessThanOrEqualPredicate(inner), nil

	case LessThanPredicate: // !(A < B) == A >= B
		return GreaterThanOrEqualPredicate(inner), nil

	case GreaterThanOrEqualPredicate: // !(A >= B) == A < B
		return LessThanPredicate(inner), nil

	case LessThanOrEqualPredicate: // !(A <= B) == A > B
		return GreaterThanPredicate(inner), nil

	case InPredicate:
		// TODO: can be supported when we introduce NotInPredicate.
		return nil, fmt.Errorf("can't simplify InPredicate")

	case FuncPredicate:
		return nil, fmt.Errorf("can't simplify FuncPredicate")

	default:
		panic(fmt.Sprintf("unsupported predicate type %T", inner))
	}
}

// buildColumnPredicateRanges returns the row ranges of the pages of column c
// where p may be true. A page without statistics is kept, unless it holds only
// nulls and p is an EqualPredicate or InPredicate that no null can pass.
//
// p must be an EqualPredicate, an InPredicate, or one of the four ordering
// predicates. Any other type panics.
func (r *RowReader) buildColumnPredicateRanges(ctx context.Context, c Column, p Predicate) (rangeset.Set, error) {
	// Get the wrapped column so that the result of c.ListPages can be cached.
	if idx, ok := r.columnsLookup[c]; ok {
		c = r.allColumns()[idx]
	} else {
		return rangeset.Set{}, fmt.Errorf("column %v not found in RowReader columns", c)
	}

	region := xcap.RegionFromContext(ctx)

	var (
		ranges       rangeset.Set
		pageStart    int
		lastPageSize int

		isStreamCol      = isStreamIDColumn(c)
		prevPageIncluded bool // used for tracking avg run length

		totalPages    = uint64(c.ColumnDesc().PagesCount)
		relevantPages = uint64(0)
	)

	for result := range c.ListPages(ctx) {
		pageStart += lastPageSize

		page, err := result.Value()
		if err != nil {
			return rangeset.Set{}, err
		}
		pageInfo := page.PageDesc()
		lastPageSize = pageInfo.RowCount

		pageRange := rangeset.Range{
			Start: uint64(pageStart),
			End:   uint64(pageStart + pageInfo.RowCount),
		}

		if isStreamCol {
			region.Record(dataobj.StatStreamPagesTotal.Observe(1))
		}

		minValue, maxValue, err := readMinMax(pageInfo.Stats)
		if err != nil {
			return rangeset.Set{}, fmt.Errorf("failed to read page stats: %w", err)
		} else if minValue.IsNil() || maxValue.IsNil() {
			// A page with no values holds only nulls, so writers leave its
			// min/max unset. Without this check, a sparse column keeps every
			// all-null page for an equality that no null can pass.
			if pageInfo.ValuesCount == 0 && !nullMayPassEquality(p) {
				region.Record(dataobj.StatDatasetPagesPruned.Observe(1))
				prevPageIncluded = false
				continue
			}

			// No stats, so we add the whole range.
			ranges.Add(pageRange)
			relevantPages++

			if isStreamCol {
				region.Record(dataobj.StatStreamRelevantPages.Observe(1))

				// record start of a new run
				if !prevPageIncluded {
					region.Record(dataobj.StatStreamPageRuns.Observe(1))
				}

			}

			prevPageIncluded = true
			continue
		}

		var include bool

		// Page statistics skip nulls, and CompareValues treats a null as equal to an
		// empty binary value. A page can hold a null that passes an EqualPredicate or
		// a LessThanOrEqualPredicate on an empty value, even when minValue and
		// maxValue rule the page out. Keep the page for that value.
		//
		// A GreaterThanOrEqualPredicate needs no such check, because no binary
		// maxValue is below an empty value.
		//
		// A null also passes a LessThanPredicate or a LessThanOrEqualPredicate on any
		// other value. The statistics do not show nulls, so the pruning ignores them.
		switch p := p.(type) {
		case EqualPredicate: // EqualPredicate may be true if p.Value is inside the range of the page, or if p.Value is empty.
			include = isEmptyBinary(p.Value) || (CompareValues(&p.Value, &minValue) >= 0 && CompareValues(&p.Value, &maxValue) <= 0)
		case GreaterThanPredicate: // GreaterThanPredicate may be true if maxValue of a page is greater than p.Value
			include = CompareValues(&maxValue, &p.Value) > 0
		case LessThanPredicate: // LessThanPredicate may be true if minValue of a page is less than p.Value
			include = CompareValues(&minValue, &p.Value) < 0
		case GreaterThanOrEqualPredicate: // GreaterThanOrEqualPredicate may be true if maxValue of a page is greater than or equal to p.Value
			include = CompareValues(&maxValue, &p.Value) >= 0
		case LessThanOrEqualPredicate: // LessThanOrEqualPredicate may be true if minValue of a page is less than or equal to p.Value, or if p.Value is empty
			include = isEmptyBinary(p.Value) || CompareValues(&minValue, &p.Value) <= 0
		case InPredicate:
			// Check if any value falls within the page's range
			for v := range p.Values.Iter() {
				if CompareValues(&v, &minValue) >= 0 && CompareValues(&v, &maxValue) <= 0 {
					include = true
					break
				}
			}
		default:
			panic(fmt.Sprintf("unsupported predicate type %T", p))
		}

		if include {
			ranges.Add(pageRange)
			relevantPages++

			if isStreamCol {
				region.Record(dataobj.StatStreamRelevantPages.Observe(1))

				// track start of a new run
				if !prevPageIncluded {
					region.Record(dataobj.StatStreamPageRuns.Observe(1))
				}
			}
		} else {
			// Page-level stats were present and the predicate ruled out the page,
			// so the page will not be downloaded for this predicate. Pages without
			// stats short-circuit above and are counted there if they are pruned.
			region.Record(dataobj.StatDatasetPagesPruned.Observe(1))
		}

		prevPageIncluded = include
	}

	if r.opts.StatsTracker != nil {
		r.opts.StatsTracker.OnColumnPredicateBuilt(c, ColumnReadPageStats{totalPages, relevantPages})
	}

	return ranges, nil
}

// nullMayPassEquality reports whether a null value can pass p. It follows the
// row evaluation:
//   - an EqualPredicate passes a null for a nil or empty binary value,
//   - an InPredicate never passes a null.
//
// It reports true for every other predicate type, so callers keep the page.
func nullMayPassEquality(p Predicate) bool {
	switch p := p.(type) {
	case EqualPredicate:
		return p.Value.IsNil() || isEmptyBinary(p.Value)
	case InPredicate:
		return false
	default:
		return true
	}
}

// isEmptyBinary reports whether v is a binary value of length zero. It reports
// false for a nil value.
func isEmptyBinary(v Value) bool {
	return v.Type() == datasetmd.PHYSICAL_TYPE_BINARY && v.IsZero()
}

// readMinMax reads the minimum and maximum values from the provided
// statistics. If either minValue or maxValue is NULL, the value is not present
// in the statistics.
func readMinMax(stats *datasetmd.Statistics) (minValue Value, maxValue Value, err error) {
	// TODO(rfratto): We should have a dataset-specific Statistics type that
	// already has the min and max value decoded, and make it the decoders just
	// to read these.

	if stats == nil {
		return
	}

	if err := minValue.UnmarshalBinary(stats.MinValue); err != nil {
		return Value{}, Value{}, fmt.Errorf("failed to unmarshal min value: %w", err)
	} else if err := maxValue.UnmarshalBinary(stats.MaxValue); err != nil {
		return Value{}, Value{}, fmt.Errorf("failed to unmarshal max value: %w", err)
	}
	return
}

func (r *RowReader) predicateColumns(p Predicate, keep func(c Column) bool) ([]Column, []int) {
	columns := make(map[Column]struct{})

	WalkPredicateColumn(p, func(c Column) { columns[c] = struct{}{} })

	ret := make([]Column, 0, len(columns))
	idxs := make([]int, 0, len(columns))
	for c := range columns {
		idx, ok := r.columnsLookup[c]
		if !ok {
			panic(fmt.Errorf("predicateColumns: column %v not found in RowReader columns", c))
		}

		c := r.allColumns()[idx]
		if !keep(c) {
			continue
		}

		idxs = append(idxs, idx)
		ret = append(ret, c)
	}

	return ret, idxs
}

func isStreamIDPredicate(p Predicate) bool {
	in, ok := p.(InPredicate)
	if !ok {
		return false
	}

	return isStreamIDColumn(in.Column)
}

func isStreamIDColumn(col Column) bool {
	return col.ColumnDesc().Type.Logical == format.LogsColumnStreamID
}
