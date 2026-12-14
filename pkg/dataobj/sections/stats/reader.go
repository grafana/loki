package stats

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.opentelemetry.io/otel"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/memory"
)

// Section represents an opened stats section.
type Section struct {
	inner   *columnar.Section
	columns []*Column
}

// Open opens a [Section] from an underlying [dataobj.Section]. Open returns an
// error if the section metadata could not be read or if the provided ctx is
// canceled.
func Open(ctx context.Context, section *dataobj.Section) (*Section, error) {
	if !CheckSection(section) {
		return nil, fmt.Errorf("section type mismatch: got=%s want=%s", section.Type, sectionType)
	} else if !columnar.IsSupportedVersion(section.Type.Version) {
		return nil, fmt.Errorf("unsupported section version: got=%d", section.Type.Version)
	}

	dec, err := columnar.NewDecoder(section.Reader, section.Type.Version)
	if err != nil {
		return nil, fmt.Errorf("creating decoder: %w", err)
	}

	columnarSection, err := columnar.Open(ctx, section.Tenant, dec)
	if err != nil {
		return nil, fmt.Errorf("opening columnar section: %w", err)
	}

	sec := &Section{inner: columnarSection}
	if err := sec.init(); err != nil {
		return nil, fmt.Errorf("initializing section: %w", err)
	}
	return sec, nil
}

func (s *Section) init() error {
	for _, col := range s.inner.Columns() {
		colType, err := ParseColumnType(col.Type.Logical)
		if err != nil {
			// Skip over unrecognized columns; probably come from a newer
			// version of the code.
			continue
		}

		s.columns = append(s.columns, &Column{
			Section: s,
			Name:    col.Tag,
			Type:    colType,

			inner: col,
		})
	}

	return nil
}

// Layout returns the stream layout that the section records. ok is false if
// the section records none, as sections written before stats sections
// recorded a layout do.
//
// Layout returns an error if the recorded layout is not one that
// [streams.NewLayout] can produce.
func (s *Section) Layout() (layout streams.Layout, ok bool, err error) {
	return streams.LayoutFromSortInfo(s.inner.SortInfo())
}

// Columns returns the set of Columns in the section. The slice of returned
// columns must not be mutated.
//
// Unrecognized columns (e.g., when running older code against newer stats
// sections) are skipped.
func (s *Section) Columns() []*Column { return s.columns }

// Empty reports whether the section has no physical columns, as a section
// from a [LayoutSectionBuilder] has. An empty section has no rows. A section
// whose columns are all of types that this code does not know is not empty.
func (s *Section) Empty() bool { return len(s.inner.Columns()) == 0 }

// ObjectPathColumn returns the object_path column of the section. ok is false
// for an empty section, which has no rows.
//
// It returns an error if a section that is not empty has no object_path column
// or more than one. A reader that needs every object path must not skip such a
// section, because it could miss object paths.
func (s *Section) ObjectPathColumn() (column *Column, ok bool, err error) {
	if s.Empty() {
		return nil, false, nil
	}
	for _, c := range s.columns {
		if c.Type != ColumnTypeObjectPath {
			continue
		}
		if column != nil {
			return nil, false, errors.New("stats section has more than one object_path column")
		}
		column = c
	}
	if column == nil {
		return nil, false, errors.New("stats section has no object_path column")
	}
	return column, true, nil
}

// A Column represents one of the columns in the stats section. Valid columns
// can only be retrieved by calling [Section.Columns].
//
// Data in columns can be read by using a [Reader].
type Column struct {
	Section *Section   // Section that contains the column.
	Name    string     // Optional name of the column (label name for dynamic columns).
	Type    ColumnType // Type of data in the column.

	inner *columnar.Column
}

var tracer = otel.Tracer("pkg/dataobj/sections/stats")

var readerTracing = columnar.Tracing{
	Tracer:   tracer,
	OpenSpan: "stats.Reader.Open",
	ReadSpan: "stats.Reader.Read",
}

// RowReaderStatsTracker is the type of [ReaderOptions.StatsTracker] and of the
// tracker argument of [NewRowReader].
type RowReaderStatsTracker = dataset.RowReaderStatsTracker

// ReaderOptions customizes the behavior of a [Reader].
type ReaderOptions struct {
	// ProjectedColumns are the columns that the Reader returns. Each column
	// must belong to the same [Section]. Each column type can appear once,
	// except the label columns, which can repeat. A repeat of another type
	// makes the first ReadRecordBatch fail.
	ProjectedColumns []*Column

	// StatsTracker keeps track of the various reader internal stats.
	StatsTracker dataset.RowReaderStatsTracker
}

