// Package logsobj provides tooling for creating logs-oriented data objects.
package logsobj

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/flagext"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/scratch"
)

// ErrBuilderEmpty is returned by the flush methods of [Builder] when there is
// no buffered data to flush.
var (
	ErrBuilderEmpty = errors.New("builder empty")

	// ErrFlushDropDuplicates is returned by [Builder.Flush] when DropDuplicates is set.
	ErrFlushDropDuplicates = errors.New("flush does not support DropDuplicates, use FlushAndSort")

	// ErrFlushOutOfOrder is returned by [Builder.Flush] when the streams were not
	// appended in stream key order.
	ErrFlushOutOfOrder = errors.New("flush needs the streams in stream key order, use FlushAndSort")
)

// BuilderBaseConfig configures a data object builder.
type BuilderBaseConfig struct {
	// TargetPageSize configures a target size for encoded pages within the data
	// object. TargetPageSize accounts for encoding, but not for compression.
	TargetPageSize flagext.Bytes `yaml:"target_page_size" category:"experimental"`

	// MaxPageRows configures a maximum row count for encoded pages within the data
	// object. If set to 0 or negative number, the page size will not be limited by a
	// row count.
	MaxPageRows int `yaml:"max_page_rows" category:"experimental"`

	// TODO(rfratto): We need an additional parameter for TargetMetadataSize, as
	// metadata payloads can't be split and must be downloaded in a single
	// request.
	//
	// At the moment, we don't have a good mechanism for implementing a metadata
	// size limit (we need to support some form of section splitting or column
	// combinations), so the option is omitted for now.

	// TargetObjectSize configures a target size for data objects.
	TargetObjectSize flagext.Bytes `yaml:"target_object_size" category:"experimental"`

	// TargetSectionSize configures the maximum size of data in a section. Sections
	// which support this parameter will place overflow data into new sections of
	// the same type.
	TargetSectionSize flagext.Bytes `yaml:"target_section_size" category:"experimental"`

	// EstimatedCompressionRatio is the expected compression ratio for log data,
	// used to approximate compressed output size from uncompressed buffered
	// records.
	// Higher values allow more data to accumulate before the builder is full,
	// producing larger objects. They also raise the limits on the number of
	// buffered records and streams. Set to either 0 or 1 to disable.
	EstimatedCompressionRatio int `yaml:"estimated_compression_ratio" category:"experimental"`

	// SortParallelism is the maximum number of goroutines that sort the logs in
	// FlushAndSort. A value of 1 or less sorts the stream ranges one at a time.
	SortParallelism int `yaml:"-"`

	// DropDuplicates indicates whether duplicate Log records should be dropped or retained during FlushAndSort.
	// Log records are considered duplicates if they have the same stream ID, timestamp, metadata, and line bytes.
	// Flush returns an error if DropDuplicates is set.
	DropDuplicates bool `yaml:"-"`
}

// RegisterFlagsWithPrefix registers flags with the given prefix.
func (cfg *BuilderBaseConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.Var(&cfg.TargetPageSize, prefix+"target-page-size", "Experimental: The target maximum amount of uncompressed data to hold in data pages (for columnar sections). Uncompressed size is used for consistent I/O and planning.")
	f.IntVar(&cfg.MaxPageRows, prefix+"max-page-rows", 10000, "Experimental: The maximum row count for pages to use for the data object builder. A value of 0 means no limit.")
	f.Var(&cfg.TargetObjectSize, prefix+"target-builder-memory-limit", "Experimental: The target maximum size of the encoded object and all of its encoded sections (after compression), to limit memory usage of a builder.")
	f.Var(&cfg.TargetSectionSize, prefix+"target-section-size", "Experimental: The target maximum amount of uncompressed data to hold in sections, for sections that support being limited by size. Uncompressed size is used for consistent I/O and planning.")
	f.IntVar(&cfg.EstimatedCompressionRatio, prefix+"estimated-compression-ratio", 8, "Experimental: Expected compression ratio for log data, used to estimate compressed output size from uncompressed buffered records. Set to either 0 or 1 to disable.")
}

