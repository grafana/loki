package logs

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/result"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/labelencoding"
)

// A table is a collection of columns that form a logs section.
type table struct {
	StreamID  *tableColumn
	Timestamp *tableColumn
	Metadatas []*tableColumn
	Message   *tableColumn
}

type tableColumn struct {
	*dataset.MemColumn

	Type ColumnType
}

var _ dataset.Dataset = (*table)(nil)

// ListColumns implements [dataset.Dataset].
func (t *table) ListColumns(_ context.Context) result.Seq[dataset.Column] {
	return result.Iter(func(yield func(dataset.Column) bool) error {
		if !yield(t.StreamID) {
			return nil
		}
		if !yield(t.Timestamp) {
			return nil
		}
		for _, metadata := range t.Metadatas {
			if !yield(metadata) {
				return nil
			}
		}
		if !yield(t.Message) {
			return nil
		}

		return nil
	})
}

// ListPages implements [dataset.Dataset].
func (t *table) ListPages(ctx context.Context, columns []dataset.Column) result.Seq[dataset.Pages] {
	return result.Iter(func(yield func(dataset.Pages) bool) error {
		for _, c := range columns {
			pages, err := result.Collect(c.ListPages(ctx))
			if err != nil {
				return err
			} else if !yield(dataset.Pages(pages)) {
				return nil
			}
		}

		return nil
	})
}

// ReadPages implements [dataset.Dataset].
func (t *table) ReadPages(ctx context.Context, pages []dataset.Page) result.Seq[dataset.PageData] {
	return result.Iter(func(yield func(dataset.PageData) bool) error {
		for _, p := range pages {
			data, err := p.ReadPage(ctx)
			if err != nil {
				return err
			} else if !yield(data) {
				return nil
			}
		}

		return nil
	})
}

// UncompressedSize returns the total uncompressed size of the table in bytes.
func (t *table) UncompressedSize() int {
	var size int

	size += t.StreamID.ColumnDesc().UncompressedSize
	size += t.Timestamp.ColumnDesc().UncompressedSize
	for _, metadata := range t.Metadatas {
		size += metadata.ColumnDesc().UncompressedSize
	}
	size += t.Message.ColumnDesc().UncompressedSize

	return size
}

// CompressedSize returns the total compressed size of the table in bytes.
func (t *table) CompressedSize() int {
	var size int

	size += t.StreamID.ColumnDesc().CompressedSize
	size += t.Timestamp.ColumnDesc().CompressedSize
	for _, metadata := range t.Metadatas {
		size += metadata.ColumnDesc().CompressedSize
	}
	size += t.Message.ColumnDesc().CompressedSize

	return size
}

// A column builder keeps its encoding across resets. One metadata name can
// need another encoding in the next section, so the lookup key includes the
// encoding and compression.
type metadataColumnKey struct {
	name        string
	encoding    datasetmd.EncodingType
	compression datasetmd.CompressionType
}

// A tableBuffer holds a set of column builders used for constructing tables.
// The zero value is ready for use.
type tableBuffer struct {
	streamID  *dataset.ColumnBuilder
	timestamp *dataset.ColumnBuilder

	metadataEncoding    labelencoding.Encoding
	messageEncoding     MessageEncoding
	messagePageSizeHint int
	metadatas           []*dataset.ColumnBuilder
	metadataLookup      map[metadataColumnKey]*dataset.ColumnBuilder
	usedMetadatas       map[*dataset.ColumnBuilder]metadataColumnKey

	message *dataset.ColumnBuilder
}

// StreamID gets or creates a stream ID column for the buffer.
func (b *tableBuffer) StreamID(pageSize, pageRowCount int) *dataset.ColumnBuilder {
	if b.streamID != nil {
		return b.streamID
	}

	col, err := dataset.NewColumnBuilder("", dataset.BuilderOptions{
		PageSizeHint:    pageSize,
		PageMaxRowCount: pageRowCount,
		Type: dataset.ColumnType{
			Physical: datasetmd.PHYSICAL_TYPE_INT64,
			Logical:  ColumnTypeStreamID.String(),
		},
		Encoding:    datasetmd.ENCODING_TYPE_DELTA,
		Compression: datasetmd.COMPRESSION_TYPE_NONE,
		Statistics: dataset.StatisticsOptions{
			StoreRangeStats:       true,
			StoreCardinalityStats: true,
		},
	})
	if err != nil {
		// We control the Value/Encoding tuple so this can't fail; if it does,
		// we're left in an unrecoverable state where nothing can be encoded
		// properly so we panic.
		panic(fmt.Sprintf("creating stream ID column: %v", err))
	}

	b.streamID = col
	return col
}

