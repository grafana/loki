package parquet

import (
	"fmt"
	"io"
	"slices"
	"sync/atomic"

	"github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
)

// copyPathCounter counts column chunks copied verbatim. It exists so tests can
// assert that the L0 fast path was taken; it is otherwise unused.
var copyPathCounter atomic.Int64

// disableWriteCopy forces WriteRowGroup onto the regular re-encode path. It
// exists only so benchmarks can measure the copy optimization against an
// otherwise identical baseline.
var disableWriteCopy bool

// This file implements the "L0" copy optimization for Writer.WriteRowGroup:
// when a source row group's column chunks can be copied verbatim (compressed
// bytes moved through without decompression, decoding, re-encoding, or
// re-compression), the writer splices the source bytes directly into the output
// and copies the associated statistics and page index.
//
// The optimization is transparent: WriteRowGroup detects copyable sources and
// falls back to the regular re-encode path otherwise. It is conservative — it
// only fires when a verbatim copy is provably indistinguishable from the
// configured re-encode behavior (matching type, encoding, codec, data page
// version; no encryption; no writer-requested bloom filter unless the source
// carries an equivalent one; source statistics, bounds, and page index laid out
// as the writer's statistics configuration would produce them). See
// docs/merge-copy-optimization.md.
//
// Increment 1 is all-or-nothing per row group: every column chunk must be
// copyable, otherwise the whole row group falls back to the regular path.

// copiedChunk holds the prebuilt metadata for a column chunk copied verbatim
// from a source file, plus the source byte ranges of its dictionary and data
// pages. The bytes are streamed directly from the source into the output during
// row group assembly (no intermediate buffer or per-chunk allocation).
type copiedChunk struct {
	reader        io.ReaderAt // source file reader
	dictOffset    int64       // byte offset of the dictionary page in the source
	dictLength    int64       // length of the dictionary page, 0 if none
	dataOffset    int64       // byte offset of the first data page in the source
	dataLength    int64       // length of all data pages
	bloomOffset   int64       // byte offset of the bloom filter in the source
	bloomLength   int64       // length of the bloom filter (header + bitset), 0 if not copied
	columnIndex   format.ColumnIndex
	sizeStats     format.SizeStatistics
	statistics    format.Statistics
	geospatial    format.GeospatialStatistics
	encodingStats []format.PageEncodingStats
	numValues     int64
	numRows       int64

	totalUncompressedSize int64
	totalCompressedSize   int64
}

// orderedRowGroupSegments is implemented by row groups that are the in-order
// concatenation of independently writable sub-row-groups: writing the segments
// in sequence yields the same rows, in the same order, as reading Rows(). It is
// used so the writer can route copyable segments of a merge through the verbatim
// copy fast path. A row group whose order depends on interleaving across its
// children (e.g. an overlapping heap merge) or that applies cross-segment
// deduplication must return nil to opt out.
type orderedRowGroupSegments interface {
	rowGroupSegments() []RowGroup
}

// splittableCopyableSegments returns the writable segments of rowGroup when it
// is a segmented row group and at least one segment can be written through an
// optimized segment path. The writer then emits packed output row groups so
// copyable single segments can take the L0 fast path and multi-segment batches
// can take the L3 column-oriented packing path. Splitting is gated on
// optimization eligibility so that pure re-encode merges keep their existing
// output structure.
func (w *Writer) splittableCopyableSegments(rowGroup RowGroup) ([]RowGroup, bool) {
	if disableWriteCopy && disableWriteReencode {
		return nil, false
	}
	v, ok := rowGroup.(orderedRowGroupSegments)
	if !ok {
		return nil, false
	}
	segments := v.rowGroupSegments()
	if len(segments) <= 1 {
		return nil, false
	}
	for _, seg := range segments {
		if _, ok := w.copyableColumnChunks(seg); ok {
			return segments, true
		}
		if _, ok := w.reencodableRowGroup(seg); ok {
			return segments, true
		}
	}
	return nil, false
}

