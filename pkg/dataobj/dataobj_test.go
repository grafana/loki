package dataobj_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"io"
	"testing"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
	"github.com/grafana/loki/v3/pkg/util/test"
	"github.com/grafana/loki/v3/pkg/xcap"
	"github.com/grafana/loki/v3/pkg/xcap/xcaptest"
)

var (
	logsSectionType     = dataobj.SectionType{Namespace: "github.com/grafana/loki", Kind: "logs"}
	streamsSectionType  = dataobj.SectionType{Namespace: "github.com/grafana/loki", Kind: "streams"}
	pointersSectionType = dataobj.SectionType{Namespace: "github.com/grafana/loki", Kind: "pointers"}
)

func TestFromBucket(t *testing.T) {
	// upload builds an object with one section and stores it at key. The builder options decide
	// whether the file metadata records a compaction.
	upload := func(t *testing.T, bucket objstore.Bucket, key string, opts ...dataobj.BuilderOption) {
		t.Helper()
		builder := dataobj.NewBuilder(nil, opts...)
		require.NoError(t, builder.Append(fakeSectionBuilder{SectionType: logsSectionType}))
		obj, closer, err := builder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		reader, err := obj.Reader(t.Context())
		require.NoError(t, err)
		defer reader.Close()
		require.NoError(t, bucket.Upload(t.Context(), key, reader))
	}
	compacted := dataobj.WithSizeLeveledCompaction(dataobj.SizeLeveledCompaction{Level: 1})
	level0 := dataobj.WithSizeLeveledCompaction(dataobj.Uncompacted)

	for name, tc := range map[string]struct {
		key                          string
		opts                         []dataobj.BuilderOption
		wantCompacted, wantUncompact int64
	}{
		"counts an object that records a compaction as compacted":                            {opts: []dataobj.BuilderOption{compacted}, wantCompacted: 1},
		"counts an object that records level 0 as uncompacted":                               {opts: []dataobj.BuilderOption{level0}, wantUncompact: 1},
		"counts an object without a compaction outside a tenant directory as uncompacted":    {key: "objects/aa/x", wantUncompact: 1},
		"counts an object without a compaction in a tenant directory as compacted":           {wantCompacted: 1},
		"counts an object that records a compaction outside a tenant directory as compacted": {key: "objects/aa/x", opts: []dataobj.BuilderOption{compacted}, wantCompacted: 1},
	} {
		t.Run(name, func(t *testing.T) {
			key := cmp.Or(tc.key, "objects/tenants/a/aa/x")
			bucket := objstore.NewInMemBucket()
			upload(t, bucket, key, tc.opts...)
			ctx, recorded := xcaptest.NewRegion(t)

			_, err := dataobj.FromBucket(ctx, bucket, key, 0)
			require.NoError(t, err)

			require.Equal(t, tc.wantCompacted, recorded(dataobj.StatObjectsOpenedCompacted))
			require.Equal(t, tc.wantUncompact, recorded(dataobj.StatObjectsOpenedUncompacted))
		})
	}
}

func TestFromBucket_RangesReader(t *testing.T) {
	raw := buildObject(t, sectionSpec{typ: logsSectionType, meta: []byte("meta"), data: []byte("data")})
	bucket := objstore.NewInMemBucket()
	require.NoError(t, bucket.Upload(t.Context(), "obj", bytes.NewReader(raw)))

	t.Run("the sections of the object read with the ranges reader of the option", func(t *testing.T) {
		rangesReader := rangeio.NewRangesReader(rangeio.DefaultConfig())

		obj, err := dataobj.FromBucket(t.Context(), bucket, "obj", 0, dataobj.WithRangesReader(rangesReader))

		require.NoError(t, err)
		require.Same(t, rangesReader, obj.Sections()[0].Reader.RangesReader())
	})

	t.Run("the sections of the object read with no buffer pool when the option is missing", func(t *testing.T) {
		obj, err := dataobj.FromBucket(t.Context(), bucket, "obj", 0)

		require.NoError(t, err)
		require.Nil(t, obj.Sections()[0].Reader.RangesReader().Config().BufferPool)
	})
}

func TestFromReaderAt_RangesReader(t *testing.T) {
	raw := buildObject(t, sectionSpec{typ: logsSectionType, meta: []byte("meta"), data: []byte("data")})

	t.Run("the sections of the object read with the ranges reader of the option", func(t *testing.T) {
		rangesReader := rangeio.NewRangesReader(rangeio.DefaultConfig())

		obj, err := dataobj.FromReaderAt(bytes.NewReader(raw), int64(len(raw)), dataobj.WithRangesReader(rangesReader))

		require.NoError(t, err)
		require.Same(t, rangesReader, obj.Sections()[0].Reader.RangesReader())
	})

	t.Run("the sections of the object read with no buffer pool when the option is missing", func(t *testing.T) {
		obj, err := dataobj.FromReaderAt(bytes.NewReader(raw), int64(len(raw)))

		require.NoError(t, err)
		require.Nil(t, obj.Sections()[0].Reader.RangesReader().Config().BufferPool)
	})
}