// validate returns an error if opts is invalid. ReaderOptions are valid when
// ProjectedColumns is non-empty, no column is nil and every column belongs to
// the same Section.
func (opts *ReaderOptions) validate() error {
	if len(opts.ProjectedColumns) == 0 {
		return errors.New("ReaderOptions.ProjectedColumns must be non-empty")
	}
	var section *Section
	for i, col := range opts.ProjectedColumns {
		if col == nil {
			return fmt.Errorf("ReaderOptions.ProjectedColumns[%d] is nil", i)
		}
		if section == nil {
			section = col.Section
		} else if col.Section != section {
			return fmt.Errorf("ReaderOptions.ProjectedColumns[%d] belongs to a different Section", i)
		}
	}
	return nil
}

// A Reader reads batches of rows from a stats [Section].
// [Reader.ReadRecordBatch] returns each batch as a [RecordBatch] with one array
// for each entry in [ReaderOptions.ProjectedColumns].
//
// A Reader is not safe for concurrent use.
type Reader struct {
	opts    ReaderOptions
	batches columnar.BatchReader
}

// NewReader creates a new Reader. Options are not validated until the first
// call to [Reader.Open].
func NewReader(opts ReaderOptions) *Reader {
	var r Reader
	r.Reset(opts)
	return &r
}

// ProjectedColumns returns the [Column]s that the Reader returns. The caller
// must not modify the returned slice.
func (r *Reader) ProjectedColumns() []*Column { return r.opts.ProjectedColumns }

// Reset closes the Reader and sets new options. The Reader is not open until the
// next call to [Reader.Open].
func (r *Reader) Reset(opts ReaderOptions) {
	r.opts = opts

	// Clone the columns to protect against the caller changing the slice.
	// ReadRecordBatch pairs each array of a batch with the column at the same
	// position, so a changed slice would mislabel the arrays.
	r.opts.ProjectedColumns = slices.Clone(opts.ProjectedColumns)
	r.batches.Reset()
}

// Open initializes Reader resources. Must be called before
// [Reader.ReadRecordBatch]. Safe to call multiple times.
func (r *Reader) Open(ctx context.Context) error {
	if r.batches.IsOpen() {
		return nil
	}

	plan, err := r.plan()
	if err != nil {
		return fmt.Errorf("initializing Reader: invalid options: %w", err)
	}
	return r.batches.Open(ctx, readerTracing, plan)
}

// ReadRecordBatch reads the next rows of the section, at most batchSize of them.
// A nil error means that the batch has between one and batchSize rows. A batch
// with fewer rows does not mean that the section ended.
//
// At the end of the section, and on every call after it, ReadRecordBatch
// returns nil and [io.EOF]. On any other error it returns nil and the error.
// Treat any error other than [io.EOF] as final. It returns an error when
// batchSize is not positive, alloc is nil, or the Reader is not open.
//
// The arrays of the batch use memory from alloc. They stay valid until the
// caller reclaims alloc. A call can leave temporary memory in alloc, also when
// it fails. The caller should reclaim alloc after each batch.
//
// The call must have the allocator to itself: do not use alloc in another
// goroutine during the call.
func (r *Reader) ReadRecordBatch(ctx context.Context, alloc *memory.Allocator, batchSize int) (*RecordBatch, error) {
	rb, err := r.batches.ReadRecordBatch(ctx, alloc, batchSize)
	if err != nil {
		return nil, err
	}

	batch, err := newRecordBatch(r.opts.ProjectedColumns, rb)
	if err != nil {
		return nil, fmt.Errorf("decoding record batch: %w", err)
	}
	return batch, nil
}

func (r *Reader) plan() (columnar.ReadPlan, error) {
	if err := r.opts.validate(); err != nil {
		return columnar.ReadPlan{}, err
	}

	cols := r.opts.ProjectedColumns
	innerColumns := make([]*columnar.Column, len(cols))
	for i, c := range cols {
		innerColumns[i] = c.inner
	}

	return columnar.ReadPlan{
		Section:      cols[0].Section.inner,
		Columns:      innerColumns,
		Projected:    len(cols),
		StatsTracker: r.opts.StatsTracker,
	}, nil
}

// Close closes the Reader and releases any resources it holds.
func (r *Reader) Close() error { return r.batches.Close() }
