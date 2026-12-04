package metastore

import (
	"context"
	"io"
	"math"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/memory"
)

func TestPostingsIndexSectionsReader_ResolvesAndEmitsResultBatch(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), tenantID)

	ts := now.Add(-2 * time.Hour)
	obj, closer := buildIndexObject(t, tenantID, []postings.LabelObservation{
		{ObjectPath: "src-obj", SectionIndex: 3, ColumnName: "app", LabelValue: "nginx", StreamID: 7, Time: postings.At(ts), UncompressedSize: 0},
		{ObjectPath: "src-obj", SectionIndex: 3, ColumnName: "app", LabelValue: "loki", StreamID: 9, Time: postings.At(ts), UncompressedSize: 0},
	})
	defer closer()

	matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}
	r := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj}}, now.Add(-4*time.Hour), now, matchers, nil, 8192, nil)
	t.Cleanup(r.Close)
	require.NoError(t, r.Open(ctx))

	rec, err := r.Read(ctx)
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.Equal(t, int64(1), rec.NumRows())

	// The emitted batch must decode through the same path CollectSections
	// uses, preserving section identity, stream ID, and the timestamp envelope.
	rows, err := resolvedRowsFromRecordBatch(rec)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "src-obj", rows[0].objectPath)
	require.Equal(t, int64(3), rows[0].sectionIndex)
	require.Equal(t, int64(7), rows[0].streamID)
	require.Equal(t, ts.UnixNano(), rows[0].minTimestamp)
	require.Equal(t, ts.UnixNano(), rows[0].maxTimestamp)

	// Drained.
	_, err = r.Read(ctx)
	require.ErrorIs(t, err, io.EOF)
}

func TestPostingsIndexSectionsReader_MissingOrgIDReturnsError(t *testing.T) {
	obj, closer := buildIndexObject(t, tenantID, []postings.LabelObservation{
		{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "nginx", StreamID: 1, Time: postings.At(now), UncompressedSize: 0},
	})
	defer closer()

	matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}
	r := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj}}, now.Add(-time.Hour), now, matchers, nil, 8192, nil)
	t.Cleanup(r.Close)

	// No org ID injected into the context.
	err := r.Open(context.Background())
	require.Error(t, err)
}

func TestPostingsIndexSectionsReader_PaginatesByBatchSize(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), tenantID)

	ts := now.Add(-2 * time.Hour)
	obj, closer := buildIndexObject(t, tenantID, []postings.LabelObservation{
		{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "nginx", StreamID: 1, Time: postings.At(ts), UncompressedSize: 0},
		{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "nginx", StreamID: 2, Time: postings.At(ts), UncompressedSize: 0},
		{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "nginx", StreamID: 3, Time: postings.At(ts), UncompressedSize: 0},
	})
	defer closer()

	matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}
	r := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj}}, now.Add(-4*time.Hour), now, matchers, nil, 2, nil)
	t.Cleanup(r.Close)
	require.NoError(t, r.Open(ctx))

	var total int64
	var batches int
	for {
		rec, err := r.Read(ctx)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		require.LessOrEqual(t, rec.NumRows(), int64(2), "no batch exceeds batchSize")
		total += rec.NumRows()
		batches++
	}
	require.Equal(t, int64(3), total, "every matching stream is delivered")
	require.Equal(t, 2, batches, "3 rows at batchSize 2 paginates into 2 batches")
}

func TestPostingsIndexSectionsReader_ZeroMatchersEOF(t *testing.T) {
	ctx := user.InjectOrgID(context.Background(), tenantID)
	obj, closer := buildIndexObject(t, tenantID, []postings.LabelObservation{
		{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "nginx", StreamID: 1, Time: postings.At(now), UncompressedSize: 0},
	})
	defer closer()

	r := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj}}, now.Add(-time.Hour), now, nil, nil, 8192, nil)
	t.Cleanup(r.Close)
	require.NoError(t, r.Open(ctx))

	rec, err := r.Read(ctx)
	require.ErrorIs(t, err, io.EOF)
	require.Nil(t, rec)
}

