// Package objtest builds a data-object storage directory for testing: a bucket holding logs
// objects, the index objects that describe them, and the tables of contents a
// [metastore.Metastore] resolves through.
//
// Reach for objtest when a test needs section resolution to work, because the metastore, the
// section indexes and the stream IDs are all real.
//
// Reach for [github.com/grafana/loki/v3/pkg/dataobj/fixtures] instead when a test only needs one
// object with a hand-laid section and no bucket. That is cheaper and lets the test state every
// row.
package objtest

import (
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"github.com/thanos-io/objstore/providers/filesystem"

	"github.com/grafana/loki/v3/pkg/dataobj"
	compactionv2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	"github.com/grafana/loki/v3/pkg/dataobj/index"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/dataobj/uploader"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// Tenant is the tenant a [Builder] stores logs for. A Builder holds one tenant
// because the index Calculator accepts only single-tenant objects.
const Tenant = "objtest"

// defaultObjectsPerIndex is the most logs objects that one index covers, unless
// [WithObjectsPerIndex] sets another count.
const defaultObjectsPerIndex = 16

// Option customizes a [Builder].
type Option func(*builderOptions)

type builderOptions struct {
	targetSectionSize flagext.Bytes
	targetPageSize    flagext.Bytes
	targetObjectSize  flagext.Bytes
	bufferSize        flagext.Bytes
	maxPageRows       int
	objectsPerIndex   int
	overrides         logsobj.TenantOverrides
	compactedLayout   bool
}

// WithCompactedLayout stores every logs object and every index object under the keys the compactor
// uses. A query then counts them as compacted objects. The default keys are the ones the builders
// use.
func WithCompactedLayout() Option {
	return func(o *builderOptions) { o.compactedLayout = true }
}

// WithTargetSectionSize targets the uncompressed data one logs section holds, so a small value
// forces an object to hold several logs sections. Overflow goes to a new section rather than
// being refused, which is why it is a target and not a limit.
//
// Zero keeps the builder's default, which is large enough that a test's worth of logs lands in
// one section.
func WithTargetSectionSize(size flagext.Bytes) Option {
	return func(o *builderOptions) { o.targetSectionSize = size }
}

// WithTargetPageSize targets the uncompressed data one encoded page holds. Zero keeps the
// builder's default.
func WithTargetPageSize(size flagext.Bytes) Option {
	return func(o *builderOptions) { o.targetPageSize = size }
}

// WithTargetObjectSize targets the compressed, encoded data one object holds before Append
// flushes it and starts a new one, so a small value splits a corpus across many objects instead
// of the few the builder's default otherwise produces. Zero keeps the builder's default.
func WithTargetObjectSize(size flagext.Bytes) Option {
	return func(o *builderOptions) { o.targetObjectSize = size }
}

// WithBufferSize sets the size of the buffer the builder accumulates encoded data in before
// flushing it. Zero keeps the builder's default.
func WithBufferSize(size flagext.Bytes) Option {
	return func(o *builderOptions) { o.bufferSize = size }
}

// WithMaxPageRows caps the row count of an encoded page. Zero keeps the builder's default.
func WithMaxPageRows(rows int) Option {
	return func(o *builderOptions) { o.maxPageRows = rows }
}

// WithObjectsPerIndex sets the most logs objects that one index covers. [Builder.Close] starts a
// new index when the current one reaches this count, or when the next object has another layout.
// A small value splits a corpus across several index objects. Zero keeps the default of 16.
func WithObjectsPerIndex(objects int) Option {
	return func(o *builderOptions) { o.objectsPerIndex = objects }
}

// WithTenantOverrides sets the per-tenant settings that the logs builder reads for [Tenant]: the
// sort schema and the shard layout. The default is [logsobj.NoTenantOverrides]: no schema labels
// and the default shard layout.
//
// The builder reads the settings once for each object, at the first append to it. A change applies
// to the objects that start after it. The object in progress keeps its layout.
func WithTenantOverrides(overrides logsobj.TenantOverrides) Option {
	return func(o *builderOptions) { o.overrides = overrides }
}

// Builder is a bucket holding logs data objects and index data objects. Append logs with
// [Builder.Append], then call [Builder.Close] to write the indexes that make them resolvable.
type Builder struct {
	t      testing.TB // Test associated with the store
	dir    string     // Actual directory holding data
	logger log.Logger

	dirty  bool // Whether there's any pending data to flush.
	closed bool // Whether Close has written the indexes.

	compactedLayout                     bool // Whether objects use the keys of the compactor.
	objectsPerIndex                     int  // The most logs objects that one index covers.
	builderConfig                       logsobj.BuilderBaseConfig
	uploader                            *uploader.Uploader
	bucket, indexBucket                 objstore.Bucket
	logsBuilder                         *logsobj.Builder
	logsMetastoreToc, indexMetastoreToc *metastore.TableOfContentsWriter
}

// NewBuilder creates a builder that can be used for accumulating logs.
func NewBuilder(t testing.TB, opts ...Option) *Builder {
	options := builderOptions{overrides: logsobj.NoTenantOverrides{}, objectsPerIndex: defaultObjectsPerIndex}
	for _, opt := range opts {
		opt(&options)
	}
	if options.objectsPerIndex == 0 {
		options.objectsPerIndex = defaultObjectsPerIndex
	}
	require.Positive(t, options.objectsPerIndex, "WithObjectsPerIndex needs zero or a positive count")

	logger := log.NewNopLogger()

	dir := t.TempDir()

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "tocs"), 0700), "could not create object toc directory")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, metastore.IndexStoragePrefix, "tocs"), 0700), "could not create index toc directory")

	bucket, err := filesystem.NewBucket(dir)
	require.NoError(t, err, "expected to be able to create bucket")

	var builderConfig logsobj.BuilderBaseConfig
	_ = builderConfig.TargetPageSize.Set("1MB")
	_ = builderConfig.TargetObjectSize.Set("512MB")
	_ = builderConfig.BufferSize.Set("128MB")
	_ = builderConfig.TargetSectionSize.Set("512MB")
	builderConfig.RegisterFlagsWithPrefix("", flag.NewFlagSet("", flag.PanicOnError)) // Acquire the remaining defaults
	if options.targetSectionSize > 0 {
		builderConfig.TargetSectionSize = options.targetSectionSize
	}
	if options.targetPageSize > 0 {
		builderConfig.TargetPageSize = options.targetPageSize
	}
	if options.targetObjectSize > 0 {
		builderConfig.TargetObjectSize = options.targetObjectSize
	}
	if options.bufferSize > 0 {
		builderConfig.BufferSize = options.bufferSize
	}
	if options.maxPageRows > 0 {
		builderConfig.MaxPageRows = options.maxPageRows
	}

	logsBuilder, err := logsobj.NewBuilder(Tenant, builderConfig, nil, logsobj.NewBuilderMetrics(), log.NewNopLogger(), options.overrides)
	require.NoError(t, err, "expected to be able to create logs builder")

	indexWriterBucket := metastore.NewIndexBucket(bucket)
	logsMetastoreToc := newTableOfContentsWriter(bucket, logger)
	indexMetastoreToc := newTableOfContentsWriter(indexWriterBucket, logger)

	return &Builder{
		t:      t,
		dir:    dir,
		logger: logger,

		compactedLayout:   options.compactedLayout,
		objectsPerIndex:   options.objectsPerIndex,
		builderConfig:     builderConfig,
		uploader:          uploader.New(uploader.Config{SHAPrefixSize: 2}, bucket, logger),
		bucket:            bucket,
		indexBucket:       indexWriterBucket,
		logsBuilder:       logsBuilder,
		logsMetastoreToc:  logsMetastoreToc,
		indexMetastoreToc: indexMetastoreToc,
	}
}

