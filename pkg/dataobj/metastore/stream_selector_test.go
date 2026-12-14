package metastore

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	syntaxutil "github.com/grafana/loki/v3/pkg/util/syntax"
)

// streamIDs expands a SectionStreams' stream bitmap to ascending stream IDs.
func streamIDs(r SectionStreams) []int64 {
	var ids []int64
	for id := range r.StreamBitmap.IterValues(true) {
		ids = append(ids, int64(id))
	}
	return ids
}

func openAndSelectStreams(ctx context.Context, t *testing.T, selector *streamSelector, start, end time.Time, sections []*postings.Section) ([]SectionStreams, error) {
	t.Helper()
	if err := selector.open(ctx, sections, maxConcurrentSectionOpens); err != nil {
		return nil, err
	}
	t.Cleanup(func() { require.NoError(t, selector.close()) })
	return selector.selectStreams(ctx, start, end)
}

func TestStreamSelector_ZeroMatchers(t *testing.T) {
	r := newUnbucketedStreamSelector(nil, nil, nil)
	res, err := openAndSelectStreams(context.Background(), t, r, time.Unix(0, 0), time.Unix(0, 100), nil)
	require.NoError(t, err)
	require.Empty(t, res)
}

func TestStreamSelector_SingleSectionLabelMatch(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "nginx", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "app", value: "loki", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	m := labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")
	r := newUnbucketedStreamSelector([]*labels.Matcher{m}, nil, nil)
	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Equal(t, "obj-a", res[0].Section.ObjectPath)
	require.Equal(t, int64(0), res[0].Section.SectionIndex)
	require.Equal(t, []int64{1}, streamIDs(res[0]))
}

func TestStreamSelector_MatcherANDViaBitmap(t *testing.T) {
	ctx := context.Background()
	// distributor is on {0,1}, dev is on {0,1}: the AND resolves to {0,1}.
	// worker is on {2} only, so it shares no stream with dev.
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "job", value: "worker", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "job", value: "distributor", streamID: 0, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "job", value: "distributor", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "namespace", value: "dev", streamID: 0, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "namespace", value: "dev", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	r := newUnbucketedStreamSelector([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "job", "distributor"),
		labels.MustNewMatcher(labels.MatchEqual, "namespace", "dev"),
	}, nil, nil)

	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.ElementsMatch(t, []int64{0, 1}, streamIDs(res[0]))
}

// TestStreamSelector_ANDAcrossPhysicalSections guards that an AND of two matchers
// resolves a stream whose matched label rows live in different physical postings
// sections of the same object. The builder splits a logical section's labels
// across physical sections by column name, so the cross-matcher intersection
// must union each matcher's hits across all physical sections before ANDing.
func TestStreamSelector_ANDAcrossPhysicalSections(t *testing.T) {
	ctx := context.Background()
	// One logical section (obj-a, 0), stream 1: app=foo lives in physical
	// section 0, env=prod in physical section 1.
	secs, closer := buildSplitPostingsSections(t,
		[]labelPosting{{name: "app", value: "foo", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20}},
		[]labelPosting{{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20}},
	)
	defer closer()
	require.Len(t, secs, 2, "fixture must produce two physical postings sections")

	r := newUnbucketedStreamSelector([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
		labels.MustNewMatcher(labels.MatchEqual, "env", "prod"),
	}, nil, nil)

	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1, "stream matches both labels only when sections are combined")
	require.Equal(t, "obj-a", res[0].Section.ObjectPath)
	require.Equal(t, int64(0), res[0].Section.SectionIndex)
	require.Equal(t, []int64{1}, streamIDs(res[0]))
}

func TestStreamSelector_CrossStreamNoFalsePositive(t *testing.T) {
	ctx := context.Background()
	// job=worker only on stream 2; namespace=dev only on streams 0,1.
	// {job="worker", namespace="dev"} must match NOTHING.
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "job", value: "worker", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "namespace", value: "dev", streamID: 0, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "namespace", value: "dev", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	r := newUnbucketedStreamSelector([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "job", "worker"),
		labels.MustNewMatcher(labels.MatchEqual, "namespace", "dev"),
	}, nil, nil)

	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Empty(t, res)
}

func TestStreamSelector_TimePruning(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "nginx", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()
	r := newUnbucketedStreamSelector(
		[]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")},
		nil, // no overlap with [10,20]
		nil)
	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 100), time.Unix(0, 200), secs)
	require.NoError(t, err)
	require.Empty(t, res)
}

func TestStreamSelector_MissingLabelSemantics(t *testing.T) {
	ctx := context.Background()
	// stream 1 has app=nginx (no "team" label); team!="bar" must match it.
	// app="nginx" is the value-selecting matcher that seeds the result.
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "nginx", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()
	r := newUnbucketedStreamSelector(
		[]*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "nginx"),
			labels.MustNewMatcher(labels.MatchNotEqual, "team", "bar"),
		},
		nil,
		nil)
	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Equal(t, []int64{1}, streamIDs(res[0]))
}

func TestStreamSelector_MissingLabelViaAndNot(t *testing.T) {
	ctx := context.Background()
	// app=loki on {0,1}; stream 2 carries job=worker. job="" matches streams
	// lacking job, so app=loki AND job="" resolves to {0,1}.
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "loki", streamID: 0, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "app", value: "loki", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "job", value: "worker", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	r := newUnbucketedStreamSelector([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "loki"),
		labels.MustNewMatcher(labels.MatchEqual, "job", ""),
	}, nil, nil)

	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.ElementsMatch(t, []int64{0, 1}, streamIDs(res[0]))
}

func TestStreamSelector_SectionWideTimestampEnvelope(t *testing.T) {
	ctx := context.Background()
	// The fixture records each observation at minTs, so the section envelope
	// spans the earliest and latest observation timestamps across all rows.
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "loki", streamID: 0, obj: "obj-a", section: 0, minTs: 100, maxTs: 100},
		{name: "app", value: "loki", streamID: 1, obj: "obj-a", section: 0, minTs: 400, maxTs: 400},
	}, nil)
	defer closer()
	r := newUnbucketedStreamSelector(
		[]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "loki")},
		nil,
		nil)
	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Equal(t, int64(100), res[0].MinTimestamp)
	require.Equal(t, int64(400), res[0].MaxTimestamp)
}

func TestStreamSelector_OrderIndependent(t *testing.T) {
	ctx := context.Background()
	secsA, closeA := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "nginx", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closeA()
	secsB, closeB := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "nginx", streamID: 2, obj: "obj-b", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closeB()
	m := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}

	r1 := newUnbucketedStreamSelector(m, nil, nil)
	res1, err := openAndSelectStreams(ctx, t, r1, time.Unix(0, 0), time.Unix(0, 1000), append(append([]*postings.Section{}, secsA...), secsB...))
	require.NoError(t, err)
	r2 := newUnbucketedStreamSelector(m, nil, nil)
	res2, err := openAndSelectStreams(ctx, t, r2, time.Unix(0, 0), time.Unix(0, 1000), append(append([]*postings.Section{}, secsB...), secsA...))
	require.NoError(t, err)

	require.ElementsMatch(t, normalize(res1), normalize(res2))
}

// normalize reduces results to a comparable "object:streamIDs" form so two
// resolutions can be compared independent of section ordering.
func normalize(results []SectionStreams) []string {
	out := make([]string, 0, len(results))
	for _, r := range results {
		ids := streamIDs(r)
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		out = append(out, fmt.Sprintf("%s:%v", r.Section.ObjectPath, ids))
	}
	return out
}

func TestStreamSelector_StreamLabelPredicateAdmission(t *testing.T) {
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "web", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "provider", value: "idology", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()
	ms := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "web")}

	tests := []struct {
		name  string
		preds []*labels.Matcher
		want  int
	}{
		{
			name:  "admits the section when an equality predicate names a stream label that no matcher selects",
			preds: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "provider", "idology")},
			want:  1,
		},
		{
			name:  "drops the section when an equality predicate names neither a stream label nor a bloom column",
			preds: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc")},
			want:  0,
		},
		{
			name: "admits the section when a regex predicate shares its name with an equality predicate on a stream label",
			preds: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "provider", "idology"),
				labels.MustNewMatcher(labels.MatchRegexp, "provider", "idol.*"),
			},
			want: 1,
		},
		{
			name:  "admits the section when the predicates hold a nil entry and an equality predicate on a stream label",
			preds: []*labels.Matcher{nil, labels.MustNewMatcher(labels.MatchEqual, "provider", "idology")},
			want:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newUnbucketedStreamSelector(ms, tt.preds, nil)
			res, err := openAndSelectStreams(context.Background(), t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
			require.NoError(t, err)
			require.Len(t, res, tt.want)
		})
	}
}

func TestStreamSelector_PredicateAdmission(t *testing.T) {
	t.Run("drops the section when the predicate shares its name with a filter, and the section has no label row for that name and no bloom hit for the predicate", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "a"),
			labels.MustNewMatcher(labels.MatchNotEqual, "team", "b"),
		}
		predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "team", "x")}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Empty(t, res)
	})

	t.Run("drops the section when the predicate shares its name with a filter, and the section has no label row for that name and no bloom hit for the predicate, even though it has a label row for the name of another filter", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "a"),
			labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"),
			labels.MustNewMatcher(labels.MatchNotEqual, "team", "b"),
		}
		predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "team", "x")}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Empty(t, res)
	})

	t.Run("keeps the section when the predicate shares its name with a filter, and the section has no label row for that name but has a bloom hit for the predicate", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, []bloomPosting{
			{columnName: "team", values: []string{"x"}, streamID: 1, obj: "obj-a", section: 0},
		})
		defer closer()
		matchers := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "a"),
			labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"),
			labels.MustNewMatcher(labels.MatchNotEqual, "team", "b"),
		}
		predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "team", "x")}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 0}}, sectionRefs(res))
	})

	t.Run("keeps the section when the predicate shares its name with a filter, and the section has a label row for that name", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "a"),
			labels.MustNewMatcher(labels.MatchNotEqual, "team", "b"),
		}
		predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "team", "x")}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 0}}, sectionRefs(res))
	})

	t.Run("keeps only the section that has a label row for the name that the predicate shares with a filter", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "a", streamID: 1, obj: "obj-b", section: 1, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 1, obj: "obj-b", section: 1, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "a"),
			labels.MustNewMatcher(labels.MatchNotEqual, "team", "b"),
		}
		predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "team", "x")}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-b", SectionIndex: 1}}, sectionRefs(res))
	})

	t.Run("drops the section when two predicates share their names with filters, and the section has a label row for the name of one predicate but no label row and no bloom hit for the other predicate", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "a"),
			labels.MustNewMatcher(labels.MatchNotEqual, "team", "b"),
			labels.MustNewMatcher(labels.MatchNotEqual, "region", "z"),
		}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "region", "y"),
		}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Empty(t, res)
	})

	t.Run("keeps the section when two predicates share their names with filters, and the section has a label row for the name of one predicate and a bloom hit for the other predicate", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, []bloomPosting{
			{columnName: "region", values: []string{"y"}, streamID: 1, obj: "obj-a", section: 0},
		})
		defer closer()
		matchers := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "a"),
			labels.MustNewMatcher(labels.MatchNotEqual, "team", "b"),
			labels.MustNewMatcher(labels.MatchNotEqual, "region", "z"),
		}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "region", "y"),
		}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 0}}, sectionRefs(res))
	})

	t.Run("drops the section when two predicates share their names with filters, and the section has a label row for the name of one predicate but no label row for the name of the other predicate, and the bloom of that name holds only another value", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, []bloomPosting{
			{columnName: "region", values: []string{"other"}, streamID: 1, obj: "obj-a", section: 0},
		})
		defer closer()
		matchers := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "a"),
			labels.MustNewMatcher(labels.MatchNotEqual, "team", "b"),
			labels.MustNewMatcher(labels.MatchNotEqual, "region", "z"),
		}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "region", "y"),
		}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Empty(t, res)
	})

	t.Run("keeps the section when it has a label row for the name of each predicate", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "region", value: "y", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "region", "y"),
		}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 0}}, sectionRefs(res))
	})

	t.Run("keeps the section when it has a label row for the name of one predicate and a bloom hit for the other predicate", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "region", value: "y", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, []bloomPosting{
			{columnName: "team", values: []string{"x"}, streamID: 1, obj: "obj-a", section: 0},
		})
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "region", "y"),
		}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 0}}, sectionRefs(res))
	})

	t.Run("drops the section when it has no label row for the name of one predicate and no bloom hit for that predicate, although it has a label row for the name of the other predicate", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "region", value: "y", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "region", "y"),
		}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Empty(t, res)
	})

	t.Run("drops the section when it has a bloom hit for one predicate, and no label row for the name of the other predicate and no bloom hit for the other predicate", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, []bloomPosting{
			{columnName: "team", values: []string{"x"}, streamID: 1, obj: "obj-a", section: 0},
		})
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "region", "y"),
		}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Empty(t, res)
	})

	t.Run("keeps the section when the label rows for the names of two predicates are in different postings sections", func(t *testing.T) {
		secs, closer := buildSplitPostingsSections(t,
			[]labelPosting{
				{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
				{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			},
			[]labelPosting{
				{name: "region", value: "y", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			},
		)
		defer closer()
		require.Len(t, secs, 2)
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "region", "y"),
		}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 0}}, sectionRefs(res))
	})

	t.Run("keeps the section when the bloom hits for two predicates are in different postings sections", func(t *testing.T) {
		teamSecs, closeTeam := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, []bloomPosting{
			{columnName: "team", values: []string{"x"}, streamID: 1, obj: "obj-a", section: 0},
		})
		defer closeTeam()
		regionSecs, closeRegion := buildLabelBloomSection(t, nil, []bloomPosting{
			{columnName: "region", values: []string{"y"}, streamID: 1, obj: "obj-a", section: 0},
		})
		defer closeRegion()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "region", "y"),
		}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), append(teamSecs, regionSecs...))

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 0}}, sectionRefs(res))
	})

	t.Run("keeps both sections when one has a label row for the name of the first predicate and a bloom hit for the second predicate, and the other has the reverse", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "a", streamID: 1, obj: "obj-b", section: 1, minTs: 10, maxTs: 20},
			{name: "region", value: "y", streamID: 1, obj: "obj-b", section: 1, minTs: 10, maxTs: 20},
		}, []bloomPosting{
			{columnName: "region", values: []string{"y"}, streamID: 1, obj: "obj-a", section: 0},
			{columnName: "team", values: []string{"x"}, streamID: 1, obj: "obj-b", section: 1},
		})
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "region", "y"),
		}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 0}, {ObjectPath: "obj-b", SectionIndex: 1}}, sectionRefs(res))
	})

	t.Run("keeps only the section that has a label row for the predicate name when a section of another object has the same section index", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "a", streamID: 1, obj: "obj-b", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "team", "x")}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 0}}, sectionRefs(res))
	})

	t.Run("keeps only the section that has a label row for the predicate name when another section of the same object has none", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 1, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 1, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "team", "x")}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 1}}, sectionRefs(res))
	})

	t.Run("keeps only the section that has a bloom hit for the predicate when a section of another object has the same section index", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "a", streamID: 1, obj: "obj-b", section: 0, minTs: 10, maxTs: 20},
		}, []bloomPosting{
			{columnName: "team", values: []string{"x"}, streamID: 1, obj: "obj-a", section: 0},
		})
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "team", "x")}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 0}}, sectionRefs(res))
	})

	t.Run("keeps only the section that has a bloom hit for the predicate when another section of the same object has no bloom hit", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 1, minTs: 10, maxTs: 20},
		}, []bloomPosting{
			{columnName: "team", values: []string{"x"}, streamID: 1, obj: "obj-a", section: 1},
		})
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "team", "x")}

		res, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Equal(t, []postings.SectionRef{{ObjectPath: "obj-a", SectionIndex: 1}}, sectionRefs(res))
	})
}