func TestPostingsIndexSectionsReader_ReadBeforeOpenErrors(t *testing.T) {
	r := newPostingsIndexSectionsReader(log.NewNopLogger(), nil, now, now, nil, nil, 8192, nil)
	rec, err := r.Read(context.Background())
	require.ErrorIs(t, err, errIndexSectionsReaderNotOpen)
	require.Nil(t, rec)
}

func TestPostingsReader_ExpandsBitmapToStreamRows(t *testing.T) {
	results := []SectionStreams{{
		Section:      postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 1},
		StreamBitmap: bitmapOfStreams(1, 2),
		MinTimestamp: 100,
		MaxTimestamp: 400,
	}}

	rows := expandResults(results)
	require.Len(t, rows, 2)
	require.Equal(t, int64(1), rows[0].streamID)
	require.Equal(t, int64(2), rows[1].streamID)
	for _, row := range rows {
		require.Equal(t, "obj-a", row.objectPath)
		require.Equal(t, int64(1), row.sectionIndex)
		require.Equal(t, int64(100), row.minTimestamp)
		require.Equal(t, int64(400), row.maxTimestamp)
	}

	rec := sectionResultsToRecordBatch(rows)
	require.Equal(t, int64(2), rec.NumRows())
}

func TestPostingsIndexSectionsReader_Open(t *testing.T) {
	t.Run("names each postings section with the path of its index object and its position in the object", func(t *testing.T) {
		ctx := user.InjectOrgID(t.Context(), tenantID)
		objBuilder := dataobj.NewBuilder(nil)
		for _, value := range []string{"foo", "bar"} {
			b := postings.NewBuilder(nil, 0, 0, 1<<20)
			b.SetTenant(tenantID)
			b.ObserveLabelPosting(postings.LabelObservation{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: value, StreamID: 1, Time: postings.At(now)})
			require.NoError(t, objBuilder.Append(b))
		}
		obj, closer, err := objBuilder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { _ = closer.Close() })
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", ".+")}
		reader := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj, path: "index/obj-a"}}, now.Add(-time.Hour), now.Add(time.Hour), matchers, nil, 0, nil)
		t.Cleanup(reader.Close)

		require.NoError(t, reader.Open(ctx))

		require.Equal(t, []postings.SectionRef{
			{ObjectPath: "index/obj-a", SectionIndex: 0},
			{ObjectPath: "index/obj-a", SectionIndex: 1},
		}, sectionRefsOf(reader.selector.scanners))
	})
}

func TestOpenPostingsFromIndexRun(t *testing.T) {
	t.Run("returns an error that names the index object and the section index when a section is not a postings section", func(t *testing.T) {
		obj, closer := buildIndexObject(t, tenantID,
			[]postings.LabelObservation{{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)}},
			streams.NewLayout(streams.DefaultShardLayout(), nil))
		t.Cleanup(closer)
		var notPostings objectSection
		for _, section := range obj.Sections().Filter(stats.CheckSection) {
			notPostings = objectSection{section: section, ref: postings.SectionRef{ObjectPath: "index-1", SectionIndex: 4}}
			break
		}
		require.NotNil(t, notPostings.section)

		_, _, err := openPostingsFromIndexRun(t.Context(), tenantID, []objectSection{notPostings}, nil)

		require.ErrorContains(t, err, "index object index-1 section 4: opening postings section: ")
	})
}