func TestFromBucket_MetadataCache(t *testing.T) {
	// dataBeyondPrefetchWindow exceeds the minimum prefetch window, so an object with this much data is
	// not tiny.
	const dataBeyondPrefetchWindow = 32 * 1024

	t.Run("a cold open populates the cache and a warm open serves entirely from it", func(t *testing.T) {
		ctx := context.Background()
		raw := buildObject(t, sectionSpec{typ: streamsSectionType, meta: []byte("streams-meta"), data: []byte("streams-data")})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		metadataCache := newMetadataCache(cache.NewMockCache(), 0)
		t.Cleanup(metadataCache.Stop)

		coldCtx, coldRecorded := xcaptest.NewRegion(t)
		_, err := dataobj.FromBucket(coldCtx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Positive(t, cb.getRanges.Load(), "the cold open reads from object storage")
		require.Equal(t, metadataStats{
			cacheRequests:   1,
			fromStorage:     int64(len(raw)),
			storageRequests: cb.getRanges.Load(),
		}, recordedMetadataStats(coldRecorded), "the cold open looks up the cache, and loads the whole small object")

		cb.reset()
		warmCtx, warmRecorded := xcaptest.NewRegion(t)
		obj, err := dataobj.FromBucket(warmCtx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Zero(t, cb.getRanges.Load(), "the warm open is served entirely from the cache")
		require.Equal(t, metadataStats{cacheRequests: 1, fromCache: int64(len(raw))}, recordedMetadataStats(warmRecorded))

		sec := obj.Sections()[0]
		gotMeta, stats := readMetadataWithStats(t, sec.Reader)
		require.Equal(t, []byte("streams-meta"), gotMeta)
		require.Equal(t, metadataStats{}, stats)
	})

	t.Run("an object that fits in the prefetch window is cached whole, so a warm open reads no data from object storage", func(t *testing.T) {
		ctx := t.Context()
		raw := buildObject(t, sectionSpec{typ: streamsSectionType, meta: []byte("streams-meta"), data: []byte("streams-data")})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, 0)
		t.Cleanup(metadataCache.Stop)

		_, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Equal(t, raw, onlyCachedBlob(t, memoryCache))

		cb.reset()
		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		sec := obj.Sections()[0]
		gotData := readAll(t, func() (io.ReadCloser, error) {
			return sec.Reader.DataRange(ctx, dataobj.RelativeByteRange{Offset: 0, Length: sec.Reader.DataSize()})
		})
		require.Zero(t, cb.getRanges.Load())
		require.Equal(t, []byte("streams-data"), gotData)
	})

	t.Run("an object larger than the prefetch window keeps section data out of the cache", func(t *testing.T) {
		ctx := t.Context()
		data := bytes.Repeat([]byte("d"), dataBeyondPrefetchWindow)
		raw := buildObject(t, sectionSpec{typ: streamsSectionType, meta: []byte("streams-meta"), data: data})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, 0)
		t.Cleanup(metadataCache.Stop)

		_, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Less(t, len(onlyCachedBlob(t, memoryCache)), len(raw))

		cb.reset()
		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		sec := obj.Sections()[0]
		gotData := readAll(t, func() (io.ReadCloser, error) {
			return sec.Reader.DataRange(ctx, dataobj.RelativeByteRange{Offset: 0, Length: sec.Reader.DataSize()})
		})
		require.Positive(t, cb.getRanges.Load())
		require.Equal(t, data, gotData)
	})

	t.Run("a first read cut short before the end of the object is not cached as the whole object", func(t *testing.T) {
		ctx := t.Context()
		raw := buildObject(t, sectionSpec{typ: streamsSectionType, meta: []byte("streams-meta"), data: []byte("streams-data")})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, 0)
		t.Cleanup(metadataCache.Stop)

		_, err := dataobj.FromBucket(ctx, &truncatedHeadBucket{Bucket: inmem, limit: 12}, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)

		cb := &countingBucket{Bucket: inmem}
		logger := &test.CapturingLogger{}
		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache), dataobj.WithLogger(logger))
		require.NoError(t, err)
		require.Empty(t, logger.Entries(), "the cached region decodes, so the open does not fall back to a direct read")

		sec := obj.Sections()[0]
		gotMeta, stats := readMetadataWithStats(t, sec.Reader)
		require.Zero(t, cb.getRanges.Load(), "the warm open serves the section metadata from the cache")
		require.Equal(t, []byte("streams-meta"), gotMeta)
		require.Equal(t, metadataStats{}, stats)
	})

	t.Run("a cached open decodes the same sections tenants and data as an uncached open", func(t *testing.T) {
		ctx := context.Background()
		raw := buildObject(t,
			sectionSpec{typ: logsSectionType, meta: []byte("meta-0"), data: []byte("data-0")},
			sectionSpec{typ: streamsSectionType, meta: []byte("meta-1"), data: []byte("data-1")},
		)

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))

		direct, err := dataobj.FromBucket(ctx, inmem, "obj", 0)
		require.NoError(t, err)

		metadataCache := newMetadataCache(cache.NewMockCache(), 0)
		t.Cleanup(metadataCache.Stop)

		_, err = dataobj.FromBucket(ctx, inmem, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		cached, err := dataobj.FromBucket(ctx, inmem, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)

		require.Equal(t, len(direct.Sections()), len(cached.Sections()))
		require.Equal(t, direct.Tenants(), cached.Tenants())
		for i := range direct.Sections() {
			require.Equal(t, direct.Sections()[i].Type, cached.Sections()[i].Type)
			require.Equal(t, direct.Sections()[i].Tenant, cached.Sections()[i].Tenant)

			wantData := readAll(t, func() (io.ReadCloser, error) {
				return direct.Sections()[i].Reader.DataRange(ctx, dataobj.RelativeByteRange{Offset: 0, Length: direct.Sections()[i].Reader.DataSize()})
			})
			gotData := readAll(t, func() (io.ReadCloser, error) {
				return cached.Sections()[i].Reader.DataRange(ctx, dataobj.RelativeByteRange{Offset: 0, Length: cached.Sections()[i].Reader.DataSize()})
			})
			require.Equal(t, wantData, gotData)
		}
	})

	t.Run("an object with a logs section appended after the streams section caches the streams section metadata but not the logs section metadata", func(t *testing.T) {
		ctx := context.Background()
		bigLogsMeta := bytes.Repeat([]byte("m"), 20*1024) // exceeds the 16 KiB minimum prefetch
		raw := buildObject(t,
			sectionSpec{typ: streamsSectionType, meta: []byte("streams-meta"), data: []byte("streams-data")},
			sectionSpec{typ: logsSectionType, meta: bigLogsMeta, data: []byte("logs-data")},
		)

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, 0)
		t.Cleanup(metadataCache.Stop)

		_, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Less(t, len(onlyCachedBlob(t, memoryCache)), 20*1024, "the cached region excludes the logs section's metadata")
		require.Less(t, len(onlyCachedBlob(t, memoryCache)), len(raw))

		cb.reset()
		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Zero(t, cb.getRanges.Load(), "opening from the metadata cache reads nothing from object storage")

		streamsSec := sectionByKind(t, obj.Sections(), "streams")
		logsSec := sectionByKind(t, obj.Sections(), "logs")

		streamsMeta, streamsStats := readMetadataWithStats(t, streamsSec.Reader)
		require.Zero(t, cb.getRanges.Load(), "streams metadata is served from the cached region")
		require.Equal(t, []byte("streams-meta"), streamsMeta)
		require.Equal(t, metadataStats{}, streamsStats)

		logsMeta, logsStats := readMetadataWithStats(t, logsSec.Reader)
		require.Positive(t, cb.getRanges.Load(), "logs metadata is outside the cached region and falls through to storage")
		require.Equal(t, bigLogsMeta, logsMeta)
		require.Equal(t, metadataStats{fromStorage: int64(len(logsMeta)), storageRequests: cb.getRanges.Load()}, logsStats)
	})

	t.Run("an object with a logs section appended before the streams section caches both sections' metadata", func(t *testing.T) {
		ctx := context.Background()
		logsMeta := bytes.Repeat([]byte("m"), 20*1024)
		streamsMeta := []byte("streams-meta")
		raw := buildObject(t,
			sectionSpec{typ: logsSectionType, meta: logsMeta, data: []byte("logs-data")},
			sectionSpec{typ: streamsSectionType, meta: streamsMeta, data: []byte("streams-data")},
		)

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, 0)
		t.Cleanup(metadataCache.Stop)

		_, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Greater(t, len(onlyCachedBlob(t, memoryCache)), len(logsMeta), "the cutoff must span past the logs section to reach the streams section's metadata")

		cb.reset()
		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Zero(t, cb.getRanges.Load())

		logsSec := sectionByKind(t, obj.Sections(), "logs")
		gotLogsMeta, logsStats := readMetadataWithStats(t, logsSec.Reader)
		require.Zero(t, cb.getRanges.Load(), "the logs metadata is served from the cached region too, since the region has to span past it anyway")
		require.Equal(t, logsMeta, gotLogsMeta)
		require.Equal(t, metadataStats{}, logsStats)

		streamsSec := sectionByKind(t, obj.Sections(), "streams")
		gotStreamsMeta, streamsStats := readMetadataWithStats(t, streamsSec.Reader)
		require.Zero(t, cb.getRanges.Load(), "the streams metadata is served from the cached region even though it is appended after the logs section")
		require.Equal(t, streamsMeta, gotStreamsMeta)
		require.Equal(t, metadataStats{}, streamsStats)
	})

	t.Run("an object with only a logs section caches just the file metadata", func(t *testing.T) {
		ctx := context.Background()
		logsMeta := []byte("logs-meta")
		raw := buildObject(t, sectionSpec{typ: logsSectionType, meta: logsMeta, data: bytes.Repeat([]byte("d"), dataBeyondPrefetchWindow)})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, 0)
		t.Cleanup(metadataCache.Stop)

		_, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Less(t, len(onlyCachedBlob(t, memoryCache)), len(raw), "the cached region excludes the only section's metadata")

		cb.reset()
		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Zero(t, cb.getRanges.Load())

		sec := obj.Sections()[0]
		gotMeta, stats := readMetadataWithStats(t, sec.Reader)
		require.Positive(t, cb.getRanges.Load(), "the only section is a logs section, so its metadata always falls through")
		require.Equal(t, logsMeta, gotMeta)
		require.Equal(t, metadataStats{fromStorage: int64(len(gotMeta)), storageRequests: cb.getRanges.Load()}, stats)
	})

	t.Run("an object with logs sections appended before and after the streams section caches up to the streams section metadata but not the last logs section's metadata", func(t *testing.T) {
		ctx := context.Background()
		streamsMeta := []byte("streams-meta")
		lastLogsMeta := bytes.Repeat([]byte("b"), 8*1024)
		raw := buildObject(t,
			sectionSpec{typ: logsSectionType, meta: bytes.Repeat([]byte("a"), 8*1024), data: []byte("logs-data-1")},
			sectionSpec{typ: streamsSectionType, meta: streamsMeta, data: []byte("streams-data")},
			sectionSpec{typ: logsSectionType, meta: lastLogsMeta, data: []byte("logs-data-2")},
		)

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, 0)
		t.Cleanup(metadataCache.Stop)

		_, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Greater(t, len(onlyCachedBlob(t, memoryCache)), 8*1024, "the cutoff must span past the first logs section to reach the streams section's metadata")
		require.Less(t, len(onlyCachedBlob(t, memoryCache)), len(raw), "the cutoff must not include the last logs section's metadata")

		cb.reset()
		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Zero(t, cb.getRanges.Load())

		streamsSec := sectionByKind(t, obj.Sections(), "streams")
		gotStreamsMeta, streamsStats := readMetadataWithStats(t, streamsSec.Reader)
		require.Zero(t, cb.getRanges.Load(), "the streams metadata is served from the cached region despite sitting between two logs sections")
		require.Equal(t, streamsMeta, gotStreamsMeta)
		require.Equal(t, metadataStats{}, streamsStats)

		// obj.Sections()[2], not sectionByKind, since there are two logs sections and this must be the
		// last one specifically: a bug that special-cases only the first logs section it sees would
		// wrongly include this one's metadata in the cached region too.
		lastLogsSec := obj.Sections()[2]
		gotLastLogsMeta, lastLogsStats := readMetadataWithStats(t, lastLogsSec.Reader)
		require.Positive(t, cb.getRanges.Load(), "the last logs section's metadata is outside the cached region and falls through to storage")
		require.Equal(t, lastLogsMeta, gotLastLogsMeta)
		require.Equal(t, metadataStats{fromStorage: int64(len(gotLastLogsMeta)), storageRequests: cb.getRanges.Load()}, lastLogsStats)
	})

	t.Run("a cached region larger than the prefetch window is completed with an exact read of the missing tail", func(t *testing.T) {
		ctx := context.Background()
		bigMeta := bytes.Repeat([]byte("m"), 20*1024) // exceeds the 16 KiB minimum prefetch
		raw := buildObject(t,
			sectionSpec{typ: streamsSectionType, meta: []byte("streams-meta"), data: []byte("streams-data")},
			sectionSpec{typ: pointersSectionType, meta: bigMeta, data: []byte("pointers-data")},
		)

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, 0)
		t.Cleanup(metadataCache.Stop)

		coldCtx, coldRecorded := xcaptest.NewRegion(t)
		_, err := dataobj.FromBucket(coldCtx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		cachedBlob := onlyCachedBlob(t, memoryCache)
		require.Greater(t, len(cachedBlob), 16*1024, "the cached region exceeds the optimistic prefetch window")
		require.GreaterOrEqual(t, cb.getRanges.Load(), int64(2), "an oversized region needs the optimistic prefetch plus an exact read of the missing tail")
		// Reading only the missing tail (not re-reading the prefetched bytes) means the total bytes
		// requested equals the cached region exactly, not the region plus a second full-length read.
		require.Equal(t, int64(len(cachedBlob)), cb.rangeBytes.Load(), "the miss must not re-read bytes the prefetch already holds")

		require.Equal(t, metadataStats{
			cacheRequests:   1,
			fromStorage:     int64(len(cachedBlob)),
			storageRequests: cb.getRanges.Load(),
		}, recordedMetadataStats(coldRecorded), "the cold open counts the head read and the read of the missing tail")

		cb.reset()
		warmCtx, warmRecorded := xcaptest.NewRegion(t)
		obj, err := dataobj.FromBucket(warmCtx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Zero(t, cb.getRanges.Load(), "a cache hit still reads nothing from object storage")
		require.Equal(t, metadataStats{cacheRequests: 1, fromCache: int64(len(cachedBlob))}, recordedMetadataStats(warmRecorded))

		pointersSec := sectionByKind(t, obj.Sections(), "pointers")
		gotMeta, stats := readMetadataWithStats(t, pointersSec.Reader)
		require.Zero(t, cb.getRanges.Load())
		require.Equal(t, bigMeta, gotMeta)
		require.Equal(t, metadataStats{}, stats)
	})

	// maxItemBytes is a custom limit, not the unlimited value of a zero, so this also proves MaxItemBytes
	// is genuinely plumbed through fetchExtendedMetadataRegion.
	t.Run("a metadata region above the cache size cap still caches the file metadata but not the oversized section's metadata", func(t *testing.T) {
		ctx := context.Background()
		const maxItemBytes = 4096
		oversizedMeta := bytes.Repeat([]byte("m"), maxItemBytes+1) // just over maxItemBytes
		raw := buildObject(t, sectionSpec{typ: pointersSectionType, meta: oversizedMeta, data: []byte("data")})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, maxItemBytes)
		t.Cleanup(metadataCache.Stop)
		logger := &test.CapturingLogger{}

		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache), dataobj.WithLogger(logger))
		require.NoError(t, err)
		require.Empty(t, logger.Entries(), "caching only the file metadata is not a degradation, so nothing is logged")
		require.Len(t, obj.Sections(), 1)
		require.Less(t, len(onlyCachedBlob(t, memoryCache)), len(oversizedMeta), "the section's oversized metadata must never be part of the cached blob")
		require.Equal(t, int64(1), cb.getRanges.Load(), "caching the file metadata costs a single optimistic prefetch")

		cb.reset()
		reopened, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.NoError(t, err)
		require.Zero(t, cb.getRanges.Load(), "the second open is served entirely from the cached file metadata")

		sec := reopened.Sections()[0]
		gotMeta, stats := readMetadataWithStats(t, sec.Reader)
		require.Positive(t, cb.getRanges.Load(), "the section's own metadata is outside the cached region and falls through to storage")
		require.Equal(t, oversizedMeta, gotMeta, "section metadata round-trips through the direct read")
		require.Equal(t, metadataStats{fromStorage: int64(len(gotMeta)), storageRequests: cb.getRanges.Load()}, stats, "one counted request must be one request to the bucket")
	})

	// extendedMetadataRegionEnd's cap bounds the absolute region end, not a size relative to startOff.
	// startOff is itself derived from the object's header, which decodeFileMetadata's self-delimiting
	// protobuf parse never validates against the header's claimed size — so a corrupted header inflates
	// startOff without affecting decoding. A cap checked only against regionEnd-startOff would miss
	// this entirely and let fetchExtendedMetadataRegion attempt an allocation sized by the corrupted value.
	//
	// The object must exceed the prefetch window: a smaller one's tail read fails on EOF for an
	// unrelated reason (the object is simply too short), which would let this test pass even under the
	// exact bug it targets. The two file-metadata reads below (1 optimistic prefetch, 1 full read of
	// the corruptly large declared size) happen twice — once for the failed cache attempt, once for the
	// fallback's direct read — and the getRanges assertion pins that neither ever attempts a tail read
	// or allocation sized by the corrupted value.
	t.Run("a corrupted header that inflates the region end still falls back to a direct read instead of failing", func(t *testing.T) {
		ctx := context.Background()
		bigMeta := bytes.Repeat([]byte("m"), 20*1024) // exceeds the 16 KiB minimum prefetch
		raw := buildObject(t,
			sectionSpec{typ: streamsSectionType, meta: []byte("streams-meta"), data: []byte("streams-data")},
			sectionSpec{typ: pointersSectionType, meta: bigMeta, data: []byte("pointers-data")},
		)

		corrupted := append([]byte{}, raw...)
		binary.LittleEndian.PutUint32(corrupted[4:8], 128<<20) // claims 128 MiB of file metadata

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(corrupted)))
		cb := &countingBucket{Bucket: inmem}
		memoryCache := cache.NewMockCache()
		// The item limit stops the open from reading the region that the header claims. Without a limit,
		// the open tries to read 128 MiB and fails, and it does not fall back to a direct read.
		metadataCache := newMetadataCache(memoryCache, 8<<20)
		t.Cleanup(metadataCache.Stop)
		logger := &test.CapturingLogger{}

		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache), dataobj.WithLogger(logger))
		require.NoError(t, err, "a corrupted header must degrade to a direct read, not fail the open")
		require.Empty(t, memoryCache.GetInternal(), "a region derived from a corrupted header must never be cached")
		require.Len(t, logger.Entries(), 1, "the fallback logs exactly once")
		require.Contains(t, logger.Entries()[0], "data-object metadata cannot be cached; reading directly")
		require.Equal(t, int64(4), cb.getRanges.Load(),
			"1 optimistic prefetch + 1 full read of the corruptly large declared size, for both the failed cache attempt and the fallback's direct read")
		require.Len(t, obj.Sections(), 2)
	})

	t.Run("an object truncated shorter than its section layout claims fails the cached open", func(t *testing.T) {
		ctx := context.Background()
		bigMeta := bytes.Repeat([]byte("m"), 20*1024) // forces the exact-range tail read in fetchExtendedMetadataRegion
		raw := buildObject(t,
			sectionSpec{typ: streamsSectionType, meta: []byte("streams-meta"), data: []byte("streams-data")},
			sectionSpec{typ: pointersSectionType, meta: bigMeta, data: []byte("pointers-data")},
		)
		truncated := raw[:len(raw)/2]

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(truncated)))
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, 0)
		t.Cleanup(metadataCache.Stop)

		_, err := dataobj.FromBucket(ctx, inmem, "obj", 0)
		require.NoError(t, err, "sanity: the uncached path only needs the file metadata, which survives the truncation")

		_, err = dataobj.FromBucket(ctx, inmem, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.Error(t, err, "the tail read past the file metadata fails on the truncated object, and a read failure never falls back")
		require.Empty(t, memoryCache.GetInternal(), "a failed load must not be cached")
	})

	t.Run("a load error from object storage fails the open and leaves nothing cached", func(t *testing.T) {
		ctx := context.Background()
		wantErr := errors.New("object storage unavailable")
		bucket := &failingBucket{err: wantErr}
		memoryCache := cache.NewMockCache()
		metadataCache := newMetadataCache(memoryCache, 0)
		t.Cleanup(metadataCache.Stop)

		_, err := dataobj.FromBucket(ctx, bucket, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.Error(t, err)
		require.ErrorIs(t, err, wantErr)
		require.Empty(t, memoryCache.GetInternal(), "a failed load must not poison the cache")
	})

	t.Run("a read failure fetching the file metadata during the cache-triggered load fails the open outright", func(t *testing.T) {
		ctx := context.Background()
		raw := buildObject(t, sectionSpec{typ: streamsSectionType, meta: []byte("streams-meta"), data: []byte("streams-data")})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		wantErr := errors.New("read failure")
		bucket := &flakyBucket{Bucket: inmem, err: wantErr}
		bucket.remaining.Store(1) // only the cache-triggered load's own read fails; a retry would succeed
		metadataCache := newMetadataCache(cache.NewMockCache(), 0)
		t.Cleanup(metadataCache.Stop)

		_, err := dataobj.FromBucket(ctx, bucket, "obj", 0, dataobj.WithMetadataCache(metadataCache))
		require.Error(t, err, "fetchAndDecodeMetadata reads the same bytes on both paths, so this must not fall back and retry")
		require.ErrorIs(t, err, wantErr)
	})

	t.Run("a corrupt cached entry falls back to a direct read and is logged", func(t *testing.T) {
		ctx := context.Background()
		raw := buildObject(t,
			sectionSpec{typ: logsSectionType, meta: []byte("meta-0"), data: []byte("data-0")},
			sectionSpec{typ: streamsSectionType, meta: []byte("meta-1"), data: []byte("data-1")},
		)

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		metadataCache := newMetadataCache(cache.NewMockCache(), 0)
		t.Cleanup(metadataCache.Stop)
		// A corrupt cached entry for the object (not a valid data-object header).
		seedCache(ctx, t, metadataCache, "obj", []byte("garbage-not-a-dataobj-header"))
		logger := &test.CapturingLogger{}

		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache), dataobj.WithLogger(logger))
		require.NoError(t, err, "a corrupt cached entry falls back to a direct read instead of failing")
		require.Len(t, obj.Sections(), 2)
		require.Positive(t, cb.getRanges.Load(), "the fallback reads from object storage")
		require.Len(t, logger.Entries(), 1, "the fallback logs exactly once")
		require.Contains(t, logger.Entries()[0], "cached data-object metadata region did not decode; falling back to a direct read")
		require.Contains(t, logger.Entries()[0], "obj", "the log identifies which key was affected")

		sec := obj.Sections()[0]
		got := readAll(t, func() (io.ReadCloser, error) {
			return sec.Reader.DataRange(ctx, dataobj.RelativeByteRange{Offset: 0, Length: sec.Reader.DataSize()})
		})
		require.Equal(t, []byte("data-0"), got)
	})

	t.Run("a cached entry truncated before its declared metadata length falls back to a direct read", func(t *testing.T) {
		ctx := context.Background()
		raw := buildObject(t, sectionSpec{typ: logsSectionType, meta: []byte("meta-0"), data: []byte("data-0")})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		metadataCache := newMetadataCache(cache.NewMockCache(), 0)
		t.Cleanup(metadataCache.Stop)
		// Real magic and a real, correctly encoded metadataSize field, but the blob stops well short of
		// that declared length.
		truncatedBlob := append([]byte{}, raw[:12]...)
		seedCache(ctx, t, metadataCache, "obj", truncatedBlob)
		logger := &test.CapturingLogger{}

		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache), dataobj.WithLogger(logger))
		require.NoError(t, err, "a truncated cached entry falls back to a direct read instead of failing")
		require.Positive(t, cb.getRanges.Load(), "the fallback reads from object storage")
		require.Len(t, logger.Entries(), 1)
		require.Contains(t, logger.Entries()[0], "cached data-object metadata region did not decode; falling back to a direct read")
		require.Len(t, obj.Sections(), 1)
	})

	t.Run("a cached entry whose payload is not valid protobuf falls back to a direct read", func(t *testing.T) {
		ctx := context.Background()
		raw := buildObject(t, sectionSpec{typ: logsSectionType, meta: []byte("meta-0"), data: []byte("data-0")})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))
		cb := &countingBucket{Bucket: inmem}
		metadataCache := newMetadataCache(cache.NewMockCache(), 0)
		t.Cleanup(metadataCache.Stop)
		// Real magic, a header claiming a 4-byte file metadata that the blob's length does satisfy, but
		// those 4 bytes (all varint continuation bits set, no terminator) are not a valid encoded message.
		badBlob := append([]byte{}, raw[:8]...)
		binary.LittleEndian.PutUint32(badBlob[4:8], 4)
		badBlob = append(badBlob, 0xFF, 0xFF, 0xFF, 0xFF)
		seedCache(ctx, t, metadataCache, "obj", badBlob)
		logger := &test.CapturingLogger{}

		obj, err := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataCache(metadataCache), dataobj.WithLogger(logger))
		require.NoError(t, err, "a cached entry with an invalid payload falls back to a direct read instead of failing")
		require.Positive(t, cb.getRanges.Load(), "the fallback reads from object storage")
		require.Len(t, logger.Entries(), 1)
		require.Contains(t, logger.Entries()[0], "cached data-object metadata region did not decode; falling back to a direct read")
		require.Len(t, obj.Sections(), 1)
	})

	t.Run("passing a nil MetadataCache interface behaves the same as omitting the option", func(t *testing.T) {
		ctx := context.Background()
		raw := buildObject(t, sectionSpec{typ: logsSectionType, meta: []byte("meta-0"), data: []byte("data-0")})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))

		noOption, err := dataobj.FromBucket(ctx, inmem, "obj", 0)
		require.NoError(t, err)
		nilCache, err := dataobj.FromBucket(ctx, inmem, "obj", 0, dataobj.WithMetadataCache(nil))
		require.NoError(t, err)

		require.Equal(t, len(noOption.Sections()), len(nilCache.Sections()))
		sec := noOption.Sections()[0]
		nilSec := nilCache.Sections()[0]
		require.Equal(t, readAll(t, func() (io.ReadCloser, error) {
			return sec.Reader.DataRange(ctx, dataobj.RelativeByteRange{Offset: 0, Length: sec.Reader.DataSize()})
		}),
			readAll(t, func() (io.ReadCloser, error) {
				return nilSec.Reader.DataRange(ctx, dataobj.RelativeByteRange{Offset: 0, Length: nilSec.Reader.DataSize()})
			}))
	})

	t.Run("passing a typed nil concrete cache behaves the same as omitting the option", func(t *testing.T) {
		ctx := context.Background()
		raw := buildObject(t, sectionSpec{typ: logsSectionType, meta: []byte("meta-0"), data: []byte("data-0")})

		inmem := objstore.NewInMemBucket()
		require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))

		noOption, err := dataobj.FromBucket(ctx, inmem, "obj", 0)
		require.NoError(t, err)

		// typedNil is *metadata.Cache, the real concrete type callers pass, not a test-only
		// stand-in: this proves WithMetadataCache's typed-nil normalization covers it specifically,
		// rather than panicking on first use the way a direct method call on it would.
		var typedNil *metadata.Cache
		typedNilCache, err := dataobj.FromBucket(ctx, inmem, "obj", 0, dataobj.WithMetadataCache(typedNil))
		require.NoError(t, err)

		require.Equal(t, len(noOption.Sections()), len(typedNilCache.Sections()))
		sec := noOption.Sections()[0]
		typedNilSec := typedNilCache.Sections()[0]
		require.Equal(t, readAll(t, func() (io.ReadCloser, error) {
			return sec.Reader.DataRange(ctx, dataobj.RelativeByteRange{Offset: 0, Length: sec.Reader.DataSize()})
		}),
			readAll(t, func() (io.ReadCloser, error) {
				return typedNilSec.Reader.DataRange(ctx, dataobj.RelativeByteRange{Offset: 0, Length: typedNilSec.Reader.DataSize()})
			}))
	})
}

