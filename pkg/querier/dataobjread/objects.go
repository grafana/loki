package dataobjread

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/go-kit/log/level"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/thanos-io/objstore"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/dataobj/sections"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
	util_server "github.com/grafana/loki/v3/pkg/util/server"
)

// DefaultHeadPrefetchBytes is how many bytes an object open reads up front. The encoder packs
// the file metadata and every section's metadata region contiguously at the head, and this
// window is meant to cover them.
const DefaultHeadPrefetchBytes = 256 * 1024

// openLogsSectionsConcurrency is how many logs sections one object opens at a time for its row
// layout.
const openLogsSectionsConcurrency = 16

// streamLabelsDecodeBatchSize is how many streams one read of a streams section decodes at a
// time.
const streamLabelsDecodeBatchSize = 1024

// ObjectOpener opens the data objects of one tenant.
//
// It keeps no reference to an object it opens. When nothing else references an object, the garbage
// collector frees it, together with the metadata that only the object references.
type ObjectOpener struct {
	bucket        objstore.BucketReader
	tenant        string
	prefetchBytes int64

	// metadataCache holds each object's metadata region, or the entire object if it is tiny. It is
	// shared across queries, and nil when caching is off.
	metadataCache dataobj.MetadataCache

	// metadataPrefetcher, when set, serves the metadata that the prefetch set reads.
	metadataPrefetcher  metadata.Prefetcher
	metadataPrefetchSet metadata.PrefetchSet

	// rangesReader reads the ranges of every opened object. It is never nil.
	rangesReader *rangeio.RangesReader
}

// ObjectOpenerOption customizes an [ObjectOpener].
type ObjectOpenerOption func(*ObjectOpener)

// WithMetadataCache caches the metadata region of every opened object in cache.
func WithMetadataCache(cache dataobj.MetadataCache) ObjectOpenerOption {
	return func(o *ObjectOpener) { o.metadataCache = cache }
}

// WithMetadataPrefetcher serves the metadata of every opened object through prefetcher, which
// returns the metadata that the prefetch set reads.
func WithMetadataPrefetcher(prefetcher metadata.Prefetcher, prefetchSet metadata.PrefetchSet) ObjectOpenerOption {
	return func(o *ObjectOpener) { o.metadataPrefetcher, o.metadataPrefetchSet = prefetcher, prefetchSet }
}

// WithRangesReader reads the ranges of every opened object with rangesReader. The objects share its
// buffer pool. Without this option, the objects read with [rangeio.DefaultRangesReader]. rangesReader
// must not be nil.
func WithRangesReader(rangesReader *rangeio.RangesReader) ObjectOpenerOption {
	return func(o *ObjectOpener) { o.rangesReader = rangesReader }
}