// copyableColumnChunks returns the source column chunks of rowGroup if the whole
// row group can be copied verbatim into the writer's output, along with true.
// Otherwise it returns nil and false, indicating the caller must fall back to
// the regular re-encode path.
func (w *Writer) copyableColumnChunks(rowGroup RowGroup) ([]*FileColumnChunk, bool) {
	if disableWriteCopy {
		return nil, false
	}
	// A verbatim byte copy cannot honor encryption: per-page AAD keys depend on
	// the output row-group/column/page ordinals, so an encrypted output requires
	// re-encoding from plaintext.
	if w.writer.encryption != nil {
		return nil, false
	}
	// A verbatim copy reproduces the source row group as a single output row
	// group, so it cannot honor a smaller configured MaxRowsPerRowGroup. When the
	// source exceeds the limit, demote so the row path splits it correctly.
	if rowGroup.NumRows() > w.writer.currentRowGroup.maxRows {
		return nil, false
	}
	// Row groups whose Rows() implements semantics beyond reading the column
	// chunks in order cannot be handled at the chunk level.
	if !chunkTransparentRowGroup(rowGroup) {
		return nil, false
	}

	dst := w.writer.currentRowGroup.columns
	columns := rowGroup.ColumnChunks()
	if len(columns) != len(dst) {
		return nil, false
	}

	srcs := make([]*FileColumnChunk, len(columns))
	for i, col := range columns {
		fc, ok := col.(*FileColumnChunk)
		if !ok {
			return nil, false
		}
		if !columnChunkIsCopyable(dst[i], fc) {
			return nil, false
		}
		srcs[i] = fc
	}
	return srcs, true
}

// chunkTransparentMarker is implemented by row group types for which reading
// the column chunks in order is equivalent to reading Rows(). The method is
// unexported on purpose: row group implementations outside this package cannot
// opt in, so they always take the row-oriented path, which honors whatever
// semantics their Rows() implements.
type chunkTransparentMarker interface {
	chunkTransparentRowGroup()
}

// chunkTransparentRowGroup reports whether reading rowGroup's column chunks in
// order is equivalent to reading its Rows(). The fast paths in this file and in
// writer_reencode.go operate on the column chunks directly, so they must only
// be applied to row group types that explicitly opt in via
// chunkTransparentMarker. Everything else — including application-defined
// RowGroup implementations — is conservatively assumed to implement semantics
// in Rows() and handled through the row-oriented path.
//
// Known examples of wrappers whose Rows() adds semantics on top of the chunks:
//
//   - dedupRowGroup drops duplicated rows in Rows(); its ColumnChunks() are
//     promoted unchanged from the wrapped row group, so a chunk-level copy
//     would silently retain the duplicates.
//   - convertedRowGroup applies value conversion in Rows() (e.g. numeric or
//     time unit conversions); its ColumnChunks() expose the unconverted source
//     chunks, so a chunk-level copy would emit pre-conversion values under the
//     post-conversion schema. Note that a physical type check is not sufficient
//     to detect this: conversions such as timestamp millis→micros change values
//     while preserving the INT64 physical type.
//
// Identity conversions never produce wrappers (ConvertRowGroup returns the row
// group unwrapped when schemas are equal), so requiring the marker does not
// cost the fast paths anything in the matched-schema case.
func chunkTransparentRowGroup(rowGroup RowGroup) bool {
	_, ok := rowGroup.(chunkTransparentMarker)
	return ok
}

// loadCopiedChunks stages every source column chunk into its destination
// ColumnWriter. The per-column work here is cheap (it reads only the page index
// and records byte ranges); the data bytes are streamed straight to the output
// during row group assembly, so this is done sequentially.
func (w *Writer) loadCopiedChunks(srcs []*FileColumnChunk) error {
	cols := w.writer.currentRowGroup.columns
	for i, src := range srcs {
		if err := cols[i].loadCopiedChunk(src); err != nil {
			return err
		}
	}
	return nil
}