func TestFromBucket_MetadataPrefetcher(t *testing.T) {
	var (
		ctx   = t.Context()
		raw   = buildObject(t, sectionSpec{typ: streamsSectionType, meta: []byte("streams-meta"), data: []byte("streams-data")})
		inmem = objstore.NewInMemBucket()
	)

	require.NoError(t, inmem.Upload(ctx, "obj", bytes.NewReader(raw)))

	// newPrefetcher returns a prefetcher that keeps its items in backend, and that remembers its last
	// request and response.
	newPrefetcher := func(t *testing.T, backend cache.Cache) *spyPrefetcher {
		t.Helper()

		var cfg metadata.PrefetcherConfig
		cfg.RegisterFlagsWithPrefix("prefetcher.", flag.NewFlagSet("test", flag.PanicOnError))
		p, err := metadata.NewCachedPrefetcher(backend, 0, cfg, nil, nil)
		require.NoError(t, err)
		t.Cleanup(p.Stop)
		return &spyPrefetcher{Prefetcher: p}
	}

	// open opens the object in bucket through prefetcher, and returns the metadata of its section and
	// the number of reads it made to the object storage.
	open := func(ctx context.Context, t *testing.T, bucket objstore.Bucket, prefetcher metadata.Prefetcher) (meta []byte, reads int64, openErr error) {
		t.Helper()

		cb := &countingBucket{Bucket: bucket}
		obj, openErr := dataobj.FromBucket(ctx, cb, "obj", 0, dataobj.WithMetadataPrefetcher(prefetcher, metadata.PrefetchSet{}))
		if openErr != nil {
			return nil, cb.getRanges.Load(), openErr
		}

		sec := obj.Sections()[0]
		meta = readMetadata(ctx, t, sec.Reader)
		return meta, cb.getRanges.Load(), nil
	}

	t.Run("reads the metadata directly when the prefetcher cannot prefetch the object", func(t *testing.T) {
		ctx, recorded := xcaptest.NewRegion(t)
		prefetcher := newPrefetcher(t, unavailableCache{cache.NewMockCache()})

		meta, reads, err := open(ctx, t, inmem, prefetcher)

		require.NoError(t, err)
		require.Positive(t, reads)
		require.Equal(t, []byte("streams-meta"), meta)
		require.Equal(t, metadataStats{
			prefetchCacheRequests: 1,
			fromStorage:           int64(len(raw)),
			storageRequests:       1,
		}, recordedMetadataStats(recorded), "the failed lookup of the prefetcher counts, and the direct read of the head holds the whole small object")
	})

	t.Run("reads the metadata directly when the prefetched ranges do not decode", func(t *testing.T) {
		garbage := prefetcherFunc(func(context.Context, metadata.PrefetchRequest) (metadata.PrefetchResponse, error) {
			return metadata.PrefetchResponse{PrefetchedRanges: metadata.PrefetchedRanges{{Offset: 0, Data: []byte("not a data object")}}}, nil
		})
		ctx, recorded := xcaptest.NewRegion(t)

		meta, reads, err := open(ctx, t, inmem, garbage)

		require.NoError(t, err)
		require.Positive(t, reads)
		require.Equal(t, []byte("streams-meta"), meta)
		require.Equal(t, metadataStats{
			fromStorage:     int64(len(raw)),
			storageRequests: 1,
		}, recordedMetadataStats(recorded), "the direct read of the head holds the whole small object")
	})

	t.Run("serves the metadata from the prefetched ranges without a read", func(t *testing.T) {
		prefetcher := newPrefetcher(t, cache.NewMockCache())

		// The first open reads the metadata from object storage and writes it to the cache.
		coldCtx, coldRecorded := xcaptest.NewRegion(t)
		_, coldReads, err := open(coldCtx, t, inmem, prefetcher)
		require.NoError(t, err)
		require.Equal(t, int64(1), coldReads)

		cold := recordedMetadataStats(coldRecorded)
		cold.prefetchCacheRequests, cold.prefetchFromCache = 0, 0 // The loader reads the cache and object storage at once. The cache read can run after the region store, so a cold open counts one or two lookups, and none or all of the region bytes.
		require.Equal(t, metadataStats{
			prefetchFromStorage:     int64(len(raw)),
			prefetchStorageRequests: 1,
		}, cold, "the load downloads the whole small object, and the response holds a part of it")

		ctx, recorded := xcaptest.NewRegion(t)

		meta, reads, err := open(ctx, t, inmem, prefetcher)

		require.NoError(t, err)
		require.Zero(t, reads)
		require.Equal(t, []byte("streams-meta"), meta)
		require.Equal(t, metadataStats{
			prefetchFromCache:     prefetcher.res.PrefetchedRanges.DataBytes(),
			prefetchCacheRequests: 1,
		}, recordedMetadataStats(recorded))
	})

	t.Run("asks the prefetcher for the object path and the prefetch set, with a reader of the object", func(t *testing.T) {
		wantSet := metadata.PrefetchSet{Message: true, MetadataNames: []string{"trace_id"}}
		prefetcher := newPrefetcher(t, cache.NewMockCache())
		openCtx, recorded := xcaptest.NewRegion(t)

		_, err := dataobj.FromBucket(openCtx, &countingBucket{Bucket: inmem}, "obj", 0, dataobj.WithMetadataPrefetcher(prefetcher, wantSet))

		require.NoError(t, err)
		stats := recordedMetadataStats(recorded)
		stats.prefetchCacheRequests, stats.prefetchFromCache = 0, 0 // The loader reads the cache and object storage at once. The cache read can run after the region store, so a cold open counts one or two lookups, and none or all of the region bytes.
		require.Equal(t, metadataStats{prefetchFromStorage: int64(len(raw)), prefetchStorageRequests: 1}, stats, "the open reads no section metadata")
		require.Equal(t, "obj", prefetcher.req.Path)
		require.Equal(t, wantSet, prefetcher.req.PrefetchSet)
		rc, err := prefetcher.req.Source.ReadRange(ctx, 0, 4)
		require.NoError(t, err)
		magic, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		require.Equal(t, "DOBJ", string(magic))
	})

	t.Run("takes precedence over the metadata cache", func(t *testing.T) {
		prefetcher := newPrefetcher(t, cache.NewMockCache())
		openCtx, recorded := xcaptest.NewRegion(t)

		_, err := dataobj.FromBucket(openCtx, &countingBucket{Bucket: inmem}, "obj", 0,
			dataobj.WithMetadataCache(failingMetadataCache{t}),
			dataobj.WithMetadataPrefetcher(prefetcher, metadata.PrefetchSet{}),
		)

		require.NoError(t, err)
		stats := recordedMetadataStats(recorded)
		stats.prefetchCacheRequests, stats.prefetchFromCache = 0, 0 // The loader reads the cache and object storage at once. The cache read can run after the region store, so a cold open counts one or two lookups, and none or all of the region bytes.
		require.Equal(t, metadataStats{prefetchFromStorage: int64(len(raw)), prefetchStorageRequests: 1}, stats, "the prefetcher served the open")
	})

	t.Run("fails when the prefetcher fails for another reason", func(t *testing.T) {
		wantErr := errors.New("object storage is down")
		prefetcher := newPrefetcher(t, cache.NewMockCache())
		ctx, recorded := xcaptest.NewRegion(t)

		_, _, err := open(ctx, t, &failingBucket{Bucket: inmem, err: wantErr}, prefetcher)

		require.ErrorIs(t, err, wantErr)
		require.Equal(t, metadataStats{prefetchCacheRequests: 2, prefetchStorageRequests: 1}, recordedMetadataStats(recorded), "the lookup of the groups and the read of the region, and the failed request of the load")
	})
}