// NewObjectOpener returns an ObjectOpener for the objects that bucket holds. Each open reads
// prefetchBytes from the head of the object up front. The opened object lists only the sections
// of tenant.
func NewObjectOpener(bucket objstore.BucketReader, tenant string, prefetchBytes int64, opts ...ObjectOpenerOption) *ObjectOpener {
	o := &ObjectOpener{
		bucket:        bucket,
		tenant:        tenant,
		prefetchBytes: prefetchBytes,
		rangesReader:  rangeio.DefaultRangesReader(),
	}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

// open opens the object at path. Every call returns a new object, and the opener keeps no
// reference to it.
//
// Safe for concurrent use.
func (o *ObjectOpener) open(ctx context.Context, path string) (*openObject, error) {
	openOpts := []dataobj.OpenOption{dataobj.WithMetadataCache(o.metadataCache), dataobj.WithRangesReader(o.rangesReader)}
	if o.metadataPrefetcher != nil {
		openOpts = append(openOpts, dataobj.WithMetadataPrefetcher(o.metadataPrefetcher, o.metadataPrefetchSet))
	}
	opened, err := dataobj.FromBucket(ctx, o.bucket, path, o.prefetchBytes, openOpts...)
	if err != nil {
		return nil, fmt.Errorf("opening data object %q: %w", path, err)
	}
	tenantSections, err := sections.ForTenant(opened.Sections(), o.tenant)
	if err != nil {
		return nil, fmt.Errorf("resolving sections of data object %q: %w", path, err)
	}

	return &openObject{path: path, tenant: tenantSections}, nil
}

// openObject is one opened data object and the sections of it that belong to the tenant.
//
// It holds no resource beyond memory, because reads go through the bucket reader.
type openObject struct {
	path   string
	tenant sections.TenantSet

	// streamsSectionMu guards streamsSection.
	streamsSectionMu sync.Mutex

	// streamsSection is the tenant's streams section. openStreamsSection opens it on first use, and
	// releaseStreamsSection clears it.
	streamsSection *streams.Section
}

// shardBucketRange returns the bucket range that shard can hold in this object. The range depends
// on the shard layout of the object.
//
// It returns nil without reading the layout if the shard has no hash range to push down. It also
// returns nil if the range covers every bucket of the layout.
func (o *openObject) shardBucketRange(ctx context.Context, shard *QueryShard) (*shardBucketRange, error) {
	if shard.hashRange() == nil {
		return nil, nil
	}
	layout, err := o.shardLayout(ctx)
	if err != nil {
		return nil, err
	}
	return shard.bucketRange(layout), nil
}

// shardLayout returns the shard layout that the streams section of the tenant records.
//
// An object that records none was written before the streams section recorded its layout. Writers
// had no other shard layout then, so shardLayout returns the default shard layout.
//
// shardLayout returns an error if the object has no streams section for the tenant, if the
// section does not open, or if it records a layout that cannot be read.
func (o *openObject) shardLayout(ctx context.Context) (streams.ShardLayout, error) {
	section, err := o.openStreamsSection(ctx)
	if err != nil {
		return streams.ShardLayout{}, err
	}

	layout, ok, err := section.Layout()
	if err != nil {
		return streams.ShardLayout{}, fmt.Errorf("reading the layout of data object %q: %w", o.path, err)
	}
	if !ok {
		return streams.DefaultShardLayout(), nil
	}
	return layout.ShardLayout(), nil
}

// hasStartRow reports whether the streams section of the tenant holds the start_row column. A
// section written without a stream layout, or before that column existed, does not hold it.
//
// It returns an error when the object holds no streams section for the tenant, or when the section
// does not open.
func (o *openObject) hasStartRow(ctx context.Context) (bool, error) {
	section, err := o.openStreamsSection(ctx)
	if err != nil {
		return false, err
	}
	return section.HasColumn(streams.ColumnTypeStartRow), nil
}

// readStreams decodes the labels of the wanted stream IDs, reading only those streams. It also
// returns the row span of each of those streams, when the streams section holds the start_row
// column.
//
// The returned label sets may be retained: [streams.NewRowReader] allocates a fresh one per row
// and never hands out a shared buffer.
//
// The read fails when the streams section carries no shard-bucket column, and when the object
// holds no streams section for the tenant at all.
func (o *openObject) readStreams(ctx context.Context, want []int64, shardBuckets *shardBucketRange) (labelsByID map[int64]labels.Labels, streamRowSpans []logs.StreamRowSpan, returnErr error) {
	defer o.recoverPanic(&returnErr)

	labelsByID = make(map[int64]labels.Labels, len(want))
	if len(want) == 0 {
		return labelsByID, nil, nil
	}
	if o.tenant.Streams == nil {
		// The metastore listed streams of this object, so the object must hold the section they
		// came from.
		return nil, nil, fmt.Errorf("data object %q holds no streams section for the tenant, though %d of its streams were listed", o.path, len(want))
	}

	section, err := o.openStreamsSection(ctx)
	if err != nil {
		return nil, nil, err
	}

	// A section written before the shard-bucket column existed matches no row under the bucket
	// predicate, so reading one would return no stream at all. Failing says so instead of
	// reporting an empty result.
	if !section.HasColumn(streams.ColumnTypeShardBucket) {
		return nil, nil, fmt.Errorf("data object %q has no %s column in its streams section, which this read path requires", o.path, streams.ColumnTypeShardBucket)
	}

	reader := streams.NewRowReader(section)
	defer func() {
		// Report a close failure only when nothing else failed, so the first error wins.
		if closeErr := reader.Close(); returnErr == nil {
			returnErr = closeErr
		}
	}()

	if err := reader.MatchStreams(slices.Values(want)); err != nil {
		return nil, nil, err
	}

	if shardBuckets != nil {
		if err := reader.SetPredicate(streams.ShardBucketRangeRowPredicate{From: uint64(shardBuckets.from), To: uint64(shardBuckets.to)}); err != nil {
			return nil, nil, err
		}
	}

	if err := reader.Open(ctx); err != nil {
		return nil, nil, err
	}

	if section.HasColumn(streams.ColumnTypeStartRow) {
		streamRowSpans = make([]logs.StreamRowSpan, 0, len(want))
	}

	buf := make([]streams.Stream, streamLabelsDecodeBatchSize)
	for {
		n, err := reader.Read(ctx, buf)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, nil, fmt.Errorf("reading streams of data object %q: %w", o.path, err)
		}
		for i := range buf[:n] {
			labelsByID[buf[i].ID] = buf[i].Labels
			if streamRowSpans != nil {
				streamRowSpans = append(streamRowSpans, logs.StreamRowSpan{StreamID: buf[i].ID, StartRow: buf[i].StartRow, Rows: int64(buf[i].Rows)})
			}
		}
		if n == 0 && errors.Is(err, io.EOF) {
			return labelsByID, streamRowSpans, nil
		}
	}
}

