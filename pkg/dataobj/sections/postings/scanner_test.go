package postings_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/memory"
)

func TestCompileMatcher_PreservesMatcherAndCompilesRegex(t *testing.T) {
	eq := labels.MustNewMatcher(labels.MatchEqual, "env", "prod")
	cm, err := postings.CompileMatcher(eq)
	require.NoError(t, err)
	require.Equal(t, eq, cm.Matcher())

	re := labels.MustNewMatcher(labels.MatchRegexp, "env", "pr.*")
	cm, err = postings.CompileMatcher(re)
	require.NoError(t, err)
	require.Equal(t, re, cm.Matcher())
}

func TestScanner_MatchLabel_PushesValuePredicate(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "env", value: "dev", streamID: 2, obj: "/o", section: 0, minTs: 30, maxTs: 40},
	}, nil)
	defer closer()

	cm, err := postings.CompileMatcher(labels.MustNewMatcher(labels.MatchEqual, "env", "prod"))
	require.NoError(t, err)

	cms := []postings.CompiledMatcher{cm}
	got := scanAll(t, secs, scannerFactory(ctx, t, cms, nil, nil), func(sc *postings.Scanner) (map[postings.SectionRef][]postings.MatchedStreams, error) {
		return sc.MatchLabels(ctx, nil, cms)
	})
	require.Len(t, got, 1)

	ref := postings.SectionRef{ObjectPath: "/o", SectionIndex: 0}
	perMatcher, ok := got[ref]
	require.True(t, ok)
	require.Len(t, perMatcher, 1)
	ms := perMatcher[0]

	require.Equal(t, []int{1}, bitmapIDs(ms.Matched), "only stream 1 (env=prod) is returned")
	require.True(t, ms.Has)
	require.Equal(t, int64(10), ms.MinNS)
	require.Equal(t, int64(20), ms.MaxNS, "envelope spans only the matching row")
}

func TestScanner_LabelStreams_PresentAndMatched(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "env", value: "dev", streamID: 2, obj: "/o", section: 0, minTs: 30, maxTs: 40},
	}, nil)
	defer closer()

	cm, err := postings.CompileMatcher(labels.MustNewMatcher(labels.MatchEqual, "env", "prod"))
	require.NoError(t, err)

	cms := []postings.CompiledMatcher{cm}
	got := scanAll(t, secs, scannerFactory(ctx, t, nil, cms, nil), func(sc *postings.Scanner) (map[postings.SectionRef][]postings.LabelStreams, error) {
		return sc.LabelStreams(ctx, nil, cms)
	})
	require.Len(t, got, 1)

	ref := postings.SectionRef{ObjectPath: "/o", SectionIndex: 0}
	perMatcher, ok := got[ref]
	require.True(t, ok)
	require.Len(t, perMatcher, 1)
	ls := perMatcher[0]

	require.Equal(t, []int{1, 2}, bitmapIDs(ls.Present), "both streams carry env (name-only scan)")
	require.Equal(t, []int{1}, bitmapIDs(ls.Matched), "only stream 1 has env=prod")
	require.True(t, ls.Has)
	require.Equal(t, int64(10), ls.MinNS)
	require.Equal(t, int64(40), ls.MaxNS, "envelope spans every row for the name")
}

// TestScanner_LabelStreams_UnionZeroExtends covers accumulating rows whose
// stream bitmaps differ in byte length. Stream 70 lives beyond the first byte,
// so its bitmap is longer than stream 1's; the union must zero-extend the
// shorter operand rather than reject the length mismatch.
func TestScanner_LabelStreams_UnionZeroExtends(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "env", value: "prod", streamID: 70, obj: "/o", section: 0, minTs: 30, maxTs: 40},
	}, nil)
	defer closer()

	cm, err := postings.CompileMatcher(labels.MustNewMatcher(labels.MatchEqual, "env", "prod"))
	require.NoError(t, err)

	cms := []postings.CompiledMatcher{cm}
	got := scanAll(t, secs, scannerFactory(ctx, t, nil, cms, nil), func(sc *postings.Scanner) (map[postings.SectionRef][]postings.LabelStreams, error) {
		return sc.LabelStreams(ctx, nil, cms)
	})
	require.Len(t, got, 1)

	ref := postings.SectionRef{ObjectPath: "/o", SectionIndex: 0}
	perMatcher, ok := got[ref]
	require.True(t, ok)
	require.Len(t, perMatcher, 1)
	ls := perMatcher[0]

	require.Equal(t, []int{1, 70}, bitmapIDs(ls.Present), "both streams union across differing bitmap lengths")
	require.Equal(t, []int{1, 70}, bitmapIDs(ls.Matched))
}