// Timestamp gets or creates a timestamp column for the buffer.
func (b *tableBuffer) Timestamp(pageSize, pageRowCount int) *dataset.ColumnBuilder {
	if b.timestamp != nil {
		return b.timestamp
	}

	col, err := dataset.NewColumnBuilder("", dataset.BuilderOptions{
		PageSizeHint:    pageSize,
		PageMaxRowCount: pageRowCount,
		Type: dataset.ColumnType{
			Physical: datasetmd.PHYSICAL_TYPE_INT64,
			Logical:  ColumnTypeTimestamp.String(),
		},
		Encoding:    datasetmd.ENCODING_TYPE_DELTA,
		Compression: datasetmd.COMPRESSION_TYPE_NONE,
		Statistics: dataset.StatisticsOptions{
			StoreRangeStats: true,
		},
	})
	if err != nil {
		// We control the Value/Encoding tuple so this can't fail; if it does,
		// we're left in an unrecoverable state where nothing can be encoded
		// properly so we panic.
		panic(fmt.Sprintf("creating timestamp column: %v", err))
	}

	b.timestamp = col
	return col
}

// Metadata returns the column builder for metadata name. It picks the
// encoding from cells, the non-null values of name in one section, and reuses
// a builder with the same name and encoding.
func (b *tableBuffer) Metadata(name string, cells []metadataCell, pageSize, pageRowCount int, compressionOpts *dataset.CompressionOptions) *dataset.ColumnBuilder {
	if b.usedMetadatas == nil {
		b.usedMetadatas = make(map[*dataset.ColumnBuilder]metadataColumnKey)
	}

	encoding, compression := labelencoding.PlainOptions()
	if b.metadataEncoding != labelencoding.Plain {
		count := labelencoding.NewCardinality(len(cells))
		for _, cell := range cells {
			if !count.Add(cell.value) {
				break
			}
		}
		encoding, compression = count.Options(b.metadataEncoding)
	}
	key := metadataColumnKey{name: name, encoding: encoding, compression: compression}
	if builder, ok := b.metadataLookup[key]; ok {
		b.usedMetadatas[builder] = key
		return builder
	}

	col, err := dataset.NewColumnBuilder(name, dataset.BuilderOptions{
		PageSizeHint:    pageSize,
		PageMaxRowCount: pageRowCount,
		Type: dataset.ColumnType{
			Physical: datasetmd.PHYSICAL_TYPE_BINARY,
			Logical:  ColumnTypeMetadata.String(),
		},
		Encoding:           encoding,
		Compression:        compression,
		CompressionOptions: compressionOpts,
		Statistics: dataset.StatisticsOptions{
			StoreRangeStats:       true,
			StoreCardinalityStats: true,
		},
	})
	if err != nil {
		// We control the Value/Encoding tuple so this can't fail; if it does,
		// we're left in an unrecoverable state where nothing can be encoded
		// properly so we panic.
		panic(fmt.Sprintf("creating metadata column: %v", err))
	}

	b.metadatas = append(b.metadatas, col)

	if b.metadataLookup == nil {
		b.metadataLookup = make(map[metadataColumnKey]*dataset.ColumnBuilder)
	}
	b.metadataLookup[key] = col
	b.usedMetadatas[col] = key
	return col
}