func TestStreamSelector_NonEqualityPredicatesAndAdmission(t *testing.T) {
	secs, closer := buildLabelBloomSection(t,
		[]labelPosting{
			{name: "app", value: "nginx", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		},
		[]bloomPosting{
			{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0},
		},
	)
	defer closer()
	ms := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}
	regex := labels.MustNewMatcher(labels.MatchRegexp, "trace_id", "a.*")

	tests := []struct {
		name  string
		preds []*labels.Matcher
		want  int
	}{
		{
			name:  "keeps the section when only a regex predicate names a label that is not a stream label",
			preds: []*labels.Matcher{regex},
			want:  1,
		},
		{
			name:  "keeps the section when only a not-equal predicate names a label that is not a stream label",
			preds: []*labels.Matcher{labels.MustNewMatcher(labels.MatchNotEqual, "trace_id", "zzz")},
			want:  1,
		},
		{
			name:  "keeps the section when only a not-regexp predicate names a label that is not a stream label",
			preds: []*labels.Matcher{labels.MustNewMatcher(labels.MatchNotRegexp, "trace_id", "z.*")},
			want:  1,
		},
		{
			name:  "keeps the section when the equality predicate hits the bloom and a regex predicate is present",
			preds: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc"), labels.MustNewMatcher(labels.MatchRegexp, "app", "ng.*")},
			want:  1,
		},
		{
			name:  "drops the section when the equality predicate misses the bloom and a regex predicate is present",
			preds: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "zzz"), labels.MustNewMatcher(labels.MatchRegexp, "app", "ng.*")},
			want:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newUnbucketedStreamSelector(ms, tt.preds, nil)
			res, err := openAndSelectStreams(context.Background(), t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
			require.NoError(t, err)
			require.Len(t, res, tt.want)
		})
	}
}

func TestStreamSelector_EqualityPredicateWithEmptyValue(t *testing.T) {
	matchApp := labels.MustNewMatcher(labels.MatchEqual, "app", "a")
	emptyTeam := labels.MustNewMatcher(labels.MatchEqual, "team", "")
	traceID := labels.MustNewMatcher(labels.MatchEqual, "trace_id", "zzz")
	appRow := labelPosting{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20}

	t.Run("keeps the section when the only predicate is an equality with an empty value", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{appRow}, nil)
		defer closer()

		selector := newUnbucketedStreamSelector([]*labels.Matcher{matchApp}, []*labels.Matcher{emptyTeam}, nil)
		res, err := openAndSelectStreams(t.Context(), t, selector, time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Len(t, res, 1)
	})

	t.Run("drops the section when another equality predicate has no bloom hit", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{appRow}, []bloomPosting{
			{columnName: "trace_id", values: []string{"x"}, streamID: 1, obj: "obj-a", section: 0},
		})
		defer closer()

		selector := newUnbucketedStreamSelector([]*labels.Matcher{matchApp}, []*labels.Matcher{emptyTeam, traceID}, nil)
		res, err := openAndSelectStreams(t.Context(), t, selector, time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Empty(t, res)
	})

	t.Run("keeps the section when another equality predicate has a bloom hit", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{appRow}, []bloomPosting{
			{columnName: "trace_id", values: []string{"zzz"}, streamID: 1, obj: "obj-a", section: 0},
		})
		defer closer()

		selector := newUnbucketedStreamSelector([]*labels.Matcher{matchApp}, []*labels.Matcher{emptyTeam, traceID}, nil)
		res, err := openAndSelectStreams(t.Context(), t, selector, time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Len(t, res, 1)
	})
}

func TestStreamSelector_BloomFilters(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t,
		[]labelPosting{
			{name: "app", value: "nginx", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		},
		[]bloomPosting{
			{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0},
		},
	)
	defer closer()
	ms := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}

	// Predicate present in bloom -> section kept.
	rHit := newUnbucketedStreamSelector(ms,
		[]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc")}, nil)
	res, err := openAndSelectStreams(ctx, t, rHit, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)

	// Predicate absent from bloom -> section dropped.
	rMiss := newUnbucketedStreamSelector(ms,
		[]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "zzz")}, nil)
	res, err = openAndSelectStreams(ctx, t, rMiss, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Empty(t, res)
}

func TestStreamSelector_StreamLabelPredicateDropped(t *testing.T) {
	ctx := context.Background()
	// "app" is a stream label. A predicate on "app" must be dropped before
	// bloom matching, not treated as a structured-metadata bloom predicate.
	secs, closer := buildLabelBloomSection(t,
		[]labelPosting{
			{name: "app", value: "nginx", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		},
		nil,
	)
	defer closer()
	ms := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}
	r := newUnbucketedStreamSelector(ms,
		[]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}, nil)
	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)
}

func TestStreamSelector_PerObjectStreamIDReuse(t *testing.T) {
	ctx := context.Background()
	// Two sections in DIFFERENT objects both use stream ID 5, but only obj-b's
	// stream 5 satisfies the query.
	secsA, closeA := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "other", streamID: 5, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closeA()
	secsB, closeB := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "loki", streamID: 5, obj: "obj-b", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closeB()

	r := newUnbucketedStreamSelector(
		[]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "loki")},
		nil,
		nil)
	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), append(append([]*postings.Section{}, secsA...), secsB...))
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Equal(t, "obj-b", res[0].Section.ObjectPath)
	require.Equal(t, []int64{5}, streamIDs(res[0]))
}

// TestStreamSelector_InterleavedLogicalSections guards the production shape where
// one physical postings section holds rows for many logical (object, section)
// pairs. Stream ID 5 in obj-a/section 0 and stream ID 5 in obj-b/section 1 are
// distinct streams and must not be conflated; each logical section yields its
// own result.
func TestStreamSelector_InterleavedLogicalSections(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "loki", streamID: 5, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "app", value: "loki", streamID: 5, obj: "obj-b", section: 1, minTs: 10, maxTs: 20},
		{name: "app", value: "loki", streamID: 7, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "app", value: "other", streamID: 9, obj: "obj-b", section: 1, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	r := newUnbucketedStreamSelector(
		[]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "loki")},
		nil,
		nil)
	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)

	byKey := map[string][]int64{}
	for _, sr := range res {
		byKey[fmt.Sprintf("%s/%d", sr.Section.ObjectPath, sr.Section.SectionIndex)] = streamIDs(sr)
	}
	require.Len(t, byKey, 2)
	require.ElementsMatch(t, []int64{5, 7}, byKey["obj-a/0"])
	require.Equal(t, []int64{5}, byKey["obj-b/1"])
}

// TestStreamSelector_SecondMatcherOnlyKeyDropped guards that a logs section
// with rows for only a later matcher is dropped. obj-a/0 has
// both app and team; obj-b/1 has only team, so the app matcher has no rows for it.
func TestStreamSelector_SecondMatcherOnlyKeyDropped(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "loki", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "team", value: "x", streamID: 2, obj: "obj-b", section: 1, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	r := newUnbucketedStreamSelector([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "loki"),
		labels.MustNewMatcher(labels.MatchEqual, "team", "x"),
	}, nil, nil)

	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Equal(t, "obj-a", res[0].Section.ObjectPath)
	require.Equal(t, int64(0), res[0].Section.SectionIndex)
	require.Equal(t, []int64{1}, streamIDs(res[0]))
}

func TestStreamSelector_MatchAllRegexp(t *testing.T) {
	t.Run("keeps the streams that lack the label of a match-all selector next to another matcher", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "loki", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "loki", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "job", value: "worker", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "job", value: "worker", streamID: 3, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()

		r := newUnbucketedStreamSelector([]*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "loki"),
			labels.MustNewMatcher(labels.MatchRegexp, "job", ".*"),
		}, nil, nil)
		res, err := openAndSelectStreams(t.Context(), t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Len(t, res, 1)
		require.Equal(t, []int64{1, 2}, streamIDs(res[0]))
	})

	t.Run("returns an error for a request with only match-all selectors", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "loki", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()

		r := newUnbucketedStreamSelector([]*labels.Matcher{
			labels.MustNewMatcher(labels.MatchRegexp, "app", ".*"),
			labels.MustNewMatcher(labels.MatchRegexp, "job", ".*"),
		}, nil, nil)
		_, err := openAndSelectStreams(t.Context(), t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.EqualError(t, err, "stream selector requires at least one non-filter matcher")
	})

	t.Run("keeps the selector that negates a match-all selector as a matcher that selects no stream", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "loki", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "loki", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()

		r := newUnbucketedStreamSelector([]*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "loki"),
			labels.MustNewMatcher(labels.MatchNotRegexp, "team", ".*"),
		}, nil, nil)
		res, err := openAndSelectStreams(t.Context(), t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Empty(t, res)
	})

	t.Run("keeps a regular expression that matches the empty value and more as a filter", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "loki", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "loki", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "loki", streamID: 3, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "y", streamID: 3, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()

		r := newUnbucketedStreamSelector([]*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "app", "loki"),
			labels.MustNewMatcher(labels.MatchRegexp, "team", "x|"),
		}, nil, nil)
		res, err := openAndSelectStreams(t.Context(), t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Len(t, res, 1)
		require.Equal(t, []int64{1, 2}, streamIDs(res[0]))
	})

	t.Run("matches every value of a match-all selector, including a value with a newline", func(t *testing.T) {
		matchAll := labels.MustNewMatcher(labels.MatchRegexp, "team", ".*")

		require.True(t, isMatchAll(matchAll))
		for _, value := range []string{"", "x", "x\ny", "\n", "x\r\ny", "x\u2028y"} {
			require.Truef(t, matchAll.Matches(value), "the match-all selector must match %q", value)
		}
	})
}

