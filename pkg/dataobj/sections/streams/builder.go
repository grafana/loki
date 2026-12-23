package streams

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/streamio"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/util/sliceclear"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/labelencoding"
)

// A Stream is an individual stream within a data object.
type Stream struct {
	// ID to uniquely represent a stream in a data object. Valid IDs start at 1.
	// IDs are used to track streams across multiple sections in the same data
	// object.
	ID int64

	// MinTime and MaxTime denote the range of timestamps across all entries in
	// the stream.
	MinTimestamp, MaxTimestamp time.Time // Minimum timestamp in the stream.

	// Uncompressed size of the log lines and structured metadata values in the stream.
	UncompressedSize int64

	// Labels of the stream.
	Labels labels.Labels

	// Total number of log records in the stream.
	Rows int

	// StartRow is the first row of the stream in the row sequence of the
	// object. It is valid only when the section has the [ColumnTypeStartRow]
	// column. Otherwise it is 0, which is also a valid start row.
	StartRow int64

	// ShardBucket is the bucket that the builder's [ShardLayout] assigned
	// to Labels, in [0, Buckets()).
	ShardBucket int64
}

// Reset zeroes all values in the stream struct so it can be reused.
func (s *Stream) Reset() {
	s.ID = 0
	s.ShardBucket = 0
	s.Labels = labels.EmptyLabels()
	s.MinTimestamp = time.Time{}
	s.MaxTimestamp = time.Time{}
	s.UncompressedSize = 0
	s.Rows = 0
	s.StartRow = 0
}

var streamPool = sync.Pool{
	New: func() any {
		return &Stream{}
	},
}

// Builder builds a streams section.
type Builder struct {
	metrics      *Metrics
	pageSize     int
	pageRowCount int
	lastID       atomic.Int64
	lookup       map[uint64][]*Stream

	// shardLayout selects the shard bucket of each stream.
	shardLayout ShardLayout

	labelEncoding labelencoding.Encoding

	// layout is the layout that Flush records in the section metadata, or nil
	// to record none. A layout also makes Flush write the start row column.
	// Reset clears it.
	layout *Layout

	// The optional tenant that owns the builder. If specified, the section
	// must only contain streams owned by the tenant, and no other tenants.
	tenant string

	// Uncompressed size of all label values across all streams. It feeds
	// [Builder.EstimatedCompressedSize]. Resets on [Builder.Reset].
	currentLabelValuesUncompressedSize int

	globalMinTimestamp time.Time // Minimum timestamp across all streams, used for metrics.
	globalMaxTimestamp time.Time // Maximum timestamp across all streams, used for metrics.

	// ordered holds the streams in append order, so iteration over them is
	// deterministic.
	ordered []*Stream
}

// NewBuilder creates a new streams section builder. pageSize is the target
// page size in bytes. shardLayout selects the shard bucket of each stream
// that the builder adds.
//
// The builder records no layout and writes no start row column until SetLayout
// is called, and again after [Builder.Reset].
func NewBuilder(metrics *Metrics, pageSize, pageRowCount int, shardLayout ShardLayout) *Builder {
	if metrics == nil {
		metrics = NewMetrics()
	}
	return &Builder{
		metrics:      metrics,
		pageSize:     pageSize,
		pageRowCount: pageRowCount,
		shardLayout:  shardLayout,
		lookup:       make(map[uint64][]*Stream, 1024),
		ordered:      make([]*Stream, 0, 1024),
	}
}

// SetLayout makes b record layout in the section metadata on Flush. Flush then
// also writes the start row column.
//
// A layout states that the rows of the logs sections are sorted by stream ID
// first. The caller of SetLayout guarantees this order. The builder never sees
// the logs sections, so Flush trusts the caller and does not check their rows.
//
// The layout applies until the next [Builder.Reset].
//
// SetLayout panics if layout has another shard layout than b, because the
// shard buckets of the streams would not match the recorded layout. It also
// panics if layout is the zero value.
func (b *Builder) SetLayout(layout Layout) {
	if layout.shardLayout != b.shardLayout {
		panic("streams: SetLayout called with another shard layout than the builder")
	}
	if layout.streamOrder == StreamOrderUnspecified {
		panic("streams: SetLayout called with a layout that has no stream order")
	}
	b.layout = &layout
}

