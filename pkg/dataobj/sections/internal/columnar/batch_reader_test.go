package columnar_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.uber.org/atomic"

	arrays "github.com/grafana/loki/v3/pkg/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
	"github.com/grafana/loki/v3/pkg/memory"
	"github.com/grafana/loki/v3/pkg/xcap"
)

var testTracing = columnar.Tracing{
	Tracer:   otel.Tracer("pkg/dataobj/sections/internal/columnar_test"),
	OpenSpan: "test.Reader.Open",
	ReadSpan: "test.Reader.Read",
}

func TestBatchReader_Open(t *testing.T) {
	t.Run("returns an error when the plan has no column", func(t *testing.T) {
		var r columnar.BatchReader

		err := r.Open(t.Context(), testTracing, columnar.ReadPlan{})

		require.EqualError(t, err, "initializing Reader: invalid plan: 0 projected of 0 columns")
	})

	t.Run("returns an error when the plan projects no column", func(t *testing.T) {
		var r columnar.BatchReader

		err := r.Open(t.Context(), testTracing, planOf(openSection(t, 3, 2), 0))

		require.EqualError(t, err, "initializing Reader: invalid plan: 0 projected of 2 columns")
	})

	t.Run("returns an error when the plan projects more columns than it has", func(t *testing.T) {
		var r columnar.BatchReader

		err := r.Open(t.Context(), testTracing, planOf(openSection(t, 3, 2), 3))

		require.EqualError(t, err, "initializing Reader: invalid plan: 3 projected of 2 columns")
	})

	t.Run("returns the error of the predicate mapping and stays closed", func(t *testing.T) {
		var r columnar.BatchReader
		plan := planOf(openSection(t, 3, 1), 1)
		plan.MapPredicates = func([]dataset.Column) ([]dataset.Predicate, error) {
			return nil, errors.New("unsupported")
		}

		err := r.Open(t.Context(), testTracing, plan)

		require.EqualError(t, err, "initializing Reader: mapping predicates: unsupported")
		_, err = r.ReadRecordBatch(t.Context(), newAllocator(t), 8)
		require.Equal(t, columnar.ErrNotOpen, err)
	})

	t.Run("returns an error when a column of the plan belongs to another section", func(t *testing.T) {
		var r columnar.BatchReader
		plan := columnar.ReadPlan{Section: openSection(t, 3, 1), Columns: openSection(t, 3, 1).Columns(), Projected: 1}

		err := r.Open(t.Context(), testTracing, plan)

		require.ErrorContains(t, err, "initializing Reader: creating dataset: all columns must be from the same section")
	})

	t.Run("returns the error of the dataset, stays closed and opens again once the dataset reads", func(t *testing.T) {
		fail := atomic.NewBool(true)
		var r columnar.BatchReader
		t.Cleanup(func() { require.NoError(t, r.Close()) })
		plan := planOf(openFlakySection(t, 3, fail), 1)

		err := r.Open(t.Context(), testTracing, plan)

		require.EqualError(t, err, "initializing Reader: opening reader: initializing reader: prefetching pages: read failed")
		_, err = r.ReadRecordBatch(t.Context(), newAllocator(t), 8)
		require.Equal(t, columnar.ErrNotOpen, err)

		fail.Store(false)
		require.NoError(t, r.Open(t.Context(), testTracing, plan))
		batch, err := r.ReadRecordBatch(t.Context(), newAllocator(t), 8)
		require.NoError(t, err)
		require.Equal(t, int64(3), batch.NumRows())
	})

	t.Run("does not restart the reads when Open runs on an open reader", func(t *testing.T) {
		const (
			rows      = 5
			batchSize = 2
		)
		sec := openSection(t, rows, 1)
		r := openReader(t.Context(), t, sec, 1)
		alloc := newAllocator(t)
		first, err := r.ReadRecordBatch(t.Context(), alloc, batchSize)
		require.NoError(t, err)
		firstRows := first.NumRows()

		require.NoError(t, r.Open(t.Context(), testTracing, planOf(sec, 1)))

		rest := readAll(t.Context(), t, r, alloc, batchSize)
		require.Equal(t, int64(rows), firstRows+rest)
	})

	t.Run("records one open region and ends it", func(t *testing.T) {
		ctx, capture := xcap.NewCapture(t.Context(), nil)

		openReader(ctx, t, openSection(t, 3, 1), 1)

		opens := regionsNamed(capture, testTracing.OpenSpan)
		require.Len(t, opens, 1)
		opens[0].Record(dataobj.StatDatasetPagesPruned.Observe(1))
		require.Zero(t, opens[0].Int64Value(dataobj.StatDatasetPagesPruned))
	})
}