// columnChunkIsCopyable reports whether the source chunk can be copied verbatim
// into the column managed by dst, producing output indistinguishable from the
// configured re-encode behavior.
func columnChunkIsCopyable(dst *ColumnWriter, src *FileColumnChunk) bool {
	// Source must be plaintext; we cannot copy ciphertext into a plaintext file.
	if src.decryptionKey != nil {
		return false
	}
	// Destination must not be encrypting (also covered by the writer-level check,
	// kept here for defensiveness).
	if dst.encKey != nil {
		return false
	}

	meta := &src.chunk.MetaData

	// Physical type must match.
	if meta.Type != dst.columnChunk.MetaData.Type {
		return false
	}
	// Compression codec must match the configured codec.
	if meta.Codec != dst.compression.CompressionCodec() {
		return false
	}
	// A writer-requested bloom filter can only be satisfied by a verbatim copy
	// when the source chunk carries a filter equivalent to the one the writer
	// would build; otherwise the filter must be recomputed from decoded values.
	if dst.columnFilter != nil && !bloomFilterIsCopyable(dst, src) {
		return false
	}
	// Statistics are copied from the source, so they must be trustworthy under
	// the column's order. The offset index is required to rebuild page locations.
	if src.column.ignoreOrder || src.chunk.OffsetIndexOffset == 0 {
		return false
	}
	// All data pages must use the configured encoding and data page version, and
	// dictionary presence must match the configured encoding.
	if !encodingStatsMatch(meta.EncodingStats, dst) {
		return false
	}
	// The source's bounds (column index and chunk min/max) and page header
	// statistics are copied as-is, so they must match what the writer's
	// SkipPageBounds / SkipPageStatistics / DataPageStatistics configuration
	// would produce. The page header check reads from the source, so it runs
	// last.
	if !boundsLayoutMatches(dst, src) {
		return false
	}
	if !pageStatisticsLayoutMatches(dst, src) {
		return false
	}
	return true
}

// boundsLayoutMatches reports whether the source chunk's min/max bounds (the
// column index and the chunk statistics) have the layout the destination column
// would write, so they can be copied verbatim.
//
// A writer that records bounds writes a column index, and chunk min/max unless
// every value is null. A writer configured with SkipPageBounds writes no chunk
// min/max, and writes a column index only when every value is null (in which
// case the index carries no bounds). The deprecated chunk Min/Max fields are
// normalized by loadCopiedChunk, so they are not checked here.
func boundsLayoutMatches(dst *ColumnWriter, src *FileColumnChunk) bool {
	meta := &src.chunk.MetaData
	hasColumnIndex := src.chunk.ColumnIndexOffset != 0
	hasChunkBounds := meta.Statistics.MinValue != nil && meta.Statistics.MaxValue != nil
	allNull := meta.Statistics.NullCount >= meta.NumValues

	if dst.writePageBounds {
		return hasColumnIndex && (hasChunkBounds || allNull)
	}
	return meta.Statistics.MinValue == nil && meta.Statistics.MaxValue == nil && (!hasColumnIndex || allNull)
}

