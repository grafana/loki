package dataobj

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/grafana/loki/v3/pkg/dataobj/bucketstat"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/filemd"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
	"github.com/grafana/loki/v3/pkg/xcap"
)

// errCannotCacheMetadata signals that extendedMetadataRegionEnd could not size a region to cache: it
// would exceed the cache's size limit, or a section's type or layout is invalid or overflows.
var errCannotCacheMetadata = errors.New("cannot cache data-object metadata region")

// logsSectionType is the type of the logs sections, without a version.
var logsSectionType = SectionType{Namespace: format.SectionNamespace, Kind: format.LogsSectionKind}

// minimumPrefetchBytes is the minimum number of bytes to prefetch before
// decoding.
const minimumPrefetchBytes int64 = 16 * 1024

type decoder struct {
	rr            rangeReader
	size          int64
	startOff      int64
	prefetchBytes int64

	prefetchedRangeReader rangeReader

	// rangesReader reads the ranges of the sections. It is never nil.
	rangesReader *rangeio.RangesReader

	// dataobjPath is the path of the object. The metadata cache and the metadata prefetcher use it to
	// identify the object.
	dataobjPath string

	// metadataCache, when set, serves the metadata region, or the entire object if it is tiny, so a warm
	// cache avoids re-reading it from object storage on every open.
	metadataCache MetadataCache

	// metadataPrefetcher, when set, serves the file metadata and the metadata that metadataPrefetchSet names.
	metadataPrefetcher  metadata.Prefetcher
	metadataPrefetchSet metadata.PrefetchSet

	// logger reports otherwise-invisible degradations, such as a cached metadata entry that does not
	// decode. FromBucket and FromReaderAt default it to a no-op logger, so it is never nil here.
	logger log.Logger
}

func (d *decoder) Metadata(ctx context.Context) (*filemd.Metadata, error) {
	// An empty path would collide every object onto one cache entry, so treat it as no cache.
	switch {
	case d.metadataPrefetcher != nil && d.dataobjPath != "":
		return d.metadataViaPrefetcher(ctx)
	case d.metadataCache != nil && d.dataobjPath != "":
		return d.metadataViaCache(ctx)
	}
	return d.metadataDirect(ctx)
}

// metadataViaPrefetcher decodes the file metadata from the ranges that the prefetcher returns, and
// keeps the ranges as the prefetched ranges of the decoder.
func (d *decoder) metadataViaPrefetcher(ctx context.Context) (*filemd.Metadata, error) {
	// Read directly when the prefetcher cannot serve the object or its ranges do not decode.
	res, err := d.metadataPrefetcher.Prefetch(ctx, metadata.PrefetchRequest{Path: d.dataobjPath, PrefetchSet: d.metadataPrefetchSet, Source: d.rr})
	if errors.Is(err, metadata.ErrNotPrefetchable) {
		// Log at debug level. The prefetcher counts these fallbacks, and an object that cannot be
		// prefetched falls back on every open.
		level.Debug(d.logger).Log("msg", "data-object metadata cannot be prefetched; reading directly", "key", d.dataobjPath, "err", err)
		return d.metadataDirect(ctx)
	}
	if err != nil {
		return nil, err
	}

	md, metadataSize, err := d.decodeHeaderAndFileMetadata(res.PrefetchedRanges[0].Data)
	if err != nil {
		level.Warn(d.logger).Log("msg", "prefetched data-object metadata did not decode; falling back to a direct read", "key", d.dataobjPath, "err", err)
		return d.metadataDirect(ctx)
	}

	d.setPrefetchedRanges(res.PrefetchedRanges)
	d.startOff = format.HeaderSize + int64(metadataSize)
	return md, nil
}

// metadataDirect reads and decodes the file metadata straight from the range reader. It keeps the
// whole prefetch buffer as the prefetched window, so an over-sized prefetch also serves the first data
// reads.
//
// It records these statistics in the xcap region of ctx:
//   - [metadata.StatMetadataRequestsToStorage]
//   - [metadata.StatMetadataBytesFromStorage]
func (d *decoder) metadataDirect(ctx context.Context) (*filemd.Metadata, error) {
	type result struct {
		md           *filemd.Metadata
		buf          []byte
		metadataSize uint64
	}

	// A read that the prefetcher does not send is an on demand read.
	res, err := xcap.RunIsolated(ctx, "direct_metadata",
		func(ctx context.Context) (result, error) {
			md, buf, metadataSize, err := d.fetchAndDecodeMetadata(ctx)
			return result{md, buf, metadataSize}, err
		},
		xcap.MergeDerived(
			xcap.Derive(metadata.StatMetadataRequestsToStorage, bucketstat.StatObjectRequestsGetRange),
			xcap.Derive(metadata.StatMetadataBytesFromStorage, bucketstat.StatObjectBytesDownloaded),
		))
	if err != nil {
		return nil, err
	}
	d.setPrefetchedBytes(0, res.buf)
	d.startOff = format.HeaderSize + int64(res.metadataSize)
	return res.md, nil
}