// Validate validates the BuilderBaseConfig.
func (cfg *BuilderBaseConfig) Validate() error {
	var errs []error

	if cfg.TargetPageSize <= 0 {
		errs = append(errs, errors.New("TargetPageSize must be greater than 0"))
	} else if cfg.TargetPageSize >= cfg.TargetObjectSize {
		errs = append(errs, errors.New("TargetPageSize must be less than TargetObjectSize"))
	}

	if cfg.TargetObjectSize <= 0 {
		errs = append(errs, errors.New("TargetObjectSize must be greater than 0"))
	}

	if cfg.TargetSectionSize <= 0 || cfg.TargetSectionSize > cfg.TargetObjectSize {
		errs = append(errs, errors.New("SectionSize must be greater than 0 and less than or equal to TargetObjectSize"))
	}

	return errors.Join(errs...)
}

// TenantOverrides provides per-tenant configuration for the Builder. The
// Builder reads it once per object, for its own tenant.
type TenantOverrides interface {
	SortSchemaLabels(tenant string) []string

	// DataObjShardLayout returns the shard layout for the streams of the tenant in a new object.
	DataObjShardLayout(tenant string) streams.ShardLayout
}

// NoTenantOverrides is a [TenantOverrides] that overrides nothing. Every tenant has no sort schema
// labels and the default shard layout.
type NoTenantOverrides struct{}

// SortSchemaLabels returns no schema labels.
func (NoTenantOverrides) SortSchemaLabels(string) []string { return nil }

// DataObjShardLayout returns the default shard layout.
func (NoTenantOverrides) DataObjShardLayout(string) streams.ShardLayout {
	return streams.DefaultShardLayout()
}

var (
	errNilOverrides = errors.New("tenant overrides must not be nil")
	errEmptyTenant  = errors.New("tenant must not be empty")
)

// A Builder constructs a logs-oriented data object of one tenant from a set of
// incoming log data. [Builder.Append] and [Builder.AppendRecord] add log data.
// [Builder.FlushAndSort] sorts the data object-wide. [Builder.Flush] needs
// records in stream key order and returns [ErrFlushOutOfOrder] otherwise.
//
// Methods on Builder are not goroutine-safe; callers are responsible for
// synchronization.
type Builder struct {
	tenant    string
	cfg       BuilderBaseConfig
	metrics   *BuilderMetrics
	overrides TenantOverrides
	logger    log.Logger
	scratch   scratch.Store

	labelCache *lru.Cache[string, labels.Labels]

	// layout is the layout of the current object. The first append of an
	// object reads it from the overrides, and Reset clears it, so a limits
	// change applies from the next object. It is valid only while streams is
	// not nil.
	layout streams.Layout

	// lastTarget is the target of the last appended stream, or nil. Callers
	// append many records of one stream in a row, so the builder resolves a
	// target once per run of a stream, not once per record.
	//
	// Reset sets it to nil, because it holds values from the layout of the
	// current object.
	lastTarget *streamTarget

	// appendedOutOfOrder is true when a stream did not sort after the stream
	// appended before it. A stream that returns after another stream counts
	// too. Reset clears it.
	appendedOutOfOrder bool

	// sortLogsMetrics and sortStreamsMetrics are never registered. They absorb
	// the section metrics of the sort in FlushAndSort, which would otherwise
	// count data that metrics already observed during the build.
	sortLogsMetrics    *logs.Metrics
	sortStreamsMetrics *streams.Metrics

	// sectionRecordLimit is the number of buffered records above which the sort
	// cuts a section. It bounds the heap of one section in the sort, where the
	// record limit of the builder group does not apply.
	sectionRecordLimit int

	objEstimatedCompressedSize int

	builder *dataobj.Builder // Inner builder for accumulating sections.

	// streams and logs are nil until the first append of an object, and Reset
	// sets them back to nil.
	streams *streams.Builder
	logs    *logs.Builder

	// earliestRecordTime tracks the timestamp of the earliest record appended
	// to the builder. It is required for the metastore index.
	earliestRecordTime time.Time

	state builderState
}

type builderState int

const (
	// builderStateEmpty indicates the builder is empty and ready to accept new data.
	builderStateEmpty builderState = iota

	// builderStateDirty indicates the builder has been modified since the last flush.
	builderStateDirty
)

