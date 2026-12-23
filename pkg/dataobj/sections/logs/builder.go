package logs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	datasetmd_v2 "github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/sliceclear"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/labelencoding"
)

// A Record is an individual log record within the logs section.
type Record struct {
	StreamID  int64
	Timestamp time.Time
	Metadata  labels.Labels
	Line      []byte

	// SchemaKey is a pre-computed schema sort key. It is not encoded into the section;
	// it only guides the in-memory sort during building.
	SchemaKey string

	// ShardBucket is the physical shard bucket for the record's stream. It is
	// not encoded into LOG sections; it guides schema-layout sorting.
	ShardBucket uint32

	// StreamHash is labels.StableHash of the record's stream labels. It is not
	// encoded into LOG sections; it guides schema-layout sorting.
	StreamHash uint64
}

// UncompressedSize returns the line bytes plus the structured metadata value
// bytes of r. It matches streams.Stream.UncompressedSize and the index
// statistics, so every producer reports the same quantity.
//
// Metadata names are not counted because the section stores each name once
// per column, not once per record.
func (r *Record) UncompressedSize() int64 {
	size := int64(len(r.Line))
	r.Metadata.Range(func(l labels.Label) {
		size += int64(len(l.Value))
	})
	return size
}

// Reset clears r so it can be reused for another row.
//
// The line is truncated rather than dropped, so it keeps its capacity and a reused Record
// does not reallocate its buffer for every row.
func (r *Record) Reset() {
	r.StreamID = 0
	r.Timestamp = time.Time{}
	r.Metadata = labels.EmptyLabels()
	r.Line = r.Line[:0]
	r.SchemaKey = ""
	r.ShardBucket = 0
	r.StreamHash = 0
}

func (r *Record) Copy() Record {
	return Record{
		StreamID:    r.StreamID,
		Timestamp:   r.Timestamp,
		Metadata:    r.Metadata.Copy(),
		Line:        slices.Clone(r.Line),
		SchemaKey:   strings.Clone(r.SchemaKey),
		ShardBucket: r.ShardBucket,
		StreamHash:  r.StreamHash,
	}
}

// sectionCompressionOptions is shared by all builders. The builder never modifies it.
var sectionCompressionOptions = &dataset.CompressionOptions{
	Zstd: []zstd.EOption{zstd.WithEncoderLevel(zstd.SpeedDefault)},
}

type SortOrder int

const (
	SortStreamASC SortOrder = iota
	SortTimestampDESC
	SortSchemaASC
)

// BuilderOptions configures the behavior of the logs section.
type BuilderOptions struct {
	// PageSizeHint is the size of pages to use when encoding the logs section.
	PageSizeHint int

	// MessagePageSizeHint overrides PageSizeHint for log lines only. Zero uses PageSizeHint.
	MessagePageSizeHint int

	// PageMaxRowCount is the maximum amount of rows of pages to use when encoding the logs section.
	PageMaxRowCount int

	// EstimatedCompressionRatio is the expected compression ratio used by
	// [Builder.EstimatedCompressedSize] to approximate compressed output size from
	// uncompressed buffered records. A value of either 0 or 1 disables the
	// adjustment.
	EstimatedCompressionRatio int

	// SortOrder defines the order in which the rows of the logs sections are sorted.
	// They can either be sorted by [streamID ASC, timestamp DESC] ([SortStreamASC]) or [timestamp DESC, streamID ASC] ([SortTimestampDESC]).
	SortOrder SortOrder

	// DropDuplicates indicates whether duplicate records should be dropped or retained during Flush.
	// Records are considered duplicates if they have the same stream ID, timestamp, metadata, and line bytes.
	DropDuplicates bool

	// MetadataEncoding selects the encoding for structured metadata. The default is plain with Zstd.
	MetadataEncoding labelencoding.Encoding

	// MessageEncoding selects the encoding for log lines. The default is plain with Zstd.
	MessageEncoding MessageEncoding
}