// metadataViaCache serves the metadata region from the cache (loading it on a miss), then decodes the
// file metadata from it. It prefetches whatever was cached, so a later read inside it is served from
// memory instead of a fresh read from object storage.
func (d *decoder) metadataViaCache(ctx context.Context) (*filemd.Metadata, error) {
	blob, err := d.metadataCache.GetOrLoadMetadataRegion(ctx, d.dataobjPath, d.fetchExtendedMetadataRegion)
	if err != nil {
		if errors.Is(err, errCannotCacheMetadata) {
			level.Warn(d.logger).Log("msg", "data-object metadata cannot be cached; reading directly", "key", d.dataobjPath, "err", err)
			return d.metadataDirect(ctx)
		}
		return nil, err
	}

	md, metadataSize, decodeErr := d.decodeHeaderAndFileMetadata(blob)
	if decodeErr != nil {
		level.Warn(d.logger).Log("msg", "cached data-object metadata region did not decode; falling back to a direct read",
			"key", d.dataobjPath, "blob_bytes", len(blob), "err", decodeErr)
		return d.metadataDirect(ctx)
	}

	d.setPrefetchedBytes(0, blob)
	d.startOff = format.HeaderSize + int64(metadataSize)
	return md, nil
}

// decodeHeaderAndFileMetadata decodes the header and the file metadata from blob, the first bytes of
// the object, and returns the file metadata size from the header (which the caller uses to compute
// startOff). A non-nil error means the blob is too short or does not decode, so the caller can fall
// back and report why.
func (d *decoder) decodeHeaderAndFileMetadata(blob []byte) (md *filemd.Metadata, metadataSize uint64, err error) {
	header, err := d.header(blob)
	if err != nil {
		return nil, 0, fmt.Errorf("scanning header: %w", err)
	}
	if uint64(len(blob)) < header.MetadataSize+format.HeaderSize {
		return nil, 0, fmt.Errorf("blob is shorter than the file metadata: have %d bytes, need at least %d", len(blob), header.MetadataSize+format.HeaderSize)
	}
	md, err = decodeFileMetadata(bytes.NewReader(blob[format.HeaderSize:]))
	if err != nil {
		return nil, 0, fmt.Errorf("decoding file metadata: %w", err)
	}
	return md, header.MetadataSize, nil
}

// fetchExtendedMetadataRegion reads the metadata region its caller should cache: the file metadata
// plus, per extendedMetadataRegionEnd, every non-logs section's own metadata. A tiny object is
// returned whole.
//
// extendedMetadataRegionEnd already wraps its own error in errCannotCacheMetadata, so metadataViaCache
// falls back to a direct read instead of failing the open.
func (d *decoder) fetchExtendedMetadataRegion(ctx context.Context) ([]byte, error) {
	md, buf, metadataSize, err := d.fetchAndDecodeMetadata(ctx)
	if err != nil {
		return nil, err
	}

	// MaxItemBytes is the cache backend's own size limit: asking upfront, before extending the region
	// with further reads or allocations, avoids doing that work for a region the backend would reject
	// anyway. MetadataCache guarantees a positive value, so there is nothing to default here.
	startOff := format.HeaderSize + int64(metadataSize)
	regionEnd, err := d.extendedMetadataRegionEnd(md, startOff, d.metadataCache.MaxItemBytes())
	if err != nil {
		return nil, err
	}

	// A read shorter than the prefetch window that ends with the trailer magic fetched the entire
	// object: it is tiny. Cache all of it, unless it exceeds MaxItemBytes. The metadata region alone
	// would send every section data read of a warm open back to object storage. That costs more than
	// no cache.
	//
	// The magic check rejects a truncated read, such as a connection that drops mid-body. Without it,
	// the cache would keep the truncated prefix, and every warm open would reuse it.
	//
	// Return a right-sized copy, not a slice of buf. The copy outlives buf, and a slice would pin its
	// larger backing array.
	bufLen := int64(len(buf))
	fetchedEntireObject := bufLen < d.effectivePrefetchBytes() && bytes.HasSuffix(buf, magic)
	if fetchedEntireObject && bufLen <= d.metadataCache.MaxItemBytes() {
		return bytes.Clone(buf), nil
	}

	if int64(len(buf)) >= regionEnd {
		return bytes.Clone(buf[:regionEnd]), nil
	}

	// The region exceeds the prefetch window; read only the missing tail and append it, instead of
	// re-reading the bytes buf already holds. If the file metadata itself also exceeded the prefetch
	// window, fetchAndDecodeMetadata already issued its own separate read for that; this tail read
	// adds to that read rather than replacing it.
	rc, err := d.rr.ReadRange(ctx, int64(len(buf)), regionEnd-int64(len(buf)))
	if err != nil {
		return nil, fmt.Errorf("reading metadata region: %w", err)
	}
	defer rc.Close()

	region := make([]byte, regionEnd)
	copy(region, buf)
	if _, err := io.ReadFull(rc, region[len(buf):]); err != nil {
		return nil, fmt.Errorf("reading metadata region: %w", err)
	}
	return region, nil
}