// TestScanner_MatchLabels_MultiMatcherAttribution verifies the single OR scan
// attributes each row to the right matcher position, including a regex matcher
// (which forces the in-memory Matches re-test) and a matcher whose value is
// absent (empty result, not a misattribution).
func TestScanner_MatchLabels_MultiMatcherAttribution(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "loki", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "app", value: "mimir", streamID: 2, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "env", value: "dev", streamID: 3, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "tier", value: "gold", streamID: 9, obj: "/o", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	cms := compileAllT(t,
		labels.MustNewMatcher(labels.MatchEqual, "app", "loki"),    // -> stream 1
		labels.MustNewMatcher(labels.MatchRegexp, "env", "pro.*"),  // regex -> stream 1
		labels.MustNewMatcher(labels.MatchEqual, "tier", "silver"), // value absent -> empty
	)

	got := scanAll(t, secs, scannerFactory(ctx, t, cms, nil, nil), func(sc *postings.Scanner) (map[postings.SectionRef][]postings.MatchedStreams, error) {
		return sc.MatchLabels(ctx, nil, cms)
	})
	require.Len(t, got, 1)

	ref := postings.SectionRef{ObjectPath: "/o", SectionIndex: 0}
	perMatcher := got[ref]
	require.Len(t, perMatcher, 3)

	require.Equal(t, []int{1}, bitmapIDs(perMatcher[0].Matched), "app=loki -> stream 1 only")
	require.Equal(t, []int{1}, bitmapIDs(perMatcher[1].Matched), "env=~pro.* -> stream 1 only (regex re-test)")
	require.Nil(t, perMatcher[2].Matched, "tier=silver absent -> no matched streams")
}

// TestScanner_MatchLabels_SharedNameDisambiguation guards the in-memory Matches
// re-test: two matchers on the same name (legal for differing matcher types)
// produce OR branches that share name==app. A row must attribute only to the
// matcher whose value it actually satisfies, not to every same-name matcher.
func TestScanner_MatchLabels_SharedNameDisambiguation(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "loki", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "app", value: "mimir", streamID: 2, obj: "/o", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	cms := compileAllT(t,
		labels.MustNewMatcher(labels.MatchRegexp, "app", "lo.*"), // -> stream 1 (loki)
		labels.MustNewMatcher(labels.MatchEqual, "app", "mimir"), // -> stream 2
	)

	got := scanAll(t, secs, scannerFactory(ctx, t, cms, nil, nil), func(sc *postings.Scanner) (map[postings.SectionRef][]postings.MatchedStreams, error) {
		return sc.MatchLabels(ctx, nil, cms)
	})
	require.Len(t, got, 1)

	ref := postings.SectionRef{ObjectPath: "/o", SectionIndex: 0}
	perMatcher := got[ref]
	require.Len(t, perMatcher, 2)

	require.Equal(t, []int{1}, bitmapIDs(perMatcher[0].Matched), "app=~lo.* -> stream 1 only, not mimir's stream 2")
	require.Equal(t, []int{2}, bitmapIDs(perMatcher[1].Matched), "app=mimir -> stream 2 only, not loki's stream 1")
}

