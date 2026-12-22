// Package indexobj provides tooling for creating index-oriented data objects.
package indexobj

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/watermarks"
	"github.com/grafana/loki/v3/pkg/scratch"
)

var ErrBuilderEmpty = errors.New("builder empty")

// A Builder constructs a single-tenant index object. Callers add index data with the
// Append and Observe methods, and build the object with [Builder.Flush].
//
// Methods on Builder are not goroutine-safe; callers are responsible for
// synchronization.
type Builder struct {
	tenant  string
	cfg     logsobj.BuilderBaseConfig
	metrics *BuilderMetrics

	builder *dataobj.Builder // Inner builder for accumulating sections.

	// layout is the stream layout of the data objects that the index
	// describes, or nil before [Builder.SetLayout]. Every stats section
	// records it. Reset clears it.
	layout *streams.Layout

	// sortSchema is the schema labels of layout joined for [stats.Stat].
	// SetLayout computes it once, because AppendStat runs for every stat.
	sortSchema string

	// Each section builder is nil until first use, and Reset sets it back to
	// nil. NewBuilder does not create them, so a Builder is cheap to create.
	indexPointers *indexpointers.Builder
	stats         *stats.Builder
	postings      *postings.Builder
	watermarks    *watermarks.Builder

	// bloomDenyList holds the names of the columns that are not bloom-indexed.
	bloomDenyList []string

	state builderState
}

type builderState int

const (
	// builderStateEmpty indicates the builder is empty and ready to accept new data.
	builderStateEmpty builderState = iota

	// builderStateDirty indicates the builder has been modified since the last flush.
	builderStateDirty
)

