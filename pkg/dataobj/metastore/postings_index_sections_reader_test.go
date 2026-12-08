package metastore

import (
	"context"
	"math"
	"slices"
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

func TestPostingsIndexSectionsReader_SelectStreams(t *testing.T) {
	t.Run("returns the section and the matching streams with the time range of their label rows", func(t *testing.T) {
		ctx := user.InjectOrgID(t.Context(), tenantID)
		first, last := now.Add(-3*time.Hour), now.Add(-2*time.Hour)
		obj, closer := buildIndexObject(t, tenantID, []postings.LabelObservation{
			{ObjectPath: "src-obj", SectionIndex: 3, ColumnName: "app", LabelValue: "nginx", StreamID: 7, Time: postings.At(first)},
			{ObjectPath: "src-obj", SectionIndex: 3, ColumnName: "app", LabelValue: "nginx", StreamID: 8, Time: postings.At(last)},
			{ObjectPath: "src-obj", SectionIndex: 3, ColumnName: "app", LabelValue: "loki", StreamID: 9, Time: postings.At(first)},
		})
		t.Cleanup(closer)
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}
		reader := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj}}, now.Add(-4*time.Hour), now, matchers, nil, nil)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		require.NoError(t, reader.Open(ctx))

		results, err := reader.selectStreams(ctx)

		require.NoError(t, err)
		require.Len(t, results, 1)
		require.Equal(t, postings.SectionRef{ObjectPath: "src-obj", SectionIndex: 3}, results[0].Section)
		require.Equal(t, []int{7, 8}, slices.Collect(results[0].StreamBitmap.IterValues(true)))
		require.Equal(t, first.UnixNano(), results[0].MinTimestamp)
		require.Equal(t, last.UnixNano(), results[0].MaxTimestamp)
	})

	t.Run("returns an error when the reader is closed before the selection", func(t *testing.T) {
		ctx := user.InjectOrgID(t.Context(), tenantID)
		obj, closer := buildIndexObject(t, tenantID, []postings.LabelObservation{
			{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "nginx", StreamID: 1, Time: postings.At(now)},
		})
		t.Cleanup(closer)
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}
		reader := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj}}, now.Add(-time.Hour), now.Add(time.Hour), matchers, nil, nil)
		require.NoError(t, reader.Open(ctx))
		require.NoError(t, reader.Close())

		results, err := reader.selectStreams(ctx)

		require.EqualError(t, err, "stream selector not opened")
		require.Empty(t, results)
	})

	t.Run("returns the context error when the context is canceled after the reader opens", func(t *testing.T) {
		ctx, cancel := context.WithCancel(user.InjectOrgID(t.Context(), tenantID))
		t.Cleanup(cancel)
		obj, closer := buildIndexObject(t, tenantID, []postings.LabelObservation{
			{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "nginx", StreamID: 1, Time: postings.At(now)},
		})
		t.Cleanup(closer)
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}
		reader := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj}}, now.Add(-time.Hour), now.Add(time.Hour), matchers, nil, nil)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		require.NoError(t, reader.Open(ctx))
		cancel()

		results, err := reader.selectStreams(ctx)

		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, results)
	})
}

func TestPostingsIndexSectionsReader_Open(t *testing.T) {
	t.Run("returns an error when the context has no tenant ID", func(t *testing.T) {
		obj, closer := buildIndexObject(t, tenantID, []postings.LabelObservation{
			{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "nginx", StreamID: 1, Time: postings.At(now)},
		})
		t.Cleanup(closer)
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}
		reader := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj}}, now.Add(-time.Hour), now, matchers, nil, nil)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

		err := reader.Open(t.Context())

		require.ErrorContains(t, err, "extracting org ID")
	})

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
		reader := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj, path: "index/obj-a"}}, now.Add(-time.Hour), now.Add(time.Hour), matchers, nil, nil)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })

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
		reader := newPostingsIndexSectionsReader(log.NewNopLogger(), []indexObject{{obj: obj, shardBuckets: tocBuckets}}, now.Add(-time.Hour), now.Add(time.Hour), matchers, nil, hashRange)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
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