func TestPostingsIndexSectionsReader_ShardBucketRange(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), tenantID)
	observations := []postings.LabelObservation{
		{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
	}
	eightBuckets := streams.NewLayout(streams.MustShardLayoutFromBuckets(8), nil)
	sixtyFourBuckets := streams.NewLayout(streams.MustShardLayoutFromBuckets(64), nil)

	setupWithToC := func(t *testing.T, hashRange *streams.HashRange, tocBuckets indexpointers.ShardBuckets, layouts ...streams.Layout) *postingsIndexSectionsReader {
		t.Helper()

		obj, closer := buildIndexObject(t, tenantID, observations, layouts...)
		t.Cleanup(closer)
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}
		reader := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj, shardBuckets: tocBuckets}}, now.Add(-time.Hour), now.Add(time.Hour), matchers, nil, 0, hashRange)
		t.Cleanup(reader.Close)
		return reader
	}
	setup := func(t *testing.T, hashRange *streams.HashRange, layouts ...streams.Layout) *postingsIndexSectionsReader {
		t.Helper()
		return setupWithToC(t, hashRange, indexpointers.ShardBuckets{}, layouts...)
	}

	t.Run("maps the upper half of the hashes to the upper buckets of the layout that the index records", func(t *testing.T) {
		reader := setup(t, &streams.HashRange{From: 1 << 63, To: math.MaxUint64}, eightBuckets)

		require.NoError(t, reader.Open(ctx))
		require.Equal(t, &postings.ShardBucketRange{From: 4, To: 7}, reader.selector.bucketRange)
	})

	t.Run("returns no range when the range covers every bucket of the layout", func(t *testing.T) {
		reader := setup(t, &streams.HashRange{From: 0, To: math.MaxUint64}, eightBuckets)

		require.NoError(t, reader.Open(ctx))
		require.Nil(t, reader.selector.bucketRange)
	})

	t.Run("fails when the stats sections record different layouts", func(t *testing.T) {
		reader := setup(t, &streams.HashRange{From: 1 << 63, To: math.MaxUint64}, eightBuckets, sixtyFourBuckets)

		require.ErrorIs(t, reader.Open(ctx), indexobj.ErrMixedLayouts)
	})

	t.Run("maps the hashes with the layout from the ToC when the ToC records one", func(t *testing.T) {
		// The ToC and the index disagree only to show which layout the reader uses. Writers never
		// produce such a pair.
		tocBuckets := indexpointers.NewShardBuckets(sixtyFourBuckets.ShardLayout())
		reader := setupWithToC(t, &streams.HashRange{From: 1 << 63, To: math.MaxUint64}, tocBuckets, eightBuckets)

		require.NoError(t, reader.Open(ctx))
		require.Equal(t, &postings.ShardBucketRange{From: 32, To: 63}, reader.selector.bucketRange)
	})

	t.Run("reads no stats section when the ToC records the layout", func(t *testing.T) {
		tocBuckets := indexpointers.NewShardBuckets(eightBuckets.ShardLayout())
		reader := setupWithToC(t, &streams.HashRange{From: 1 << 63, To: math.MaxUint64}, tocBuckets, eightBuckets, sixtyFourBuckets)

		require.NoError(t, reader.Open(ctx), "the mixed layouts of the stats sections must not be read")
		require.Equal(t, &postings.ShardBucketRange{From: 4, To: 7}, reader.selector.bucketRange)
	})

	t.Run("reads no layout when the request has no hash range", func(t *testing.T) {
		reader := setup(t, nil, eightBuckets, sixtyFourBuckets)

		require.NoError(t, reader.Open(ctx))
	})

	t.Run("returns no range when no index object has a postings section of the tenant", func(t *testing.T) {
		reader := setup(t, &streams.HashRange{From: 1 << 63, To: math.MaxUint64}, eightBuckets)

		require.NoError(t, reader.Open(user.InjectOrgID(t.Context(), "other-tenant")))
		require.Nil(t, reader.selector.bucketRange)
	})
}

// sectionRefsOf returns the reference of the postings section of each scanner.
func sectionRefsOf(scanners []*postings.Scanner) []postings.SectionRef {
	refs := make([]postings.SectionRef, 0, len(scanners))
	for _, scanner := range scanners {
		refs = append(refs, scanner.SectionRef())
	}
	return refs
}

// bitmapOfStreams returns a bitmap that owns its memory, with the given streams set.
func bitmapOfStreams(ids ...int64) memory.Bitmap {
	var bitmap memory.Bitmap
	for _, id := range ids {
		if missing := int(id) + 1 - bitmap.Len(); missing > 0 {
			bitmap.AppendCount(false, missing)
		}
		bitmap.Set(int(id), true)
	}
	return bitmap
}