func TestStreamSelector_SplitFiltersAndMatchers(t *testing.T) {
	const (
		ignoredSelector = iota
		filterSelector
		matcherSelector
	)
	cases := []struct {
		name     string
		selector *labels.Matcher
		want     int
	}{
		{"ignores the regular expression .*", labels.MustNewMatcher(labels.MatchRegexp, "team", ".*"), ignoredSelector},
		{"keeps the negated regular expression .* as a matcher", labels.MustNewMatcher(labels.MatchNotRegexp, "team", ".*"), matcherSelector},
		{"keeps a regular expression with .* and an alternative as a filter", labels.MustNewMatcher(labels.MatchRegexp, "team", ".*|x"), filterSelector},
		{"keeps a regular expression with a suffix after .* as a matcher", labels.MustNewMatcher(labels.MatchRegexp, "team", ".*x"), matcherSelector},
		{"keeps a regular expression with a prefix before .* as a matcher", labels.MustNewMatcher(labels.MatchRegexp, "team", "x.*"), matcherSelector},
		{"keeps the regular expression .+ as a matcher", labels.MustNewMatcher(labels.MatchRegexp, "team", ".+"), matcherSelector},
		{"keeps the regular expression (.*) as a filter", labels.MustNewMatcher(labels.MatchRegexp, "team", "(.*)"), filterSelector},
		{"keeps a regular expression with an empty alternative as a filter", labels.MustNewMatcher(labels.MatchRegexp, "team", "x|"), filterSelector},
		{"keeps the equality with an empty value as a filter", labels.MustNewMatcher(labels.MatchEqual, "team", ""), filterSelector},
		{"keeps the inequality with an empty value as a matcher", labels.MustNewMatcher(labels.MatchNotEqual, "team", ""), matcherSelector},
		{"keeps the inequality with a value as a filter", labels.MustNewMatcher(labels.MatchNotEqual, "team", "x"), filterSelector},
		{"keeps the equality with a value as a matcher", labels.MustNewMatcher(labels.MatchEqual, "team", "x"), matcherSelector},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			filters, matchers := newBucketedStreamSelector([]*labels.Matcher{nil, tc.selector, nil}, nil).splitFiltersAndMatchers()

			var wantFilters, wantMatchers []*labels.Matcher
			switch tc.want {
			case filterSelector:
				wantFilters = []*labels.Matcher{tc.selector}
			case matcherSelector:
				wantMatchers = []*labels.Matcher{tc.selector}
			}
			require.Equal(t, wantFilters, filters)
			require.Equal(t, wantMatchers, matchers)
		})
	}

	t.Run("splits every selector as LogQL does", func(t *testing.T) {
		var selectors []*labels.Matcher
		for _, tc := range cases {
			selectors = append(selectors, tc.selector)
		}

		filters, matchers := newBucketedStreamSelector(selectors, nil).splitFiltersAndMatchers()
		wantFilters, wantMatchers := syntaxutil.SplitFiltersAndMatchers(selectors)

		require.Equal(t, wantFilters, filters)
		require.Equal(t, wantMatchers, matchers)
	})
}

// TestStreamSelector_OnlyFiltersErrors guards that a query carrying only filters
// (which LogQL rejects before stream selection) returns an error rather than
// silently dropping streams.
func TestStreamSelector_OnlyFiltersErrors(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "loki", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	r := newUnbucketedStreamSelector(
		[]*labels.Matcher{labels.MustNewMatcher(labels.MatchNotEqual, "team", "bar")},
		nil,
		nil)
	_, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.Error(t, err)
}

func TestStreamSelector_TimePruningConservativeEnvelope(t *testing.T) {
	ctx := context.Background()
	// Two rows for the same section: one inside the window, one outside. The
	// time range of the rows of the matcher, [10,1000], overlaps [900,1100], so
	// both streams survive. This is the intended conservative behavior: exact
	// timestamp pruning happens downstream.
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "loki", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "app", value: "loki", streamID: 2, obj: "obj-a", section: 0, minTs: 1000, maxTs: 1000},
	}, nil)
	defer closer()

	r := newUnbucketedStreamSelector(
		[]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "loki")},
		nil,
		nil)
	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 900), time.Unix(0, 1100), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.ElementsMatch(t, []int64{1, 2}, streamIDs(res[0]))
}

// TestStreamSelector_MatchNotRegexp guards the filter negative-regexp
// path: env!~"prod.*" matches streams whose env fails the regex AND streams
// lacking env entirely. app=web seeds {1,2,3}; stream 1 has env=production
// (dropped), stream 2 has env=dev (kept), stream 3 lacks env (kept).
func TestStreamSelector_MatchNotRegexp(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "web", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "app", value: "web", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "app", value: "web", streamID: 3, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "env", value: "production", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "env", value: "dev", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	r := newUnbucketedStreamSelector([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "web"),
		labels.MustNewMatcher(labels.MatchNotRegexp, "env", "prod.*"),
	}, nil, nil)

	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.ElementsMatch(t, []int64{2, 3}, streamIDs(res[0]))
}

// TestStreamSelector_LogicalSectionAcrossPhysicalSections guards that one
// logical section whose label rows are split across several physical postings
// sections is read as a single section: each matcher's hits must union across
// every physical section before the per-section result is assembled. app=web
// lives in physical section 0, env=prod in section 1, region=us in section 2;
// stream 1 satisfies all three only when the physical sections are combined.
func TestStreamSelector_LogicalSectionAcrossPhysicalSections(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildSplitPostingsSections(t,
		[]labelPosting{
			{name: "app", value: "web", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "web", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		},
		[]labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		},
		[]labelPosting{
			{name: "region", value: "us", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		},
	)
	defer closer()
	require.Len(t, secs, 3, "fixture must produce three physical postings sections")

	r := newUnbucketedStreamSelector([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "web"),
		labels.MustNewMatcher(labels.MatchEqual, "env", "prod"),
		labels.MustNewMatcher(labels.MatchEqual, "region", "us"),
	}, nil, nil)

	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1, "the logical section resolves to one result across physical sections")
	require.Equal(t, "obj-a", res[0].Section.ObjectPath)
	require.Equal(t, int64(0), res[0].Section.SectionIndex)
	require.Equal(t, []int64{1}, streamIDs(res[0]))
}

