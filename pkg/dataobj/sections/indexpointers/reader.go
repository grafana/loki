package indexpointers

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/scalar"
	"go.opentelemetry.io/otel"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/arrowconv"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
	"github.com/grafana/loki/v3/pkg/memory"
)

var tracer = otel.Tracer("pkg/dataobj/sections/indexpointers")

var readerTracing = columnar.Tracing{
	Tracer:   tracer,
	OpenSpan: "indexpointers.Reader.Open",
	ReadSpan: "indexpointers.Reader.Read",
}

// ReaderOptions customizes the behavior of a [Reader].
type ReaderOptions struct {
	// ProjectedColumns are the columns that the Reader returns. Each column
	// must belong to the same [Section]. Each column type can appear once. A
	// repeat makes the first ReadRecordBatch fail.
	ProjectedColumns []*Column

	// Predicates holds a set of predicates to apply when reading the section.
	// Columns referenced in Predicates must be in the set of ProjectedColumns.
	Predicates []Predicate
}

// Validate returns an error if the opts is not valid. ReaderOptions are only
// valid when:
//
//   - ProjectedColumns is not empty and holds no nil column.
//   - Each [Column] in ProjectedColumns belongs to the same [Section].
//   - Each [Predicate] in Predicates references a [Column] from
//     ProjectedColumns.
//   - Scalar values used in predicates are of a supported type: an int64,
//     uint64, timestamp, or a byte array.
func (opts *ReaderOptions) Validate() error {
	if len(opts.ProjectedColumns) == 0 {
		return errors.New("ReaderOptions.ProjectedColumns must be non-empty")
	}

	columnLookup := make(map[*Column]struct{}, len(opts.ProjectedColumns))

	// Ensure all columns belong to the same section.
	var checkSection *Section

	for i, col := range opts.ProjectedColumns {
		if col == nil {
			return fmt.Errorf("ReaderOptions.ProjectedColumns[%d] is nil", i)
		}
		if checkSection != nil && col.Section != checkSection {
			return fmt.Errorf("all columns must belong to the same section: got=%p want=%p", col.Section, checkSection)
		} else if checkSection == nil {
			checkSection = col.Section
		}
		columnLookup[col] = struct{}{}
	}

	var errs []error

	validateColumn := func(col *Column) {
		if col == nil {
			errs = append(errs, fmt.Errorf("column is nil"))
		} else if _, found := columnLookup[col]; !found {
			errs = append(errs, fmt.Errorf("column %p not in ProjectedColumns", col))
		}
	}

	validateScalar := func(s scalar.Scalar) {
		_, ok := arrowconv.DatasetType(s.DataType())
		if !ok {
			errs = append(errs, fmt.Errorf("unsupported scalar type %s", s.DataType()))
		}
	}

	for _, p := range opts.Predicates {
		walkPredicate(p, func(p Predicate) bool {
			// Validate that predicates reference valid columns and use valid
			// scalars.
			switch p := p.(type) {
			case nil: // End of walk; nothing to do.

			case AndPredicate: // Nothing to do.
			case OrPredicate: // Nothing to do.
			case NotPredicate: // Nothing to do.
			case TruePredicate: // Nothing to do.
			case FalsePredicate: // Nothing to do.

			case EqualPredicate:
				validateColumn(p.Column)
				validateScalar(p.Value)

			case InPredicate:
				validateColumn(p.Column)
				for _, val := range p.Values {
					validateScalar(val)
				}

			case GreaterThanPredicate:
				validateColumn(p.Column)
				validateScalar(p.Value)

			case LessThanPredicate:
				validateColumn(p.Column)
				validateScalar(p.Value)

			case FuncPredicate:
				validateColumn(p.Column)

			default:
				errs = append(errs, fmt.Errorf("unrecognized predicate type %T", p))
			}

			return true
		})
	}

	return errors.Join(errs...)
}

// A Reader reads batches of rows from an index pointers [Section].
// [Reader.ReadRecordBatch] returns each batch as a [RecordBatch] with one array
// for each entry in [ReaderOptions.ProjectedColumns].
//
// A Reader is not safe for concurrent use.
type Reader struct {
	opts    ReaderOptions
	batches columnar.BatchReader
}

// NewReader creates a new Reader from the provided options. Options are not
// validated until the first call to [Reader.Open].
func NewReader(opts ReaderOptions) *Reader {
	var r Reader
	r.Reset(opts)
	return &r
}

// Open initializes Reader resources.
//
// Open must be called before [Reader.ReadRecordBatch]. Open is safe to call
// multiple times.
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
	if err := r.opts.Validate(); err != nil {
		return columnar.ReadPlan{}, err
	}

	cols := r.opts.ProjectedColumns
	var innerSection *columnar.Section
	innerColumns := make([]*columnar.Column, len(cols))
	for i, column := range cols {
		if innerSection == nil {
			innerSection = column.Section.inner
		}
		innerColumns[i] = column.inner
	}

	return columnar.ReadPlan{
		Section:   innerSection,
		Columns:   innerColumns,
		Projected: len(cols),
		MapPredicates: func(datasetColumns []dataset.Column) ([]dataset.Predicate, error) {
			columnLookup := make(map[*Column]dataset.Column, len(cols))
			for i, col := range datasetColumns {
				columnLookup[cols[i]] = col
			}
			return mapPredicates(r.opts.Predicates, columnLookup)
		},
	}, nil
}