// Builder accumulate a set of [Record]s within a data object.
type Builder struct {
	metrics *Metrics
	opts    BuilderOptions

	// The optional tenant that owns the builder. If specified, the section
	// must only contain logs owned by the tenant, and no other tenants.
	tenant string

	// Records are held in memory until Flush. Flush sorts them and builds a
	// single table, which it encodes as one section.
	records []Record

	// recordsUncompressedSize is the sum of [Record.UncompressedSize] over records.
	recordsUncompressedSize int

	sectionBuffer tableBuffer
}

// NewBuilder creates a new logs section.
func NewBuilder(metrics *Metrics, opts BuilderOptions) *Builder {
	if metrics == nil {
		metrics = NewMetrics()
	}

	return &Builder{
		metrics: metrics,
		opts:    opts,
		sectionBuffer: tableBuffer{
			metadataEncoding:    opts.MetadataEncoding,
			messageEncoding:     opts.MessageEncoding,
			messagePageSizeHint: opts.MessagePageSizeHint,
		},
	}
}

// Tenant returns the optional tenant that owns the builder.
func (b *Builder) Tenant() string { return b.tenant }

// SetTenant sets the tenant that owns the builder. A builder can be made
// multi-tenant by passing an empty string.
func (b *Builder) SetTenant(tenant string) { b.tenant = tenant }

// Type returns the [dataobj.SectionType] of the logs builder.
func (b *Builder) Type() dataobj.SectionType { return sectionType }

// Append adds a new entry to b.
func (b *Builder) Append(entry Record) {
	b.metrics.appendsTotal.Inc()
	b.metrics.recordCount.Inc()

	b.records = append(b.records, entry)
	b.recordsUncompressedSize += int(entry.UncompressedSize())
}

func (b *Builder) flushSection() *table {
	if len(b.records) == 0 {
		return nil
	}

	section := buildTable(&b.sectionBuffer, b.opts.PageSizeHint, b.opts.PageMaxRowCount, sectionCompressionOptions, b.records, b.opts.SortOrder, b.opts.DropDuplicates)

	b.records = sliceclear.Clear(b.records)
	b.recordsUncompressedSize = 0
	return section
}

// UncompressedSize returns the sum of [Record.UncompressedSize] over the
// buffered records.
func (b *Builder) UncompressedSize() int {
	return b.recordsUncompressedSize
}

// EstimatedCompressedSize returns the estimated compressed size of the Logs
// section in bytes.
//
// Records are held uncompressed in memory until flush. If
// [BuilderOptions.EstimatedCompressionRatio] is set (> 1), the uncompressed
// record size is divided by that ratio to approximate compressed output size.
func (b *Builder) EstimatedCompressedSize() int {
	if b.opts.EstimatedCompressionRatio > 1 {
		return b.recordsUncompressedSize / b.opts.EstimatedCompressionRatio
	}
	return b.recordsUncompressedSize
}

// Flush flushes b to the provided writer.
//
// After successful encoding, the b is reset and can be reused.
func (b *Builder) Flush(w dataobj.SectionWriter) (n int64, err error) {
	timer := prometheus.NewTimer(b.metrics.encodeSeconds)
	defer timer.ObserveDuration()

	section := b.flushSection()
	if section == nil {
		return 0, nil
	}

	// TODO(rfratto): handle an individual section having oversized metadata.
	// This can happen when the number of columns is very wide, due to a lot of
	// metadata columns.
	//
	// As the caller likely creates many smaller logs sections, the best solution
	// for this is to aggregate the lowest cardinality columns into a combined
	// column. This will reduce the number of columns in the section and thus the
	// metadata size.

	logsEnc := columnar.NewEncoder()
	if err := b.encodeSection(logsEnc, section); err != nil {
		return 0, fmt.Errorf("encoding section: %w", err)
	}

	// The first two columns of each row are *always* stream ID and timestamp.
	// TODO(ashwanth): Find a safer way to do this. Same as [CompareRows]
	logsEnc.SetSortInfo(sortInfo(b.opts.SortOrder))
	logsEnc.SetTenant(b.tenant)

	n, err = logsEnc.Flush(w)
	if err == nil {
		b.Reset()
	}
	return n, err
}