// Tenant returns the optional tenant that owns the builder.
func (b *Builder) Tenant() string { return b.tenant }

// SetTenant sets the tenant that owns the builder. A builder can be made
// multi-tenant by passing an empty string.
func (b *Builder) SetTenant(tenant string) { b.tenant = tenant }

// SetLabelEncoding selects the encoding for label columns until the next Reset.
func (b *Builder) SetLabelEncoding(encoding labelencoding.Encoding) { b.labelEncoding = encoding }

// Type returns the [dataobj.SectionType] of the streams builder.
func (b *Builder) Type() dataobj.SectionType { return sectionType }

// TimeRange returns the minimum and maximum timestamp across all streams.
func (b *Builder) TimeRange() (time.Time, time.Time) {
	return b.globalMinTimestamp, b.globalMaxTimestamp
}

// Record a stream record within the section. The provided timestamp is used to
// track the minimum and maximum timestamp of a stream. The number of calls to
// Record is used to track the number of rows for a stream. The recordSize is
// used to track the uncompressed size of the stream.
//
// The stream ID of the recorded stream is returned.
func (b *Builder) Record(streamLabels labels.Labels, ts time.Time, recordUncompressedSize int64) int64 {
	ts = ts.UTC()
	b.observeRecord(ts)

	stream := b.getOrAddStream(streamLabels)
	if stream.MinTimestamp.IsZero() || ts.Before(stream.MinTimestamp) {
		stream.MinTimestamp = ts
	}
	if stream.MaxTimestamp.IsZero() || ts.After(stream.MaxTimestamp) {
		stream.MaxTimestamp = ts
	}
	stream.Rows++
	stream.UncompressedSize += recordUncompressedSize

	return stream.ID
}

func (b *Builder) observeRecord(ts time.Time) {
	b.metrics.recordsTotal.Inc()

	if ts.Before(b.globalMinTimestamp) || b.globalMinTimestamp.IsZero() {
		b.globalMinTimestamp = ts
		b.metrics.minTimestamp.Set(float64(ts.Unix()))
	}
	if ts.After(b.globalMaxTimestamp) || b.globalMaxTimestamp.IsZero() {
		b.globalMaxTimestamp = ts
		b.metrics.maxTimestamp.Set(float64(ts.Unix()))
	}
}

// AppendValue may only be used for copying streams from an existing section.
//
// AppendValue returns an error, and does not add the stream, if val.ID is not
// greater than the ID of the stream added before it. The IDs of a section
// ascend, and the start row column relies on that order.
//
// AppendValue ignores val.StartRow. Flush derives the start row column from
// Rows.
func (b *Builder) AppendValue(val Stream) error {
	if n := len(b.ordered); n > 0 && val.ID <= b.ordered[n-1].ID {
		return fmt.Errorf("stream ID %d is not greater than the ID %d of the previous stream", val.ID, b.ordered[n-1].ID)
	}

	newStream := streamPool.Get().(*Stream)
	newStream.Reset()

	newStream.ID = val.ID
	newStream.ShardBucket = val.ShardBucket
	newStream.MinTimestamp, newStream.MaxTimestamp = val.MinTimestamp, val.MaxTimestamp
	newStream.UncompressedSize = val.UncompressedSize
	newStream.Labels = val.Labels
	newStream.Rows = val.Rows

	newStream.Labels.Range(func(l labels.Label) {
		b.currentLabelValuesUncompressedSize += len(l.Value)
	})

	hash := labels.StableHash(newStream.Labels)
	b.lookup[hash] = append(b.lookup[hash], newStream)
	b.ordered = append(b.ordered, newStream)
	return nil
}