// TestScanner_LabelStreams_MultiMatcherAttribution verifies the name-only OR
// scan attributes Present (all streams with the name) and Matched (value subset)
// to the correct matcher position across multiple matchers.
func TestScanner_LabelStreams_MultiMatcherAttribution(t *testing.T) {
	ctx := context.Background()
	secs, closer := buildLabelBloomSection(t, []labelPosting{
		{name: "app", value: "loki", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "app", value: "mimir", streamID: 2, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		{name: "env", value: "dev", streamID: 3, obj: "/o", section: 0, minTs: 10, maxTs: 20},
	}, nil)
	defer closer()

	cms := compileAllT(t,
		labels.MustNewMatcher(labels.MatchEqual, "app", "loki"),
		labels.MustNewMatcher(labels.MatchEqual, "env", "prod"),
	)

	got := scanAll(t, secs, scannerFactory(ctx, t, nil, cms, nil), func(sc *postings.Scanner) (map[postings.SectionRef][]postings.LabelStreams, error) {
		return sc.LabelStreams(ctx, nil, cms)
	})
	require.Len(t, got, 1)

	ref := postings.SectionRef{ObjectPath: "/o", SectionIndex: 0}
	perMatcher := got[ref]
	require.Len(t, perMatcher, 2)

	require.Equal(t, []int{1, 2}, bitmapIDs(perMatcher[0].Present), "app present on streams 1,2")
	require.Equal(t, []int{1}, bitmapIDs(perMatcher[0].Matched), "app=loki on stream 1")
	require.Equal(t, []int{1, 3}, bitmapIDs(perMatcher[1].Present), "env present on streams 1,3")
	require.Equal(t, []int{1}, bitmapIDs(perMatcher[1].Matched), "env=prod on stream 1")
}

func compileAllT(t *testing.T, matchers ...*labels.Matcher) []postings.CompiledMatcher {
	t.Helper()
	cms := make([]postings.CompiledMatcher, len(matchers))
	for i, m := range matchers {
		cm, err := postings.CompileMatcher(m)
		require.NoError(t, err)
		cms[i] = cm
	}
	return cms
}

// scanAll runs scan over each section and returns the single non-empty result
// map (the builder splits label and bloom rows across sections).
func scannerFactory(ctx context.Context, t *testing.T, matchers []postings.CompiledMatcher, filters []postings.CompiledMatcher, predicates []*labels.Matcher) func(*postings.Section) *postings.Scanner {
	t.Helper()
	return func(sec *postings.Section) *postings.Scanner {
		readers, err := postings.NewScannerReaders(sec, matchers, filters, predicates, nil, nil, nil)
		require.NoError(t, err)
		require.NoError(t, readers.Open(ctx))
		t.Cleanup(func() { require.NoError(t, readers.Close()) })
		return postings.NewScanner(sec, readers)
	}
}

func scanAll[T any](
	t *testing.T,
	secs []*postings.Section,
	newScanner func(*postings.Section) *postings.Scanner,
	scan func(*postings.Scanner) (map[postings.SectionRef]T, error),
) map[postings.SectionRef]T {
	t.Helper()
	var got map[postings.SectionRef]T
	for _, sec := range secs {
		m, err := scan(newScanner(sec))
		require.NoError(t, err)
		if len(m) > 0 {
			got = m
		}
	}
	return got
}

// bitmapIDs expands a bitmap's set bits to ascending ints for assertions.
func bitmapIDs(b *memory.Bitmap) []int {
	if b == nil {
		return nil
	}
	var out []int
	for id := range b.IterValues(true) {
		out = append(out, id)
	}
	return out
}

func TestScanner_PredicateBloomHits(t *testing.T) {
	t.Run("reports a hit when the bloom holds the predicate value", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t,
			[]labelPosting{{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 1}},
			[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "/o", section: 0}},
		)
		defer closer()

		got := collectPredicateBloomHits(t, secs, []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc")})

		require.Equal(t, map[postings.PredicateValue]struct{}{{Name: "trace_id", Value: "abc"}: {}}, got)
	})

	t.Run("attributes each hit to its own name and value when several predicates share one scan", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, nil, []bloomPosting{
			{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "/o", section: 0},
			{columnName: "span_id", values: []string{"xyz"}, streamID: 1, obj: "/o", section: 0},
			{columnName: "user_id", values: []string{"u1"}, streamID: 1, obj: "/o", section: 0},
			{columnName: "region", values: []string{"eu"}, streamID: 1, obj: "/o", section: 0},
		})
		defer closer()

		got := collectPredicateBloomHits(t, secs, []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc"), // present
			labels.MustNewMatcher(labels.MatchEqual, "span_id", "xyz"),  // present
			labels.MustNewMatcher(labels.MatchEqual, "user_id", "u1"),   // present
			labels.MustNewMatcher(labels.MatchEqual, "region", "us"),    // name present, value absent
			labels.MustNewMatcher(labels.MatchEqual, "absent", "x"),     // name absent entirely
		})

		require.Equal(t, map[postings.PredicateValue]struct{}{
			{Name: "trace_id", Value: "abc"}: {},
			{Name: "span_id", Value: "xyz"}:  {},
			{Name: "user_id", Value: "u1"}:   {},
		}, got)
	})

	t.Run("reports no hit when the bloom holds the name with another value", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, nil, []bloomPosting{
			{columnName: "app", values: []string{"loki"}, streamID: 1, obj: "/o", section: 0},
		})
		defer closer()

		got := collectPredicateBloomHits(t, secs, []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "mimir")})

		require.Empty(t, got)
	})

	t.Run("reports hits for the equality predicates only when the types are mixed", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t,
			[]labelPosting{{name: "provider", value: "idology", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 1}},
			[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "/o", section: 0}},
		)
		defer closer()

		got := collectPredicateBloomHits(t, secs, []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc"),
			labels.MustNewMatcher(labels.MatchNotRegexp, "provider", "oth.*"),
		})

		require.Equal(t, map[postings.PredicateValue]struct{}{{Name: "trace_id", Value: "abc"}: {}}, got)
	})

	for _, tc := range []struct {
		name       string
		predicates []*labels.Matcher
	}{
		{
			name: "returns an error when the readers were created without predicates",
		},
		{
			name: "returns an error when every predicate is non-equality",
			predicates: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchRegexp, "provider", "idol.*"),
				labels.MustNewMatcher(labels.MatchNotEqual, "trace_id", "zzz"),
			},
		},
		{
			name:       "returns an error when the only predicate is a regex that shares its name with a bloom column",
			predicates: []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "trace_id", "abc")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secs, closer := buildLabelBloomSection(t,
				[]labelPosting{{name: "provider", value: "idology", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 1}},
				[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "/o", section: 0}},
			)
			defer closer()

			var errs []error
			for _, sec := range secs {
				_, err := scannerFactory(t.Context(), t, nil, nil, tc.predicates)(sec).PredicateBloomHits(t.Context())
				if err != nil {
					errs = append(errs, err)
				}
			}

			require.NotEmpty(t, errs)
			for _, err := range errs {
				require.EqualError(t, err, "predicate bloom hits reader not provided")
			}
		})
	}
}