// extendedMetadataRegionEnd returns the end offset of the region to fetch and cache for md: startOff
// extended as far as possible, without exceeding maxBytes, to also cover non-logs sections' own
// metadata. A logs section's metadata is always excluded: it can grow arbitrarily large with schema
// width, which is exactly the cost this function exists to avoid caching.
//
// The dataobj layout this relies on (see encoder.Flush):
//
//	+--------+---------------+----------------------+------------------+-------+
//	| header | file metadata |   metadata regions   |   data regions   | magic |
//	+--------+---------------+----------------------+------------------+-------+
//	                         ^ startOff             ^ data regions begin
//	                         |----------------------|  extended up to maxBytes (non-logs sections only)
//
// Every section's metadata sits in one contiguous block, followed by every section's data in a
// second block. The returned end never reaches the data block, however large maxBytes is. A logs
// section's own metadata is never what grows the region, but it can still be included incidentally
// if it comes before an included non-logs section. Listing every non-logs section type in [WithPrioritySections] prevents this, because then all logs
// metadata follows all non-logs metadata. Objects built without that option can have logs metadata
// first.
//
// A non-logs section that alone would exceed maxBytes is skipped rather than aborting the whole
// extension, so the result is the largest offset achievable. This depends only on each section's own
// layout offset, not its position in md.Sections, because the file format does not require
// md.Sections to be in offset order.
//
// maxBytes also guards against a corrupt layout driving a huge allocation in fetchExtendedMetadataRegion.
// Only startOff itself exceeding maxBytes fails outright, since then nothing is left to cache, not
// even the file metadata.
func (d *decoder) extendedMetadataRegionEnd(md *filemd.Metadata, startOff, maxBytes int64) (int64, error) {
	if startOff > maxBytes {
		return 0, fmt.Errorf("%w: file metadata alone is %d bytes, exceeding the %d byte limit", errCannotCacheMetadata, startOff, maxBytes)
	}

	regionEnd := startOff

	for i, sec := range md.Sections {
		typ, err := getSectionType(md, sec)
		if err != nil {
			return 0, fmt.Errorf("%w: getting section %d type: %w", errCannotCacheMetadata, i, err)
		}
		if typ.Equals(logsSectionType) {
			// Its layout is skipped too, not just its contribution: since it is excluded regardless, a
			// corrupt layout here must not block caching every other section that does fit.
			continue
		}

		region := sec.GetLayout().GetMetadata()
		if region.GetOffset() > math.MaxInt64 || region.GetLength() > math.MaxInt64 {
			return 0, fmt.Errorf("%w: section %d metadata region is invalid: offset=%d length=%d", errCannotCacheMetadata, i, region.GetOffset(), region.GetLength())
		}

		end := startOff + int64(region.GetOffset()) + int64(region.GetLength())
		if end < startOff {
			return 0, fmt.Errorf("%w: section %d metadata region overflows: offset=%d length=%d", errCannotCacheMetadata, i, region.GetOffset(), region.GetLength())
		}

		if end <= maxBytes {
			regionEnd = max(regionEnd, end)
		}
	}

	return regionEnd, nil
}

// fetchAndDecodeMetadata reads the prefetch window from offset 0 and decodes the file metadata. It
// returns the decoded metadata, the buffer it read (starting at offset 0, so callers can reuse it as
// the prefetched window), and the file metadata size from the header.
func (d *decoder) fetchAndDecodeMetadata(ctx context.Context) (*filemd.Metadata, []byte, uint64, error) {
	prefetchBytes := d.effectivePrefetchBytes()

	// TODO(rfratto): If there was a Close method on [Object], we could use a
	// pool here to reduce allocations and return it to the pool when the object
	// is closed.
	buf := make([]byte, prefetchBytes)

	n, err := d.readFirstBytes(ctx, prefetchBytes, buf)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("reading first %d bytes: %w", prefetchBytes, err)
	}
	buf = buf[:n]

	header, err := d.header(buf)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("reading header: %w", err)
	}

	var md *filemd.Metadata
	if header.MetadataSize+format.HeaderSize <= uint64(len(buf)) {
		// Optimistic read was successful, so we can decode the metadata from
		// the buffer.
		md, err = decodeFileMetadata(bytes.NewReader(buf[format.HeaderSize:]))
		if err != nil {
			return nil, nil, 0, fmt.Errorf("decoding file metadata: %w", err)
		}
	} else {
		// Optimistic read was too small, so we need to read the metadata fully.
		rc, err := d.rr.ReadRange(ctx, format.HeaderSize, int64(header.MetadataSize))
		if err != nil {
			return nil, nil, 0, fmt.Errorf("getting metadata: %w", err)
		}
		defer rc.Close()

		md, err = decodeFileMetadata(bufio.NewReader(rc))
		if err != nil {
			return nil, nil, 0, fmt.Errorf("decoding file metadata: %w", err)
		}
	}

	return md, buf, header.MetadataSize, nil
}

