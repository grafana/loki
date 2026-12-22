package indexobj

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/scratch"
)

// MergeBuilder accumulates aggregated posting and stat entries from
// existing sections for merging. Unlike Builder, which aggregates per-observation,
// MergeBuilder accepts already-aggregated entries and forwards them to
// merge-mode sub-builders.
//
// A MergeBuilder builds the index of one tenant, whose data objects share one
// stream layout. Every stats section records that layout. A MergeBuilder
// built with the zero layout accepts postings but no stats, because it has no
// layout to record.
//
// Methods on MergeBuilder are not goroutine-safe; callers are responsible for
// synchronization.
type MergeBuilder struct {
	cfg     logsobj.BuilderBaseConfig
	metrics *BuilderMetrics
	tenant  string

	objEstimatedCompressedSize int
	builderFull                bool

	builder  *dataobj.Builder
	stats    *stats.Builder
	layout   streams.Layout
	postings *postings.MergeBuilder

	// bloomDenyList holds the names of the columns that are not bloom-indexed.
	bloomDenyList []string

	// wroteStats is true once the builder appended a stats section to the
	// object it builds.
	wroteStats bool

	state builderState
}

// NewMergeBuilder creates a new [MergeBuilder] for merging pre-aggregated
// posting and stats entries of tenant, whose data objects have layout.
//
// NewMergeBuilder returns an error if the provided config is invalid or
// tenant is empty.
//
// NewMergeBuilder passes opts to the underlying [dataobj.Builder], after its
// own options.
func NewMergeBuilder(cfg logsobj.BuilderBaseConfig, scratchStore scratch.Store, tenant string, layout streams.Layout, bloomDenyList []string, compaction dataobj.SizeLeveledCompaction, opts ...dataobj.BuilderOption) (*MergeBuilder, error) {
	if tenant == "" {
		return nil, errors.New("tenant must not be empty")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	metrics := NewBuilderMetrics(nil)
	metrics.ObserveConfig(cfg)

	statsBuilder := stats.NewBuilder(metrics.stats, stats.ColumnarSectionEncoder(int(cfg.TargetPageSize), cfg.MaxPageRows), layout)
	statsBuilder.SetTenant(tenant)
	postingsBuilder := postings.NewMergeBuilder(metrics.postings, int(cfg.TargetPageSize), cfg.MaxPageRows, int(cfg.TargetSectionSize))
	postingsBuilder.SetTenant(tenant)

	return &MergeBuilder{
		cfg:     cfg,
		metrics: metrics,
		tenant:  tenant,

		builder:  dataobj.NewBuilder(scratchStore, append([]dataobj.BuilderOption{dataobj.WithSizeLeveledCompaction(compaction)}, opts...)...),
		stats:    statsBuilder,
		layout:   layout,
		postings: postingsBuilder,

		bloomDenyList: bloomDenyList,
	}, nil
}

// checkTenant returns an error if tenantID is not the tenant of b.
func (b *MergeBuilder) checkTenant(tenantID string) error {
	if tenantID != b.tenant {
		return fmt.Errorf("merge builder for tenant %q got an entry of tenant %q", b.tenant, tenantID)
	}
	return nil
}

// GetEstimatedCompressedSize returns the estimated size of the object that the
// builder builds, as of the last append.
func (b *MergeBuilder) GetEstimatedCompressedSize() int {
	return b.objEstimatedCompressedSize
}

func (b *MergeBuilder) IsFull() bool {
	return b.builderFull
}

// AppendStat records a per-sort-key aggregate for a data object section.
func (b *MergeBuilder) AppendStat(tenantID string, stat stats.Stat) error {
	b.metrics.appendsTotal.Inc()
	if err := b.checkTenant(tenantID); err != nil {
		return err
	}

	if b.layout.StreamOrder() == streams.StreamOrderUnspecified {
		return errors.New("merge builder without a stream layout got a stat")
	}

	tenantStats := b.stats

	tenantStats.Append(stat)

	estimatedUncompressedSize := tenantStats.EstimatedUncompressedSize()

	if estimatedUncompressedSize > int(b.cfg.TargetSectionSize) {
		if err := b.builder.Append(tenantStats); err != nil {
			return err
		}
		b.wroteStats = true
	}

	b.objEstimatedCompressedSize = b.estimatedCompressedSize()
	b.state = builderStateDirty
	if b.objEstimatedCompressedSize > int(b.cfg.TargetObjectSize) {
		b.builderFull = true
	}

	return nil
}

// AppendPostingsLabelEntry appends an aggregated label posting entry
// directly to the builder.
func (b *MergeBuilder) AppendPostingsLabelEntry(tenantID string, entry postings.LabelEntry) error {
	b.metrics.appendsTotal.Inc()
	if err := b.checkTenant(tenantID); err != nil {
		return err
	}

	tenantPostings := b.postings

	if err := tenantPostings.AppendLabelEntry(entry); err != nil {
		return err
	}

	estimatedUncompressedSize := tenantPostings.EstimatedUncompressedSize()

	if estimatedUncompressedSize > int(b.cfg.TargetSectionSize) {
		if err := b.builder.Append(tenantPostings); err != nil {
			return err
		}
	}

	b.objEstimatedCompressedSize = b.estimatedCompressedSize()
	b.state = builderStateDirty
	if b.objEstimatedCompressedSize > int(b.cfg.TargetObjectSize) {
		b.builderFull = true
	}
	return nil
}

// AppendPostingsBloomEntry appends an aggregated bloom posting entry
// directly to the builder.
func (b *MergeBuilder) AppendPostingsBloomEntry(tenantID string, entry postings.BloomEntry) error {
	b.metrics.appendsTotal.Inc()
	if err := b.checkTenant(tenantID); err != nil {
		return err
	}
	if slices.Contains(b.bloomDenyList, entry.ColumnName) {
		entry.BloomFilter = postings.PassAllBloomFilter()
	}

	tenantPostings := b.postings

	if err := tenantPostings.AppendBloomEntry(entry); err != nil {
		return err
	}

	estimatedUncompressedSize := tenantPostings.EstimatedUncompressedSize()

	// Cut a section at the target size; see AppendPostingsLabelEntry.
	if estimatedUncompressedSize > int(b.cfg.TargetSectionSize) {
		if err := b.builder.Append(tenantPostings); err != nil {
			return err
		}
	}

	b.objEstimatedCompressedSize = b.estimatedCompressedSize()
	b.state = builderStateDirty
	if b.objEstimatedCompressedSize > int(b.cfg.TargetObjectSize) {
		b.builderFull = true
	}
	return nil
}

// estimatedCompressedSize returns the estimated size of the object that the
// builder builds. It adds the estimated uncompressed sizes of the sections that
// the builder holds to the encoded size of the sections that it already cut.
func (b *MergeBuilder) estimatedCompressedSize() int {
	var size int
	size += b.stats.EstimatedUncompressedSize()
	size += b.postings.EstimatedUncompressedSize()
	size += b.builder.Bytes()
	b.metrics.sizeEstimate.Set(float64(size))
	return size
}

// Flush flushes all buffered data and returns the built object.
//
// The object records the layout of the builder in a stats section, even if
// the builder got no stats rows. A builder with the zero layout writes no stats
// section: its index has no layout, which compaction accepts for an index whose
// sources have none.
//
// On success the caller owns the returned [io.Closer] and must close it to
// release the object's backing scratch storage; reads of the object fail once
// it is closed. If an error is returned the closer is always nil.
//
// Flush always resets MergeBuilder.
func (b *MergeBuilder) Flush() (*dataobj.Object, io.Closer, error) {
	if b.state == builderStateEmpty {
		return nil, nil, ErrBuilderEmpty
	}
	defer b.Reset()

	b.metrics.flushTotal.Inc()
	timer := prometheus.NewTimer(b.metrics.buildTime)
	defer timer.ObserveDuration()

	var flushErrors []error

	switch {
	case b.stats.EstimatedUncompressedSize() > 0:
		flushErrors = append(flushErrors, b.builder.Append(b.stats))
	case !b.wroteStats && b.layout.StreamOrder() != streams.StreamOrderUnspecified:
		flushErrors = append(flushErrors, b.builder.Append(stats.NewLayoutSectionBuilder(b.tenant, b.layout)))
	}
	if b.postings.EstimatedUncompressedSize() > 0 {
		flushErrors = append(flushErrors, b.builder.Append(b.postings))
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

func (b *MergeBuilder) observeObject(ctx context.Context, obj *dataobj.Object) error {
	var errs []error

	errs = append(errs, b.metrics.dataobj.Observe(obj))

	for _, sec := range obj.Sections() {
		switch {
		case postings.CheckSection(sec):
			postingSection, err := postings.Open(ctx, sec, postings.SectionRef{})
			if err != nil {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, b.metrics.postings.Observe(ctx, postingSection))
		case stats.CheckSection(sec):
			statSection, err := stats.Open(ctx, sec)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, b.metrics.stats.Observe(ctx, statSection))
		}
	}

	return errors.Join(errs...)
}

// Reset discards pending data and resets the builder to an empty state.
func (b *MergeBuilder) Reset() {
	b.builder.Reset()
	b.stats.Reset()
	b.postings.Reset()

	b.metrics.sizeEstimate.Set(0)
	b.objEstimatedCompressedSize = 0
	b.builderFull = false
	b.wroteStats = false
	b.state = builderStateEmpty
}