// failingMetadataCache is a metadata cache that fails the test when an open uses it.
type failingMetadataCache struct{ t *testing.T }

func (c failingMetadataCache) GetOrLoadMetadataRegion(context.Context, string, func(context.Context) ([]byte, error)) ([]byte, error) {
	c.t.Error("unexpected call to the metadata cache")
	return nil, errors.New("unexpected call to the metadata cache")
}

func (c failingMetadataCache) MaxItemBytes() int64 { return 1 }

// prefetcherFunc is a [metadata.Prefetcher] that calls a function.
type prefetcherFunc func(context.Context, metadata.PrefetchRequest) (metadata.PrefetchResponse, error)

func (f prefetcherFunc) Prefetch(ctx context.Context, req metadata.PrefetchRequest) (metadata.PrefetchResponse, error) {
	return f(ctx, req)
}

// spyPrefetcher keeps the last request and the last response of the prefetcher that it wraps. A test
// must not use it from several goroutines.
type spyPrefetcher struct {
	metadata.Prefetcher
	req metadata.PrefetchRequest
	res metadata.PrefetchResponse
}

func (p *spyPrefetcher) Prefetch(ctx context.Context, req metadata.PrefetchRequest) (metadata.PrefetchResponse, error) {
	p.req = req
	res, err := p.Prefetcher.Prefetch(ctx, req)
	p.res = res
	return res, err
}