func (b *Builder) encodeSection(enc *columnar.Encoder, section *table) error {
	{
		errs := make([]error, 0, len(section.Metadatas)+3)
		errs = append(errs, encodeColumn(enc, ColumnTypeStreamID, section.StreamID))
		errs = append(errs, encodeColumn(enc, ColumnTypeTimestamp, section.Timestamp))
		for _, md := range section.Metadatas {
			errs = append(errs, encodeColumn(enc, ColumnTypeMetadata, md))
		}
		errs = append(errs, encodeColumn(enc, ColumnTypeMessage, section.Message))
		if err := errors.Join(errs...); err != nil {
			return fmt.Errorf("encoding columns: %w", err)
		}
	}

	return nil
}

func sortInfo(sort SortOrder) *datasetmd_v2.SortInfo {
	switch sort {
	case SortStreamASC, SortSchemaASC:
		// SortSchemaASC sorts rows by the stream key of each record. If stream
		// IDs follow stream key order, as in an object that records a stream
		// layout, the rows also follow [streamID ASC, timestamp DESC].
		return &datasetmd_v2.SortInfo{
			ColumnSorts: []*datasetmd_v2.SortInfo_ColumnSort{
				{ColumnIndex: 0, Direction: datasetmd_v2.SORT_DIRECTION_ASCENDING},  // StreamID ASC
				{ColumnIndex: 1, Direction: datasetmd_v2.SORT_DIRECTION_DESCENDING}, // Timestamp DESC
			},
		}
	case SortTimestampDESC:
		return &datasetmd_v2.SortInfo{
			ColumnSorts: []*datasetmd_v2.SortInfo_ColumnSort{
				{ColumnIndex: 1, Direction: datasetmd_v2.SORT_DIRECTION_DESCENDING}, // Timestamp DESC
				{ColumnIndex: 0, Direction: datasetmd_v2.SORT_DIRECTION_ASCENDING},  // StreamID ASC
			},
		}
	default:
		panic("invalid sort order")
	}
}

func encodeColumn(enc *columnar.Encoder, columnType ColumnType, column *tableColumn) error {
	columnEnc, err := enc.OpenColumn(column.ColumnDesc())
	if err != nil {
		return fmt.Errorf("opening %s column encoder: %w", columnType, err)
	}
	defer func() {
		// Discard on defer for safety. This will return an error if we
		// successfully committed.
		_ = columnEnc.Discard()
	}()
	if len(column.Pages) == 0 {
		// Column has no data; discard.
		return nil
	}

	// Our column is in memory, so we don't need a "real" context in the calls
	// below.
	for result := range column.ListPages(context.Background()) {
		page, err := result.Value()
		if err != nil {
			return fmt.Errorf("getting %s page: %w", columnType, err)
		}

		data, err := page.ReadPage(context.Background())
		if err != nil {
			return fmt.Errorf("reading %s page: %w", columnType, err)
		}

		memPage := &dataset.MemPage{
			Desc: *page.PageDesc(),
			Data: data,
		}
		if err := columnEnc.AppendPage(memPage); err != nil {
			return fmt.Errorf("appending %s page: %w", columnType, err)
		}
	}

	return columnEnc.Commit()
}

// Reset resets all state, allowing b to be reused.
func (b *Builder) Reset() {
	b.metrics.recordCount.Set(0)

	b.tenant = ""

	b.records = sliceclear.Clear(b.records)
	b.recordsUncompressedSize = 0

	b.sectionBuffer.Reset()
}