// pageStatisticsLayoutMatches reports whether the source chunk's data page
// headers carry statistics exactly when the destination column writes them
// (DataPageStatistics enabled and the column not listed in
// SkipPageStatistics). The page headers are copied verbatim, so a mismatch
// would either drop statistics the writer was configured to write or retain
// statistics it was configured to skip.
//
// Only the first data page header is inspected: writers apply the page
// statistics setting per column, so it is uniform across a chunk's pages, and
// reading every header would cost one read per page on remote storage.
//
// A header whose statistics are all zero is what a writer skipping page
// statistics produces, but a writer recording them produces the same header
// for a page of empty byte arrays with no nulls, whose later pages may still
// carry min/max values. See pageStatisticsSkipped for how the two are told
// apart; chunks where they cannot be are demoted.
func pageStatisticsLayoutMatches(dst *ColumnWriter, src *FileColumnChunk) bool {
	oi, err := src.OffsetIndex()
	if err != nil {
		return false
	}
	index := oi.(*FileOffsetIndex).index
	if len(index.PageLocations) == 0 {
		return false
	}
	first := index.PageLocations[0]

	section := io.NewSectionReader(src.file.reader, first.Offset, int64(first.CompressedPageSize))
	rbuf, rbufpool := getBufioReader(section, 1024)
	defer putBufioReader(rbuf, rbufpool)

	var header format.PageHeader
	compact := thrift.CompactProtocol{}
	if err := thrift.NewDecoder(compact.NewReader(rbuf)).Decode(&header); err != nil {
		return false
	}

	var stats *format.Statistics
	var numValues, numNulls int32 // only data page v2 headers record numNulls
	switch {
	case header.Type == format.DataPage && header.DataPageHeader.Valid:
		h := &header.DataPageHeader.V
		stats, numValues = &h.Statistics, h.NumValues
	case header.Type == format.DataPageV2 && header.DataPageHeaderV2.Valid:
		h := &header.DataPageHeaderV2.V
		stats, numValues, numNulls = &h.Statistics, h.NumValues, h.NumNulls
	default:
		return false
	}

	hasStats := stats.NullCount != 0 || stats.DistinctCount != 0 ||
		stats.MinValue != nil || stats.MaxValue != nil ||
		stats.Min != nil || stats.Max != nil
	if hasStats {
		return dst.writePageStats
	}
	// The header has no statistics. If the writer writes them, the chunk is
	// either missing statistics or ambiguous; demote in both cases.
	return !dst.writePageStats && pageStatisticsSkipped(src, index, numValues, numNulls)
}

// pageStatisticsSkipped reports whether the source chunk's first data page,
// whose header has all-zero statistics, was written with page statistics
// skipped rather than recorded for a page whose min and max are empty.
//
// Recorded statistics are all zero only when the page has values, no nulls,
// and an empty min and max, which only BYTE_ARRAY values can have (all other
// physical types encode to at least one byte). So the statistics were skipped
// when the page has nulls, when the column is not BYTE_ARRAY, or when the
// offset index records a non-zero unencoded size for the page, meaning at
// least one value is non-empty. When none of these hold the header is
// ambiguous and the chunk is demoted.
func pageStatisticsSkipped(src *FileColumnChunk, index *format.OffsetIndex, numValues, numNulls int32) bool {
	switch {
	case numValues == 0:
		return false // an empty page has no statistics to record either way
	case numNulls > 0, src.chunk.MetaData.Type != format.ByteArray:
		return true
	}
	sizes := index.UnencodedByteArrayDataBytes
	return len(sizes) == len(index.PageLocations) && sizes[0] > 0
}

// encodingStatsMatch reports whether every page recorded in the source encoding
// stats is compatible with the destination column's configured encoding and
// data page version.
func encodingStatsMatch(stats []format.PageEncodingStats, dst *ColumnWriter) bool {
	if len(stats) == 0 {
		return false // cannot verify the source encodings; demote
	}

	wantPageType := dst.header.page.Type // DataPage (v1) or DataPageV2
	wantEncoding := dst.encoding.Encoding()
	wantDict := dst.dictionary != nil
	sawDict := false

	for _, s := range stats {
		switch s.PageType {
		case format.DictionaryPage:
			sawDict = true
			if !wantDict {
				return false
			}
		case format.DataPage, format.DataPageV2:
			if s.PageType != wantPageType {
				return false // data page version mismatch
			}
			if s.Encoding != wantEncoding {
				return false // encoding mismatch
			}
		default:
			return false
		}
	}

	if wantDict != sawDict {
		return false
	}
	return true
}