func TestScanner_PredicateLabelNameHits(t *testing.T) {
	t.Run("reports every predicate name that is a stream label and omits the others", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 1},
			{name: "app", value: "loki", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 1},
		}, nil)
		defer closer()

		got := collectPredicateLabelNameHits(t, secs, []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "env", "prod"),
			labels.MustNewMatcher(labels.MatchEqual, "app", "loki"),
			labels.MustNewMatcher(labels.MatchEqual, "absent", "x"),
		})

		require.Equal(t, map[string]struct{}{"env": {}, "app": {}}, got)
	})

	t.Run("reports the name of a predicate when its value matches no label row", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 1},
		}, nil)
		defer closer()

		got := collectPredicateLabelNameHits(t, secs, []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "env", "dev")})

		require.Equal(t, map[string]struct{}{"env": {}}, got)
	})

	t.Run("reports the names of non-equality predicates", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t,
			[]labelPosting{{name: "provider", value: "idology", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 1}},
			[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "/o", section: 0}},
		)
		defer closer()

		got := collectPredicateLabelNameHits(t, secs, []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchRegexp, "provider", "idol.*"),
			labels.MustNewMatcher(labels.MatchNotEqual, "trace_id", "zzz"),
		})

		require.Equal(t, map[string]struct{}{"provider": {}}, got)
	})

	t.Run("reports the names of all predicates when the types are mixed", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t,
			[]labelPosting{{name: "provider", value: "idology", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 1}},
			[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "/o", section: 0}},
		)
		defer closer()

		got := collectPredicateLabelNameHits(t, secs, []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc"),
			labels.MustNewMatcher(labels.MatchNotRegexp, "provider", "oth.*"),
		})

		require.Equal(t, map[string]struct{}{"provider": {}}, got)
	})

	t.Run("returns an error when the readers were created without predicates", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 1},
		}, nil)
		defer closer()

		var errs []error
		for _, sec := range secs {
			_, err := scannerFactory(t.Context(), t, nil, nil, nil)(sec).PredicateLabelNameHits(t.Context())
			if err != nil {
				errs = append(errs, err)
			}
		}

		require.NotEmpty(t, errs)
		for _, err := range errs {
			require.EqualError(t, err, "predicate label name hits reader not provided")
		}
	})
}