func (d *decoder) readFirstBytes(ctx context.Context, readSize int64, buf []byte) (int, error) {
	rc, err := d.rr.ReadRange(ctx, 0, readSize)
	if err != nil {
		return 0, fmt.Errorf("reading data: %w", err)
	}
	defer rc.Close()

	// readSize may be bigger than the actual file, but we'll read as much as
	// possible and let the decoders decide if the file is missing data.
	n, err := io.ReadAtLeast(rc, buf, int(readSize))
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return n, err
	}
	return n, nil
}

func (d *decoder) objectSize(ctx context.Context) (int64, error) {
	if d.size == 0 {
		size, err := d.rr.Size(ctx)
		if err != nil {
			return 0, fmt.Errorf("reading size: %w", err)
		}
		d.size = size
	}
	return d.size, nil
}

type header struct {
	MetadataSize uint64
}

func (d *decoder) header(headData []byte) (header, error) {
	off := min(int64(len(headData)), format.HeaderSize)

	br := bytes.NewReader(headData[:off])

	metadataSize, err := decodeHeader(br)
	if err != nil {
		return header{}, fmt.Errorf("scanning header: %w", err)
	}

	return header{MetadataSize: uint64(metadataSize)}, nil
}

func (d *decoder) SectionReader(metadata *filemd.Metadata, section *filemd.SectionInfo, extensionData []byte) SectionReader {
	rr := d.rr
	if d.prefetchedRangeReader != nil {
		rr = d.prefetchedRangeReader
	}

	return &sectionReader{
		rr:  rr,
		md:  metadata,
		sec: section,

		startOff: d.startOff,

		extensionData: extensionData,
		rangesReader:  d.rangesReader,
	}
}

func (d *decoder) effectivePrefetchBytes() int64 {
	return max(minimumPrefetchBytes, d.prefetchBytes)
}

func (d *decoder) setPrefetchedBytes(offset int64, data []byte) {
	if len(data) == 0 {
		return
	}
	d.setPrefetchedRanges(metadata.PrefetchedRanges{{Offset: offset, Data: data}})
}

// setPrefetchedRanges serves reads inside ranges from memory. The ranges must be sorted by offset and
// must not overlap.
func (d *decoder) setPrefetchedRanges(ranges metadata.PrefetchedRanges) {
	if len(ranges) == 0 {
		return
	}
	d.prefetchedRangeReader = &prefetchedRangeReader{inner: d.rr, ranges: ranges, rangesReader: d.rangesReader}
}

var errMissingSectionType = errors.New("missing section type")

// getSectionType returns the [SectionType] for the given section.
func getSectionType(md *filemd.Metadata, section *filemd.SectionInfo) (SectionType, error) {
	if section.TypeRef == 0 || section.TypeRef >= uint32(len(md.Types)) {
		return SectionType{}, fmt.Errorf("%w: typeRef %d out of bounds [1, %d)", errMissingSectionType, section.TypeRef, len(md.Types))
	}

	rawType := md.Types[section.TypeRef]

	// The name reference is a pointer that decoding sets only when the field is in the bytes. A corrupt object can
	// leave it nil.
	nameRef := rawType.GetNameRef()
	if nameRef == nil {
		return SectionType{}, fmt.Errorf("%w: typeRef %d has no name reference", errMissingSectionType, section.TypeRef)
	}

	var (
		namespaceRef = nameRef.NamespaceRef
		kindRef      = nameRef.KindRef
	)

	// Validate the namespace and kind references.
	if namespaceRef == 0 || namespaceRef >= uint32(len(md.Dictionary)) {
		return SectionType{}, fmt.Errorf("%w: namespaceRef %d out of bounds [1, %d)", errMissingSectionType, namespaceRef, len(md.Dictionary))
	} else if kindRef == 0 || kindRef >= uint32(len(md.Dictionary)) {
		return SectionType{}, fmt.Errorf("%w: kindRef %d out of bounds [1, %d)", errMissingSectionType, kindRef, len(md.Dictionary))
	}

	return SectionType{
		Namespace: md.Dictionary[namespaceRef],
		Kind:      md.Dictionary[kindRef],
		Version:   rawType.Version,
	}, nil
}
