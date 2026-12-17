package metastore

import (
	"math"
	"testing"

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

func TestOpenUnbucketedStreamSelector(t *testing.T) {
	observations := []postings.LabelObservation{
		{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: "foo", StreamID: 1, Time: postings.At(now)},
	}
	matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}
	eightBuckets := streams.NewLayout(streams.MustShardLayoutFromBuckets(8), nil)
	sixtyFourBuckets := streams.NewLayout(streams.MustShardLayoutFromBuckets(64), nil)

	openForTenant := func(t *testing.T, tenant string, hashRange *streams.HashRange, tocBuckets indexpointers.ShardBuckets, layouts ...streams.Layout) (*streamSelector, error) {
		t.Helper()

		obj, closer := buildIndexObject(t, tenantID, observations, layouts...)
		t.Cleanup(closer)
		selector, err := openUnbucketedStreamSelector(
			user.InjectOrgID(t.Context(), tenant),
			SectionsRequest{Matchers: matchers, StreamHashRange: hashRange},
			[]indexObject{{obj: obj, shardBuckets: tocBuckets}},
		)
		if selector != nil {
			t.Cleanup(func() { require.NoError(t, selector.close()) })
		}
		return selector, err
	}
	open := func(t *testing.T, hashRange *streams.HashRange, layouts ...streams.Layout) (*streamSelector, error) {
		t.Helper()
		return openForTenant(t, tenantID, hashRange, indexpointers.ShardBuckets{}, layouts...)
	}

	t.Run("names each postings section with the path of its index object and its position in the object", func(t *testing.T) {
		objBuilder := dataobj.NewBuilder(nil)
		for _, value := range []string{"foo", "bar"} {
			b := postings.NewBuilder(nil, 0, 0, 1<<20)
			b.SetTenant(tenantID)
			b.ObserveLabelPosting(postings.LabelObservation{ObjectPath: "src-obj", SectionIndex: 0, ColumnName: "app", LabelValue: value, StreamID: 1, Time: postings.At(now)})
			require.NoError(t, objBuilder.Append(b))
		}
		obj, closer, err := objBuilder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })

		selector, err := openUnbucketedStreamSelector(
			user.InjectOrgID(t.Context(), tenantID),
			SectionsRequest{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", ".+")}},
			[]indexObject{{obj: obj, path: "index/obj-a"}},
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		require.Equal(t, []postings.SectionRef{
			{ObjectPath: "index/obj-a", SectionIndex: 0},
			{ObjectPath: "index/obj-a", SectionIndex: 1},
		}, sectionRefsOf(selector.scanners))
	})

	t.Run("maps the upper half of the hashes to the upper buckets of the layout that the index records", func(t *testing.T) {
		selector, err := open(t, &streams.HashRange{From: 1 << 63, To: math.MaxUint64}, eightBuckets)

		require.NoError(t, err)
		require.Equal(t, &postings.ShardBucketRange{From: 4, To: 7}, selector.bucketRange)
	})

	t.Run("returns no range when the range covers every bucket of the layout", func(t *testing.T) {
		selector, err := open(t, &streams.HashRange{From: 0, To: math.MaxUint64}, eightBuckets)

		require.NoError(t, err)
		require.Nil(t, selector.bucketRange)
	})

	t.Run("fails when the stats sections record different layouts", func(t *testing.T) {
		_, err := open(t, &streams.HashRange{From: 1 << 63, To: math.MaxUint64}, eightBuckets, sixtyFourBuckets)

		require.ErrorIs(t, err, indexobj.ErrMixedLayouts)
	})

	t.Run("uses the layout from the ToC instead of the layout that the index records when the two differ", func(t *testing.T) {
		tocBuckets := indexpointers.NewShardBuckets(sixtyFourBuckets.ShardLayout())

		selector, err := openForTenant(t, tenantID, &streams.HashRange{From: 1 << 63, To: math.MaxUint64}, tocBuckets, eightBuckets)

		require.NoError(t, err)
		require.Equal(t, &postings.ShardBucketRange{From: 32, To: 63}, selector.bucketRange)
	})

	t.Run("reads no stats section when the ToC records the layout", func(t *testing.T) {
		tocBuckets := indexpointers.NewShardBuckets(eightBuckets.ShardLayout())

		selector, err := openForTenant(t, tenantID, &streams.HashRange{From: 1 << 63, To: math.MaxUint64}, tocBuckets, eightBuckets, sixtyFourBuckets)

		require.NoError(t, err, "the mixed layouts of the stats sections must not be read")
		require.Equal(t, &postings.ShardBucketRange{From: 4, To: 7}, selector.bucketRange)
	})

	t.Run("reads no layout when the request has no hash range", func(t *testing.T) {
		selector, err := open(t, nil, eightBuckets, sixtyFourBuckets)

		require.NoError(t, err)
		require.Nil(t, selector.bucketRange)
	})

	t.Run("returns the no-matcher error wrapped as a failed open, and no stream selector, when every selector is a filter", func(t *testing.T) {
		obj, closer := buildIndexObject(t, tenantID, observations)
		t.Cleanup(closer)
		filters := []*labels.Matcher{labels.MustNewMatcher(labels.MatchNotEqual, "app", "dev")}

		selector, err := openUnbucketedStreamSelector(
			user.InjectOrgID(t.Context(), tenantID),
			SectionsRequest{Matchers: filters},
			[]indexObject{{obj: obj}},
		)

		require.ErrorIs(t, err, errNoNonFilterMatcher)
		require.ErrorContains(t, err, "opening postings readers: ")
		require.Nil(t, selector)
	})

	t.Run("returns no range when no index object has a postings section of the tenant", func(t *testing.T) {
		selector, err := openForTenant(t, "other-tenant", &streams.HashRange{From: 1 << 63, To: math.MaxUint64}, indexpointers.ShardBuckets{}, eightBuckets)

		require.NoError(t, err)
		require.Nil(t, selector.bucketRange)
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