// TestStreamSelector_MixedMatcherTypes guards an AND that mixes every matcher
// type in a single query: value-selecting MatchEqual/MatchRegexp seed the result,
// filter MatchNotEqual/MatchNotRegexp prune it. Only stream 1 satisfies
// app=web AND job=~"api.*" AND team!="sre" AND region!~"eu.*".
func TestStreamSelector_MixedMatcherTypes(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		// stream 1: matches all four.
		{name: "app", value: "web", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "job", value: "api-server", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "team", value: "platform", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "region", value: "us-east", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		// stream 2: team=sre fails team!="sre".
		{name: "app", value: "web", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "job", value: "api-worker", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "team", value: "sre", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		// stream 3: region=eu-west fails region!~"eu.*".
		{name: "app", value: "web", streamID: 3, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "job", value: "api-gateway", streamID: 3, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "region", value: "eu-west", streamID: 3, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		// stream 4: job=cron fails job=~"api.*".
		{name: "app", value: "web", streamID: 4, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		{name: "job", value: "cron", streamID: 4, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	r := newUnbucketedStreamSelector([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "web"),
		labels.MustNewMatcher(labels.MatchRegexp, "job", "api.*"),
		labels.MustNewMatcher(labels.MatchNotEqual, "team", "sre"),
		labels.MustNewMatcher(labels.MatchNotRegexp, "region", "eu.*"),
	}, nil, nil)

	res, err := openAndSelectStreams(ctx, t, r, time.Unix(0, 0), time.Unix(0, 1000), secs)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Equal(t, []int64{1}, streamIDs(res[0]))
}

func TestStreamSelector_SelectStreams(t *testing.T) {
	t.Run("applies the time window to the time range of the rows", func(t *testing.T) {
		const hour = int64(time.Hour)
		at := func(nanos int64) time.Time { return time.Unix(0, nanos) }

		selectIn := func(t *testing.T, sections []*postings.Section, matchers []*labels.Matcher, start, end time.Time) []SectionStreams {
			t.Helper()

			result, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, nil, nil), start, end, sections)
			require.NoError(t, err)
			return result
		}

		t.Run("a filter with rows of other streams in a later hour", func(t *testing.T) {
			sections, closer := buildLabelBloomSection(t, []labelPosting{
				{name: "app", value: "a", streamID: 1, obj: "o", section: 0, minTs: 10 * hour, maxTs: 11 * hour},
				{name: "team", value: "x", streamID: 1, obj: "o", section: 0, minTs: 10 * hour, maxTs: 11 * hour},
				{name: "app", value: "b", streamID: 2, obj: "o", section: 0, minTs: 13 * hour, maxTs: 14 * hour},
				{name: "env", value: "prod", streamID: 2, obj: "o", section: 0, minTs: 13 * hour, maxTs: 14 * hour},
			}, nil)
			defer closer()
			selector := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a"), labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev")}

			t.Run("keeps the stream with the time range of its own rows when the window overlaps only them", func(t *testing.T) {
				result := selectIn(t, sections, selector, at(10*hour+hour/2), at(10*hour+3*hour/4))

				require.Len(t, result, 1)
				require.Equal(t, []int64{1}, streamIDs(result[0]))
				require.Equal(t, 10*hour, result[0].MinTimestamp)
				require.Equal(t, 11*hour, result[0].MaxTimestamp)
			})

			t.Run("drops the section when the window lies in the gap between the rows", func(t *testing.T) {
				require.Empty(t, selectIn(t, sections, selector, at(12*hour), at(12*hour+hour/2)))
			})

			t.Run("drops the section when the window overlaps only a filter row of a stream outside the section", func(t *testing.T) {
				require.Empty(t, selectIn(t, sections, selector, at(13*hour), at(14*hour)))
			})

			t.Run("reports the union of the time ranges of the rows when the window overlaps all of them", func(t *testing.T) {
				result := selectIn(t, sections, selector, at(9*hour), at(15*hour))

				require.Len(t, result, 1)
				require.Equal(t, []int64{1}, streamIDs(result[0]))
				require.Equal(t, 10*hour, result[0].MinTimestamp)
				require.Equal(t, 14*hour, result[0].MaxTimestamp)
			})

			t.Run("keeps the section when the window touches the time range of the rows at an end", func(t *testing.T) {
				require.Len(t, selectIn(t, sections, selector, at(8*hour), at(10*hour)), 1)
				require.Len(t, selectIn(t, sections, selector, at(11*hour), at(12*hour)), 1)
			})

			t.Run("drops the section when the window ends one nanosecond before the rows start or starts one after they end", func(t *testing.T) {
				require.Empty(t, selectIn(t, sections, selector, at(8*hour), at(10*hour-1)))
				require.Empty(t, selectIn(t, sections, selector, at(11*hour+1), at(12*hour)))
			})

			t.Run("keeps the section and reports no time range when the request has no time range", func(t *testing.T) {
				for _, window := range []struct {
					name       string
					start, end time.Time
				}{
					{name: "the zero time", start: time.Time{}, end: time.Time{}},
					{name: "the Unix epoch", start: time.Unix(0, 0), end: time.Unix(0, 0)},
				} {
					t.Run(window.name, func(t *testing.T) {
						result := selectIn(t, sections, selector, window.start, window.end)

						require.Len(t, result, 1)
						require.Equal(t, []int64{1}, streamIDs(result[0]))
						require.Zero(t, result[0].MinTimestamp)
						require.Zero(t, result[0].MaxTimestamp)
					})
				}
			})
		})

		t.Run("one postings section with rows of one matcher at different times", func(t *testing.T) {
			sections, closer := buildLabelBloomSection(t, []labelPosting{
				{name: "app", value: "a", streamID: 1, obj: "o", section: 0, minTs: 10 * hour, maxTs: 11 * hour},
				{name: "app", value: "b", streamID: 2, obj: "o", section: 0, minTs: 13 * hour, maxTs: 13 * hour},
			}, nil)
			defer closer()

			t.Run("keeps the streams of all the rows when the window overlaps only the later row", func(t *testing.T) {
				result := selectIn(t, sections, []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", "a|b")}, at(12*hour), at(14*hour))

				require.Len(t, result, 1)
				require.Equal(t, []int64{1, 2}, streamIDs(result[0]))
				require.Equal(t, 10*hour, result[0].MinTimestamp)
				require.Equal(t, 13*hour, result[0].MaxTimestamp)
			})
		})

		t.Run("one postings section with a later row that starts and ends earlier than the first", func(t *testing.T) {
			sections, closer := buildLabelBloomSection(t, []labelPosting{
				{name: "app", value: "a", streamID: 1, obj: "o", section: 0, minTs: 13 * hour, maxTs: 13 * hour},
				{name: "app", value: "b", streamID: 2, obj: "o", section: 0, minTs: 10 * hour, maxTs: 11 * hour},
			}, nil)
			defer closer()

			t.Run("keeps the earliest start and the latest end of the rows when the window overlaps only the first row", func(t *testing.T) {
				result := selectIn(t, sections, []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", "a|b")}, at(12*hour+hour/2), at(14*hour))

				require.Len(t, result, 1)
				require.Equal(t, []int64{1, 2}, streamIDs(result[0]))
				require.Equal(t, 10*hour, result[0].MinTimestamp)
				require.Equal(t, 13*hour, result[0].MaxTimestamp)
			})
		})

		t.Run("a logs section in two postings sections with rows at different times", func(t *testing.T) {
			sections, closer := buildSplitPostingsSections(t,
				[]labelPosting{
					{name: "app", value: "a", streamID: 1, obj: "o", section: 0, minTs: 10 * hour, maxTs: 10 * hour},
					{name: "env", value: "prod", streamID: 1, obj: "o", section: 0, minTs: 10 * hour, maxTs: 10 * hour},
				},
				[]labelPosting{
					{name: "app", value: "b", streamID: 2, obj: "o", section: 0, minTs: 13 * hour, maxTs: 13 * hour},
					{name: "env", value: "prod", streamID: 3, obj: "o", section: 0, minTs: 13 * hour, maxTs: 13 * hour},
				},
			)
			defer closer()
			require.Len(t, sections, 2)

			t.Run("keeps only the streams whose rows overlap the window", func(t *testing.T) {
				result := selectIn(t, sections, []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", "a|b")}, at(12*hour), at(14*hour))

				require.Len(t, result, 1)
				require.Equal(t, []int64{2}, streamIDs(result[0]))
			})

			t.Run("keeps the streams of every row that the window overlaps", func(t *testing.T) {
				result := selectIn(t, sections, []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", "a|b")}, at(9*hour), at(14*hour))

				require.Len(t, result, 1)
				require.Equal(t, []int64{1, 2}, streamIDs(result[0]))
			})

			t.Run("keeps the streams of the other rows when the window also overlaps a filter row of another stream", func(t *testing.T) {
				matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", "a|b"), labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev")}

				result := selectIn(t, sections, matchers, at(9*hour), at(14*hour))

				require.Len(t, result, 1)
				require.Equal(t, []int64{1, 2}, streamIDs(result[0]))
			})

			t.Run("keeps only the streams of the rows in the window when each postings section has a filter row", func(t *testing.T) {
				matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", "a|b"), labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev")}

				result := selectIn(t, sections, matchers, at(13*hour), at(14*hour))

				require.Len(t, result, 1)
				require.Equal(t, []int64{2}, streamIDs(result[0]))
				require.Equal(t, 13*hour, result[0].MinTimestamp)
				require.Equal(t, 13*hour, result[0].MaxTimestamp)
			})
		})

		t.Run("a stream whose filter rows start before its matcher rows", func(t *testing.T) {
			sections, closer := buildLabelBloomSection(t, []labelPosting{
				{name: "app", value: "a", streamID: 1, obj: "o", section: 0, minTs: 10 * hour, maxTs: 11 * hour},
				{name: "env", value: "prod", streamID: 1, obj: "o", section: 0, minTs: 8 * hour, maxTs: 9 * hour},
			}, nil)
			defer closer()

			t.Run("reports the earliest start of the rows that the window overlaps", func(t *testing.T) {
				result := selectIn(t, sections, []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a"), labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev")}, at(7*hour), at(15*hour))

				require.Len(t, result, 1)
				require.Equal(t, 8*hour, result[0].MinTimestamp)
				require.Equal(t, 11*hour, result[0].MaxTimestamp)
			})
		})
	})

	t.Run("evaluates filters", func(t *testing.T) {
		t.Run("keeps a stream above the highest stream of the filter label when it lacks the label", func(t *testing.T) {
			result := selectPostings(t,
				[]labelPosting{streamPosting("app", "a", 1), streamPosting("app", "a", 9), streamPosting("env", "dev", 1)},
				newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev"),
			)

			require.Len(t, result, 1)
			require.Equal(t, []int64{9}, streamIDs(result[0]))
		})

		t.Run("keeps the streams of a section when a filter has no row but another filter has", func(t *testing.T) {
			result := selectPostings(t,
				[]labelPosting{streamPosting("app", "a", 1), streamPosting("env", "prod", 1)},
				newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev"), newMatcher(labels.MatchNotEqual, "team", "b"),
			)

			require.Len(t, result, 1)
			require.Equal(t, []int64{1}, streamIDs(result[0]))
		})

		t.Run("applies two filters that share a label name", func(t *testing.T) {
			result := selectPostings(t,
				[]labelPosting{streamPosting("app", "a", 1), streamPosting("app", "a", 2), streamPosting("app", "a", 3), streamPosting("env", "dev", 1), streamPosting("env", "staging", 2)},
				newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev"), newMatcher(labels.MatchNotEqual, "env", "staging"),
			)

			require.Len(t, result, 1)
			require.Equal(t, []int64{3}, streamIDs(result[0]))
		})

	})

	t.Run("evaluates matchers that share a label name", func(t *testing.T) {
		t.Run("returns no stream when the matchers match different streams", func(t *testing.T) {
			result := selectPostings(t,
				[]labelPosting{streamPosting("app", "loki", 1), streamPosting("app", "mimir", 2)},
				newMatcher(labels.MatchRegexp, "app", "lo.*"), newMatcher(labels.MatchEqual, "app", "mimir"),
			)

			require.Empty(t, result)
		})

		t.Run("keeps a stream that both matchers match", func(t *testing.T) {
			result := selectPostings(t,
				[]labelPosting{streamPosting("app", "loki", 1), streamPosting("app", "mimir", 2)},
				newMatcher(labels.MatchRegexp, "app", "lo.*"), newMatcher(labels.MatchRegexp, "app", ".*ki"),
			)

			require.Len(t, result, 1)
			require.Equal(t, []int64{1}, streamIDs(result[0]))
		})
	})

	t.Run("unions rows whose streams lie in different bytes of the bitmap", func(t *testing.T) {
		selectIn := func(t *testing.T, appStreams map[string]int64) []SectionStreams {
			t.Helper()

			var labelsIn []labelPosting
			for value, streamID := range appStreams {
				labelsIn = append(labelsIn,
					labelPosting{name: "app", value: value, streamID: streamID, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
					labelPosting{name: "team", value: "x", streamID: streamID, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
				)
			}
			sections, closer := buildLabelBloomSection(t, labelsIn, nil)
			t.Cleanup(closer)
			matchers := []*labels.Matcher{newMatcher(labels.MatchRegexp, "app", "a|b|c"), newMatcher(labels.MatchEqual, "team", "x")}
			result, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, nil, nil), time.Unix(0, 0), time.Unix(0, 1000), sections)
			require.NoError(t, err)
			return result
		}

		t.Run("unions the rows of streams in different bitmap bytes when the shortest row comes first", func(t *testing.T) {
			result := selectIn(t, map[string]int64{"a": 1, "b": 9, "c": 70})

			require.Len(t, result, 1)
			require.Equal(t, []int64{1, 9, 70}, streamIDs(result[0]))
		})

		t.Run("unions the rows of streams in different bitmap bytes when the longest row comes first", func(t *testing.T) {
			result := selectIn(t, map[string]int64{"a": 70, "b": 9, "c": 1})

			require.Len(t, result, 1)
			require.Equal(t, []int64{1, 9, 70}, streamIDs(result[0]))
		})
	})

	t.Run("admits sections by equality predicate", func(t *testing.T) {
		selectIn := func(t *testing.T, labelsIn []labelPosting, bloomsIn []bloomPosting, predicates ...*labels.Matcher) []SectionStreams {
			t.Helper()

			sections, closer := buildLabelBloomSection(t, labelsIn, bloomsIn)
			t.Cleanup(closer)
			matchers := []*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")}
			result, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), sections)
			require.NoError(t, err)
			return result
		}

		t.Run("drops the section when the first equality predicate misses its bloom and the second hits", func(t *testing.T) {
			result := selectIn(t,
				[]labelPosting{{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20}},
				[]bloomPosting{
					{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0},
					{columnName: "span_id", values: []string{"s1"}, streamID: 1, obj: "obj-a", section: 0},
				},
				newMatcher(labels.MatchEqual, "trace_id", "zzz"), newMatcher(labels.MatchEqual, "span_id", "s1"),
			)

			require.Empty(t, result)
		})

		t.Run("keeps only the sections of the object whose bloom hits when two objects share a section index", func(t *testing.T) {
			result := selectIn(t,
				[]labelPosting{
					{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
					{name: "app", value: "a", streamID: 1, obj: "obj-b", section: 0, minTs: 10, maxTs: 20},
				},
				[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0}},
				newMatcher(labels.MatchEqual, "trace_id", "abc"),
			)

			require.Len(t, result, 1)
			require.Equal(t, "obj-a", result[0].Section.ObjectPath)
		})

		t.Run("keeps only the section of the object whose bloom hits when two sections of the object match", func(t *testing.T) {
			result := selectIn(t,
				[]labelPosting{
					{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
					{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 1, minTs: 10, maxTs: 20},
				},
				[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 1}},
				newMatcher(labels.MatchEqual, "trace_id", "abc"),
			)

			require.Len(t, result, 1)
			require.Equal(t, int64(1), result[0].Section.SectionIndex)
		})

		t.Run("drops the section when a predicate names a filter label that the section has no row for and the bloom misses", func(t *testing.T) {
			sections, closer := buildLabelBloomSection(t, []labelPosting{
				{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			}, nil)
			defer closer()
			matchers := []*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "team", "b")}
			predicates := []*labels.Matcher{newMatcher(labels.MatchEqual, "team", "x")}

			result, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), sections)

			require.NoError(t, err)
			require.Empty(t, result)
		})

		t.Run("drops the section when a predicate names a filter that has no row, even if another filter has a row", func(t *testing.T) {
			sections, closer := buildLabelBloomSection(t, []labelPosting{
				{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
				{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			}, nil)
			defer closer()
			selectors := []*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev"), newMatcher(labels.MatchNotEqual, "team", "b")}
			predicates := []*labels.Matcher{newMatcher(labels.MatchEqual, "team", "x")}

			result, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(selectors, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), sections)

			require.NoError(t, err)
			require.Empty(t, result)
		})

		t.Run("keeps the section when the bloom filter holds the value of a predicate on a filter that has no row", func(t *testing.T) {
			sections, closer := buildLabelBloomSection(t, []labelPosting{
				{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
				{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			}, []bloomPosting{
				{columnName: "team", values: []string{"x"}, streamID: 1, obj: "obj-a", section: 0},
			})
			defer closer()
			selectors := []*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev"), newMatcher(labels.MatchNotEqual, "team", "b")}
			predicates := []*labels.Matcher{newMatcher(labels.MatchEqual, "team", "x")}

			result, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(selectors, predicates, nil), time.Unix(0, 0), time.Unix(0, 1000), sections)

			require.NoError(t, err)
			require.Len(t, result, 1)
		})

		t.Run("drops the section when a stream label predicate hits and another predicate misses its bloom", func(t *testing.T) {
			result := selectIn(t,
				[]labelPosting{
					{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
					{name: "team", value: "x", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
				},
				[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0}},
				newMatcher(labels.MatchEqual, "team", "x"), newMatcher(labels.MatchEqual, "trace_id", "zzz"),
			)

			require.Empty(t, result)
		})
	})

	t.Run("returns the sections in the order of their object path and section index", func(t *testing.T) {
		var labelsIn []labelPosting
		for _, obj := range []string{"obj-d", "obj-b", "obj-c", "obj-a"} {
			for section := int64(3); section >= 0; section-- {
				labelsIn = append(labelsIn, labelPosting{name: "app", value: "a", streamID: 1, obj: obj, section: section, minTs: 10, maxTs: 20})
			}
		}

		result := selectPostings(t, labelsIn, newMatcher(labels.MatchEqual, "app", "a"))

		require.Len(t, result, 16)
		require.True(t, sort.SliceIsSorted(result, func(i, j int) bool {
			a, b := result[i].Section, result[j].Section
			return a.ObjectPath < b.ObjectPath || (a.ObjectPath == b.ObjectPath && a.SectionIndex < b.SectionIndex)
		}))
	})

	// replaceScanner replaces the scanner of an opened selector with one whose readers were built for
	// the given matchers and filters only, with no predicate. The selector closes the new scanner.
	replaceScanner := func(t *testing.T, selector *streamSelector, section *postings.Section, matchers, filters []postings.CompiledMatcher) {
		t.Helper()

		require.NoError(t, selector.scanners[0].Close())
		readers, err := postings.NewScannerReaders(section, matchers, filters, nil, nil, nil, nil, false)
		require.NoError(t, err)
		require.NoError(t, readers.Open(t.Context()))
		selector.scanners[0] = postings.NewScanner(section, readers)
	}

	for _, test := range []struct {
		name         string
		withMatchers bool
		withFilters  bool
		wantErr      string
	}{
		{
			name:    "returns an error when a postings scanner has no matcher reader",
			wantErr: "index object index-object section 0: match labels reader not provided",
		},
		{
			name:         "returns an error when a postings scanner has no filter reader",
			withMatchers: true,
			wantErr:      "index object index-object section 0: label streams reader not provided",
		},
		{
			name:         "returns an error when a postings scanner has no predicate reader",
			withMatchers: true,
			withFilters:  true,
			wantErr:      "predicate bloom hits reader not provided",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			secs, closer := buildLabelBloomSection(t,
				[]labelPosting{
					{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
					{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
				},
				[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0}},
			)
			defer closer()
			selectors := []*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev")}
			predicates := []*labels.Matcher{newMatcher(labels.MatchEqual, "trace_id", "abc")}
			selector := newUnbucketedStreamSelector(selectors, predicates, nil)
			require.NoError(t, selector.open(t.Context(), secs, maxConcurrentSectionOpens))
			t.Cleanup(func() { require.NoError(t, selector.close()) })

			var matchers, filters []postings.CompiledMatcher
			if test.withMatchers {
				matchers = selector.compiledMatchers
			}
			if test.withFilters {
				filters = selector.compiledFilters
			}
			replaceScanner(t, selector, secs[0], matchers, filters)

			_, err := selector.selectStreams(t.Context(), time.Unix(0, 0), time.Unix(0, 1000))

			require.EqualError(t, err, test.wantErr)
		})
	}

	t.Run("returns an error when the selector reads only the predicate admissions", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		selector := newPredicateAdmissionsStreamSelector(newMatcher(labels.MatchEqual, "trace_id", "abc"))
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		_, err := selector.selectStreams(t.Context(), time.Time{}, time.Time{})

		require.EqualError(t, err, "stream selector not built for an unbucketed scan")
	})

	t.Run("returns an error when the selector is not open", func(t *testing.T) {
		results, err := newUnbucketedStreamSelector(nil, nil, nil).selectStreams(t.Context(), time.Unix(0, 0), time.Unix(0, 1000))

		require.EqualError(t, err, "stream selector not opened")
		require.Empty(t, results)
	})

	t.Run("returns no section and no error when the stream selector has no selectors", func(t *testing.T) {
		selector := newUnbucketedStreamSelector(nil, nil, nil)
		require.NoError(t, selector.open(t.Context(), nil, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		results, err := selector.selectStreams(t.Context(), time.Unix(0, 0), time.Unix(0, 1000))

		require.NoError(t, err)
		require.Empty(t, results)
	})

	t.Run("returns an error when the selector is closed before the selection", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		t.Cleanup(closer)
		selector := newUnbucketedStreamSelector([]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")}, nil, nil)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		require.NoError(t, selector.close())

		results, err := selector.selectStreams(t.Context(), time.Unix(0, 0), time.Unix(0, 1000))

		require.EqualError(t, err, "stream selector not opened")
		require.Empty(t, results)
	})

	t.Run("returns the context error when the context is canceled after the selector opens", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		t.Cleanup(closer)
		selector := newUnbucketedStreamSelector([]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")}, nil, nil)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })
		canceled, cancel := context.WithCancel(t.Context())
		cancel()

		results, err := selector.selectStreams(canceled, time.Unix(0, 0), time.Unix(0, 1000))

		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, results)
	})
}