// NewBuilder creates a new [Builder] which stores log-oriented data objects of
// tenant.
//
// NewBuilder returns an error if tenant is empty.
//
// NewBuilder also returns an error if overrides is nil, so a caller cannot forget to set it. Use
// [NoTenantOverrides] to give the tenant the default layout.
//
// NewBuilder passes opts to the underlying [dataobj.Builder], after its own
// options.
func NewBuilder(tenant string, cfg BuilderBaseConfig, scratchStore scratch.Store, metrics *BuilderMetrics, logger log.Logger, overrides TenantOverrides, opts ...dataobj.BuilderOption) (*Builder, error) {
	if tenant == "" {
		return nil, errEmptyTenant
	}
	if overrides == nil {
		return nil, errNilOverrides
	}

	labelCache, err := lru.New[string, labels.Labels](5000)
	if err != nil {
		return nil, fmt.Errorf("failed to create LRU cache: %w", err)
	}

	return &Builder{
		tenant:     tenant,
		cfg:        cfg,
		metrics:    metrics,
		logger:     logger,
		scratch:    scratchStore,
		overrides:  overrides,
		labelCache: labelCache,
		builder: dataobj.NewBuilder(scratchStore, append([]dataobj.BuilderOption{
			dataobj.WithPrioritySections(streams.SectionType()),
			dataobj.WithSizeLeveledCompaction(dataobj.Uncompacted),
		}, opts...)...),

		sortLogsMetrics:    logs.NewMetrics(),
		sortStreamsMetrics: streams.NewMetrics(),
		sectionRecordLimit: int(cfg.TargetSectionSize) / MinRecordSize,
	}, nil
}

// init creates the layout and the section builders of the current object. It
// does nothing if the object already started.
//
// init reads the overrides only once per object. Every section and stream of
// an object must use the same layout, and the overrides can change while the
// object is open.
func (b *Builder) init() {
	if b.streams != nil {
		return
	}

	b.layout = streams.NewLayout(b.overrides.DataObjShardLayout(b.tenant), b.overrides.SortSchemaLabels(b.tenant))

	b.streams = streams.NewBuilder(b.metrics.streams, int(b.cfg.TargetPageSize), b.cfg.MaxPageRows, b.layout.ShardLayout())
	b.streams.SetTenant(b.tenant)

	b.logs = logs.NewBuilder(b.metrics.logs, logs.BuilderOptions{
		PageSizeHint:              int(b.cfg.TargetPageSize),
		PageMaxRowCount:           b.cfg.MaxPageRows,
		EstimatedCompressionRatio: b.cfg.EstimatedCompressionRatio,
		SortOrder:                 logs.SortSchemaASC,
		DropDuplicates:            b.cfg.DropDuplicates,
	})
	b.logs.SetTenant(b.tenant)
}

func (b *Builder) GetEarliestRecordTime() time.Time {
	return b.earliestRecordTime
}

// GetEstimatedCompressedSize returns the estimated compressed size of the
// object that the builder builds, as of the last append.
func (b *Builder) GetEstimatedCompressedSize() int {
	return b.objEstimatedCompressedSize
}

// MinRecordSize is the uncompressed size in bytes that the limits on buffered
// records assume for one record. A record takes at least this much heap for its
// struct, whatever the size of its line. So a record that is smaller than this
// reaches the record limit before it reaches the size limit.
const MinRecordSize = 100

// MinStreamSize is the uncompressed size in bytes that the limits on buffered
// streams assume for one stream. A stream takes about this much heap for its
// struct, its labels and the index that finds it. So a stream that is smaller
// than this reaches the stream limit before it reaches the size limit.
const MinStreamSize = 200

// BufferedStreams returns the number of streams that the builder holds. The
// builder keeps them until it flushes the object.
func (b *Builder) BufferedStreams() int {
	if b.streams == nil {
		return 0
	}
	return b.streams.StreamCount()
}

// BufferedRecords returns the number of records in the open logs section. A
// record leaves the count when the builder encodes the section.
func (b *Builder) BufferedRecords() int {
	if b.streams == nil {
		return 0
	}
	return b.logs.RecordCount()
}

// EstimatedCompressedSizeExceedsTarget reports whether the estimated compressed
// size exceeds TargetObjectSize.
func (b *Builder) EstimatedCompressedSizeExceedsTarget() bool {
	return b.objEstimatedCompressedSize > int(b.cfg.TargetObjectSize)
}

// Append buffers a stream to be written to a data object.
// Callers are expected to poll [Builder.EstimatedCompressedSizeExceedsTarget]
// before appending and to flush the builder once it returns true. Appending
// entries to a builder over the target is permitted.
func (b *Builder) Append(stream logproto.Stream, recTime time.Time) error {
	b.metrics.appends.Inc()
	timer := prometheus.NewTimer(b.metrics.appendTime)
	defer timer.ObserveDuration()

	ls, err := b.parseLabels(stream.Labels)
	if err != nil {
		return err
	}

	t, err := b.targetFor(ls)
	if err != nil {
		return err
	}
	for _, entry := range stream.Entries {
		rec := logs.Record{
			Timestamp: entry.Timestamp,
			Metadata:  convertMetadata(entry.StructuredMetadata),
			Line:      []byte(entry.Line),
		}
		if err := b.appendTo(t, rec); err != nil {
			return err
		}
	}
	b.markAppended(recTime)
	return nil
}