// Append appends the given streams to the builder for [Tenant].
func (b *Builder) Append(ctx context.Context, streams ...logproto.Stream) {
	require.False(b.t, b.closed, "append before Close: logs appended afterwards reach no index, so a query would not see them")

	for _, stream := range streams {
		if b.logsBuilder.IsFull() {
			require.NoError(b.t, b.flush(ctx), "failed to flush logs builder")
		}

		require.NoError(b.t, b.logsBuilder.Append(stream, time.Now()), "failed to append stream")

		b.dirty = true
	}
}

// Flush writes the buffered logs as one object, so the streams appended after it land in a
// different object. It does nothing when nothing is buffered.
func (b *Builder) Flush(ctx context.Context) {
	require.False(b.t, b.closed, "flush before Close: an object written afterwards reaches no index")
	require.NoError(b.t, b.flush(ctx), "failed to flush logs builder")
}

// flush flushes any pending data in the logs builder and writes a logs
// metastore entry.
func (b *Builder) flush(ctx context.Context) error {
	if !b.dirty {
		// Nothing to do.
		return nil
	}

	timeRange := b.logsBuilder.TimeRange()

	obj, closer, err := b.logsBuilder.FlushAndSort(context.Background())
	if err != nil {
		return fmt.Errorf("flushing builder: %w", err)
	}
	defer closer.Close()

	// Upload the logs object.
	var path string
	if b.compactedLayout {
		path, err = uploadCompacted(ctx, b.bucket, obj, compactionv2.CompactedLogObjectPath)
	} else {
		path, err = b.uploader.Upload(ctx, obj)
	}
	if err != nil {
		return fmt.Errorf("uploading logs object: %w", err)
	}

	if err := writeTableOfContentsEntries(ctx, b.logsMetastoreToc, path, []dataobj.TimeRange{timeRange}); err != nil {
		return fmt.Errorf("updating metastore: %w", err)
	}

	b.logsBuilder.Reset()
	b.dirty = false
	return nil
}