func TestNewScannerReaders_PredicateNames(t *testing.T) {
	secs, closer := buildLabelBloomSection(t,
		[]labelPosting{{name: "provider", value: "idology", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 1}},
		[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "/o", section: 0}},
	)
	defer closer()

	t.Run("rejects two equality predicates that share a name", func(t *testing.T) {
		for _, sec := range secs {
			_, err := postings.NewScannerReaders(sec, nil, nil, []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
				labels.MustNewMatcher(labels.MatchEqual, "app", "bar"),
			}, nil, nil, nil)

			require.EqualError(t, err, `duplicate equal-predicate name "app" ("foo", "bar"); PredicateBloomHits assumes distinct names`)
		}
	})

	t.Run("accepts an equality predicate with an empty value that shares its name with another equality predicate", func(t *testing.T) {
		for _, sec := range secs {
			_, err := postings.NewScannerReaders(sec, nil, nil, []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc"),
				labels.MustNewMatcher(labels.MatchEqual, "trace_id", ""),
			}, nil, nil, nil)

			require.NoError(t, err)
		}
	})

	t.Run("creates no bloom reader when the only equality predicate has an empty value", func(t *testing.T) {
		for _, sec := range secs {
			readers, err := postings.NewScannerReaders(sec, nil, nil, []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "trace_id", ""),
			}, nil, nil, nil)

			require.NoError(t, err)
			require.Nil(t, readers.BloomMatches)
			require.NotNil(t, readers.LabelNames)
		}
	})

	t.Run("accepts predicates of different types that share a name", func(t *testing.T) {
		for _, sec := range secs {
			_, err := postings.NewScannerReaders(sec, nil, nil, []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc"),
				labels.MustNewMatcher(labels.MatchRegexp, "trace_id", "a.*"),
			}, nil, nil, nil)

			require.NoError(t, err)
		}
	})

	t.Run("accepts two non-equality predicates that share a name", func(t *testing.T) {
		for _, sec := range secs {
			_, err := postings.NewScannerReaders(sec, nil, nil, []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchRegexp, "provider", "a.*"),
				labels.MustNewMatcher(labels.MatchNotEqual, "provider", "b"),
			}, nil, nil, nil)

			require.NoError(t, err)
		}
	})
}