// bloomFilterIsCopyable reports whether the source chunk carries a bloom filter
// equivalent to the one the destination column writer is configured to build,
// so that copying its bytes verbatim is indistinguishable from recomputing it:
//
//   - the source records the filter location and length (older files omit the
//     length, in which case the byte range is unknown);
//   - both source and destination use the uncompressed filter representation
//     (this library's default; compressed filters would require comparing
//     post-compression content);
//   - the source header describes the same algorithm and hash the writer would
//     use (split-block, xxhash — the only ones supported); and
//   - the source bitset has exactly the size the destination filter would
//     allocate for this chunk's value count, i.e. the same bits-per-value.
func bloomFilterIsCopyable(dst *ColumnWriter, src *FileColumnChunk) bool {
	meta := &src.chunk.MetaData
	if meta.BloomFilterOffset == 0 || meta.BloomFilterLength <= 0 {
		return false
	}
	if dst.bloomFilterCompression != nil && dst.bloomFilterCompression.CompressionCodec() != format.Uncompressed {
		return false
	}

	section := io.NewSectionReader(src.file.reader, meta.BloomFilterOffset, int64(meta.BloomFilterLength))
	rbuf, rbufpool := getBufioReader(section, 1024)
	defer putBufioReader(rbuf, rbufpool)

	var header format.BloomFilterHeader
	compact := thrift.CompactProtocol{}
	if err := thrift.NewDecoder(compact.NewReader(rbuf)).Decode(&header); err != nil {
		return false
	}
	if !isSplitBlockAlgorithm(&header) || !isXxHash(&header) {
		return false
	}
	if _, ok := header.Compression.Value.(*format.BloomFilterUncompressed); !ok {
		return false
	}
	return int(header.NumBytes) == dst.columnFilter.Size(meta.NumValues)
}