func mapPredicates(ps []Predicate, columnLookup map[*Column]dataset.Column) (predicates []dataset.Predicate, err error) {
	// For simplicity, [mapPredicate] and the functions it calls panic if they
	// encounter an unsupported conversion.
	//
	// These should normally be handled by [ReaderOptions.Validate], but we catch
	// any panics here to gracefully return an error to the caller instead of
	// potentially crashing the goroutine.
	defer func() {
		if r := recover(); r == nil {
			return
		} else if recoveredErr, ok := r.(error); ok {
			err = recoveredErr
		} else {
			err = fmt.Errorf("error while mapping: %v", r)
		}
	}()

	for _, p := range ps {
		predicates = append(predicates, mapPredicate(p, columnLookup))
	}
	return
}

func mapPredicate(p Predicate, columnLookup map[*Column]dataset.Column) dataset.Predicate {
	switch p := p.(type) {
	case AndPredicate:
		return dataset.AndPredicate{
			Left:  mapPredicate(p.Left, columnLookup),
			Right: mapPredicate(p.Right, columnLookup),
		}

	case OrPredicate:
		return dataset.OrPredicate{
			Left:  mapPredicate(p.Left, columnLookup),
			Right: mapPredicate(p.Right, columnLookup),
		}

	case NotPredicate:
		return dataset.NotPredicate{
			Inner: mapPredicate(p.Inner, columnLookup),
		}

	case TruePredicate:
		return dataset.TruePredicate{}

	case FalsePredicate:
		return dataset.FalsePredicate{}

	case EqualPredicate:
		col, ok := columnLookup[p.Column]
		if !ok {
			panic(fmt.Sprintf("column %p not found in column lookup", p.Column))
		}
		return dataset.EqualPredicate{
			Column: col,
			Value:  arrowconv.FromScalar(p.Value, mustConvertType(p.Value.DataType())),
		}

	case InPredicate:
		col, ok := columnLookup[p.Column]
		if !ok {
			panic(fmt.Sprintf("column %p not found in column lookup", p.Column))
		}

		vals := make([]dataset.Value, len(p.Values))
		for i := range p.Values {
			vals[i] = arrowconv.FromScalar(p.Values[i], mustConvertType(p.Values[i].DataType()))
		}

		var valueSet dataset.ValueSet
		switch col.ColumnDesc().Type.Physical {
		case datasetmd.PHYSICAL_TYPE_INT64:
			valueSet = dataset.NewInt64ValueSet(vals)
		case datasetmd.PHYSICAL_TYPE_UINT64:
			valueSet = dataset.NewUint64ValueSet(vals)
		case datasetmd.PHYSICAL_TYPE_BINARY:
			valueSet = dataset.NewBinaryValueSet(vals)
		default:
			panic("InPredicate not implemented for datatype")
		}

		return dataset.InPredicate{
			Column: col,
			Values: valueSet,
		}

	case GreaterThanPredicate:
		col, ok := columnLookup[p.Column]
		if !ok {
			panic(fmt.Sprintf("column %p not found in column lookup", p.Column))
		}
		return dataset.GreaterThanPredicate{
			Column: col,
			Value:  arrowconv.FromScalar(p.Value, mustConvertType(p.Value.DataType())),
		}

	case LessThanPredicate:
		col, ok := columnLookup[p.Column]
		if !ok {
			panic(fmt.Sprintf("column %p not found in column lookup", p.Column))
		}
		return dataset.LessThanPredicate{
			Column: col,
			Value:  arrowconv.FromScalar(p.Value, mustConvertType(p.Value.DataType())),
		}

	case FuncPredicate:
		col, ok := columnLookup[p.Column]
		if !ok {
			panic(fmt.Sprintf("column %p not found in column lookup", p.Column))
		}

		fieldType, ok := columnDatatypes[p.Column.Type]
		if !ok {
			fieldType = arrow.Null
		}

		return dataset.FuncPredicate{
			Column: col,
			Keep: func(_ dataset.Column, value dataset.Value) bool {
				return p.Keep(p.Column, arrowconv.ToScalar(value, fieldType))
			},
		}

	default:
		panic(fmt.Sprintf("unsupported predicate type %T", p))
	}
}

func mustConvertType(dtype arrow.DataType) datasetmd.PhysicalType {
	toType, ok := arrowconv.DatasetType(dtype)
	if !ok {
		panic(fmt.Sprintf("unsupported dataset type %s", dtype))
	}
	return toType
}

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

// Close closes the Reader and releases any resources it holds. [Reader.Open]
// opens a closed Reader again with the same options.
func (r *Reader) Close() error { return r.batches.Close() }

// columnDatatypes maps a column type to the Arrow type of the scalars that a
// [FuncPredicate] on a column of that type receives.
var columnDatatypes = map[ColumnType]arrow.DataType{
	ColumnTypeInvalid:       arrow.Null,
	ColumnTypePath:          arrow.BinaryTypes.String,
	ColumnTypeMinTimestamp:  arrow.FixedWidthTypes.Timestamp_ns,
	ColumnTypeMaxTimestamp:  arrow.FixedWidthTypes.Timestamp_ns,
	ColumnTypeRunID:         arrow.PrimitiveTypes.Int64,
	ColumnTypeMinPostingKey: arrow.BinaryTypes.Binary,
	ColumnTypeMaxPostingKey: arrow.BinaryTypes.Binary,
	ColumnTypeShardBuckets:  arrow.PrimitiveTypes.Int64,
	ColumnTypeRunLength:     arrow.PrimitiveTypes.Int64,
}