func TestBatchReader_IsOpen(t *testing.T) {
	t.Run("returns false before Open and after Close, and true after Open succeeds", func(t *testing.T) {
		var r columnar.BatchReader
		require.False(t, r.IsOpen())

		require.NoError(t, r.Open(t.Context(), testTracing, planOf(openSection(t, 3, 1), 1)))
		require.True(t, r.IsOpen())

		require.NoError(t, r.Close())
		require.False(t, r.IsOpen())
	})

	t.Run("returns false when Open fails", func(t *testing.T) {
		var r columnar.BatchReader

		require.Error(t, r.Open(t.Context(), testTracing, columnar.ReadPlan{}))

		require.False(t, r.IsOpen())
	})
}

func TestBatchReader_ReadRecordBatch(t *testing.T) {
	t.Run("returns ErrNotOpen before the reader opens", func(t *testing.T) {
		var r columnar.BatchReader

		batch, err := r.ReadRecordBatch(t.Context(), newAllocator(t), 8)

		require.Nil(t, batch)
		require.Equal(t, columnar.ErrNotOpen, err)
	})

	t.Run("returns every row in batches of at most the batch size, then io.EOF on every later call", func(t *testing.T) {
		const (
			rows      = 5
			batchSize = 2
		)
		r := openReader(t.Context(), t, openSection(t, rows, 1), 1)
		alloc := newAllocator(t)

		var total int64
		for total < rows {
			alloc.Reclaim()
			batch, err := r.ReadRecordBatch(t.Context(), alloc, batchSize)
			require.NoError(t, err)
			require.GreaterOrEqual(t, batch.NumRows(), int64(1))
			require.LessOrEqual(t, batch.NumRows(), int64(batchSize))
			total += batch.NumRows()
		}
		require.Equal(t, int64(rows), total)

		for range 2 {
			batch, err := r.ReadRecordBatch(t.Context(), alloc, batchSize)
			require.Nil(t, batch)
			require.Equal(t, io.EOF, err)
		}
	})

	t.Run("returns an error when the batch size is not positive", func(t *testing.T) {
		const notPositive = 0
		r := openReader(t.Context(), t, openSection(t, 3, 1), 1)

		batch, err := r.ReadRecordBatch(t.Context(), newAllocator(t), notPositive)

		require.Nil(t, batch)
		require.EqualError(t, err, "reading record batch: batch size must be positive, got 0")
	})

	t.Run("returns only the leading columns of the plan", func(t *testing.T) {
		r := openReader(t.Context(), t, openSection(t, 3, 2), 1)

		batch, err := r.ReadRecordBatch(t.Context(), newAllocator(t), 8)

		require.NoError(t, err)
		require.Equal(t, int64(1), batch.NumCols())
		values, ok := batch.Column(0).(*arrays.UTF8)
		require.True(t, ok, "%T", batch.Column(0))
		require.Equal(t, []byte("c0-row0"), values.Get(0))
		require.Equal(t, []byte("c0-row2"), values.Get(2))
	})

	t.Run("filters the rows with predicates on a column that it does not return", func(t *testing.T) {
		var r columnar.BatchReader
		t.Cleanup(func() { require.NoError(t, r.Close()) })
		plan := planOf(openSection(t, 4, 2), 1)
		plan.MapPredicates = func(columns []dataset.Column) ([]dataset.Predicate, error) {
			require.Len(t, columns, 2)
			return []dataset.Predicate{dataset.EqualPredicate{
				Column: columns[1],
				Value:  dataset.BinaryValue([]byte("c1-row2")),
			}}, nil
		}
		require.NoError(t, r.Open(t.Context(), testTracing, plan))

		batch, err := r.ReadRecordBatch(t.Context(), newAllocator(t), 8)

		require.NoError(t, err)
		require.Equal(t, int64(1), batch.NumRows())
		require.Equal(t, int64(1), batch.NumCols())
		values, ok := batch.Column(0).(*arrays.UTF8)
		require.True(t, ok, "%T", batch.Column(0))
		require.Equal(t, []byte("c0-row2"), values.Get(0))
	})

	t.Run("records one read region that holds the rows of every read", func(t *testing.T) {
		const (
			rows      = 5
			batchSize = 2
		)
		ctx, capture := xcap.NewCapture(t.Context(), nil)
		r := openReader(ctx, t, openSection(t, rows, 1), 1)

		readAll(ctx, t, r, newAllocator(t), batchSize)

		reads := regionsNamed(capture, testTracing.ReadSpan)
		require.Len(t, reads, 1)
		require.Equal(t, int64(rows), reads[0].Int64Value(dataobj.StatDatasetPrimaryRowsRead))
	})
}