// EstimatedCompressedSize returns the estimated compressed size of the Streams
// section in bytes.
func (b *Builder) EstimatedCompressedSize() int {
	// Since columns are only built when encoding, we can't use
	// [dataset.ColumnBuilder.EstimatedSize] here.
	//
	// Instead, we use a basic heuristic, estimating delta encoding and
	// compression:
	//
	// 1. Assume an ID delta of 1.
	// 2. Assume a timestamp delta of 1s.
	// 3. Assume a row count delta of 500.
	// 4. Assume a delta of 500 for the start row column, like the row count.
	//    Count it with or without a layout, because [Builder.SetLayout] can run
	//    after the estimate.
	// 5. Assume (conservative) 2x compression ratio of all label values.

	var (
		idDeltaSize          = streamio.VarintSize(1)
		shardBucketDeltaSize = streamio.VarintSize(1)
		timestampDeltaSize   = streamio.VarintSize(int64(time.Second))
		rowDeltaSize         = streamio.VarintSize(500)
	)

	var estimate int

	estimate += len(b.ordered) * idDeltaSize             // ID
	estimate += len(b.ordered) * shardBucketDeltaSize    // Shard bucket
	estimate += len(b.ordered) * timestampDeltaSize      // Min timestamp
	estimate += len(b.ordered) * timestampDeltaSize      // Max timestamp
	estimate += len(b.ordered) * rowDeltaSize            // Rows (row count)
	estimate += len(b.ordered) * rowDeltaSize            // Start row column
	estimate += b.currentLabelValuesUncompressedSize / 2 // All label values (2x compression ratio)

	return estimate
}

func (b *Builder) getOrAddStream(streamLabels labels.Labels) *Stream {
	hash := labels.StableHash(streamLabels)
	matches, ok := b.lookup[hash]
	if !ok {
		return b.addStream(hash, streamLabels)
	}

	for _, stream := range matches {
		if labels.Equal(stream.Labels, streamLabels) {
			return stream
		}
	}

	return b.addStream(hash, streamLabels)
}

func (b *Builder) addStream(hash uint64, streamLabels labels.Labels) *Stream {
	streamLabels.Range(func(l labels.Label) {
		b.currentLabelValuesUncompressedSize += len(l.Value)
	})

	newStream := streamPool.Get().(*Stream)
	newStream.Reset()
	newStream.ID = b.lastID.Add(1)
	newStream.Labels = streamLabels
	newStream.ShardBucket = int64(b.shardLayout.BucketFromHash(hash))

	b.lookup[hash] = append(b.lookup[hash], newStream)
	b.ordered = append(b.ordered, newStream)
	b.metrics.streamCount.Inc()
	return newStream
}

// StreamID returns the stream ID for the provided streamLabels. If the stream
// has not been recorded, StreamID returns 0.
func (b *Builder) StreamID(streamLabels labels.Labels) int64 {
	hash := labels.StableHash(streamLabels)
	matches, ok := b.lookup[hash]
	if !ok {
		return 0
	}

	for _, stream := range matches {
		if labels.Equal(stream.Labels, streamLabels) {
			return stream.ID
		}
	}

	return 0
}

// Flush flushes the streams section to the provided writer.
//
// After successful encoding, b is reset to a fresh state and can be reused.
func (b *Builder) Flush(w dataobj.SectionWriter) (n int64, err error) {
	timer := prometheus.NewTimer(b.metrics.encodeSeconds)
	defer timer.ObserveDuration()

	columnarEnc := columnar.NewEncoder()
	defer columnarEnc.Reset()

	if err := b.encodeTo(columnarEnc); err != nil {
		return 0, fmt.Errorf("building encoder: %w", err)
	}

	columnarEnc.SetTenant(b.tenant)
	if b.layout != nil {
		columnarEnc.SetSortInfo(NewSortInfo(*b.layout, nil))
	}

	n, err = columnarEnc.Flush(w)
	if err == nil {
		b.Reset()
	}
	return n, err
}

func (b *Builder) labelCardinalities() map[string]*labelencoding.Cardinality {
	if b.labelEncoding == labelencoding.Plain {
		return nil
	}
	counts := make(map[string]*labelencoding.Cardinality)
	for _, stream := range b.ordered {
		stream.Labels.Range(func(label labels.Label) {
			count, ok := counts[label.Name]
			if !ok {
				count = labelencoding.NewCardinality(len(b.ordered))
				counts[label.Name] = count
			}
			count.Add(label.Value)
		})
	}
	return counts
}