func TestStreamSelector_Open(t *testing.T) {
	t.Run("names the postings section whose readers fail to build", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
		}, nil)
		defer closer()
		selector := newBucketedStreamSelector(
			[]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")},
			[]*labels.Matcher{newMatcher(labels.MatchEqual, "trace_id", "a"), newMatcher(labels.MatchEqual, "trace_id", "b")},
		)

		err := selector.open(t.Context(), sections, maxConcurrentSectionOpens)

		require.EqualError(t, err, `index object index-object section 0: creating scanner readers: duplicate equal-predicate name "trace_id" ("a", "b"); PredicateBloomHits assumes distinct names`)
	})
}

func TestStreamSelector_ScanUnbucketedRows(t *testing.T) {
	t.Run("reads no filter rows when no section has a stream that matches every matcher", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "team", value: "x", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchEqual, "team", "x"), newMatcher(labels.MatchNotEqual, "env", "dev")}

		selector := newUnbucketedStreamSelector(matchers, nil, nil)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		rs, err := selector.scanUnbucketedRows(t.Context())

		require.NoError(t, err)
		require.NotEmpty(t, rs.matcherGroups.groups())
		require.Empty(t, rs.filterGroups.groups())
	})

	t.Run("reads the filter rows only of the logs sections that have a stream matching every matcher", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "b", streamID: 2, obj: "obj-a", section: 1, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 2, obj: "obj-a", section: 1, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 3, obj: "obj-a", section: 2, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev")}

		selector := newUnbucketedStreamSelector(matchers, nil, nil)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		rs, err := selector.scanUnbucketedRows(t.Context())

		require.NoError(t, err)
		groups := rs.filterGroups.groups()
		require.Len(t, groups, 1)
		require.Equal(t, postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}, groups[0].section)
	})

	t.Run("returns an error when the selector is not open", func(t *testing.T) {
		_, err := newUnbucketedStreamSelector(nil, nil, nil).scanUnbucketedRows(t.Context())

		require.EqualError(t, err, "stream selector not opened")
	})

	t.Run("returns an error when the selector is bucketed", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
		}, nil)
		defer closer()
		selector := newBucketedStreamSelector([]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")}, nil)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		_, err := selector.scanUnbucketedRows(t.Context())

		require.EqualError(t, err, "stream selector not built for an unbucketed scan")
	})

	t.Run("returns an error when the selector reads only the predicate admissions", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		selector := newPredicateAdmissionsStreamSelector(newMatcher(labels.MatchEqual, "trace_id", "abc"))
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		_, err := selector.scanUnbucketedRows(t.Context())

		require.EqualError(t, err, "stream selector not built for an unbucketed scan")
	})
}

func TestNewPredicateAdmissionsStreamSelector(t *testing.T) {
	for _, test := range []struct {
		name      string
		predicate *labels.Matcher
		message   string
	}{
		{
			name:      "panics when the predicate is a negative equality",
			predicate: newMatcher(labels.MatchNotEqual, "trace_id", "abc"),
			message:   `predicate admissions stream selector needs an equality predicate with a non-empty value, got trace_id!="abc"`,
		},
		{
			name:      "panics when the predicate is a regular expression",
			predicate: newMatcher(labels.MatchRegexp, "trace_id", "abc.*"),
			message:   `predicate admissions stream selector needs an equality predicate with a non-empty value, got trace_id=~"abc.*"`,
		},
		{
			name:      "panics when the predicate is an equality with an empty value",
			predicate: newMatcher(labels.MatchEqual, "trace_id", ""),
			message:   `predicate admissions stream selector needs an equality predicate with a non-empty value, got trace_id=""`,
		},
		{
			name:    "panics when the predicate is nil",
			message: `predicate admissions stream selector needs an equality predicate with a non-empty value, got <nil>`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.PanicsWithValue(t, test.message, func() { newPredicateAdmissionsStreamSelector(test.predicate) })
		})
	}
}

func TestStreamSelector_ScanPredicateAdmissions(t *testing.T) {
	t.Run("answers the predicate of a stream selector that has no selectors", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t,
			[]labelPosting{
				{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
				{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 1, minTs: 10, maxTs: 20},
			},
			[]bloomPosting{
				{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0},
				{columnName: "trace_id", values: []string{"xyz"}, streamID: 1, obj: "obj-a", section: 1},
			},
		)
		defer closer()
		selector := newPredicateAdmissionsStreamSelector(newMatcher(labels.MatchEqual, "trace_id", "abc"))
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		admissions, err := selector.scanPredicateAdmissions(t.Context())

		require.NoError(t, err)
		require.Len(t, admissions, 1)
		require.True(t, admissions.admitSection(postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}))
		require.False(t, admissions.admitSection(postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 1}))
	})

	t.Run("returns an error when the selector scanned the predicate admissions already", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t,
			[]labelPosting{{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20}},
			[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0}},
		)
		defer closer()
		selector := newUnbucketedStreamSelector(
			[]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")},
			[]*labels.Matcher{newMatcher(labels.MatchEqual, "trace_id", "abc")},
			nil,
		)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })
		_, err := selector.scanPredicateAdmissions(t.Context())
		require.NoError(t, err)

		_, err = selector.scanPredicateAdmissions(t.Context())

		require.EqualError(t, err, "stream selector already scanned the predicate admissions")
	})

	t.Run("returns an error when the selector scans the predicate admissions again after a scan failed", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t,
			[]labelPosting{{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20}},
			[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0}},
		)
		defer closer()
		selector := newUnbucketedStreamSelector(
			[]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")},
			[]*labels.Matcher{newMatcher(labels.MatchEqual, "trace_id", "abc")},
			nil,
		)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := selector.scanPredicateAdmissions(canceled)
		require.ErrorIs(t, err, context.Canceled)

		_, err = selector.scanPredicateAdmissions(t.Context())

		require.EqualError(t, err, "stream selector already scanned the predicate admissions")
	})

	t.Run("scans the predicate admissions again when the selector is closed and opened again", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t,
			[]labelPosting{{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20}},
			[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0}},
		)
		defer closer()
		selector := newUnbucketedStreamSelector(
			[]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")},
			[]*labels.Matcher{newMatcher(labels.MatchEqual, "trace_id", "abc")},
			nil,
		)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		_, err := selector.scanPredicateAdmissions(t.Context())
		require.NoError(t, err)
		require.NoError(t, selector.close())
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		again, err := selector.scanPredicateAdmissions(t.Context())

		require.NoError(t, err)
		require.True(t, again.admitSection(postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}))
	})
}

