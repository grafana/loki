// Package dataobj holds utilities for working with data objects.
//
// Data objects are a container format for storing data intended to be
// retrieved from object storage. Each data object is composed of one or more
// "sections," each of which contains a specific type of data, such as logs
// stored in a columnar format.
//
// Sections are further split into two "regions": the section data and the
// section metadata. Section metadata is intended to be a lightweight payload
// per section (usually protobuf) which aids in reading smaller portions of the
// data region.
//
// Each section has a type indicating what kind of data was encoded in that
// section. A data object may have multiple sections of the same type.
//
// The dataobj package provides a low-level [Builder] interface for composing
// sections into a dataobj, and a [SectionReader] interface for reading encoded
// sections.
//
// Section implementations are stored in their own packages and provide
// higher-level utilities for writing and reading those sections. See
// [github.com/grafana/loki/v3/pkg/dataobj/sections/logs] for an example.
//
// # Creating a new section implementation
//
// To create a new section implementation:
//
//  1. Create a new package for your section.
//
//  2. Create a new [SectionType] for your section. Pick a combination of
//     namespace and kind that avoids collisions with other sections that may
//     be written to a file.
//
//  3. Create a "Builder" type which implmeents [SectionBuilder]. Your builder
//     type should have methods for buffering data to be appended. Encode buffered
//     data on a call to Flush.
//
//  4. Create higher-level reading APIs on top of [SectionReader], decoding the
//     data encoded from your builder.
//
// Then, callers can create an instance of your Builder and store it in a data
// object using [Builder.Append], and read it back using your higher-level
// APIs.
//
// While not required, it is typical for section packages to additionally
// implement:
//
//   - A package-level CheckSection function to check if a [Section] was built
//     with your package.
//
//   - A package-specific Section type that wraps [Section] to use in your
//     reading APIs.
//
//   - A function which returns the estimated size of something to be appended
//     to your builder, so callers can flush the section once it gets big enough.
//
//   - A method on your builder to report the estimated size of the section, both
//     before and after compression.
//
// ## Encoding and decoding
//
// There are no requirements on how to encode or decode a section, but there
// are recommendations:
//
//   - Use protobuf for representing the metadata of the section.
//
//   - Write section data so that it can be read in smaller units. For example,
//     columnar data is split into pages, each of which can be read
//     independently.
//
// [SectionReader]s cannot access data outside of their section. Calling
// DataRange with an offset of 0 reads data from the beginning of that
// section's data region, not from the start of the dataobj.
package dataobj

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/go-kit/log"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/filemd"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
	"github.com/grafana/loki/v3/pkg/xcap"
)

// An Object is a representation of a data object.
type Object struct {
	rr  rangeReader
	dec *decoder

	metadata *filemd.Metadata
	sections []*Section
	tenants  []string
}

// MetadataCache caches the metadata region of data objects, or the entire object if it is tiny, keyed
// by an opaque key. A key must name an object that never changes, so a cached entry never goes stale:
// do not cache a ToC. Implementations must be safe for concurrent use.
type MetadataCache interface {
	// GetOrLoadMetadataRegion returns the metadata region for key. On a miss it calls load, stores the
	// result, and returns it. Concurrent calls for the same key share one call of load. Only the load of
	// the call that starts the shared work runs. A load error is returned unchanged, or wrapped with %w,
	// so a caller can still match a sentinel in it via errors.Is.
	//
	// The key must uniquely identify the object across whatever scope a single cache instance is shared
	// over. A bucket-relative path is enough as long as one cache instance serves one bucket. A caller
	// that shares one instance more broadly, across buckets or tenants whose paths can collide, must add
	// that scope to the key.
	//
	// The returned slice is read-only and may be shared between concurrent callers (calls that share a
	// result get the same backing array). Callers may retain it but must not mutate it; clone first to
	// modify.
	GetOrLoadMetadataRegion(ctx context.Context, key string, load func(ctx context.Context) ([]byte, error)) ([]byte, error)

	// MaxItemBytes returns the largest region the underlying backend will store. It must always be
	// positive. An implementation with no limit returns math.MaxInt64, and the decoder then does not
	// bound the region that it reads for an item.
	MaxItemBytes() int64
}

// OpenOption customizes how an Object is opened.
type OpenOption func(*openOptions)