func TestBatchReader_Reset(t *testing.T) {
	t.Run("returns ErrNotOpen from ReadRecordBatch after Reset", func(t *testing.T) {
		r := openReader(t.Context(), t, openSection(t, 3, 1), 1)

		r.Reset()

		_, err := r.ReadRecordBatch(t.Context(), newAllocator(t), 8)
		require.Equal(t, columnar.ErrNotOpen, err)
	})

	t.Run("reads from the first row when Open runs again", func(t *testing.T) {
		sec := openSection(t, 3, 1)
		r := openReader(t.Context(), t, sec, 1)
		alloc := newAllocator(t)
		require.Equal(t, int64(3), readAll(t.Context(), t, r, alloc, 8))

		r.Reset()
		require.NoError(t, r.Open(t.Context(), testTracing, planOf(sec, 1)))

		require.Equal(t, int64(3), readAll(t.Context(), t, r, alloc, 8))
	})

	t.Run("ends the read span and starts a new one for the next reads", func(t *testing.T) {
		ctx, capture := xcap.NewCapture(t.Context(), nil)
		sec := openSection(t, 3, 1)
		r := openReader(ctx, t, sec, 1)
		readAll(ctx, t, r, newAllocator(t), 8)
		first := regionsNamed(capture, testTracing.ReadSpan)
		require.Len(t, first, 1)

		r.Reset()
		require.NoError(t, r.Open(ctx, testTracing, planOf(sec, 1)))
		readAll(ctx, t, r, newAllocator(t), 8)

		first[0].Record(dataobj.StatDatasetPagesPruned.Observe(1))
		require.Zero(t, first[0].Int64Value(dataobj.StatDatasetPagesPruned))
		require.Len(t, regionsNamed(capture, testTracing.ReadSpan), 2)
	})
}

func TestBatchReader_Close(t *testing.T) {
	t.Run("returns no error when the reader never opened", func(t *testing.T) {
		var r columnar.BatchReader

		require.NoError(t, r.Close())
	})

	t.Run("returns ErrNotOpen from ReadRecordBatch after Close", func(t *testing.T) {
		r := openReader(t.Context(), t, openSection(t, 3, 1), 1)

		require.NoError(t, r.Close())

		_, err := r.ReadRecordBatch(t.Context(), newAllocator(t), 8)
		require.Equal(t, columnar.ErrNotOpen, err)
	})

	t.Run("opens the reader again when Open runs after Close", func(t *testing.T) {
		sec := openSection(t, 3, 1)
		r := openReader(t.Context(), t, sec, 1)
		require.NoError(t, r.Close())

		require.NoError(t, r.Open(t.Context(), testTracing, planOf(sec, 1)))

		require.Equal(t, int64(3), readAll(t.Context(), t, r, newAllocator(t), 8))
	})

	t.Run("ends the read span when the reader closes", func(t *testing.T) {
		ctx, capture := xcap.NewCapture(t.Context(), nil)
		r := openReader(ctx, t, openSection(t, 3, 1), 1)
		readAll(ctx, t, r, newAllocator(t), 8)
		reads := regionsNamed(capture, testTracing.ReadSpan)
		require.Len(t, reads, 1)

		require.NoError(t, r.Close())

		reads[0].Record(dataobj.StatDatasetPagesPruned.Observe(1))
		require.Zero(t, reads[0].Int64Value(dataobj.StatDatasetPagesPruned))
	})
}