func TestNewScannerReaders(t *testing.T) {
	secs, closer := buildLabelBloomSection(t,
		[]labelPosting{{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 1, maxTs: 2}},
		[]bloomPosting{{columnName: "trace_id", values: []string{"abc"}, streamID: 1, obj: "/o", section: 0}},
	)
	defer closer()

	var (
		cms        = compileAllT(t, labels.MustNewMatcher(labels.MatchEqual, "env", "prod"))
		predicates = []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc")}

		streamScan = []postings.ColumnType{
			postings.ColumnTypeObjectPath,
			postings.ColumnTypeSectionIndex,
			postings.ColumnTypeColumnName,
			postings.ColumnTypeLabelValue,
			postings.ColumnTypeStreamIDBitmap,
			postings.ColumnTypeMinTimestamp,
			postings.ColumnTypeMaxTimestamp,
		}
		nameScan = []postings.ColumnType{
			postings.ColumnTypeObjectPath,
			postings.ColumnTypeSectionIndex,
			postings.ColumnTypeColumnName,
		}
	)

	for _, tc := range []struct {
		name        string
		bucketRange *postings.ShardBucketRange
	}{
		{
			name: "projects only the columns that each scan reads when no shard bucket range is set",
		},
		{
			name:        "projects only the columns that each scan reads when a shard bucket range is set",
			bucketRange: &postings.ShardBucketRange{From: 0, To: 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sec := range secs {
				readers, err := postings.NewScannerReaders(sec, cms, cms, predicates, nil, nil, tc.bucketRange)
				require.NoError(t, err)

				requireProjection(t, "MatchLabels", readers.MatchLabels, streamScan)
				requireProjection(t, "LabelStreams", readers.LabelStreams, streamScan)
				requireProjection(t, "LabelNames", readers.LabelNames, nameScan)
				requireProjection(t, "BloomMatches", readers.BloomMatches, nameScan)
			}
		})
	}
}

type labelPosting struct {
	name, value  string
	streamID     int64
	obj          string
	section      int64
	minTs, maxTs int64 // unix nanos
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
// returned for the scan. bloomsIn may be nil for label-only fixtures.
//
// When a label posting's maxTs exceeds its minTs, a second observation is
// recorded at maxTs so the posting's aggregated timestamp envelope spans
// [minTs, maxTs] rather than collapsing to a single point.
func buildLabelBloomSection(t *testing.T, labelsIn []labelPosting, bloomsIn []bloomPosting) ([]*postings.Section, func()) {
	t.Helper()
	ctx := context.Background()
	b := postings.NewBuilder(nil, 0, 0, 1<<20)

	for _, lp := range labelsIn {
		b.ObserveLabelPosting(postings.LabelObservation{
			ObjectPath: lp.obj, SectionIndex: lp.section, ColumnName: lp.name, LabelValue: lp.value,
			StreamID: lp.streamID, UncompressedSize: 0,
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

func requireProjection(t *testing.T, name string, reader *postings.Reader, want []postings.ColumnType) {
	t.Helper()

	require.NotNil(t, reader, name)
	require.NotEmpty(t, want, name)
	var got []postings.ColumnType
	for _, column := range reader.ProjectedColumns() {
		got = append(got, column.Type)
	}
	require.ElementsMatch(t, want, got, name)
}

// collectPredicateBloomHits returns the bloom hits of the predicates in logs
// section 0 of object /o, over all the postings sections of secs.
func collectPredicateBloomHits(t *testing.T, secs []*postings.Section, predicates []*labels.Matcher) map[postings.PredicateValue]struct{} {
	t.Helper()

	ref := postings.SectionRef{ObjectPath: "/o", SectionIndex: 0}
	got := make(map[postings.PredicateValue]struct{})
	for _, sec := range secs {
		hits, err := scannerFactory(t.Context(), t, nil, nil, predicates)(sec).PredicateBloomHits(t.Context())
		require.NoError(t, err)
		for pv := range hits[ref] {
			got[pv] = struct{}{}
		}
	}
	return got
}

// collectPredicateLabelNameHits returns the predicate names that are a stream
// label in logs section 0 of object /o, over all the postings sections of secs.
func collectPredicateLabelNameHits(t *testing.T, secs []*postings.Section, predicates []*labels.Matcher) map[string]struct{} {
	t.Helper()

	ref := postings.SectionRef{ObjectPath: "/o", SectionIndex: 0}
	got := make(map[string]struct{})
	for _, sec := range secs {
		hits, err := scannerFactory(t.Context(), t, nil, nil, predicates)(sec).PredicateLabelNameHits(t.Context())
		require.NoError(t, err)
		for name := range hits[ref] {
			got[name] = struct{}{}
		}
	}
	return got
}