func TestStreamSelector_ScanBucketedRows(t *testing.T) {
	layout := streams.DefaultShardLayout()
	scan := func(t *testing.T, sections []*postings.Section, matchers ...*labels.Matcher) *bucketedSelectorSectionMatches {
		t.Helper()

		selector := newBucketedStreamSelector(matchers, nil)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		matches, err := selector.scanBucketedRows(t.Context(), layout)
		require.NoError(t, err)
		return matches
	}
	scanError := func(ctx context.Context, t *testing.T, layout streams.ShardLayout, sections []*postings.Section, matchers ...*labels.Matcher) error {
		t.Helper()

		selector := newBucketedStreamSelector(matchers, nil)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		_, err := selector.scanBucketedRows(ctx, layout)
		return err
	}
	inBuckets := func(matches *bucketedSelectorSectionMatches, from, to uint32) []SectionStreams {
		return mustSectionStreams(matches, nil, hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: from, To: to}), requestTimeWindow{})
	}

	t.Run("lists the streams of the rows that cover each shard bucket", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "app", value: "b", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 20},
		}, nil)
		defer closer()

		matches := scan(t, sections, newMatcher(labels.MatchRegexp, "app", "a|b"))

		require.Equal(t, []int64{1}, streamIDs(inBuckets(matches, 3, 3)[0]))
		require.Equal(t, []int64{2}, streamIDs(inBuckets(matches, 20, 20)[0]))
		require.Empty(t, inBuckets(matches, 4, 19))
		require.Equal(t, []int64{1, 2}, streamIDs(inBuckets(matches, 0, 31)[0]))
	})

	t.Run("lists the streams that a read of the same bucket range lists", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "app", value: "b", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 20},
			{name: "env", value: "prod", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{newMatcher(labels.MatchRegexp, "app", "a|b"), newMatcher(labels.MatchNotEqual, "env", "dev")}
		matches := scan(t, sections, matchers...)

		for _, bucketRange := range []postings.ShardBucketRange{{From: 3, To: 3}, {From: 20, To: 20}, {From: 0, To: 31}} {
			read, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, nil, &bucketRange), time.Time{}, time.Time{}, sections)
			require.NoError(t, err)
			require.Len(t, read, 1)

			got := inBuckets(matches, bucketRange.From, bucketRange.To)

			require.Len(t, got, 1, "bucket range %v", bucketRange)
			require.Equal(t, streamIDs(read[0]), streamIDs(got[0]), "bucket range %v", bucketRange)
		}
	})

	t.Run("drops a stream that fails a filter row of another shard bucket in a bucket with no filter row", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "app", value: "a", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 20},
			{name: "env", value: "dev", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
		}, nil)
		defer closer()

		matches := scan(t, sections, newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev"))

		for _, bucket := range []uint32{3, 20} {
			got := inBuckets(matches, bucket, bucket)

			require.Len(t, got, 1, "bucket %d", bucket)
			require.Equal(t, []int64{2}, streamIDs(got[0]), "bucket %d", bucket)
		}
	})

	t.Run("keeps only the streams of the rows in the window when the rows lie in two postings sections", func(t *testing.T) {
		const hour = int64(time.Hour)
		sections, closer := buildSplitPostingsSections(t,
			[]labelPosting{
				{name: "app", value: "a", streamID: 1, obj: "o", section: 0, minTs: 10 * hour, maxTs: 10 * hour},
				{name: "env", value: "prod", streamID: 1, obj: "o", section: 0, minTs: 10 * hour, maxTs: 10 * hour},
			},
			[]labelPosting{
				{name: "app", value: "b", streamID: 2, obj: "o", section: 0, minTs: 13 * hour, maxTs: 13 * hour},
				{name: "env", value: "prod", streamID: 3, obj: "o", section: 0, minTs: 13 * hour, maxTs: 13 * hour},
			},
		)
		defer closer()
		app := newMatcher(labels.MatchRegexp, "app", "a|b")

		for _, matchers := range [][]*labels.Matcher{{app}, {app, newMatcher(labels.MatchNotEqual, "env", "dev")}} {
			matches := scan(t, sections, matchers...)

			got := mustSectionStreams(matches, nil, nil, requestTimeWindow{startNS: 12 * hour, endNS: 14 * hour})

			require.Len(t, got, 1)
			require.Equal(t, []int64{2}, streamIDs(got[0]))
		}
	})

	t.Run("returns an error that names the postings section and the label name when a row has a span outside the layout", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 40},
		}, nil)
		defer closer()

		err := scanError(t.Context(), t, layout, sections, newMatcher(labels.MatchEqual, "app", "a"))

		require.ErrorIs(t, err, ErrCorruptIndex)
		require.EqualError(t, err, `index object index-object section 0: corrupt index: label row for the label name "app" in obj-a section 0 has shard bucket span [40, 40], which does not fit the 32 buckets of the layout`)
	})

	t.Run("returns an error when a row has a span outside a layout with fewer buckets", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 20},
		}, nil)
		defer closer()

		err := scanError(t.Context(), t, streams.MustShardLayoutFromBuckets(8), sections, newMatcher(labels.MatchEqual, "app", "a"))

		require.ErrorIs(t, err, ErrCorruptIndex)
		require.EqualError(t, err, `index object index-object section 0: corrupt index: label row for the label name "app" in obj-a section 0 has shard bucket span [20, 20], which does not fit the 8 buckets of the layout`)
	})

	t.Run("returns an error when a filter row has a span outside the layout", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "env", value: "dev", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 40},
		}, nil)
		defer closer()

		err := scanError(t.Context(), t, layout, sections, newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev"))

		require.ErrorIs(t, err, ErrCorruptIndex)
		require.EqualError(t, err, `index object index-object section 0: corrupt index: label row for the label name "env" in obj-a section 0 has shard bucket span [40, 40], which does not fit the 32 buckets of the layout`)
	})

	t.Run("returns the error of the context when it is canceled", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
		}, nil)
		defer closer()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := scanError(ctx, t, layout, sections, newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev"))

		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("returns an error when a postings scanner has no reader for the rows that the scan needs", func(t *testing.T) {
		for _, test := range []struct {
			name         string
			withMatchers bool
			wantErr      string
		}{
			{name: "returns the matcher reader error when the scanner has no matcher reader", wantErr: "index object index-object section 0: match labels reader not provided"},
			{name: "returns the filter reader error when the scanner has no filter reader", withMatchers: true, wantErr: "index object index-object section 0: label streams reader not provided"},
		} {
			t.Run(test.name, func(t *testing.T) {
				sections, closer := buildLabelBloomSection(t, []labelPosting{
					{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
					{name: "env", value: "dev", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
				}, nil)
				defer closer()
				selector := newBucketedStreamSelector([]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev")}, nil)
				require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
				t.Cleanup(func() { require.NoError(t, selector.close()) })
				var matchers []postings.CompiledMatcher
				if test.withMatchers {
					matchers = selector.compiledMatchers
				}
				require.NoError(t, selector.scanners[0].Close())
				readers, err := postings.NewScannerReaders(sections[0], matchers, nil, nil, nil, nil, nil, true)
				require.NoError(t, err)
				require.NoError(t, readers.Open(t.Context()))
				selector.scanners[0] = postings.NewScanner(sections[0], readers)

				_, err = selector.scanBucketedRows(t.Context(), layout)

				require.EqualError(t, err, test.wantErr)
			})
		}
	})

	t.Run("lists only the streams that every matcher and every filter keeps when the selector has several of each", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "app", value: "a", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "app", value: "a", streamID: 3, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "app", value: "a", streamID: 4, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "region", value: "eu", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "region", value: "eu", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "region", value: "eu", streamID: 3, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "env", value: "dev", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "team", value: "y", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
		}, nil)
		defer closer()

		matches := scan(t, sections,
			newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchEqual, "region", "eu"),
			newMatcher(labels.MatchNotEqual, "env", "dev"), newMatcher(labels.MatchNotEqual, "team", "y"))

		got := mustSectionStreams(matches, nil, nil, requestTimeWindow{})
		require.Len(t, got, 1)
		require.Equal(t, []int64{3}, streamIDs(got[0]))
	})

	t.Run("applies the equality predicates of the selector to the sections that it keeps", func(t *testing.T) {
		for _, test := range []struct {
			name         string
			value        string
			wantSections int
		}{
			{name: "keeps the section when the bloom holds the value", value: "abc", wantSections: 1},
			{name: "drops the section when the bloom lacks the value", value: "xyz", wantSections: 0},
		} {
			t.Run(test.name, func(t *testing.T) {
				sections, closer := buildLabelBloomSection(t,
					[]labelPosting{{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3}},
					[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0}})
				defer closer()
				selector := newBucketedStreamSelector(
					[]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")},
					[]*labels.Matcher{newMatcher(labels.MatchEqual, "trace_id", test.value)})
				require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
				t.Cleanup(func() { require.NoError(t, selector.close()) })
				matches, err := selector.scanBucketedRows(t.Context(), layout)
				require.NoError(t, err)
				admissions, err := selector.scanPredicateAdmissions(t.Context())
				require.NoError(t, err)

				got := mustSectionStreams(matches, admissions, nil, requestTimeWindow{})

				require.Len(t, got, test.wantSections)
			})
		}
	})

	t.Run("names the second postings section when its matcher row has a corrupt span", func(t *testing.T) {
		sections, closer := buildSplitPostingsSections(t,
			[]labelPosting{{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3}},
			[]labelPosting{{name: "app", value: "b", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 40}})
		defer closer()

		err := scanError(t.Context(), t, layout, sections, newMatcher(labels.MatchRegexp, "app", "a|b"))

		require.EqualError(t, err, `index object index-object section 1: corrupt index: label row for the label name "app" in obj-a section 0 has shard bucket span [40, 40], which does not fit the 32 buckets of the layout`)
	})

	t.Run("names the second postings section when its filter row has a corrupt span", func(t *testing.T) {
		sections, closer := buildSplitPostingsSections(t,
			[]labelPosting{{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3}},
			[]labelPosting{{name: "env", value: "dev", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 40}})
		defer closer()

		err := scanError(t.Context(), t, layout, sections, newMatcher(labels.MatchEqual, "app", "a"), newMatcher(labels.MatchNotEqual, "env", "dev"))

		require.EqualError(t, err, `index object index-object section 1: corrupt index: label row for the label name "env" in obj-a section 0 has shard bucket span [40, 40], which does not fit the 32 buckets of the layout`)
	})

	t.Run("lists no section when there is no matcher", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
		}, nil)
		defer closer()

		matches := scan(t, sections)

		require.Empty(t, inBuckets(matches, 0, 31))
	})

	t.Run("returns an error when the selector is not open", func(t *testing.T) {
		_, err := newBucketedStreamSelector(nil, nil).scanBucketedRows(t.Context(), layout)

		require.EqualError(t, err, "stream selector not opened")
	})

	t.Run("returns an error when the selector is unbucketed", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")}

		for name, selector := range map[string]*streamSelector{
			"returns an error when the selector is unbucketed and has a bucket range":  newUnbucketedStreamSelector(matchers, nil, &postings.ShardBucketRange{From: 0, To: 31}),
			"returns an error when the selector is unbucketed and has no bucket range": newUnbucketedStreamSelector(matchers, nil, nil),
		} {
			t.Run(name, func(t *testing.T) {
				require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
				t.Cleanup(func() { require.NoError(t, selector.close()) })

				_, err := selector.scanBucketedRows(t.Context(), layout)

				require.EqualError(t, err, "stream selector not built for a bucketed scan")
			})
		}
	})

	t.Run("returns an error when the selector scanned the label rows already", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
		}, nil)
		defer closer()
		selector := newBucketedStreamSelector([]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")}, nil)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })
		first, err := selector.scanBucketedRows(t.Context(), layout)
		require.NoError(t, err)
		require.Len(t, inBuckets(first, 3, 3), 1)

		_, err = selector.scanBucketedRows(t.Context(), layout)

		require.EqualError(t, err, "stream selector already scanned the label rows")
	})

	t.Run("returns an error when the selector scans again after a scan failed", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 40},
		}, nil)
		defer closer()
		selector := newBucketedStreamSelector([]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")}, nil)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })
		_, err := selector.scanBucketedRows(t.Context(), layout)
		require.ErrorIs(t, err, ErrCorruptIndex)

		_, err = selector.scanBucketedRows(t.Context(), layout)

		require.EqualError(t, err, "stream selector already scanned the label rows")
	})

	t.Run("scans the label rows again when the selector is closed and opened again", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
		}, nil)
		defer closer()
		selector := newBucketedStreamSelector([]*labels.Matcher{newMatcher(labels.MatchEqual, "app", "a")}, nil)
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		_, err := selector.scanBucketedRows(t.Context(), layout)
		require.NoError(t, err)
		require.NoError(t, selector.close())
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		again, err := selector.scanBucketedRows(t.Context(), layout)

		require.NoError(t, err)
		require.Len(t, inBuckets(again, 3, 3), 1)
	})

	t.Run("returns an error when the selector reads only the predicate admissions", func(t *testing.T) {
		sections, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		selector := newPredicateAdmissionsStreamSelector(newMatcher(labels.MatchEqual, "trace_id", "abc"))
		require.NoError(t, selector.open(t.Context(), sections, maxConcurrentSectionOpens))
		t.Cleanup(func() { require.NoError(t, selector.close()) })

		_, err := selector.scanBucketedRows(t.Context(), streams.DefaultShardLayout())

		require.EqualError(t, err, "stream selector not built for a bucketed scan")
	})
}

// BenchmarkStreamSelector_SelectStreams measures selectStreams. It builds the sections outside the
// timed loop, so the benchmark isolates the cost of the selection.
//
// The mixed_matchers case selects the streams of one section with a mix of matchers and a
// filter. The many_rows cases read many label rows with one selector. In regex_matcher it is a
// matcher with a regular expression. In negative_matcher it is a filter, next to a matcher on a
// label with few values. They spread the rows of each logs section over several postings sections.
//
// The peak-heap-B metric is the peak heap of one selection. It follows the groups of rows that the
// scan keeps, which the time per operation and the allocations per operation do not show.
func BenchmarkStreamSelector_SelectStreams(b *testing.B) {
	b.Run("mixed_matchers", func(b *testing.B) {
		const nStreams = 1000
		names := []string{"app", "job", "namespace", "tenant"}
		values := []string{"loki", "worker", "distributor", "dev", "prod"}

		var lps []labelPosting
		for id := int64(0); id < nStreams; id++ {
			lps = append(lps, labelPosting{
				name: "svc", value: values[id%int64(len(values))],
				streamID: id, obj: "obj-0", section: 0, minTs: 10, maxTs: 1000,
			})
			for i, name := range names {
				if (id+int64(i))%3 != 0 {
					continue
				}
				lps = append(lps, labelPosting{
					name: name, value: values[(id+int64(i))%int64(len(values))],
					streamID: id, obj: "obj-0", section: 0, minTs: 10, maxTs: 1000,
				})
			}
		}

		secs, closer := buildLabelBloomSection(b, lps, nil)
		defer closer()

		benchmarkSelectStreams(b, secs, []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "svc", "loki"),
			labels.MustNewMatcher(labels.MatchRegexp, "app", "lo.*"),
			labels.MustNewMatcher(labels.MatchNotEqual, "namespace", "dev"),
		})
	})

	// Each stream has a row of its own for the pod label. The rows of a logs section are spread over
	// all the postings sections, and the streams of a postings section share a time range, so
	// the groups of a logs section can merge into two groups.
	const (
		logsSections      = 200
		streamsPerSection = 240
		postingsSections  = 24
	)
	rows := make([][]labelPosting, postingsSections)
	for section := range logsSections {
		for stream := range streamsPerSection {
			// A sparse stream ID gives the bitmap of a row a length of up to two kilobytes, as in the
			// index objects of a tenant with many streams.
			posting := labelPosting{streamID: int64(stream) * 64, obj: "obj-0", section: int64(section), minTs: int64(10 + 10*(stream%2))}
			postingsSection := stream % postingsSections
			rows[postingsSection] = append(rows[postingsSection],
				labelPosting{name: "pod", value: fmt.Sprintf("pod-%d-%d", section, stream), streamID: posting.streamID, obj: posting.obj, section: posting.section, minTs: posting.minTs},
				labelPosting{name: "cluster", value: "c", streamID: posting.streamID, obj: posting.obj, section: posting.section, minTs: posting.minTs},
			)
		}
	}
	secs, closer := buildSplitPostingsSections(b, rows...)
	defer closer()

	b.Run("many_rows/regex_matcher", func(b *testing.B) {
		benchmarkSelectStreams(b, secs, []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchRegexp, "pod", ".+"),
		})
	})
	b.Run("many_rows/negative_matcher", func(b *testing.B) {
		benchmarkSelectStreams(b, secs, []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchRegexp, "cluster", ".+"),
			labels.MustNewMatcher(labels.MatchNotEqual, "pod", "x"),
		})
	})
}

func benchmarkSelectStreams(b *testing.B, sections []*postings.Section, matchers []*labels.Matcher) {
	b.Helper()
	benchmarkRun(b, func() { benchmarkUnbucketedRequest(b, sections, matchers, nil) })
}