// Close flushes all remaining data and writes the indexes that make it resolvable. It does
// nothing on a second call: indexing twice would register every section again and a query would
// then count every row twice.
func (b *Builder) Close() {
	if b.closed {
		return
	}
	require.NoError(b.t, b.flush(b.t.Context()), "must be able to flush logs builder")
	require.NoError(b.t, b.buildIndex(b.t.Context()), "must be able to close logs builder")
	b.closed = true
}

func (b *Builder) buildIndex(ctx context.Context) error {
	indexBuilder, err := indexobj.NewBuilder(Tenant, b.builderConfig, nil, indexobj.NewBuilderMetrics(nil), nil, dataobj.Uncompacted)
	if err != nil {
		return fmt.Errorf("creating logs builder: %w", err)
	}

	calculator := index.NewCalculator(indexBuilder, index.NewCalculatorMetrics(nil))

	var (
		count int

		// pending counts the objects in the calculator that no flushed index covers yet.
		// pendingLayout is their layout. It has no meaning when pending is 0.
		pending       int
		pendingLayout streams.Layout
	)
	err = b.bucket.Iter(ctx, "", func(name string) error {
		if !strings.Contains(name, "objects") {
			return nil
		}

		reader, err := dataobj.FromBucket(ctx, b.bucket, name, 0)
		if err != nil {
			return fmt.Errorf("reading object: %w", err)
		}

		layout, err := streamsLayout(ctx, reader)
		if err != nil {
			return fmt.Errorf("reading layout of object %s: %w", name, err)
		}

		// The calculator rejects an index that mixes layouts, so flush before the first object of a
		// new layout.
		if pending > 0 && !layout.Equal(pendingLayout) {
			if err := b.flushAndUpload(ctx, calculator); err != nil {
				return fmt.Errorf("flushing and uploading index: %w", err)
			}
			pending = 0
		}

		if err := calculator.Calculate(ctx, b.logger, reader, name); err != nil {
			return fmt.Errorf("calculating index: %w", err)
		}

		count++
		pending++
		pendingLayout = layout
		if pending < b.objectsPerIndex {
			// Stop early if we haven't accumulated enough objects yet.
			return nil
		}

		if err := b.flushAndUpload(ctx, calculator); err != nil {
			return fmt.Errorf("flushing and uploading index: %w", err)
		}
		pending = 0
		return nil
	}, objstore.WithRecursiveIter())
	if err != nil {
		return fmt.Errorf("iterating over objects: %w", err)
	}

	if count == 0 {
		// Without an index no query resolves anything, which a test would read as an empty
		// result rather than as a missing fixture.
		return fmt.Errorf("no logs object found to index: append logs before calling Close")
	}
	if pending > 0 {
		if err := b.flushAndUpload(ctx, calculator); err != nil {
			return fmt.Errorf("failed to flush and upload index: %w", err)
		}
	}
	return nil
}