// loadCopiedChunk prepares the destination ColumnWriter to emit a source column
// chunk verbatim during row group assembly. It does not read the page bytes —
// only the (much smaller) page index and statistics — and records the source
// byte ranges so the data can be streamed straight to the output later, avoiding
// a per-chunk allocation and an extra copy.
func (c *ColumnWriter) loadCopiedChunk(src *FileColumnChunk) error {
	meta := &src.chunk.MetaData

	// The dictionary page (if any) and the data pages are contiguous byte ranges
	// in the source file.
	dataOffset := meta.DataPageOffset
	dataLength := meta.TotalCompressedSize
	var dictOffset, dictLength int64
	if meta.DictionaryPageOffset != 0 {
		dictOffset = meta.DictionaryPageOffset
		dictLength = meta.DataPageOffset - meta.DictionaryPageOffset
		if dictLength < 0 || dictLength > meta.TotalCompressedSize {
			return fmt.Errorf("invalid source column chunk layout: dictionary offset %d, data offset %d, total %d",
				meta.DictionaryPageOffset, meta.DataPageOffset, meta.TotalCompressedSize)
		}
		dataLength = meta.TotalCompressedSize - dictLength
	}

	// Copy the column index verbatim (type matches, so the raw min/max bytes are
	// directly reusable). A source written with SkipPageBounds may have no
	// column index; the copy predicate has verified that the writer would not
	// write one either, and an empty index is omitted from the output.
	var columnIndex format.ColumnIndex
	if src.chunk.ColumnIndexOffset != 0 {
		ci, err := src.ColumnIndex()
		if err != nil {
			return fmt.Errorf("reading source column index: %w", err)
		}
		columnIndex = cloneColumnIndex(ci.(*FileColumnIndex).index)
	}

	// The deprecated chunk Min/Max fields mirror MinValue/MaxValue exactly when
	// the writer is configured with DeprecatedDataPageStatistics.
	statistics := cloneStatistics(meta.Statistics)
	if c.writeDeprecatedStatistics {
		statistics.Min, statistics.Max = statistics.MinValue, statistics.MaxValue
	} else {
		statistics.Min, statistics.Max = nil, nil
	}

	// Rebuild page locations relative to the start of the data region; the writer
	// re-absolutizes them once the output data page offset is known.
	oi, err := src.OffsetIndex()
	if err != nil {
		return fmt.Errorf("reading source offset index: %w", err)
	}
	srcIndex := oi.(*FileOffsetIndex).index
	locations := make([]format.PageLocation, len(srcIndex.PageLocations))
	for i, loc := range srcIndex.PageLocations {
		loc.Offset -= meta.DataPageOffset
		locations[i] = loc
	}

	cc := &copiedChunk{
		reader:                src.file.reader,
		dictOffset:            dictOffset,
		dictLength:            dictLength,
		dataOffset:            dataOffset,
		dataLength:            dataLength,
		columnIndex:           columnIndex,
		sizeStats:             cloneSizeStatistics(meta.SizeStatistics),
		statistics:            statistics,
		geospatial:            cloneGeospatialStatistics(meta.GeospatialStatistics),
		encodingStats:         slices.Clone(meta.EncodingStats),
		numValues:             meta.NumValues,
		numRows:               src.rowGroup.NumRows,
		totalUncompressedSize: meta.TotalUncompressedSize,
		totalCompressedSize:   meta.TotalCompressedSize,
	}

	// When the destination column is configured with a bloom filter, the copy
	// predicate has already verified that the source carries an equivalent one;
	// record its byte range so it is copied verbatim during assembly.
	if c.columnFilter != nil {
		cc.bloomOffset = meta.BloomFilterOffset
		cc.bloomLength = int64(meta.BloomFilterLength)
	}

	c.copied = cc
	c.numRows = cc.numRows
	c.numPages = len(locations)
	c.offsetIndex.PageLocations = locations
	sizes := srcIndex.UnencodedByteArrayDataBytes
	if meta.Type == format.ByteArray && len(sizes) > 0 && len(sizes) == len(locations) {
		c.offsetIndex.UnencodedByteArrayDataBytes = append(c.offsetIndex.UnencodedByteArrayDataBytes[:0], sizes...)
	} else {
		c.offsetIndex.UnencodedByteArrayDataBytes = nil
	}
	copyPathCounter.Add(1)

	// Populate the column chunk metadata that the regular path would accumulate
	// via recordPageStats.
	c.columnChunk.MetaData.NumValues = cc.numValues
	c.columnChunk.MetaData.TotalUncompressedSize = cc.totalUncompressedSize
	c.columnChunk.MetaData.TotalCompressedSize = cc.totalCompressedSize
	c.columnChunk.MetaData.Statistics = cc.statistics
	c.columnChunk.MetaData.GeospatialStatistics = cc.geospatial
	c.columnChunk.MetaData.EncodingStats = append(c.columnChunk.MetaData.EncodingStats[:0], cc.encodingStats...)
	return nil
}

func cloneStatistics(s format.Statistics) format.Statistics {
	s.Min = slices.Clone(s.Min)
	s.Max = slices.Clone(s.Max)
	s.MinValue = slices.Clone(s.MinValue)
	s.MaxValue = slices.Clone(s.MaxValue)
	return s
}

func cloneSizeStatistics(s format.SizeStatistics) format.SizeStatistics {
	s.RepetitionLevelHistogram = slices.Clone(s.RepetitionLevelHistogram)
	s.DefinitionLevelHistogram = slices.Clone(s.DefinitionLevelHistogram)
	return s
}

func cloneGeospatialStatistics(s format.GeospatialStatistics) format.GeospatialStatistics {
	s.GeoSpatialTypes = slices.Clone(s.GeoSpatialTypes)
	return s
}

func cloneColumnIndex(index *format.ColumnIndex) format.ColumnIndex {
	out := *index
	out.NullPages = slices.Clone(index.NullPages)
	out.MinValues = slices.Clone(index.MinValues)
	out.MaxValues = slices.Clone(index.MaxValues)
	out.NullCounts = slices.Clone(index.NullCounts)
	out.RepetitionLevelHistogram = slices.Clone(index.RepetitionLevelHistogram)
	out.DefinitionLevelHistogram = slices.Clone(index.DefinitionLevelHistogram)
	return out
}