// unavailableCache is a cache whose lookups fail.
type unavailableCache struct{ cache.Cache }

func (unavailableCache) Fetch(context.Context, []string, ...cache.Option) ([]string, [][]byte, []string, error) {
	return nil, nil, nil, errors.New("cache is down")
}

// countingBucket counts GetRange calls and the bytes they request, to prove which reads hit storage.
type countingBucket struct {
	objstore.Bucket
	getRanges  atomic.Int64
	rangeBytes atomic.Int64
}

func (b *countingBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	b.getRanges.Add(1)
	b.rangeBytes.Add(length)
	return b.Bucket.GetRange(ctx, name, off, length)
}

func (b *countingBucket) reset() { b.getRanges.Store(0); b.rangeBytes.Store(0) }

// onlyCachedBlob returns the single blob stored in memoryCache, failing the test if there isn't exactly one.
// metadata.Cache prefixes and versions its keys internally, so tests read the cache back this
// way instead of assuming a literal key.
func onlyCachedBlob(t *testing.T, memoryCache cache.MockCache) []byte {
	t.Helper()
	entries := memoryCache.GetInternal()
	require.Len(t, entries, 1)
	for _, blob := range entries {
		return blob
	}
	return nil
}

// seedCache stores blob in c under key, as if an earlier load had already produced it. blob need not
// be valid dataobj content, so this also seeds a deliberately corrupt entry.
func seedCache(ctx context.Context, t *testing.T, c dataobj.MetadataCache, key string, blob []byte) {
	t.Helper()
	_, err := c.GetOrLoadMetadataRegion(ctx, key, func(context.Context) ([]byte, error) { return blob, nil })
	require.NoError(t, err)
}