// streamsLayout returns the layout that the streams section of [Tenant] records in obj. It returns
// an error if obj has no such section or the section records no layout.
func streamsLayout(ctx context.Context, obj *dataobj.Object) (streams.Layout, error) {
	for _, section := range obj.Sections().Filter(streams.CheckSection) {
		if section.Tenant != Tenant {
			continue
		}
		opened, err := streams.Open(ctx, section)
		if err != nil {
			return streams.Layout{}, fmt.Errorf("opening streams section: %w", err)
		}
		layout, ok, err := opened.Layout()
		if err != nil {
			return streams.Layout{}, fmt.Errorf("reading streams layout: %w", err)
		}
		if !ok {
			return streams.Layout{}, fmt.Errorf("streams section records no layout")
		}
		return layout, nil
	}
	return streams.Layout{}, fmt.Errorf("object holds no streams section for tenant %s", Tenant)
}

func (b *Builder) flushAndUpload(ctx context.Context, calculator *index.Calculator) error {
	obj, closer, timeRange, err := calculator.Flush()
	if err != nil {
		return fmt.Errorf("failed to flush index: %w", err)
	}
	defer closer.Close()

	var key string
	if b.compactedLayout {
		key, err = compactedKey(ctx, obj, compactionv2.CompactedIndexPath)
	} else {
		key, err = index.ObjectKey(ctx, obj)
	}
	if err != nil {
		return fmt.Errorf("failed to create object key: %w", err)
	}

	reader, err := obj.Reader(ctx)
	if err != nil {
		return fmt.Errorf("failed to create reader for index object: %w", err)
	}
	defer reader.Close()

	if err := b.indexBucket.Upload(ctx, key, reader); err != nil {
		return fmt.Errorf("failed to upload index: %w", err)
	} else if err := writeTableOfContentsEntries(ctx, b.indexMetastoreToc, key, []dataobj.TimeRange{timeRange}); err != nil {
		return fmt.Errorf("failed to update metastore: %w", err)
	}

	calculator.Reset()
	return nil
}

// compactedKey returns the key that the compactor gives obj. The compactor names an object by its
// tenant and its content, so name reads the whole object.
func compactedKey(ctx context.Context, obj *dataobj.Object, name func(tenant string, r io.Reader) (string, error)) (string, error) {
	reader, err := obj.Reader(ctx)
	if err != nil {
		return "", err
	}
	defer reader.Close()

	return name(Tenant, reader)
}

// uploadCompacted stores obj in bucket under its compacted key and returns the key.
func uploadCompacted(ctx context.Context, bucket objstore.Bucket, obj *dataobj.Object, name func(tenant string, r io.Reader) (string, error)) (string, error) {
	key, err := compactedKey(ctx, obj, name)
	if err != nil {
		return "", err
	}

	reader, err := obj.Reader(ctx)
	if err != nil {
		return "", err
	}
	defer reader.Close()

	return key, bucket.Upload(ctx, key, reader)
}