// openStreamsSection opens the tenant's streams section on the first call. Later calls return the
// same section until releaseStreamsSection runs. Concurrent calls share one open.
//
// It returns an error when the object holds no streams section for the tenant, or when the section
// does not open.
func (o *openObject) openStreamsSection(ctx context.Context) (*streams.Section, error) {
	if o.tenant.Streams == nil {
		return nil, fmt.Errorf("data object %q holds no streams section for the tenant", o.path)
	}

	o.streamsSectionMu.Lock()
	defer o.streamsSectionMu.Unlock()

	if o.streamsSection != nil {
		return o.streamsSection, nil
	}

	section, err := streams.Open(ctx, o.tenant.Streams)
	if err != nil {
		return nil, fmt.Errorf("opening streams section of data object %q: %w", o.path, err)
	}
	o.streamsSection = section
	return section, nil
}

// releaseStreamsSection drops the reference to the streams section. The next openStreamsSection
// call opens it again.
func (o *openObject) releaseStreamsSection() {
	o.streamsSectionMu.Lock()
	defer o.streamsSectionMu.Unlock()

	o.streamsSection = nil
}

// openLogsSections opens every logs section of the object, in section order. It opens sections the
// query does not read, because the row layout needs all of them.
//
// The uploader accepts only objects of one tenant, so the logs sections of the tenant are numbered
// from zero. It returns an error when a number is missing.
func (o *openObject) openLogsSections(ctx context.Context) ([]*logs.Section, error) {
	opened := make([]*logs.Section, len(o.tenant.Logs))

	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(openLogsSectionsConcurrency)
	for idx := range opened {
		group.Go(func() (err error) {
			defer o.recoverPanic(&err)

			opened[idx], err = o.openLogsSection(ctx, idx)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return opened, nil
}

// openLogsSection opens the tenant's logs section at the given logs-relative index. Every call
// returns a new section, and the openObject keeps no reference to it.
//
// An index the object does not hold is an error. The index comes from a metastore descriptor for
// this tenant, so an absent section means the index and the object disagree, and reading nothing
// would under-count the query without saying so.
//
// Safe for concurrent use.
func (o *openObject) openLogsSection(ctx context.Context, idx int) (*logs.Section, error) {
	descriptor, ok := o.tenant.Logs[idx]
	if !ok {
		return nil, fmt.Errorf("data object %q holds no logs section %d for the tenant", o.path, idx)
	}

	section, err := logs.Open(ctx, descriptor)
	if err != nil {
		return nil, fmt.Errorf("opening logs section %d of data object %q: %w", idx, o.path, err)
	}
	return section, nil
}

// recoverPanic sets *err to an error that holds the object path and the panic value, counts the
// panic in the panic metric, and logs the stack. err must point to the named error result of the
// deferring function.
//
// recoverPanic must be the deferred call itself, because recover works only there. An errgroup does
// not recover a panic, and an unrecovered panic on a goroutine ends the process.
func (o *openObject) recoverPanic(err *error) {
	if panicked := recover(); panicked != nil {
		util_server.RecordPanic()
		level.Error(util_log.Logger).Log(
			"msg", "panic planning the reads of a data object",
			"object", o.path,
			"panic", panicked,
			"stack", string(debug.Stack()),
		)
		*err = fmt.Errorf("planning the reads of data object %q: %v", o.path, panicked)
	}
}