// failingBucket fails every GetRange with a fixed error, to exercise a load failure through the cache.
type failingBucket struct {
	objstore.Bucket
	err error
}

func (b *failingBucket) GetRange(context.Context, string, int64, int64) (io.ReadCloser, error) {
	return nil, b.err
}

// IsObjNotFoundErr never reports a not-found error. The bucket embeds no real bucket, and the
// instrumented reader asks it to classify the error GetRange returns.
func (b *failingBucket) IsObjNotFoundErr(error) bool { return false }

// flakyBucket fails the first n GetRange calls with err, then serves every later one normally. A test
// can use this to tell whether a caller retried a failed read: if it did, and the retry landed past the
// first n calls, it would see success where a non-retrying caller would see err.
type flakyBucket struct {
	objstore.Bucket
	remaining atomic.Int64
	err       error
}

func (b *flakyBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	if b.remaining.Add(-1) >= 0 {
		return nil, b.err
	}
	return b.Bucket.GetRange(ctx, name, off, length)
}

type sectionSpec struct {
	typ  dataobj.SectionType
	meta []byte
	data []byte
}

// buildObject returns the raw bytes of an object with one section per spec, appended in order.
func buildObject(t *testing.T, specs ...sectionSpec) []byte {
	t.Helper()
	b := dataobj.NewBuilder(nil)
	for _, spec := range specs {
		require.NoError(t, b.Append(fakeSectionBuilder{
			SectionType: spec.typ,
			FlushFunc: func(w dataobj.SectionWriter) (int64, error) {
				return w.WriteSection(&dataobj.WriteSectionOptions{Tenant: "t1"}, spec.data, spec.meta)
			},
		}))
	}

	obj, closer, err := b.Flush()
	require.NoError(t, err)
	defer closer.Close()

	rc, err := obj.Reader(context.Background())
	require.NoError(t, err)
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	require.NoError(t, err)
	return raw
}