func (b *Builder) encodeTo(enc *columnar.Encoder) error {
	// TODO(rfratto): handle one section becoming too large. This can happen when
	// the number of columns is very wide. There are two approaches to handle
	// this:
	//
	// 1. Split streams into multiple sections.
	// 2. Move some columns into an aggregated column which holds multiple label
	//    keys and values.

	idBuilder, err := numberColumnBuilder(ColumnTypeStreamID, b.pageSize, b.pageRowCount)
	if err != nil {
		return fmt.Errorf("creating ID column: %w", err)
	}
	shardBucketBuilder, err := numberColumnBuilder(ColumnTypeShardBucket, b.pageSize, b.pageRowCount)
	if err != nil {
		return fmt.Errorf("creating shard bucket column: %w", err)
	}
	minTimestampBuilder, err := numberColumnBuilder(ColumnTypeMinTimestamp, b.pageSize, b.pageRowCount)
	if err != nil {
		return fmt.Errorf("creating minimum timestamp column: %w", err)
	}
	maxTimestampBuilder, err := numberColumnBuilder(ColumnTypeMaxTimestamp, b.pageSize, b.pageRowCount)
	if err != nil {
		return fmt.Errorf("creating maximum timestamp column: %w", err)
	}
	rowsCountBuilder, err := numberColumnBuilder(ColumnTypeRows, b.pageSize, b.pageRowCount)
	if err != nil {
		return fmt.Errorf("creating rows column: %w", err)
	}
	uncompressedSizeBuilder, err := numberColumnBuilder(ColumnTypeUncompressedSize, b.pageSize, b.pageRowCount)
	if err != nil {
		return fmt.Errorf("creating uncompressed size column: %w", err)
	}

	// Only a layout says that the logs rows follow the order of the stream IDs.
	// Without that order, the start row column would not hold, for each stream,
	// the sum of the rows of the streams before it. So write the column only
	// with a layout.
	var startRowBuilder *dataset.ColumnBuilder
	if b.layout != nil {
		startRowBuilder, err = numberColumnBuilder(ColumnTypeStartRow, b.pageSize, b.pageRowCount)
		if err != nil {
			return fmt.Errorf("creating start row column: %w", err)
		}
	}

	var (
		labelBuilders      []*dataset.ColumnBuilder
		labelBuilderlookup = map[string]int{} // Name to index
		cardinalities      = b.labelCardinalities()
	)

	getLabelColumn := func(name string) (*dataset.ColumnBuilder, error) {
		idx, ok := labelBuilderlookup[name]
		if ok {
			return labelBuilders[idx], nil
		}

		encoding, compression := labelencoding.PlainOptions()
		if b.labelEncoding != labelencoding.Plain {
			count, ok := cardinalities[name]
			if !ok {
				return nil, fmt.Errorf("missing cardinality for label %q", name)
			}
			encoding, compression = count.Options(b.labelEncoding)
		}
		builder, err := dataset.NewColumnBuilder(name, dataset.BuilderOptions{
			PageSizeHint:    b.pageSize,
			PageMaxRowCount: b.pageRowCount,
			Type: dataset.ColumnType{
				Physical: datasetmd.PHYSICAL_TYPE_BINARY,
				Logical:  ColumnTypeLabel.String(),
			},
			Encoding:    encoding,
			Compression: compression,
			Statistics: dataset.StatisticsOptions{
				StoreRangeStats: true,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("creating label column: %w", err)
		}

		labelBuilders = append(labelBuilders, builder)
		labelBuilderlookup[name] = len(labelBuilders) - 1
		return builder, nil
	}

	// Populate our column builders.
	var startRow int64
	for i, stream := range b.ordered {
		// Append only fails if the rows are out-of-order, which can't happen here.
		_ = idBuilder.Append(i, dataset.Int64Value(stream.ID))
		_ = shardBucketBuilder.Append(i, dataset.Int64Value(stream.ShardBucket))
		_ = minTimestampBuilder.Append(i, dataset.Int64Value(stream.MinTimestamp.UnixNano()))
		_ = maxTimestampBuilder.Append(i, dataset.Int64Value(stream.MaxTimestamp.UnixNano()))
		_ = rowsCountBuilder.Append(i, dataset.Int64Value(int64(stream.Rows)))
		if startRowBuilder != nil {
			_ = startRowBuilder.Append(i, dataset.Int64Value(startRow))
			startRow += int64(stream.Rows)
		}
		_ = uncompressedSizeBuilder.Append(i, dataset.Int64Value(stream.UncompressedSize))

		err := stream.Labels.Validate(func(label labels.Label) error {
			builder, err := getLabelColumn(label.Name)
			if err != nil {
				return fmt.Errorf("getting label column: %w", err)
			}
			_ = builder.Append(i, dataset.BinaryValue([]byte(label.Value)))
			return nil
		})
		if err != nil {
			return err
		}
	}

	// Encode our builders to sections. We ignore errors after enc.OpenStreams
	// (which may fail due to a caller) since we guarantee correct usage of the
	// encoding API.
	{
		var errs []error
		errs = append(errs, encodeColumn(enc, ColumnTypeStreamID, idBuilder))
		errs = append(errs, encodeColumn(enc, ColumnTypeMinTimestamp, minTimestampBuilder))
		errs = append(errs, encodeColumn(enc, ColumnTypeMaxTimestamp, maxTimestampBuilder))
		// Write start_row right before rows. The encoder stores columns in call
		// order, and readers merge close ranges, so one request can fetch both.
		if startRowBuilder != nil {
			errs = append(errs, encodeColumn(enc, ColumnTypeStartRow, startRowBuilder))
		}
		errs = append(errs, encodeColumn(enc, ColumnTypeRows, rowsCountBuilder))
		errs = append(errs, encodeColumn(enc, ColumnTypeUncompressedSize, uncompressedSizeBuilder))
		if err := errors.Join(errs...); err != nil {
			return fmt.Errorf("encoding columns: %w", err)
		}
	}

	for _, labelBuilder := range labelBuilders {
		// For consistency we'll make sure each label builder has the same number
		// of rows as the other columns (which is the number of streams).
		labelBuilder.Backfill(len(b.ordered))

		err := encodeColumn(enc, ColumnTypeLabel, labelBuilder)
		if err != nil {
			return fmt.Errorf("encoding label column: %w", err)
		}
	}

	if err := encodeColumn(enc, ColumnTypeShardBucket, shardBucketBuilder); err != nil {
		return fmt.Errorf("encoding shard bucket column: %w", err)
	}

	return nil
}

func numberColumnBuilder(columnType ColumnType, pageSize, pageRowCount int) (*dataset.ColumnBuilder, error) {
	return dataset.NewColumnBuilder("", dataset.BuilderOptions{
		PageSizeHint:    pageSize,
		PageMaxRowCount: pageRowCount,
		Type: dataset.ColumnType{
			Physical: datasetmd.PHYSICAL_TYPE_INT64,
			Logical:  columnType.String(),
		},
		Encoding:    datasetmd.ENCODING_TYPE_DELTA,
		Compression: datasetmd.COMPRESSION_TYPE_NONE,
		Statistics: dataset.StatisticsOptions{
			StoreRangeStats: true,
		},
	})
}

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

// Reset resets all state, allowing Streams to be reused.
func (b *Builder) Reset() {
	b.lastID.Store(0)
	for _, stream := range b.ordered {
		streamPool.Put(stream)
	}
	clear(b.lookup)
	b.tenant = ""
	b.layout = nil
	b.labelEncoding = labelencoding.Plain
	b.ordered = sliceclear.Clear(b.ordered)
	b.currentLabelValuesUncompressedSize = 0
	b.globalMinTimestamp = time.Time{}
	b.globalMaxTimestamp = time.Time{}

	b.metrics.streamCount.Set(0)
	b.metrics.minTimestamp.Set(0)
	b.metrics.maxTimestamp.Set(0)
}