// BenchmarkStreamSelector_Scans compares the unbucketed and the bucketed scan on one index object.
//
// The streams of a logs section lie in the order of their shard buckets. So the label row of one
// stream has a span of one shard bucket. The regex_matcher case reads those rows. In
// negative_matcher the matcher reads the rows of a label that every stream has. Each postings
// section holds one such row for each logs section, and it spans most shard buckets. The filter
// reads the pod rows. As in regex_matcher, each of them has a span of one shard bucket.
//
// A request asks for the streams of one shard bucket, of all shard buckets, or of each shard bucket
// in turn. The unbucketed stream selector reads the label rows again for each request. The bucketed
// stream selector reads them once, and answers each request from its matches.
//
// The peak-heap-B metric is the peak heap of one operation. The retained-B metric is the heap that
// the matches of one bucketed scan hold.
func BenchmarkStreamSelector_Scans(b *testing.B) {
	const (
		logsSections      = 200
		streamsPerSection = 240
		postingsSections  = 24
	)
	layout := streams.DefaultShardLayout()
	rows := make([][]labelPosting, postingsSections)
	for section := range logsSections {
		for stream := range streamsPerSection {
			// A sparse stream ID gives the bitmap of a row a length of up to two kilobytes.
			posting := labelPosting{
				streamID:    int64(stream) * 64,
				obj:         "obj-0",
				section:     int64(section),
				minTs:       int64(10 + 10*(stream%2)),
				shardBucket: uint32(stream * int(layout.Buckets()) / streamsPerSection),
			}
			postingsSection := stream % postingsSections

			pod, cluster := posting, posting
			pod.name, pod.value = "pod", fmt.Sprintf("pod-%d-%d", section, stream)
			cluster.name, cluster.value = "cluster", "c"
			rows[postingsSection] = append(rows[postingsSection], pod, cluster)
		}
	}
	sections, closer := buildSplitPostingsSections(b, rows...)
	defer closer()

	oneShardBucket := &postings.ShardBucketRange{From: layout.Buckets() / 2, To: layout.Buckets() / 2}
	eachShardBucket := func(run func(bucketRange *postings.ShardBucketRange)) {
		for bucket := range layout.Buckets() {
			run(&postings.ShardBucketRange{From: bucket, To: bucket})
		}
	}
	window := newRequestTimeWindow(time.Unix(0, 0), time.Unix(0, 2000))

	for _, test := range []struct {
		name     string
		matchers []*labels.Matcher
	}{
		{"regex_matcher", []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "pod", ".+")}},
		{"negative_matcher", []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchRegexp, "cluster", ".+"),
			labels.MustNewMatcher(labels.MatchNotEqual, "pod", "x"),
		}},
	} {
		b.Run(test.name, func(b *testing.B) {
			b.Run("unbucketed/one_shard_bucket", func(b *testing.B) {
				benchmarkRun(b, func() { benchmarkUnbucketedRequest(b, sections, test.matchers, oneShardBucket) })
			})
			b.Run("unbucketed/all_shard_buckets", func(b *testing.B) {
				benchmarkRun(b, func() { benchmarkUnbucketedRequest(b, sections, test.matchers, nil) })
			})
			b.Run("unbucketed/each_shard_bucket", func(b *testing.B) {
				benchmarkRun(b, func() {
					eachShardBucket(func(bucketRange *postings.ShardBucketRange) {
						benchmarkUnbucketedRequest(b, sections, test.matchers, bucketRange)
					})
				})
			})

			b.Run("bucketed/scan", func(b *testing.B) {
				benchmarkRun(b, func() { _ = benchmarkBucketedScan(b, sections, test.matchers, layout) })
				b.ReportMetric(retainedHeap(func() any { return benchmarkBucketedScan(b, sections, test.matchers, layout) }), "retained-B")
			})
			b.Run("bucketed/scan_and_answer_one_shard_bucket", func(b *testing.B) {
				benchmarkRun(b, func() {
					matches := benchmarkBucketedScan(b, sections, test.matchers, layout)
					benchmarkBucketedAnswer(b, matches, layout, oneShardBucket, window)
				})
			})
			b.Run("bucketed/scan_and_answer_all_shard_buckets", func(b *testing.B) {
				benchmarkRun(b, func() {
					matches := benchmarkBucketedScan(b, sections, test.matchers, layout)
					benchmarkBucketedAnswer(b, matches, layout, nil, window)
				})
			})
			b.Run("bucketed/scan_and_answer_each_shard_bucket", func(b *testing.B) {
				benchmarkRun(b, func() {
					matches := benchmarkBucketedScan(b, sections, test.matchers, layout)
					eachShardBucket(func(bucketRange *postings.ShardBucketRange) {
						benchmarkBucketedAnswer(b, matches, layout, bucketRange, window)
					})
				})
			})
			b.Run("bucketed/answer_one_shard_bucket", func(b *testing.B) {
				matches := benchmarkBucketedScan(b, sections, test.matchers, layout)
				benchmarkRun(b, func() { benchmarkBucketedAnswer(b, matches, layout, oneShardBucket, window) })
			})
		})
	}
}

// benchmarkRun times run. It reports the allocations of one run, and the peak heap of one run.
func benchmarkRun(b *testing.B, run func()) {
	b.Helper()
	peak := peakHeap(run)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		run()
	}
	b.StopTimer()
	b.ReportMetric(peak, "peak-heap-B")
}

// benchmarkUnbucketedRequest opens an unbucketed stream selector, selects the streams of the shard
// buckets in bucketRange, and closes the stream selector. A nil bucketRange selects every shard
// bucket.
func benchmarkUnbucketedRequest(b *testing.B, sections []*postings.Section, matchers []*labels.Matcher, bucketRange *postings.ShardBucketRange) {
	b.Helper()
	ctx := b.Context()

	selector := newUnbucketedStreamSelector(matchers, nil, bucketRange)
	require.NoError(b, selector.open(ctx, sections, maxConcurrentSectionOpens))
	_, err := selector.selectStreams(ctx, time.Unix(0, 0), time.Unix(0, 2000))
	require.NoError(b, err)
	require.NoError(b, selector.close())
}

// benchmarkBucketedScan opens a bucketed stream selector, scans the label rows, and closes the
// stream selector.
func benchmarkBucketedScan(b *testing.B, sections []*postings.Section, matchers []*labels.Matcher, layout streams.ShardLayout) *bucketedSelectorSectionMatches {
	b.Helper()
	ctx := b.Context()

	selector := newBucketedStreamSelector(matchers, nil)
	require.NoError(b, selector.open(ctx, sections, maxConcurrentSectionOpens))
	matches, err := selector.scanBucketedRows(ctx, layout)
	require.NoError(b, err)
	require.NoError(b, selector.close())
	return matches
}

// benchmarkBucketedAnswer answers a request for the shard buckets in bucketRange from the matches. A
// nil bucketRange asks for every shard bucket.
func benchmarkBucketedAnswer(b *testing.B, matches *bucketedSelectorSectionMatches, layout streams.ShardLayout, bucketRange *postings.ShardBucketRange, window requestTimeWindow) {
	b.Helper()

	var hashRange *streams.HashRange
	if bucketRange != nil {
		hashRange = hashRangeOfBuckets(layout, bucketRange)
	}
	_, err := matches.sectionStreams(nil, hashRange, window)
	require.NoError(b, err)
}

type labelPosting struct {
	name, value  string
	streamID     int64
	obj          string
	section      int64
	minTs, maxTs int64 // unix nanos
	shardBucket  uint32
}

type bloomPosting struct {
	columnName string
	values     []string
	streamID   int64
	obj        string
	section    int64
}

// buildLabelBloomSection builds the opened postings section(s) for an object
// holding the given explicit label and bloom postings. The builder emits bloom
// rows and label rows into separate sections, so every postings section is
// returned for the selector to scan. bloomsIn may be nil for label-only fixtures.
//
// When a label posting's maxTs exceeds its minTs, a second observation is
// recorded at maxTs so the posting's aggregated timestamp envelope spans
// [minTs, maxTs] rather than collapsing to a single point.
func buildLabelBloomSection(t testing.TB, labelsIn []labelPosting, bloomsIn []bloomPosting) ([]*postings.Section, func()) {
	t.Helper()
	ctx := context.Background()
	b := postings.NewBuilder(nil, 0, 0, 1<<20)

	for _, lp := range labelsIn {
		b.ObserveLabelPosting(postings.LabelObservation{
			ObjectPath: lp.obj, SectionIndex: lp.section, ColumnName: lp.name, LabelValue: lp.value,
			StreamID: lp.streamID, UncompressedSize: 0, ShardBucket: lp.shardBucket,
			Time: postings.At(time.Unix(0, lp.minTs).UTC()).Extend(time.Unix(0, lp.maxTs).UTC()),
		})
	}
	for _, bp := range bloomsIn {
		b.PrepareBloomColumn(bp.obj, bp.section, bp.columnName, 1000, 0)
		for _, v := range bp.values {
			require.NoError(t, b.ObserveBloomPosting(postings.BloomObservation{
				ObjectPath: bp.obj, SectionIndex: bp.section, ColumnName: bp.columnName,
				Value: v, StreamID: bp.streamID, Timestamp: time.Unix(0, 0).UTC(),
			}))
		}
	}

	return openPostingsSections(ctx, t, b)
}

// openPostingsSections flushes the builders into a single object, each builder
// producing its own physical postings section, and opens every postings section
// the object contains. The section at position i of the object gets the reference
// of the object index-object and the section index i.
func openPostingsSections(ctx context.Context, t testing.TB, builders ...*postings.Builder) ([]*postings.Section, func()) {
	t.Helper()
	objBuilder := dataobj.NewBuilder(nil)
	for _, b := range builders {
		require.NoError(t, objBuilder.Append(b))
	}
	obj, closer, err := objBuilder.Flush()
	require.NoError(t, err)

	var secs []*postings.Section
	for i, s := range obj.Sections() {
		if !postings.CheckSection(s) {
			continue
		}
		sec, err := postings.Open(ctx, s, postings.SectionRef{ObjectPath: "index-object", SectionIndex: int64(i)})
		require.NoError(t, err)
		secs = append(secs, sec)
	}
	require.NotEmpty(t, secs, "no postings section in object")
	return secs, func() { _ = closer.Close() }
}

// buildSplitPostingsSections builds one object with len(perSection) physical
// postings sections, the i-th holding perSection[i]'s label postings. It lets a
// test place labels for the same logical (object, section) into different
// physical postings sections.
func buildSplitPostingsSections(t testing.TB, perSection ...[]labelPosting) ([]*postings.Section, func()) {
	t.Helper()
	builders := make([]*postings.Builder, 0, len(perSection))
	for _, lps := range perSection {
		b := postings.NewBuilder(nil, 0, 0, 1<<20)
		for _, lp := range lps {
			b.ObserveLabelPosting(postings.LabelObservation{
				ObjectPath: lp.obj, SectionIndex: lp.section, ColumnName: lp.name, LabelValue: lp.value,
				StreamID: lp.streamID, Time: postings.At(time.Unix(0, lp.minTs).UTC()), UncompressedSize: 0, ShardBucket: lp.shardBucket,
			})
		}
		builders = append(builders, b)
	}
	return openPostingsSections(context.Background(), t, builders...)
}

