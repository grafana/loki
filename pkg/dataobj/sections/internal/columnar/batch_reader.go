package columnar

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.opentelemetry.io/otel/trace"

	arrays "github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/memory"
	"github.com/grafana/loki/v3/pkg/xcap"
)

// ErrNotOpen is the error that [BatchReader.ReadRecordBatch] returns while the
// reader is not open. The reader is not open before [BatchReader.Open]
// succeeds, after Open fails, and after [BatchReader.Close] or
// [BatchReader.Reset].
var ErrNotOpen = errors.New("reader not opened")

// Tracing holds the tracer and the names of the spans that a [BatchReader]
// creates.
type Tracing struct {
	Tracer trace.Tracer

	// OpenSpan is the name of the span of [BatchReader.Open].
	OpenSpan string

	// ReadSpan is the name of the span that covers the calls to
	// [BatchReader.ReadRecordBatch] between [BatchReader.Open] and
	// [BatchReader.Close].
	ReadSpan string
}

// ReadPlan describes the dataset that a [BatchReader] reads.
type ReadPlan struct {
	// Section is the section that holds Columns.
	Section *Section

	// Columns are the columns of the dataset. Each column must belong to
	// Section. A batch has one array for each of the first Projected columns, in
	// the order of Columns. The reader reads the other columns only to evaluate
	// the predicates.
	Columns []*Column

	// Projected is the number of leading Columns that a batch returns. It must be
	// at least 1 and at most len(Columns).
	Projected int

	// MapPredicates returns the dataset predicates. It receives the dataset
	// columns in the order of Columns. When nil, the reader applies no
	// predicate.
	MapPredicates func(columns []dataset.Column) ([]dataset.Predicate, error)

	// StatsTracker receives the stats of the dataset reader. When nil, the
	// reader tracks no stats.
	StatsTracker dataset.RowReaderStatsTracker
}

// A BatchReader reads record batches from the columns of a section. It reads
// the dataset that a [ReadPlan] describes.
//
// The zero BatchReader is ready to use. A BatchReader is not safe for
// concurrent use.
type BatchReader struct {
	ready   bool
	tracing Tracing
	inner   *dataset.RowReader

	// readSpan covers the calls to ReadRecordBatch between Open and Close. The
	// first call starts it. Close ends it and clears it.
	readSpan trace.Span
}

// IsOpen reports whether the reader is open.
func (r *BatchReader) IsOpen() bool { return r.ready }

// Open opens the reader on the dataset that plan describes. If the reader is
// open already, Open returns nil and ignores plan and tracing.
//
// Open returns an error when Projected is out of range. When Open fails, it
// closes the reader. The later calls to [BatchReader.ReadRecordBatch] use
// tracing for their span.
func (r *BatchReader) Open(ctx context.Context, tracing Tracing, plan ReadPlan) error {
	if r.ready {
		return nil
	}

	r.tracing = tracing
	err := r.init(ctx, plan)
	if err == nil {
		return nil
	}

	err = fmt.Errorf("initializing Reader: %w", err)
	if closeErr := r.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("closing Reader: %w", closeErr))
	}
	return err
}

func (r *BatchReader) init(ctx context.Context, p ReadPlan) error {
	if p.Projected < 1 || p.Projected > len(p.Columns) {
		return fmt.Errorf("invalid plan: %d projected of %d columns", p.Projected, len(p.Columns))
	}

	ctx, span := xcap.StartSpan(ctx, r.tracing.Tracer, r.tracing.OpenSpan)
	defer span.End()

	dset, err := MakeDataset(p.Section, p.Columns)
	if err != nil {
		return fmt.Errorf("creating dataset: %w", err)
	}

	var predicates []dataset.Predicate
	if p.MapPredicates != nil {
		predicates, err = p.MapPredicates(dset.Columns())
		if err != nil {
			return fmt.Errorf("mapping predicates: %w", err)
		}
	}

	innerOptions := dataset.RowReaderOptions{
		Dataset:           dset,
		ProjectedColumns:  dset.Columns()[:p.Projected],
		Predicates:        predicates,
		PrefetchAllOnOpen: true,
		StatsTracker:      p.StatsTracker,
	}
	if r.inner == nil {
		r.inner = dataset.NewRowReader(innerOptions)
	} else {
		r.inner.Reset(innerOptions)
	}
	if err := r.inner.Open(ctx); err != nil {
		return fmt.Errorf("opening reader: %w", err)
	}

	r.ready = true
	return nil
}

// ReadRecordBatch reads the next rows of the dataset that pass the predicates,
// at most batchSize of them. It returns [ErrNotOpen] when the reader is not
// open. At the end of the dataset, it returns nil and [io.EOF].
//
// The arrays of the batch use memory from alloc.
func (r *BatchReader) ReadRecordBatch(ctx context.Context, alloc *memory.Allocator, batchSize int) (*arrays.RecordBatch, error) {
	if !r.ready {
		return nil, ErrNotOpen
	}

	// Use one span for all reads. The dataset reader records its observations to
	// the region of the span in ctx. One span gives one region that adds up every
	// batch.
	if r.readSpan == nil {
		ctx, r.readSpan = xcap.StartSpan(ctx, r.tracing.Tracer, r.tracing.ReadSpan)
	} else {
		ctx = xcap.ContextWithSpan(ctx, r.readSpan)
	}

	rb, err := r.inner.ReadRecordBatch(ctx, alloc, batchSize)
	if errors.Is(err, io.EOF) {
		return nil, io.EOF
	} else if err != nil {
		return nil, fmt.Errorf("reading record batch: %w", err)
	}
	return rb, nil
}

// Reset closes the reader like [BatchReader.Close]. It drops the error of Close,
// because Reset has no result. [BatchReader.Open] can then open the reader
// again.
func (r *BatchReader) Reset() {
	_ = r.Close()
}

// Close closes the reader. [BatchReader.ReadRecordBatch] then returns
// [ErrNotOpen] until [BatchReader.Open] succeeds. The next read starts at the
// first row.
func (r *BatchReader) Close() error {
	r.ready = false
	if r.readSpan != nil {
		r.readSpan.End()
		r.readSpan = nil
	}
	if r.inner != nil {
		return r.inner.Close()
	}
	return nil
}