// Message gets or creates a message column for the buffer.
func (b *tableBuffer) Message(pageSize, pageRowCount int, compressionOpts *dataset.CompressionOptions) *dataset.ColumnBuilder {
	if b.message != nil {
		return b.message
	}

	if b.messagePageSizeHint > 0 {
		pageSize = b.messagePageSizeHint
	}
	encoding, compression := b.messageEncoding.columnOptions()
	col, err := dataset.NewColumnBuilder("", dataset.BuilderOptions{
		PageSizeHint:    pageSize,
		PageMaxRowCount: pageRowCount,
		Type: dataset.ColumnType{
			Physical: datasetmd.PHYSICAL_TYPE_BINARY,
			Logical:  ColumnTypeMessage.String(),
		},
		Encoding:           encoding,
		Compression:        compression,
		CompressionOptions: compressionOpts,

		// We explicitly don't have range stats for the message column:
		//
		// A "min log line" and "max log line" isn't very valuable, and since log
		// lines can be quite long, it would consume a fair amount of metadata.
		Statistics: dataset.StatisticsOptions{
			StoreRangeStats: false,
		},
	})
	if err != nil {
		// We control the Value/Encoding tuple so this can't fail; if it does,
		// we're left in an unrecoverable state where nothing can be encoded
		// properly so we panic.
		panic(fmt.Sprintf("creating messages column: %v", err))
	}

	b.message = col
	return col
}

// Reset resets the buffer to its initial state.
func (b *tableBuffer) Reset() {
	if b.streamID != nil {
		b.streamID.Reset()
	}
	if b.timestamp != nil {
		b.timestamp.Reset()
	}
	if b.message != nil {
		b.message.Reset()
	}
	for _, md := range b.metadatas {
		md.Reset()
	}

	// We don't want to keep all metadata columns around forever, so we only
	// retain the columns that were used in the last Flush.
	var (
		newMetadatas      = make([]*dataset.ColumnBuilder, 0, len(b.metadatas))
		newMetadataLookup = make(map[metadataColumnKey]*dataset.ColumnBuilder, len(b.metadatas))
	)
	for _, md := range b.metadatas {
		if b.usedMetadatas == nil {
			break // Nothing was used.
		}

		key, used := b.usedMetadatas[md]
		if !used {
			continue
		}

		newMetadatas = append(newMetadatas, md)
		newMetadataLookup[key] = md
	}
	b.metadatas = newMetadatas
	b.metadataLookup = newMetadataLookup
	clear(b.usedMetadatas) // Reset the used cache for next time.
}

// Flush flushes the buffer into a table. Flush returns an error if the stream,
// timestamp, or messages column was never appended to.
//
// Only metadata columns that were appended to since the last flush are included in the table.
func (b *tableBuffer) Flush() (*table, error) {
	defer b.Reset()

	if b.streamID == nil {
		return nil, fmt.Errorf("no stream column")
	} else if b.timestamp == nil {
		return nil, fmt.Errorf("no timestamp column")
	} else if b.message == nil {
		return nil, fmt.Errorf("no message column")
	}

	var (
		// Flush never returns an error so we ignore it here to keep the code simple.
		//
		// TODO(rfratto): remove error return from Flush to clean up code.

		streamID, _  = b.streamID.Flush()
		timestamp, _ = b.timestamp.Flush()
		messages, _  = b.message.Flush()

		metadatas = make([]*tableColumn, 0, len(b.metadatas))
	)

	for _, metadataBuilder := range b.metadatas {
		if b.usedMetadatas == nil {
			continue
		} else if _, ok := b.usedMetadatas[metadataBuilder]; !ok {
			continue
		}

		// Each metadata column may have a different number of rows compared to
		// other columns. Backfill them with NULLs to match the max rows in the buffer.
		// It is safe to use streamID column row count since it is a required column in logs section.
		metadataBuilder.Backfill(streamID.Desc.RowsCount)

		metadata, _ := metadataBuilder.Flush()

		metadatas = append(metadatas, &tableColumn{metadata, ColumnTypeMetadata})
	}

	// Sort metadata columns by name for consistency.
	slices.SortFunc(metadatas, func(a, b *tableColumn) int {
		return cmp.Compare(a.ColumnDesc().Tag, b.ColumnDesc().Tag)
	})

	return &table{
		StreamID:  &tableColumn{streamID, ColumnTypeStreamID},
		Timestamp: &tableColumn{timestamp, ColumnTypeTimestamp},
		Metadatas: metadatas,
		Message:   &tableColumn{messages, ColumnTypeMessage},
	}, nil
}