func TestStreamSelector_ShardBucketRange(t *testing.T) {
	ctx := t.Context()

	// bucketedStream is one stream of the fixture, with the shard bucket that the index records for it.
	type bucketedStream struct {
		id      int64
		section int64
		bucket  uint32
		labels  [][2]string

		// outsideWindow is true when every line of the stream lies outside the query window.
		outsideWindow bool
	}

	// bucketedStreams spreads ten streams over two logs sections and the buckets 0 to 31. Section 0
	// holds the buckets 0 to 15 and section 1 holds the buckets 18 to 31. Streams 4 and 8 have no
	// line inside the query window.
	bucketedStreams := []bucketedStream{
		{id: 1, section: 0, bucket: 0, labels: [][2]string{{"app", "a"}, {"env", "prod"}}},
		{id: 2, section: 0, bucket: 3, labels: [][2]string{{"app", "a"}, {"env", "dev"}, {"team", "x"}}},
		{id: 3, section: 0, bucket: 7, labels: [][2]string{{"app", "b"}, {"env", "prod"}}},
		{id: 4, section: 0, bucket: 12, labels: [][2]string{{"app", "b"}, {"env", "dev"}}, outsideWindow: true},
		{id: 5, section: 0, bucket: 15, labels: [][2]string{{"app", "c"}, {"env", "prod"}, {"team", "y"}}},
		{id: 6, section: 1, bucket: 18, labels: [][2]string{{"app", "c"}, {"env", "dev"}}},
		{id: 7, section: 1, bucket: 21, labels: [][2]string{{"app", "a"}, {"env", "prod"}, {"team", "x"}}},
		{id: 8, section: 1, bucket: 24, labels: [][2]string{{"app", "b"}, {"env", "dev"}, {"team", "y"}}, outsideWindow: true},
		{id: 9, section: 1, bucket: 27, labels: [][2]string{{"app", "c"}, {"env", "prod"}}},
		{id: 10, section: 1, bucket: 31, labels: [][2]string{{"app", "a"}, {"env", "dev"}}},
	}

	bucketedPostings := func() []labelPosting {
		var out []labelPosting
		for _, stream := range bucketedStreams {
			minTs, maxTs := int64(10), int64(20)
			if stream.outsideWindow {
				minTs, maxTs = 5000, 6000
			}
			for _, label := range stream.labels {
				out = append(out, labelPosting{
					name: label[0], value: label[1], streamID: stream.id,
					obj: "obj-a", section: stream.section, minTs: minTs, maxTs: maxTs, shardBucket: stream.bucket,
				})
			}
		}
		return out
	}

	bucketOf := make(map[int64]uint32, len(bucketedStreams))
	for _, stream := range bucketedStreams {
		bucketOf[stream.id] = stream.bucket
	}

	// selected returns the streams the selector resolves, by logs section. A section with no
	// stream is absent.
	selected := func(t *testing.T, matchers []*labels.Matcher, bucketRange *postings.ShardBucketRange) map[int64][]int64 {
		t.Helper()

		secs, closer := buildLabelBloomSection(t, bucketedPostings(), nil)
		defer closer()

		selector := newUnbucketedStreamSelector(matchers, nil, bucketRange)
		results, err := openAndSelectStreams(ctx, t, selector, time.Unix(0, 0), time.Unix(0, 1000), secs)
		require.NoError(t, err)

		out := map[int64][]int64{}
		for _, result := range results {
			out[result.Section.SectionIndex] = streamIDs(result)
		}
		return out
	}

	// inRange returns the IDs of the streams inside the range. Stream IDs are unique in the fixture.
	inRange := func(sections map[int64][]int64, bucketRange postings.ShardBucketRange) map[int64]struct{} {
		out := map[int64]struct{}{}
		for _, ids := range sections {
			for _, id := range ids {
				if bucket := bucketOf[id]; bucket >= bucketRange.From && bucket <= bucketRange.To {
					out[id] = struct{}{}
				}
			}
		}
		return out
	}

	// expected returns the IDs of the streams that pass three tests. Their labels match every
	// matcher. They have a line inside the query window. They lie inside the range. It reads the
	// fixture, not a selector, so it is independent of the code under test.
	expected := func(matchers []*labels.Matcher, bucketRange postings.ShardBucketRange) map[int64]struct{} {
		out := map[int64]struct{}{}
		for _, stream := range bucketedStreams {
			if stream.outsideWindow || stream.bucket < bucketRange.From || stream.bucket > bucketRange.To {
				continue
			}
			var pairs []string
			for _, label := range stream.labels {
				pairs = append(pairs, label[0], label[1])
			}
			streamLabels := labels.FromStrings(pairs...)

			matches := true
			for _, matcher := range matchers {
				matches = matches && matcher.Matches(streamLabels.Get(matcher.Name))
			}
			if matches {
				out[stream.id] = struct{}{}
			}
		}
		return out
	}

	ranges := []postings.ShardBucketRange{
		{From: 0, To: 0},
		{From: 3, To: 3},
		{From: 13, To: 14},
		{From: 7, To: 12},
		{From: 0, To: 15},
		{From: 16, To: 31},
		{From: 5, To: 20},
		{From: 31, To: 31},
		{From: 0, To: 31},
	}

	matcherSets := []struct {
		name     string
		matchers []*labels.Matcher
	}{
		{
			name:     "an equality matcher",
			matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "env", "prod")},
		},
		{
			name:     "a regular expression matcher",
			matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", "a|b")},
		},
		{
			name: "two equality matchers",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "a"),
				labels.MustNewMatcher(labels.MatchEqual, "env", "prod"),
			},
		},
		{
			name: "a not-equal matcher",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchRegexp, "app", ".+"),
				labels.MustNewMatcher(labels.MatchNotEqual, "env", "prod"),
			},
		},
		{
			name: "a not-regular-expression matcher",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchRegexp, "app", ".+"),
				labels.MustNewMatcher(labels.MatchNotRegexp, "env", "pr.*"),
			},
		},
		{
			name: "a matcher for a missing label",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchRegexp, "app", ".+"),
				labels.MustNewMatcher(labels.MatchEqual, "team", ""),
			},
		},
		{
			name: "a matcher for a present label",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchRegexp, "app", ".+"),
				labels.MustNewMatcher(labels.MatchNotEqual, "team", ""),
			},
		},
		{
			name: "a mix of positive and negative matchers",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchRegexp, "app", ".+"),
				labels.MustNewMatcher(labels.MatchRegexp, "team", "x|y"),
				labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"),
			},
		},
	}

	for _, test := range matcherSets {
		t.Run(fmt.Sprintf("%s resolves every matching stream inside every bucket range, and no stream inside it that the unpruned selection lacks", test.name), func(t *testing.T) {
			everything := postings.ShardBucketRange{From: 0, To: streams.DefaultShardLayout().Buckets() - 1}
			require.NotEmpty(t, expected(test.matchers, everything), "the matchers must select a stream, or the comparison proves nothing")

			unpruned := selected(t, test.matchers, nil)
			for _, bucketRange := range ranges {
				pruned := inRange(selected(t, test.matchers, &bucketRange), bucketRange)

				require.Subset(t, pruned, expected(test.matchers, bucketRange), "a matching stream is missing for buckets %d to %d", bucketRange.From, bucketRange.To)
				require.Subset(t, inRange(unpruned, bucketRange), pruned, "a stream the unpruned selection lacks appears for buckets %d to %d", bucketRange.From, bucketRange.To)
			}
		})
	}

	t.Run("a range of bucket 0 resolves section 0 with every env=prod stream of its row, and not section 1", func(t *testing.T) {
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "env", "prod")}

		got := selected(t, matchers, &postings.ShardBucketRange{From: 0, To: 0})

		require.Equal(t, map[int64][]int64{0: {1, 3, 5}}, got)
	})

	t.Run("a range that keeps only the row of a stream with no line in the window resolves no stream", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 5000, maxTs: 6000, shardBucket: 0},
			{name: "app", value: "b", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", "a|b")}

		unpruned, err := openAndSelectStreams(ctx, t, newUnbucketedStreamSelector(matchers, nil, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)
		require.NoError(t, err)
		require.Len(t, unpruned, 1)
		require.Equal(t, []int64{1, 2}, streamIDs(unpruned[0]), "the unpruned selection keeps the stream, because the envelope of the matcher overlaps the window")

		pruned, err := openAndSelectStreams(ctx, t, newUnbucketedStreamSelector(matchers, nil, &postings.ShardBucketRange{From: 0, To: 0}), time.Unix(0, 0), time.Unix(0, 1000), secs)
		require.NoError(t, err)
		require.Empty(t, pruned)
	})

	t.Run("a range prunes every physical postings section of an index object", func(t *testing.T) {
		build := func() ([]*postings.Section, func()) {
			return buildSplitPostingsSections(t,
				[]labelPosting{{name: "app", value: "foo", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3}},
				[]labelPosting{{name: "app", value: "foo", streamID: 1, obj: "obj-a", section: 1, minTs: 10, maxTs: 20, shardBucket: 20}},
			)
		}
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}

		sectionsFor := func(bucketRange *postings.ShardBucketRange) []int64 {
			secs, closer := build()
			defer closer()
			results, err := openAndSelectStreams(ctx, t, newUnbucketedStreamSelector(matchers, nil, bucketRange), time.Unix(0, 0), time.Unix(0, 1000), secs)
			require.NoError(t, err)

			var out []int64
			for _, result := range results {
				out = append(out, result.Section.SectionIndex)
			}
			slices.Sort(out)
			return out
		}

		require.Equal(t, []int64{0, 1}, sectionsFor(nil))
		require.Equal(t, []int64{0}, sectionsFor(&postings.ShardBucketRange{From: 3, To: 3}))
		require.Equal(t, []int64{1}, sectionsFor(&postings.ShardBucketRange{From: 20, To: 20}))
	})

	t.Run("a metadata predicate keeps working with a range", func(t *testing.T) {
		const bucket = 3
		secs, closer := buildLabelBloomSection(t,
			[]labelPosting{
				{name: "app", value: "nginx", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: bucket},
				{name: "env", value: "prod", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: bucket},
			},
			[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "obj-a", section: 0}},
		)
		defer closer()

		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "nginx")}
		bucketRange := &postings.ShardBucketRange{From: bucket, To: bucket}
		sectionsFor := func(predicate *labels.Matcher) []SectionStreams {
			selector := newUnbucketedStreamSelector(matchers, []*labels.Matcher{predicate}, bucketRange)
			results, err := openAndSelectStreams(ctx, t, selector, time.Unix(0, 0), time.Unix(0, 1000), secs)
			require.NoError(t, err)
			return results
		}

		require.Len(t, sectionsFor(labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc")), 1, "a bloom hit keeps the section")
		require.Empty(t, sectionsFor(labels.MustNewMatcher(labels.MatchEqual, "trace_id", "zzz")), "a bloom miss drops the section")
		require.Len(t, sectionsFor(labels.MustNewMatcher(labels.MatchEqual, "env", "prod")), 1, "a predicate on a stream label keeps the section")
	})

	t.Run("a range that skips the row of a filter lets the streams of that row pass the filter", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "app", value: "a", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 20},
			{name: "env", value: "dev", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 20},
		}, nil)
		defer closer()
		selectors := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a"), labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev")}

		unpruned, err := openAndSelectStreams(ctx, t, newUnbucketedStreamSelector(selectors, nil, nil), time.Unix(0, 0), time.Unix(0, 1000), secs)
		require.NoError(t, err)
		require.Len(t, unpruned, 1)
		require.Equal(t, []int64{1}, streamIDs(unpruned[0]), "the filter drops the stream whose row has the value that fails it")

		pruned, err := openAndSelectStreams(ctx, t, newUnbucketedStreamSelector(selectors, nil, &postings.ShardBucketRange{From: 3, To: 3}), time.Unix(0, 0), time.Unix(0, 1000), secs)
		require.NoError(t, err)
		require.Len(t, pruned, 1)
		require.Equal(t, []int64{1, 2}, streamIDs(pruned[0]), "the range skips the row of the stream outside it, so that stream passes the filter")
	})

	t.Run("a range keeps the section when only a stream outside it has the label that a predicate names", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "a", streamID: 1, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 3},
			{name: "app", value: "a", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 20},
			{name: "team", value: "x", streamID: 2, obj: "obj-a", section: 0, minTs: 10, maxTs: 20, shardBucket: 20},
		}, nil)
		defer closer()
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "a")}
		predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "team", "x")}

		got, err := openAndSelectStreams(ctx, t, newUnbucketedStreamSelector(matchers, predicates, &postings.ShardBucketRange{From: 3, To: 3}), time.Unix(0, 0), time.Unix(0, 1000), secs)

		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, []int64{1, 2}, streamIDs(got[0]))
	})

	t.Run("a range outside every row resolves no section", func(t *testing.T) {
		matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "env", "prod")}

		got := selected(t, matchers, &postings.ShardBucketRange{From: 16, To: 17})

		require.Empty(t, got)
	})
}

// sectionRefs returns the section refs of results, in the order of results.
func sectionRefs(results []SectionStreams) []postings.SectionRef {
	refs := make([]postings.SectionRef, 0, len(results))
	for _, r := range results {
		refs = append(refs, r.Section)
	}
	return refs
}

func newMatcher(kind labels.MatchType, name, value string) *labels.Matcher {
	return labels.MustNewMatcher(kind, name, value)
}

// selectPostings returns the streams that the matchers select from the postings built from labelsIn,
// with the time window from 0 to 1000 nanoseconds.
func selectPostings(t *testing.T, labelsIn []labelPosting, matchers ...*labels.Matcher) []SectionStreams {
	t.Helper()

	sections, closer := buildLabelBloomSection(t, labelsIn, nil)
	t.Cleanup(closer)
	result, err := openAndSelectStreams(t.Context(), t, newUnbucketedStreamSelector(matchers, nil, nil), time.Unix(0, 0), time.Unix(0, 1000), sections)
	require.NoError(t, err)
	return result
}

func streamPosting(name, value string, streamID int64) labelPosting {
	return labelPosting{name: name, value: value, streamID: streamID, obj: "obj-a", section: 0, minTs: 10, maxTs: 20}
}

// retainedHeap returns the size, in bytes, of the heap objects that the value returned by build
// keeps alive.
func retainedHeap(build func() any) float64 {
	// A pooled object survives one garbage collection, so two collections free the garbage that the
	// pools hold.
	collect := func() uint64 {
		runtime.GC()
		runtime.GC()
		sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		metrics.Read(sample)
		return sample[0].Value.Uint64()
	}

	before := collect()
	kept := build()
	after := collect()
	runtime.KeepAlive(kept)
	return float64(max(after, before) - before)
}

// peakHeap returns the peak size, in bytes, of the heap objects while run executes, above the heap
// before it. It sets a low garbage collection target, so the peak is close to the live memory of
// run and does not count the garbage that the usual target lets pile up.
func peakHeap(run func()) float64 {
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	runtime.GC()
	read := func(sample []metrics.Sample) uint64 {
		metrics.Read(sample)
		return sample[0].Value.Uint64()
	}
	newSample := func() []metrics.Sample { return []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}} }
	baseline := read(newSample())

	stop, peak := make(chan struct{}), make(chan uint64)
	go func() {
		sample := newSample()
		var highest uint64
		for {
			highest = max(highest, read(sample))
			select {
			case <-stop:
				peak <- highest
				return
			default:
				time.Sleep(50 * time.Microsecond)
			}
		}
	}()
	run()
	close(stop)
	return float64(max(<-peak, baseline) - baseline)
}
