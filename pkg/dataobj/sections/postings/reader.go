package postings

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.opentelemetry.io/otel"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
	"github.com/grafana/loki/v3/pkg/memory"
)

var tracer = otel.Tracer("pkg/dataobj/sections/postings")

var readerTracing = columnar.Tracing{
	Tracer:   tracer,
	OpenSpan: "postings.Reader.Open",
	ReadSpan: "postings.Reader.Read",
}

// RowReaderStatsTracker is the type of [ReaderOptions.StatsTracker].
type RowReaderStatsTracker = dataset.RowReaderStatsTracker

// NewOnPagesDownloadedFunc returns a stats tracker for
// [ReaderOptions.StatsTracker]. It calls fn with the compressed and the
// uncompressed size of each batch of pages that the reader downloads. It
// returns nil if fn is nil.
func NewOnPagesDownloadedFunc(fn func(compressedBytes, uncompressedBytes int64)) RowReaderStatsTracker {
	return dataset.NewOnPagesDownloadedFunc(fn)
}

// ReaderOptions customizes the behavior of a [Reader].
type ReaderOptions struct {
	// ProjectedColumns are the columns that the Reader returns. Each column
	// must belong to the same [Section]. Each column type can appear once. A
	// repeat makes the first ReadRecordBatch fail.
	ProjectedColumns []*Column

	// Predicates filter the rows returned by the Reader. Optional; when empty
	// all rows from ProjectedColumns are returned. A predicate can reference a
	// column that is not in ProjectedColumns. The Reader reads that column
	// without returning it.
	Predicates []Predicate

	// StatsTracker keeps track of the various reader internal stats.
	StatsTracker dataset.RowReaderStatsTracker
}

// validate returns an error if opts is invalid. ReaderOptions are valid when
// ProjectedColumns is non-empty and every column (projected or referenced by a
// predicate) belongs to the same Section.
func (opts *ReaderOptions) validate() error {
	if len(opts.ProjectedColumns) == 0 {
		return errors.New("ReaderOptions.ProjectedColumns must be non-empty")
	}
	var section *Section
	checkSection := func(col *Column) error {
		if col == nil {
			return errors.New("column is nil")
		}
		if section == nil {
			section = col.Section
		} else if col.Section != section {
			return errors.New("column belongs to a different Section")
		}
		return nil
	}

	for i, col := range opts.ProjectedColumns {
		if err := checkSection(col); err != nil {
			return fmt.Errorf("ReaderOptions.ProjectedColumns[%d]: %w", i, err)
		}
	}

	var perr error
	for _, p := range opts.Predicates {
		walkPredicate(p, func(p Predicate) bool {
			if perr != nil {
				return false
			}
			if col, ok := predicateColumn(p); ok {
				perr = checkSection(col)
			}
			return true
		})
	}
	return perr
}

// A Reader reads batches of rows from a postings [Section].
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

// ReadRecordBatch reads the next rows of the section that pass the predicates,
// at most batchSize of them. A nil error means that the batch has between one
// and batchSize rows. A batch with fewer rows does not mean that the section
// ended.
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

	// Compose the dataset from the projected columns plus any additional
	// columns referenced only by predicates.
	cols := withMissingColumns(r.opts.ProjectedColumns, predicateColumns(r.opts.Predicates))
	innerColumns := make([]*columnar.Column, len(cols))
	for i, c := range cols {
		innerColumns[i] = c.inner
	}

	return columnar.ReadPlan{
		Section:   cols[0].Section.inner,
		Columns:   innerColumns,
		Projected: len(r.opts.ProjectedColumns),
		MapPredicates: func(datasetColumns []dataset.Column) ([]dataset.Predicate, error) {
			columnLookup := make(map[*Column]dataset.Column, len(cols))
			for i, col := range datasetColumns {
				columnLookup[cols[i]] = col
			}
			return mapPredicates(r.opts.Predicates, columnLookup)
		},
		StatsTracker: r.opts.StatsTracker,
	}, nil
}

// withMissingColumns returns the columns of base followed by the columns of src
// that base does not hold. It compares columns by pointer. It does not modify
// base.
func withMissingColumns(base, src []*Column) []*Column {
	exists := make(map[*Column]struct{}, len(base))
	for _, col := range base {
		exists[col] = struct{}{}
	}

	// A caller can pass a prefix of [Section.Columns]. The array of that slice
	// belongs to the section. An append in place would overwrite the columns
	// after the prefix.
	out := slices.Clone(base)
	for _, col := range src {
		if _, ok := exists[col]; !ok {
			out = append(out, col)
		}
	}
	return out
}

// Close closes the Reader and releases any resources it holds.
func (r *Reader) Close() error { return r.batches.Close() }
