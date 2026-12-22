package postings

import (
	"errors"
	"fmt"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
)

// postingsEncoder encodes sorted posting entries into size-bounded sections,
// splitting at run boundaries. Stateless and reusable across flushes.
type postingsEncoder struct {
	pageSizeHint           int
	pageMaxRowCount        int
	targetSectionSizeBytes int
}

func newPostingsEncoder(pageSizeHint, pageMaxRowCount, targetSectionSizeBytes int) *postingsEncoder {
	return &postingsEncoder{
		pageSizeHint:           pageSizeHint,
		pageMaxRowCount:        pageMaxRowCount,
		targetSectionSizeBytes: targetSectionSizeBytes,
	}
}

// encodeBloomEntries splits sorted bloom entries into size-bounded sections,
// writing each to w, and returns the total bytes written.
func (p *postingsEncoder) encodeBloomEntries(w dataobj.SectionWriter, tenant string, entries []BloomEntry) (int64, error) {
	var total int64
	err := encodeInSections(entries, p.targetSectionSizeBytes, bloomEntryEstimatedUncompressedSize, func(section []BloomEntry) error {
		n, err := p.writeSection(w, tenant, section, nil)
		if err != nil {
			return err
		}
		total += n
		return nil
	})
	return total, err
}

// encodeLabelEntries splits sorted label entries into size-bounded sections,
// writing each to w, and returns the total bytes written.
func (p *postingsEncoder) encodeLabelEntries(w dataobj.SectionWriter, tenant string, entries []LabelEntry) (int64, error) {
	var total int64
	err := encodeInSections(entries, p.targetSectionSizeBytes, labelEntryEstimatedUncompressedSize, func(section []LabelEntry) error {
		n, err := p.writeSection(w, tenant, nil, section)
		if err != nil {
			return err
		}
		total += n
		return nil
	})
	return total, err
}

// encodeInSections splits sorted entries into size-bounded sections, cutting at
// any row boundary once accumulated estimated size reaches target. A single
// entry larger than target becomes its own section.
func encodeInSections[E any](entries []E, target int, sizeOf func(E) int, emit func([]E) error) error {
	if len(entries) == 0 {
		return nil
	}
	start := 0
	size := 0
	for i := range entries {
		if i > start && size >= target {
			if err := emit(entries[start:i]); err != nil {
				return err
			}
			start = i
			size = 0
		}
		size += sizeOf(entries[i])
	}
	return emit(entries[start:])
}

// bloomEntryEstimatedUncompressedSize estimates the uncompressed size of one
// bloom entry.
func bloomEntryEstimatedUncompressedSize(e BloomEntry) int {
	return 5*8 + len(e.ObjectPath) + len(e.ColumnName) + len(e.BloomFilter) + len(e.StreamIDBitmap)
}

// labelEntryEstimatedUncompressedSize estimates the uncompressed size of one
// label entry.
func labelEntryEstimatedUncompressedSize(e LabelEntry) int {
	return 7*8 + len(e.ObjectPath) + len(e.ColumnName) + len(e.LabelValue) + len(e.StreamIDBitmap)
}

// trimTrailingZeros returns b with trailing zero bytes removed. Stream-ID
// bitmaps are LSB-encoded, so trailing zero bytes contain no set bits and are
// semantically insignificant: a union zero-extends the shorter operand.
//
// The stored column is variable-length BINARY, so trimming is safe and keeps
// per-row bitmaps at their natural size. Previously every bitmap in a section
// was zero-padded to the section's longest bitmap, which — when a single hot
// label matched many streams — allocated and zeroed that maximum length for
// every row, dominating both compaction CPU and index object size.
func trimTrailingZeros(b []byte) []byte {
	n := len(b)
	for n > 0 && b[n-1] == 0 {
		n--
	}
	return b[:n]
}

// writeSection encodes a single-kind section (blooms or labels) into a columnar
// encoder, flushes to w, and returns bytes written. Encoder is reset on return.
func (p *postingsEncoder) writeSection(w dataobj.SectionWriter, tenant string, blooms []BloomEntry, labels []LabelEntry) (int64, error) {
	enc := columnar.NewEncoder()
	defer enc.Reset()
	if err := p.encodeColumns(blooms, labels, enc); err != nil {
		return 0, err
	}
	enc.SetTenant(tenant)
	return enc.Flush(w)
}