// NewBuilder returns a [Builder] that builds index objects for tenant.
//
// NewBuilder passes opts to the underlying [dataobj.Builder], after its own
// options.
func NewBuilder(tenant string, cfg logsobj.BuilderBaseConfig, scratchStore scratch.Store, metrics *BuilderMetrics, bloomDenyList []string, compaction dataobj.SizeLeveledCompaction, opts ...dataobj.BuilderOption) (*Builder, error) {
	if tenant == "" {
		return nil, errors.New("tenant must not be empty")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	metrics.ObserveConfig(cfg)

	builderOpts := append([]dataobj.BuilderOption{
		// The watermarks section comes first so that a reader finds it in its first request.
		dataobj.WithPrioritySections(watermarks.SectionType()),
		dataobj.WithSizeLeveledCompaction(compaction),
	}, opts...)

	return &Builder{
		tenant:  tenant,
		cfg:     cfg,
		metrics: metrics,

		bloomDenyList: bloomDenyList,

		builder: dataobj.NewBuilder(scratchStore, builderOpts...),
	}, nil
}

func (b *Builder) Tenant() string {
	return b.tenant
}

func (b *Builder) getIndexPointersBuilder() *indexpointers.Builder {
	if b.indexPointers == nil {
		b.indexPointers = indexpointers.NewBuilder(b.metrics.indexPointers, int(b.cfg.TargetPageSize), b.cfg.MaxPageRows)
		b.indexPointers.SetTenant(b.tenant)
	}
	return b.indexPointers
}

func (b *Builder) getWatermarksBuilder() *watermarks.Builder {
	if b.watermarks == nil {
		b.watermarks = watermarks.NewBuilder(b.metrics.watermarks, b.tenant, int(b.cfg.TargetPageSize), b.cfg.MaxPageRows)
	}
	return b.watermarks
}

// SetLayout sets the stream layout of the data objects that the index
// describes. Every data object in one index must share a layout, so
// SetLayout returns an error if the builder already has another layout.
func (b *Builder) SetLayout(layout streams.Layout) error {
	if b.layout != nil && !b.layout.Equal(layout) {
		return fmt.Errorf("index already has stream layout %v, got %v", *b.layout, layout)
	}
	b.layout = &layout
	b.sortSchema = strings.Join(layout.SchemaLabels(), ",")
	return nil
}

func (b *Builder) getStatsBuilder() (*stats.Builder, error) {
	if b.stats == nil {
		if b.layout == nil {
			return nil, errors.New("appending a stat before the stream layout is set")
		}
		b.stats = stats.NewBuilder(b.metrics.stats, stats.ColumnarSectionEncoder(int(b.cfg.TargetPageSize), b.cfg.MaxPageRows), *b.layout)
		b.stats.SetTenant(b.tenant)
	}
	return b.stats, nil
}

func (b *Builder) getPostingsBuilder() *postings.Builder {
	if b.postings == nil {
		b.postings = postings.NewBuilder(b.metrics.postings, int(b.cfg.TargetPageSize), b.cfg.MaxPageRows, int(b.cfg.TargetSectionSize))
		b.postings.SetTenant(b.tenant)
	}
	return b.postings
}

// AppendStat records a per-sort-key aggregate for a data object section. The
// stat uses the schema labels of the layout that [Builder.SetLayout] set, and
// AppendStat returns an error if no layout is set.
func (b *Builder) AppendStat(objectPath string, sectionIdx int64,
	shardBucket uint32, labels map[string]string, minTs, maxTs time.Time, rows int, uncompressedSize int64) error {
	b.metrics.appendsTotal.Inc()

	statsBuilder, err := b.getStatsBuilder()
	if err != nil {
		return err
	}

	statsBuilder.Append(stats.Stat{
		ObjectPath:       objectPath,
		SectionIndex:     sectionIdx,
		ShardBucket:      shardBucket,
		SortSchema:       b.sortSchema,
		Labels:           labels,
		MinTimestamp:     minTs.UnixNano(),
		MaxTimestamp:     maxTs.UnixNano(),
		RowCount:         int64(rows),
		UncompressedSize: uncompressedSize,
	})

	if statsBuilder.EstimatedUncompressedSize() > int(b.cfg.TargetSectionSize) {
		if err := b.builder.Append(statsBuilder); err != nil {
			return err
		}
	}

	b.state = builderStateDirty

	return nil
}

// ObserveLabelPosting records a label-based posting observation for a data
// object column. Multiple observations sharing the same
// (ObjectPath, SectionIndex, ColumnName, LabelValue) key in obs are
// aggregated internally. The aggregated postings are flushed when
// [Builder.Flush] is called.
//
// Unlike other section types (stats, index pointers), postings are NOT flushed
// mid-stream when they exceed TargetSectionSize. The aggregation model
// requires all observations for a section to be present before encoding
// (bitmap normalization, bloom filter construction).
func (b *Builder) ObserveLabelPosting(obs postings.LabelObservation) {
	b.metrics.appendsTotal.Inc()

	b.getPostingsBuilder().ObserveLabelPosting(obs)

	b.state = builderStateDirty
}

// PrepareBloomColumn initializes the bloom filter for a specific column.
// A column on the bloom deny list is not bloom-indexed.
// Must be called before any ObserveBloomPosting calls for the given (objectPath, sectionIdx, columnName).
// shardBuckets is stored on the entry immediately so a prepared-but-unobserved
// column still records the object's shard factor.
func (b *Builder) PrepareBloomColumn(
	objectPath string,
	sectionIdx int64,
	columnName string,
	estimatedCardinality uint,
	shardBuckets int64,
) {
	if slices.Contains(b.bloomDenyList, columnName) {
		b.getPostingsBuilder().PreparePassAllBloomColumn(objectPath, sectionIdx, columnName, shardBuckets)
	} else {
		b.getPostingsBuilder().PrepareBloomColumn(objectPath, sectionIdx, columnName, estimatedCardinality, shardBuckets)
	}

	// The prepared column gives a bloom posting even without observations, so
	// the builder has data to flush.
	b.state = builderStateDirty
}

// ObserveBloomPosting records a bloom-filter posting observation for a data
// object column. Returns an error if the column has not been prepared via
// PrepareBloomColumn. The aggregated postings are flushed when
// [Builder.Flush] is called.
func (b *Builder) ObserveBloomPosting(obs postings.BloomObservation) error {
	b.metrics.appendsTotal.Inc()

	if err := b.getPostingsBuilder().ObserveBloomPosting(obs); err != nil {
		return err
	}

	b.state = builderStateDirty
	return nil
}

func (b *Builder) AppendIndexPointer(pointer indexpointers.IndexPointer) error {
	b.metrics.appendsTotal.Inc()

	indexPointersBuilder := b.getIndexPointersBuilder()
	indexPointersBuilder.Append(pointer)
	b.state = builderStateDirty

	if indexPointersBuilder.EstimatedCompressedSize() > int(b.cfg.TargetSectionSize) {
		if err := b.builder.Append(indexPointersBuilder); err != nil {
			return err
		}
	}

	return nil
}

// AppendWatermark records the highest offset of a Kafka topic and partition
// whose records the object holds. A second call for the same topic and
// partition replaces the first value.
//
// AppendWatermark returns an error if the topic is empty, if the partition or
// the watermark is negative, or if the watermark is lower than the one already
// recorded for the topic and partition.
func (b *Builder) AppendWatermark(topic string, partition int32, watermark int64) error {
	if err := b.getWatermarksBuilder().Set(topic, partition, watermark); err != nil {
		return err
	}

	b.metrics.appendsTotal.Inc()
	b.state = builderStateDirty
	return nil
}

// TimeRange returns the builder's tenant and the time range of the postings in
// the builder. MinTime and MaxTime are zero when the builder holds no postings.
func (b *Builder) TimeRange() dataobj.TimeRange {
	var minTime, maxTime time.Time
	if b.postings != nil {
		minTime, maxTime = b.postings.TimeRange()
	}
	return dataobj.TimeRange{
		Tenant:  b.tenant,
		MinTime: minTime,
		MaxTime: maxTime,
	}
}

// SetRevision sets the revision that the next flushed object stores. Reset
// and Flush clear it. A Flush that returns ErrBuilderEmpty does not clear it.
// See [dataobj.Builder.SetRevision].
func (b *Builder) SetRevision(revision uint64) {
	b.builder.SetRevision(revision)
}

// Flush flushes all buffered data to the buffer provided. Calling Flush can result
// in a no-op if there is no buffered data to flush.
//
// On success the caller owns the returned [io.Closer] and must close it to
// release the object's backing scratch storage; reads of the object fail once
// it is closed. If an error is returned the closer is always nil.
//
// Flush always resets Builder.
func (b *Builder) Flush() (*dataobj.Object, io.Closer, error) {
	if b.state == builderStateEmpty {
		return nil, nil, ErrBuilderEmpty
	}
	defer b.Reset()

	b.metrics.flushTotal.Inc()
	timer := prometheus.NewTimer(b.metrics.buildTime)
	defer timer.ObserveDuration()

	var flushErrors []error
	if b.indexPointers != nil && b.indexPointers.EstimatedCompressedSize() > 0 {
		flushErrors = append(flushErrors, b.builder.Append(b.indexPointers))
	}
	if b.stats != nil && b.stats.EstimatedUncompressedSize() > 0 {
		flushErrors = append(flushErrors, b.builder.Append(b.stats))
	}
	if b.postings != nil && !b.postings.IsEmpty() {
		flushErrors = append(flushErrors, b.builder.Append(b.postings))
	}
	if b.watermarks != nil && !b.watermarks.IsEmpty() {
		flushErrors = append(flushErrors, b.builder.Append(b.watermarks))
	}

	if err := errors.Join(flushErrors...); err != nil {
		b.metrics.flushFailures.Inc()
		return nil, nil, fmt.Errorf("building object: %w", err)
	}

	obj, closer, err := b.builder.Flush()
	if err != nil {
		b.metrics.flushFailures.Inc()
		return nil, nil, fmt.Errorf("flushing object: %w", err)
	}

	b.metrics.builtSize.Observe(float64(obj.Size()))

	if err := b.observeObject(context.Background(), obj); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("observing object: %w", err), closer.Close())
	}

	return obj, closer, nil
}

func (b *Builder) observeObject(ctx context.Context, obj *dataobj.Object) error {
	var errs []error

	errs = append(errs, b.metrics.dataobj.Observe(obj))

	for _, sec := range obj.Sections() {
		switch {
		case indexpointers.CheckSection(sec):
			indexPointerSection, err := indexpointers.Open(ctx, sec)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, b.metrics.indexPointers.Observe(ctx, indexPointerSection))

		case watermarks.CheckSection(sec):
			watermarksSection, err := watermarks.Open(ctx, sec)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, b.metrics.watermarks.Observe(ctx, watermarksSection))
		}
	}

	return errors.Join(errs...)
}

// Reset discards pending data and resets the builder to an empty state.
func (b *Builder) Reset() {
	b.builder.Reset()
	b.indexPointers = nil
	b.stats = nil
	b.postings = nil
	b.watermarks = nil
	b.layout = nil
	b.sortSchema = ""

	b.state = builderStateEmpty
}