func sectionByKind(t *testing.T, sections dataobj.Sections, kind string) *dataobj.Section {
	t.Helper()
	for _, sec := range sections {
		if sec.Type.Kind == kind {
			return sec
		}
	}
	t.Fatalf("no section with kind %q", kind)
	return nil
}

func readAll(t *testing.T, open func() (io.ReadCloser, error)) []byte {
	t.Helper()
	rc, err := open()
	require.NoError(t, err)
	defer rc.Close()
	b, err := io.ReadAll(rc)
	require.NoError(t, err)
	return b
}

// metadataStats holds the metadata statistics that a region recorded. The first two groups are the
// on demand reads, of object storage and of the metadata cache. The last two are the reads of the
// metadata prefetcher.
type metadataStats struct {
	fromStorage, storageRequests int64
	fromCache, cacheRequests     int64

	prefetchFromStorage, prefetchStorageRequests int64
	prefetchFromCache, prefetchCacheRequests     int64
}

// recordedMetadataStats returns the metadata statistics that the function recorded holds. See
// [xcaptest.NewRegion].
func recordedMetadataStats(recorded func(xcap.Statistic) int64) metadataStats {
	return metadataStats{
		fromStorage:             recorded(metadata.StatMetadataBytesFromStorage),
		storageRequests:         recorded(metadata.StatMetadataRequestsToStorage),
		fromCache:               recorded(metadata.StatMetadataBytesFromCache),
		cacheRequests:           recorded(metadata.StatMetadataRequestsToCache),
		prefetchFromStorage:     recorded(metadata.StatMetadataPrefetchBytesFromStorage),
		prefetchStorageRequests: recorded(metadata.StatMetadataPrefetchRequestsToStorage),
		prefetchFromCache:       recorded(metadata.StatMetadataPrefetchBytesFromCache),
		prefetchCacheRequests:   recorded(metadata.StatMetadataPrefetchRequestsToCache),
	}
}