// Location holds information about where objects for a [Builder] are stored.
// Location can be used to read data from a builder.
type Location struct {
	Bucket      objstore.Bucket // Bucket where all data is stored.
	IndexPrefix string          // Prefix for index objects in the Bucket.
}

// Location returns the location of index for b so they can be read. Data is not
// guaranteed to exist in the location until calling [Builder.Close].
func (b *Builder) Location() Location {
	return Location{
		Bucket:      b.bucket,
		IndexPrefix: metastore.IndexStoragePrefix,
	}
}

// Metastore returns a metastore that resolves the builder's objects. Call it after
// [Builder.Close], which writes the indexes it reads.
func (b *Builder) Metastore() *metastore.ObjectMetastore {
	require.True(b.t, b.closed, "call Close before Metastore: without the indexes it resolves nothing and a query returns an empty result")

	return metastore.NewObjectMetastore(
		b.bucket,
		metastore.Config{},
		b.logger,
		nil,
	)
}

// writeTableOfContentsEntries records the object at path in the ToC of every tenant in
// timeRanges, for every window each time range overlaps.
func writeTableOfContentsEntries(ctx context.Context, toc *metastore.TableOfContentsWriter, path string, timeRanges []dataobj.TimeRange) error {
	for _, tr := range timeRanges {
		for window := tr.MinTime.UTC().Truncate(metastore.MetastoreWindowSize); !window.After(tr.MaxTime); window = window.Add(metastore.MetastoreWindowSize) {
			// WriteEntry accepts an entry of one window only, so we write 1 entry for each window
			start, end := tr.MinTime, tr.MaxTime
			if start.Before(window) {
				start = window
			}
			if lastInstant := window.Add(metastore.MetastoreWindowSize - time.Nanosecond); end.After(lastInstant) {
				end = lastInstant
			}
			if err := toc.WriteEntry(ctx, tr.Tenant, metastore.TableOfContentsEntry{
				Path:      path,
				StartTime: start,
				EndTime:   end,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// newTableOfContentsWriter returns a ToC writer for bucket with the default
// configs. It does not register the writer's metrics.
func newTableOfContentsWriter(bucket objstore.Bucket, logger log.Logger) *metastore.TableOfContentsWriter {
	return metastore.NewTableOfContentsWriter(
		bucket,
		metastore.DefaultTocWriterBackoffConfig,
		metastore.DefaultTocBuilderConfig,
		logger,
		metastore.NewTocWriterMetrics(nil),
		indexobj.NewBuilderMetrics(nil),
	)
}

// MetadataRegionEnd returns where the metadata regions of all sections of the data object at path end:
// the size of the header and the file metadata, plus the metadata of every section. The object holds
// no section data before that offset.
//
// It reads the object through the public API of package dataobj, so a test can use the result as the
// expected end of the metadata region of an object, without trusting the code under test.
func MetadataRegionEnd(t testing.TB, bucket objstore.BucketReader, path string) int64 {
	t.Helper()

	opened, err := dataobj.FromBucket(t.Context(), bucket, path, 0)
	require.NoError(t, err)

	// The header holds the size of the file metadata after the magic.
	rc, err := bucket.GetRange(t.Context(), path, int64(len(format.FileMagic)), format.HeaderSize-int64(len(format.FileMagic)))
	require.NoError(t, err)
	defer func() { require.NoError(t, rc.Close()) }()
	var size [format.HeaderSize - len(format.FileMagic)]byte
	_, err = io.ReadFull(rc, size[:])
	require.NoError(t, err)

	end := format.HeaderSize + int64(binary.LittleEndian.Uint32(size[:]))
	for _, sec := range opened.Sections() {
		end += sec.Reader.MetadataSize()
	}
	return end
}