// encodeColumns encodes bloom and label entries into the provided columnar
// encoder. Bloom entries (Kind=0) first, label entries (Kind=1) second.
func (p *postingsEncoder) encodeColumns(bloomEntries []BloomEntry, labelEntries []LabelEntry, enc *columnar.Encoder) error {
	// Build column builders for all 13 columns.

	// kind is a 2-value flag (0=bloom, 1=label). With sorted rows (blooms first,
	// then labels), deltas are almost all zeros — ZSTD compresses these runs very
	// well, unlike delta encodings on our other int64 cols.
	kindBuilder, err := dataset.NewColumnBuilder("", dataset.BuilderOptions{
		PageSizeHint:    p.pageSizeHint,
		PageMaxRowCount: p.pageMaxRowCount,
		Type: dataset.ColumnType{
			Physical: datasetmd.PHYSICAL_TYPE_INT64,
			Logical:  ColumnTypeKind.String(),
		},
		Encoding:    datasetmd.ENCODING_TYPE_DELTA,
		Compression: datasetmd.COMPRESSION_TYPE_ZSTD,
		Statistics: dataset.StatisticsOptions{
			StoreRangeStats: true,
		},
	})
	if err != nil {
		return fmt.Errorf("creating kind column: %w", err)
	}

	objectPathBuilder, err := binaryColumnBuilder(ColumnTypeObjectPath, p.pageSizeHint, p.pageMaxRowCount, false)
	if err != nil {
		return fmt.Errorf("creating object_path column: %w", err)
	}

	shardBucketsBuilder, err := numberColumnBuilder(ColumnTypeShardBuckets, p.pageSizeHint, p.pageMaxRowCount)
	if err != nil {
		return fmt.Errorf("creating shard_buckets column: %w", err)
	}

	sectionIndexBuilder, err := numberColumnBuilder(ColumnTypeSectionIndex, p.pageSizeHint, p.pageMaxRowCount)
	if err != nil {
		return fmt.Errorf("creating section_index column: %w", err)
	}

	columnNameBuilder, err := binaryColumnBuilder(ColumnTypeColumnName, p.pageSizeHint, p.pageMaxRowCount, true)
	if err != nil {
		return fmt.Errorf("creating column_name column: %w", err)
	}

	labelValueBuilder, err := binaryColumnBuilder(ColumnTypeLabelValue, p.pageSizeHint, p.pageMaxRowCount, true)
	if err != nil {
		return fmt.Errorf("creating label_value column: %w", err)
	}

	bloomFilterBuilder, err := dataset.NewColumnBuilder("", dataset.BuilderOptions{
		PageSizeHint:    p.pageSizeHint,
		PageMaxRowCount: p.pageMaxRowCount,
		Type: dataset.ColumnType{
			Physical: datasetmd.PHYSICAL_TYPE_BINARY,
			Logical:  ColumnTypeBloomFilter.String(),
		},
		Encoding:    datasetmd.ENCODING_TYPE_PLAIN,
		Compression: datasetmd.COMPRESSION_TYPE_NONE, // bloom data is pre-compressed
	})
	if err != nil {
		return fmt.Errorf("creating bloom_filter column: %w", err)
	}

	streamIDBitmapBuilder, err := binaryColumnBuilder(ColumnTypeStreamIDBitmap, p.pageSizeHint, p.pageMaxRowCount, false)
	if err != nil {
		return fmt.Errorf("creating stream_id_bitmap column: %w", err)
	}

	uncompressedSizeBuilder, err := numberColumnBuilder(ColumnTypeUncompressedSize, p.pageSizeHint, p.pageMaxRowCount)
	if err != nil {
		return fmt.Errorf("creating uncompressed_size column: %w", err)
	}

	minTimestampBuilder, err := numberColumnBuilder(ColumnTypeMinTimestamp, p.pageSizeHint, p.pageMaxRowCount)
	if err != nil {
		return fmt.Errorf("creating min_timestamp column: %w", err)
	}

	maxTimestampBuilder, err := numberColumnBuilder(ColumnTypeMaxTimestamp, p.pageSizeHint, p.pageMaxRowCount)
	if err != nil {
		return fmt.Errorf("creating max_timestamp column: %w", err)
	}

	minShardBucketBuilder, err := numberColumnBuilder(ColumnTypeMinShardBucket, p.pageSizeHint, p.pageMaxRowCount)
	if err != nil {
		return fmt.Errorf("creating min_shard_bucket column: %w", err)
	}

	maxShardBucketBuilder, err := numberColumnBuilder(ColumnTypeMaxShardBucket, p.pageSizeHint, p.pageMaxRowCount)
	if err != nil {
		return fmt.Errorf("creating max_shard_bucket column: %w", err)
	}

	// Populate column builders: bloom entries first (Kind=0), then label entries (Kind=1).
	rowIdx := 0

	for _, e := range bloomEntries {
		_ = kindBuilder.Append(rowIdx, dataset.Int64Value(int64(KindBloom)))
		_ = objectPathBuilder.Append(rowIdx, dataset.BinaryValue([]byte(e.ObjectPath)))
		_ = shardBucketsBuilder.Append(rowIdx, dataset.Int64Value(e.ShardBuckets))
		_ = sectionIndexBuilder.Append(rowIdx, dataset.Int64Value(e.SectionIndex))
		_ = columnNameBuilder.Append(rowIdx, dataset.BinaryValue([]byte(e.ColumnName)))
		_ = labelValueBuilder.Append(rowIdx, dataset.Value{}) // null for bloom
		_ = bloomFilterBuilder.Append(rowIdx, dataset.BinaryValue(e.BloomFilter))
		_ = streamIDBitmapBuilder.Append(rowIdx, dataset.BinaryValue(trimTrailingZeros(e.StreamIDBitmap)))
		_ = uncompressedSizeBuilder.Append(rowIdx, dataset.Int64Value(e.UncompressedSize))
		_ = minTimestampBuilder.Append(rowIdx, dataset.Int64Value(e.MinTimestamp))
		_ = maxTimestampBuilder.Append(rowIdx, dataset.Int64Value(e.MaxTimestamp))
		_ = minShardBucketBuilder.Append(rowIdx, dataset.Value{}) // null for bloom
		_ = maxShardBucketBuilder.Append(rowIdx, dataset.Value{}) // null for bloom
		rowIdx++
	}

	for _, e := range labelEntries {
		_ = kindBuilder.Append(rowIdx, dataset.Int64Value(int64(KindLabel)))
		_ = objectPathBuilder.Append(rowIdx, dataset.BinaryValue([]byte(e.ObjectPath)))
		_ = shardBucketsBuilder.Append(rowIdx, dataset.Int64Value(e.ShardBuckets))
		_ = sectionIndexBuilder.Append(rowIdx, dataset.Int64Value(e.SectionIndex))
		_ = columnNameBuilder.Append(rowIdx, dataset.BinaryValue([]byte(e.ColumnName)))
		_ = labelValueBuilder.Append(rowIdx, dataset.BinaryValue([]byte(e.LabelValue)))
		_ = bloomFilterBuilder.Append(rowIdx, dataset.Value{}) // null for label
		_ = streamIDBitmapBuilder.Append(rowIdx, dataset.BinaryValue(trimTrailingZeros(e.StreamIDBitmap)))
		_ = uncompressedSizeBuilder.Append(rowIdx, dataset.Int64Value(e.UncompressedSize))
		_ = minTimestampBuilder.Append(rowIdx, dataset.Int64Value(e.MinTimestamp))
		_ = maxTimestampBuilder.Append(rowIdx, dataset.Int64Value(e.MaxTimestamp))
		_ = minShardBucketBuilder.Append(rowIdx, dataset.Int64Value(int64(e.MinShardBucket)))
		_ = maxShardBucketBuilder.Append(rowIdx, dataset.Int64Value(int64(e.MaxShardBucket)))
		rowIdx++
	}

	enc.SetSortInfo(&datasetmd.SortInfo{ColumnSorts: []*datasetmd.SortInfo_ColumnSort{
		{ColumnIndex: 0, Direction: datasetmd.SORT_DIRECTION_ASCENDING},  // kind
		{ColumnIndex: 4, Direction: datasetmd.SORT_DIRECTION_ASCENDING},  // column_name
		{ColumnIndex: 5, Direction: datasetmd.SORT_DIRECTION_ASCENDING},  // label_value
		{ColumnIndex: 9, Direction: datasetmd.SORT_DIRECTION_ASCENDING},  // min_timestamp
		{ColumnIndex: 10, Direction: datasetmd.SORT_DIRECTION_ASCENDING}, // max_timestamp
		{ColumnIndex: 1, Direction: datasetmd.SORT_DIRECTION_ASCENDING},  // object_path
		{ColumnIndex: 3, Direction: datasetmd.SORT_DIRECTION_ASCENDING},  // section_index
	}})

	// Encode all columns.
	errs := make([]error, 0, 13)
	errs = append(errs, encodeColumn(enc, ColumnTypeKind, kindBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeObjectPath, objectPathBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeShardBuckets, shardBucketsBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeSectionIndex, sectionIndexBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeColumnName, columnNameBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeLabelValue, labelValueBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeBloomFilter, bloomFilterBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeStreamIDBitmap, streamIDBitmapBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeUncompressedSize, uncompressedSizeBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeMinTimestamp, minTimestampBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeMaxTimestamp, maxTimestampBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeMinShardBucket, minShardBucketBuilder))
	errs = append(errs, encodeColumn(enc, ColumnTypeMaxShardBucket, maxShardBucketBuilder))

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("encoding columns: %w", err)
	}
	return nil
}