// readMetadataWithStats returns the whole metadata region of the section, and the metadata statistics
// that the read recorded.
func readMetadataWithStats(t *testing.T, reader dataobj.SectionReader) ([]byte, metadataStats) {
	t.Helper()

	ctx, recorded := xcaptest.NewRegion(t)
	meta := readMetadata(ctx, t, reader)
	return meta, recordedMetadataStats(recorded)
}

// readMetadata returns the whole metadata region of the section.
func readMetadata(ctx context.Context, t *testing.T, reader dataobj.SectionReader) []byte {
	t.Helper()
	metadata, err := reader.MetadataRanges(ctx, []dataobj.RelativeByteRange{{Offset: 0, Length: reader.MetadataSize()}})
	require.NoError(t, err)
	return metadata[0]
}

// truncatedHeadBucket cuts the body of every GetRange that starts at offset 0 to limit bytes. This
// mimics a connection that drops mid-body.
type truncatedHeadBucket struct {
	objstore.Bucket
	limit int64
}

func (b *truncatedHeadBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	rc, err := b.Bucket.GetRange(ctx, name, off, length)
	if err != nil || off != 0 {
		return rc, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(rc, b.limit), rc}, nil
}

func newMetadataCache(backend cache.Cache, maxItemBytes int64) *metadata.Cache {
	var cfg metadata.CacheConfig
	flagext.DefaultValues(&cfg)
	return metadata.NewCache(backend, cfg, maxItemBytes, metadata.KindLogsCache, metadata.NewCacheMetrics(nil), nil)
}