// AppendRecord buffers a pre-existing log record to be written to a data object.
// Callers are expected to poll [Builder.EstimatedCompressedSizeExceedsTarget]
// before appending and to flush the builder once it returns true. Appending
// entries to a builder over the target is permitted.
// The SchemaKey, ShardBucket, StreamHash, and StreamID fields of the given
// record are ignored and re-calculated.
func (b *Builder) AppendRecord(ls labels.Labels, record logs.Record, ingestionTime time.Time) error {
	b.metrics.appends.Inc()
	timer := prometheus.NewTimer(b.metrics.appendTime)
	defer timer.ObserveDuration()

	t, err := b.targetFor(ls)
	if err != nil {
		return err
	}
	if err := b.appendTo(t, record); err != nil {
		return err
	}
	b.markAppended(ingestionTime)
	return nil
}

// streamTarget holds what the builder resolves once for a stream in the
// current object.
type streamTarget struct {
	labels labels.Labels

	// schemaKey, hash and shard are the same for every record of the stream.
	schemaKey string
	hash      uint64
	shard     uint32
}

func (t *streamTarget) sortKey() streams.SortKey {
	return streams.SortKey{ShardBucket: t.shard, SchemaKey: t.schemaKey, Hash: t.hash, Labels: t.labels}
}

// targetFor returns the target of the stream with labels ls. It returns the
// last target again when ls matches it.
func (b *Builder) targetFor(ls labels.Labels) (*streamTarget, error) {
	if t := b.lastTarget; t != nil && labels.Equal(t.labels, ls) {
		return t, nil
	}

	b.init()
	schemaKey, err := ComputeSchemaKey(ls, b.layout.SchemaLabels())
	if err != nil {
		return nil, fmt.Errorf("compute schema key for tenant %s: %w", b.tenant, err)
	}
	hash := labels.StableHash(ls)

	target := &streamTarget{
		labels:    ls,
		schemaKey: schemaKey,
		hash:      hash,
		shard:     b.layout.ShardLayout().BucketFromHash(hash),
	}
	if last := b.lastTarget; last != nil && streams.CompareSortKey(last.sortKey(), target.sortKey()) >= 0 {
		b.appendedOutOfOrder = true
	}
	b.lastTarget = target
	return target, nil
}

// appendTo appends rec to the logs builder and records its stream. It replaces
// the stream fields of rec with the values of t.
//
// appendTo flushes the logs builder as a section when it exceeds
// TargetSectionSize.
func (b *Builder) appendTo(t *streamTarget, rec logs.Record) error {
	rec.SchemaKey = t.schemaKey
	rec.ShardBucket = t.shard
	rec.StreamHash = t.hash
	rec.StreamID = b.streams.Record(t.labels, rec.Timestamp, rec.UncompressedSize())

	b.logs.Append(rec)

	if b.logs.UncompressedSize() > int(b.cfg.TargetSectionSize) {
		if err := b.builder.Append(b.logs); err != nil {
			return err
		}
		// We need to set the tenant again after flushing because the builder is reset.
		b.logs.SetTenant(b.tenant)
	}
	return nil
}

// markAppended updates the earliest record time, the size estimate and the
// state after an append of records received at recordTime.
func (b *Builder) markAppended(recordTime time.Time) {
	if b.earliestRecordTime.IsZero() || recordTime.Before(b.earliestRecordTime) {
		b.earliestRecordTime = recordTime
	}
	b.objEstimatedCompressedSize = b.estimatedCompressedSize()
	b.state = builderStateDirty
}

func (b *Builder) parseLabels(labelString string) (labels.Labels, error) {
	cached, ok := b.labelCache.Get(labelString)
	if ok {
		return cached, nil
	}

	parsed, err := syntax.ParseLabels(labelString)
	if err != nil {
		return labels.EmptyLabels(), fmt.Errorf("failed to parse labels: %w", err)
	}
	b.labelCache.Add(labelString, parsed)
	return parsed, nil
}