type openOptions struct {
	metadataCache       MetadataCache
	metadataPrefetcher  metadata.Prefetcher
	metadataPrefetchSet metadata.PrefetchSet
	logger              log.Logger
	rangesReader        *rangeio.RangesReader
}

// newOpenOptions applies opts on top of the default ranges reader.
func newOpenOptions(opts []OpenOption) openOptions {
	o := openOptions{rangesReader: rangeio.DefaultRangesReader()}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// WithRangesReader reads the object, and the ranges of its sections, with rangesReader. Objects that
// share a rangesReader share its buffer pool.
//
// Without this option, the object reads with [rangeio.DefaultRangesReader], which has no buffer pool.
// rangesReader must not be nil.
func WithRangesReader(rangesReader *rangeio.RangesReader) OpenOption {
	return func(o *openOptions) { o.rangesReader = rangesReader }
}

// WithMetadataPrefetcher serves the object's metadata through prefetcher, which returns the
// metadata that the prefetch set reads.
//
// When the prefetcher serves the object, the open does not read the head window of prefetchBytes. A
// read of metadata outside the prefetched ranges goes to object storage.
func WithMetadataPrefetcher(prefetcher metadata.Prefetcher, prefetchSet metadata.PrefetchSet) OpenOption {
	return func(o *openOptions) { o.metadataPrefetcher, o.metadataPrefetchSet = prefetcher, prefetchSet }
}

// WithMetadataCache serves the object's metadata region through the cache instead of reading it from
// object storage on every open. A tiny object is cached whole.
//
// On the cached path, the prefetched window becomes exactly the cached region, not prefetchBytes. A
// caller that also relies on prefetchBytes to warm overlapping section reads should account for that
// before enabling the cache.
func WithMetadataCache(cache MetadataCache) OpenOption {
	// normalizeNilCache collapses a typed-nil MetadataCache to a true nil interface value.
	normalizeNilCache := func(cache MetadataCache) MetadataCache {
		if cache == nil {
			return nil
		}
		v := reflect.ValueOf(cache)
		switch v.Kind() {
		case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
			if v.IsNil() {
				return nil
			}
		}
		return cache
	}

	return func(o *openOptions) { o.metadataCache = normalizeNilCache(cache) }
}

// WithLogger reports otherwise-invisible degradations of the metadata cache and the metadata
// prefetcher: an entry that does not decode, or metadata that cannot be cached or prefetched. The
// default is to report nothing.
func WithLogger(logger log.Logger) OpenOption {
	return func(o *openOptions) { o.logger = logger }
}

// FromBucket opens an Object from the given storage bucket and path.
// FromBucket returns an error if the metadata of the Object cannot be read or
// if the provided ctx times out.
//
// Every object-store request the Object makes records its statistics in the
// [xcap.Region] of the context passed to the call that makes it. See
// [NewInstrumentedBucketReader].
func FromBucket(ctx context.Context, bucket objstore.BucketReader, path string, prefetchBytes int64, opts ...OpenOption) (*Object, error) {
	o := newOpenOptions(opts)
	if o.logger == nil {
		o.logger = log.NewNopLogger()
	}

	rr := &bucketRangeReader{bucket: NewInstrumentedBucketReader(bucket), path: path, rangesReader: o.rangesReader}

	dec := &decoder{rr: rr, rangesReader: o.rangesReader, prefetchBytes: prefetchBytes, metadataCache: o.metadataCache, metadataPrefetcher: o.metadataPrefetcher, metadataPrefetchSet: o.metadataPrefetchSet, dataobjPath: path, logger: o.logger}
	obj := &Object{rr: rr, dec: dec}
	if err := obj.init(ctx); err != nil {
		return nil, err
	}

	opened := StatObjectsOpenedUncompacted
	if isCompacted(obj, path) {
		opened = StatObjectsOpenedCompacted
	}
	xcap.RegionFromContext(ctx).Record(opened.Observe(1))

	return obj, nil
}

// isCompacted reports whether the object at path counts as compacted. The compaction in the file
// metadata decides. An object without one comes from an older version. Of those, only the
// compactor wrote into a tenant directory, so the key decides.
func isCompacted(obj *Object, path string) bool {
	if sizeLeveled, ok := obj.SizeLeveledCompaction(); ok {
		return sizeLeveled.Level > 0
	}
	_, rest, found := strings.Cut(path, "/")
	return found && strings.HasPrefix(rest, tenantsSegment)
}

// FromReaderAt opens an Object from the given ReaderAt. The size argument
// specifies the size of the data object in bytes. FromReaderAt returns an
// error if the metadata of the Object cannot be read.
//
// Only [WithRangesReader] applies to FromReaderAt. The other options serve
// objects that live in a bucket.
func FromReaderAt(r io.ReaderAt, size int64, opts ...OpenOption) (*Object, error) {
	o := newOpenOptions(opts)
	rr := &readerAtRangeReader{size: size, r: r, rangesReader: o.rangesReader}
	dec := &decoder{rr: rr, size: size, rangesReader: o.rangesReader, logger: log.NewNopLogger()}
	obj := &Object{rr: rr, dec: dec}
	if err := obj.init(context.Background()); err != nil {
		return nil, err
	}
	return obj, nil
}

func (o *Object) init(ctx context.Context) error {
	metadata, err := o.dec.Metadata(ctx)
	if err != nil {
		return fmt.Errorf("reading metadata: %w", err)
	}

	sections := make([]*Section, 0, len(metadata.Sections))
	tenants := make(map[string]struct{})

	for i, sec := range metadata.Sections {
		typ, err := getSectionType(metadata, sec)
		if err != nil {
			return fmt.Errorf("getting section %d type: %w", i, err)
		}

		tenant := metadata.Dictionary[sec.TenantRef]
		sections = append(sections, &Section{
			Type:   typ,
			Reader: o.dec.SectionReader(metadata, sec, sec.ExtensionData),
			Tenant: tenant,
		})
		tenants[tenant] = struct{}{}
	}

	o.metadata = metadata
	o.sections = sections
	o.tenants = make([]string, 0, len(tenants))
	for tenant := range tenants {
		o.tenants = append(o.tenants, tenant)
	}

	return nil
}

// Size returns the size of the data object in bytes.
func (o *Object) Size() int64 {
	// By the time Size is called, objectSize would already be using a cached
	// value (by opening the object). The call shouldn't fail, since if
	// we couldn't retrieve the size, the open would've already failed and not
	// returned an object.
	sz, err := o.dec.objectSize(context.Background())
	if err != nil {
		panic(err)
	}
	return sz
}

// Sections returns the list of sections available in the Object. The slice of
// returned sections must not be mutated.
func (o *Object) Sections() Sections { return o.sections }

// Tenants returns the list of tenant that have sections in the Object. The slice of
// returned tenants must not be mutated.
//
// Data objects are expected to hold a single tenant. Prefer [Object.Tenant],
// which returns an error otherwise.
func (o *Object) Tenants() []string { return o.tenants }

var ErrNotSingleTenant = fmt.Errorf("data object must hold exactly one tenant")

// Tenant returns the tenant of the object.
func (o *Object) Tenant() (string, error) {
	tenants := o.tenants
	if len(tenants) != 1 || tenants[0] == "" {
		return "", fmt.Errorf("%w: tenants %q", ErrNotSingleTenant, tenants)
	}
	return tenants[0], nil
}

// Revision returns the revision that the writer of o set with
// [Builder.SetRevision]. It returns 0 for an object without a revision,
// including every object that an older version wrote.
func (o *Object) Revision() uint64 {
	return o.metadata.GetRevision()
}

// SizeLeveledCompaction returns where the size-leveled compaction strategy
// placed the object. Level 0 means that no compaction placed the object.
//
// The bool is false when the object has no size-leveled record. Objects that
// an older version wrote and objects that another strategy placed have none.
func (o *Object) SizeLeveledCompaction() (SizeLeveledCompaction, bool) {
	sizeLeveled := o.metadata.GetCompaction().GetSizeLeveled()
	if sizeLeveled == nil {
		return SizeLeveledCompaction{}, false
	}
	return SizeLeveledCompaction{Level: sizeLeveled.Level}, true
}

// Reader returns a reader for the entire raw data object.
func (o *Object) Reader(ctx context.Context) (io.ReadCloser, error) {
	return o.rr.Read(ctx)
}