// binaryColumnBuilder creates a column builder for BINARY/PLAIN/ZSTD columns.
//
// Tag is empty: postings columns are all fixed (one column per Logical type),
// so Logical alone uniquely identifies the column. Setting Tag would duplicate
// the Logical type.
func binaryColumnBuilder(logicalType ColumnType, pageSize, pageRowCount int, storeRangeStats bool) (*dataset.ColumnBuilder, error) {
	return dataset.NewColumnBuilder("", dataset.BuilderOptions{
		PageSizeHint:    pageSize,
		PageMaxRowCount: pageRowCount,
		Type: dataset.ColumnType{
			Physical: datasetmd.PHYSICAL_TYPE_BINARY,
			Logical:  logicalType.String(),
		},
		Encoding:    datasetmd.ENCODING_TYPE_PLAIN,
		Compression: datasetmd.COMPRESSION_TYPE_ZSTD,
		Statistics: dataset.StatisticsOptions{
			StoreRangeStats: storeRangeStats,
		},
	})
}

// numberColumnBuilder creates a column builder for INT64/DELTA/NONE columns.
//
// Tag is empty: see [binaryColumnBuilder] rationale.
func numberColumnBuilder(logicalType ColumnType, pageSize, pageRowCount int) (*dataset.ColumnBuilder, error) {
	return dataset.NewColumnBuilder("", dataset.BuilderOptions{
		PageSizeHint:    pageSize,
		PageMaxRowCount: pageRowCount,
		Type: dataset.ColumnType{
			Physical: datasetmd.PHYSICAL_TYPE_INT64,
			Logical:  logicalType.String(),
		},
		Encoding:    datasetmd.ENCODING_TYPE_DELTA,
		Compression: datasetmd.COMPRESSION_TYPE_NONE,
	})
}

// encodeColumn flushes builder and writes all its pages to enc.
func encodeColumn(enc *columnar.Encoder, columnType ColumnType, builder *dataset.ColumnBuilder) error {
	column, err := builder.Flush()
	if err != nil {
		return fmt.Errorf("flushing %s column: %w", columnType, err)
	}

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

	for _, page := range column.Pages {
		err := columnEnc.AppendPage(page)
		if err != nil {
			return fmt.Errorf("appending %s page: %w", columnType, err)
		}
	}

	return columnEnc.Commit()
}