func convertMetadata(md push.LabelsAdapter) labels.Labels {
	l := labels.NewScratchBuilder(len(md))

	for _, label := range md {
		l.Add(label.Name, label.Value)
	}

	l.Sort()
	return l.Labels()
}

// estimatedCompressedSize adds the estimated compressed size of the sections
// that the builder holds to the encoded size of the sections that it already
// cut.
func (b *Builder) estimatedCompressedSize() int {
	size := b.builder.Bytes()
	if b.streams != nil {
		size += b.streams.EstimatedCompressedSize() + b.logs.EstimatedCompressedSize()
	}
	return size
}

// TimeRange returns the time range of the buffered data of the tenant of the
// builder. MinTime and MaxTime are zero when the builder is empty.
func (b *Builder) TimeRange() dataobj.TimeRange {
	timeRange := dataobj.TimeRange{Tenant: b.tenant}
	if b.streams != nil {
		timeRange.MinTime, timeRange.MaxTime = b.streams.TimeRange()
	}
	return timeRange
}

// Flush builds a data object from all buffered data, as appended, and records
// the layout and the start row column in its streams section. Calling Flush on
// an empty builder returns [ErrBuilderEmpty].
//
// Flush needs the streams in stream key order. Then the stream IDs and the rows
// follow the layout, and readers trust the layout and the start row column
// without a check.
//
// On success the caller owns the returned [io.Closer] and must close it to
// release the object's backing scratch storage; reads of the object fail once
// it is closed. If an error is returned the closer is always nil.
//
// Flush returns [ErrFlushDropDuplicates] if DropDuplicates is set and the
// builder is not empty. The logs sections drop duplicates after the streams
// section counted them, so the stream stats would be wrong. Use
// [Builder.FlushAndSort] instead.
//
// Flush returns [ErrFlushOutOfOrder] if the streams were appended out of stream
// key order, because the start row column would be wrong. Use
// [Builder.FlushAndSort] instead.
//
// Flush always resets Builder.
func (b *Builder) Flush() (*dataobj.Object, io.Closer, error) {
	if b.cfg.DropDuplicates && b.state != builderStateEmpty {
		b.Reset()
		b.metrics.flushFailures.Inc()
		return nil, nil, ErrFlushDropDuplicates
	}
	if b.appendedOutOfOrder {
		b.Reset()
		b.metrics.flushFailures.Inc()
		return nil, nil, ErrFlushOutOfOrder
	}
	return b.flush(true)
}

// flushWithoutLayout builds a data object from all buffered data, as appended, without
// a layout. Its output is only the input to the sort in FlushAndSort.
//
// Each logs section is sorted, but stream IDs follow the order in which
// streams were first appended, and sections can overlap. Readers that need a
// layout reject the object, so it is not valid to store.
func (b *Builder) flushWithoutLayout() (*dataobj.Object, io.Closer, error) {
	return b.flush(false)
}

// flush builds the object and always resets Builder. If recordLayout is true,
// the streams section records the layout.
func (b *Builder) flush(recordLayout bool) (*dataobj.Object, io.Closer, error) {
	if b.state == builderStateEmpty {
		return nil, nil, ErrBuilderEmpty
	}
	defer b.Reset()

	timer := prometheus.NewTimer(b.metrics.buildTime)
	defer timer.ObserveDuration()

	// Flush sections one more time in case they have data.
	var flushErrors []error

	if recordLayout {
		b.streams.SetLayout(b.layout)
	}
	flushErrors = append(flushErrors, b.builder.Append(b.streams), b.builder.Append(b.logs))

	if err := errors.Join(flushErrors...); err != nil {
		b.metrics.flushFailures.Inc()
		return nil, nil, fmt.Errorf("building object: %w", err)
	}

	obj, closer, err := b.builder.Flush()
	if err != nil {
		b.metrics.flushFailures.Inc()
		return nil, nil, fmt.Errorf("building object: %w", err)
	}

	b.metrics.builtSize.Observe(float64(obj.Size()))

	if err := b.observeObject(context.Background(), obj); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("observing object: %w", err), closer.Close())
	}

	return obj, closer, nil
}