type flakyReader struct {
	dataobj.SectionReader
	fail *atomic.Bool
}

func (f flakyReader) DataRange(ctx context.Context, r dataobj.RelativeByteRange) (io.ReadCloser, error) {
	if f.fail.Load() {
		return nil, errors.New("read failed")
	}
	return f.SectionReader.DataRange(ctx, r)
}

func newAllocator(t *testing.T) *memory.Allocator {
	t.Helper()

	alloc := memory.NewAllocator(nil)
	t.Cleanup(alloc.Free)
	return alloc
}

// openSection returns a section with rows rows and the given number of binary
// columns. Column N is named cN and holds the values cN-row0, cN-row1 and so on.
func openSection(t *testing.T, rows, columns int) *columnar.Section {
	t.Helper()

	memColumns := make([]*dataset.MemColumn, columns)
	for c := range columns {
		values := make([]dataset.Value, rows)
		for r := range rows {
			values[r] = dataset.BinaryValue(fmt.Appendf(nil, "c%d-row%d", c, r))
		}
		memColumns[c] = buildColumn(t, fmt.Sprintf("c%d", c), testColumnOptions, values)
	}

	raw := buildObject(t, columnar.DefaultFormatVersion, memColumns).Sections()[0]
	return decodeSection(t, raw, raw.Reader)
}

// openFlakySection returns a section with one binary column. The section fails
// to read page data while fail is true.
func openFlakySection(t *testing.T, rows int, fail *atomic.Bool) *columnar.Section {
	t.Helper()

	values := make([]dataset.Value, rows)
	for r := range rows {
		values[r] = dataset.BinaryValue(fmt.Appendf(nil, "c0-row%d", r))
	}
	col := buildColumn(t, "c0", testColumnOptions, values)

	raw := buildObject(t, columnar.DefaultFormatVersion, []*dataset.MemColumn{col}).Sections()[0]
	return decodeSection(t, raw, flakyReader{SectionReader: raw.Reader, fail: fail})
}

func decodeSection(t *testing.T, raw *dataobj.Section, reader dataobj.SectionReader) *columnar.Section {
	t.Helper()

	dec, err := columnar.NewDecoder(reader, raw.Type.Version)
	require.NoError(t, err)

	sec, err := columnar.Open(t.Context(), raw.Tenant, dec)
	require.NoError(t, err)
	return sec
}

// planOf returns the plan that reads all columns of sec and returns only the
// first projected of them.
func planOf(sec *columnar.Section, projected int) columnar.ReadPlan {
	return columnar.ReadPlan{Section: sec, Columns: sec.Columns(), Projected: projected}
}

// openReader returns a reader that is open on all columns of sec and closes at
// the end of the test.
func openReader(ctx context.Context, t *testing.T, sec *columnar.Section, projected int) *columnar.BatchReader {
	t.Helper()

	var r columnar.BatchReader
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	require.NoError(t, r.Open(ctx, testTracing, planOf(sec, projected)))
	return &r
}

// readAll reads batches until io.EOF and returns the number of rows. It reclaims
// alloc before each read.
func readAll(ctx context.Context, t *testing.T, r *columnar.BatchReader, alloc *memory.Allocator, batchSize int) int64 {
	t.Helper()

	var total int64
	for {
		alloc.Reclaim()
		batch, err := r.ReadRecordBatch(ctx, alloc, batchSize)
		if errors.Is(err, io.EOF) {
			return total
		}
		require.NoError(t, err)
		total += batch.NumRows()
	}
}

func regionsNamed(capture *xcap.Capture, name string) []*xcap.Region {
	var out []*xcap.Region
	for _, region := range capture.Regions() {
		if region.Name() == name {
			out = append(out, region)
		}
	}
	return out
}