// FlushAndSort builds a data object from all buffered data and sorts it
// object-wide. Calling FlushAndSort on an empty builder returns
// [ErrBuilderEmpty].
//
// The object holds the streams section first, then the logs sections. Stream
// IDs follow stream key order. Logs rows are ordered by stream ID, then by
// timestamp descending.
//
// The sort uses the layout that the builder used, so it never reads the
// overrides. Every section already follows that layout, so the sort
// is a k-way merge of the sections.
//
// The caller owns the returned [io.Closer], as for [Builder.Flush].
// FlushAndSort always resets Builder.
func (b *Builder) FlushAndSort(ctx context.Context) (*dataobj.Object, io.Closer, error) {
	layout := b.layout
	built, builtCloser, err := b.flushWithoutLayout()
	if err != nil {
		return nil, nil, err
	}

	// A failure to release the built object leaks scratch storage, but the
	// sorted object is still valid. So the failure is counted and logged, and
	// it does not fail the flush.
	defer func() {
		if err := builtCloser.Close(); err != nil {
			b.metrics.releaseFailures.Inc()
			level.Warn(b.logger).Log("msg", "failed to release built data object", "err", err)
		}
	}()

	timer := prometheus.NewTimer(b.metrics.sortTime)
	sorted, sortedCloser, err := b.sort(ctx, built, layout)
	timer.ObserveDuration()
	if err != nil {
		b.metrics.flushFailures.Inc()
		// The caller never closes an object returned with an error, so release
		// it here. err already reports the failure, so a close error adds
		// nothing.
		if sortedCloser != nil {
			_ = sortedCloser.Close()
		}
		return nil, nil, fmt.Errorf("sorting object: %w", err)
	}
	return sorted, sortedCloser, nil
}

func (b *Builder) observeObject(ctx context.Context, obj *dataobj.Object) error {
	var errs []error

	errs = append(errs, b.metrics.dataobj.Observe(obj))

	for _, sec := range obj.Sections() {
		switch {
		case streams.CheckSection(sec):
			streamSection, err := streams.Open(context.Background(), sec)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, b.metrics.streams.Observe(ctx, streamSection))

		case logs.CheckSection(sec):
			logsSection, err := logs.Open(context.Background(), sec)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, b.metrics.logs.Observe(ctx, logsSection))
		}
	}

	return errors.Join(errs...)
}

// Reset discards pending data and resets the builder to an empty state.
func (b *Builder) Reset() {
	b.builder.Reset()

	// We currently discard all sub builders to be reclaimed by garbage
	// collection, instead of pooling them. If we pooled them, what would
	// happen is all builders would eventually reach the maximum size over
	// time, even if the tenant had a small amount of data, and we would OOM.
	// To be able to reuse the builders, we need to pool them by their size,
	// and ensure that we have different buckets of different sized builders
	// relative to our memory limit. Maybe we will consider this in future.
	b.logs = nil
	b.streams = nil
	b.layout = streams.Layout{}
	b.lastTarget = nil
	b.appendedOutOfOrder = false

	b.earliestRecordTime = time.Time{}
	b.objEstimatedCompressedSize = 0
	b.state = builderStateEmpty
}

// ComputeSchemaKey builds a composite sort key from stream labels using FQN entries.
// Each FQN must be "label:<name>" — validation.SortSchema.Validate() enforces this.
func ComputeSchemaKey(ls labels.Labels, schemaLabels []string) (string, error) {
	if len(schemaLabels) == 0 {
		return "", nil
	}
	resolveLabel := func(fqn string) (string, error) {
		typ, name, ok := strings.Cut(fqn, ":")
		if !ok || typ != "label" {
			return "", fmt.Errorf("ComputeSortKey: unexpected FQN %q — only \"label:<name>\" is supported", fqn)
		}
		return ls.Get(name), nil
	}
	if len(schemaLabels) == 1 {
		return resolveLabel(schemaLabels[0])
	}
	values := make([]string, len(schemaLabels))
	for i, fqn := range schemaLabels {
		s, err := resolveLabel(fqn)
		if err != nil {
			return "", err
		}
		values[i] = s
	}
	return streams.EncodeSchemaKey(values), nil
}

// StreamSortPrefix returns the sort prefix of the stream with labels ls in
// objects of layout.
//
// It must return the prefix that the index calculator records for the stream
// in its stats rows. The compaction planner cuts tasks by the recorded
// prefixes, and workers filter streams by this one. If they differ, a task can
// miss the records of a stream.
func StreamSortPrefix(ls labels.Labels, layout streams.Layout) (streams.SortPrefix, error) {
	schemaKey, err := ComputeSchemaKey(ls, layout.SchemaLabels())
	if err != nil {
		return streams.SortPrefix{}, err
	}
	return layout.ShardLayout().NewSortKey(ls, schemaKey).Prefix(), nil
}
