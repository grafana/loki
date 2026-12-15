package postings_test

import (
	"context"
	"errors"
	"slices"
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

func TestScanner_ForEachMatchingLabelRow(t *testing.T) {
	t.Run("stops at the first row and returns the error of the callback", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "dev", streamID: 2, obj: "/o", section: 0, minTs: 30, maxTs: 40},
		}, nil)
		defer closer()
		cms := compileAllT(t, labels.MustNewMatcher(labels.MatchRegexp, "env", "prod|dev"))
		scanner := scannerFactory(t.Context(), t, cms, nil, nil)(secs[0])
		calls := 0

		err := scanner.ForEachMatchingLabelRow(t.Context(), func(postings.LabelRow, int) error {
			calls++
			return errors.New("callback failed")
		})

		require.EqualError(t, err, "callback failed")
		require.Equal(t, 1, calls)
	})

	t.Run("reports the rows whose value satisfies the matcher", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "dev", streamID: 2, obj: "/o", section: 0, minTs: 30, maxTs: 40},
		}, nil)
		defer closer()
		cms := compileAllT(t, labels.MustNewMatcher(labels.MatchEqual, "env", "prod"))

		rows := matchedLabelRows(t, secs, cms)

		require.ElementsMatch(t, []matchedRow{{LabelRow: wantRow("env", "prod", 10, 20, 1), matcherIndex: 0}}, rows)
	})

	t.Run("reports no row when no row has the value of the matcher", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "tier", value: "gold", streamID: 9, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		cms := compileAllT(t, labels.MustNewMatcher(labels.MatchEqual, "tier", "silver"))

		require.Empty(t, matchedLabelRows(t, secs, cms))
	})

	t.Run("attributes each row to the matcher on its name, including a regular expression", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "loki", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "mimir", streamID: 2, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "dev", streamID: 3, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "tier", value: "gold", streamID: 9, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		cms := compileAllT(t,
			labels.MustNewMatcher(labels.MatchEqual, "app", "loki"),
			labels.MustNewMatcher(labels.MatchRegexp, "env", "pro.*"),
			labels.MustNewMatcher(labels.MatchEqual, "tier", "silver"),
		)

		rows := matchedLabelRows(t, secs, cms)

		require.ElementsMatch(t, []matchedRow{
			{LabelRow: wantRow("app", "loki", 10, 20, 1), matcherIndex: 0},
			{LabelRow: wantRow("env", "prod", 10, 20, 1), matcherIndex: 1},
		}, rows)
	})

	t.Run("attributes a row only to the matchers of its name whose value it satisfies", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "loki", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "mimir", streamID: 2, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		cms := compileAllT(t,
			labels.MustNewMatcher(labels.MatchRegexp, "app", "lo.*"),
			labels.MustNewMatcher(labels.MatchEqual, "app", "mimir"),
		)

		rows := matchedLabelRows(t, secs, cms)

		require.ElementsMatch(t, []matchedRow{
			{LabelRow: wantRow("app", "loki", 10, 20, 1), matcherIndex: 0},
			{LabelRow: wantRow("app", "mimir", 10, 20, 2), matcherIndex: 1},
		}, rows)
	})

	t.Run("attributes a row only to the matchers of its name when another matcher accepts its value", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "x", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "x", streamID: 2, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		cms := compileAllT(t,
			labels.MustNewMatcher(labels.MatchEqual, "app", "x"),
			labels.MustNewMatcher(labels.MatchEqual, "env", "x"),
		)

		rows := matchedLabelRows(t, secs, cms)

		require.ElementsMatch(t, []matchedRow{
			{LabelRow: wantRow("app", "x", 10, 20, 1), matcherIndex: 0},
			{LabelRow: wantRow("env", "x", 10, 20, 2), matcherIndex: 1},
		}, rows)
	})

	t.Run("reports a row once for each matcher that it satisfies", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "loki", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		cms := compileAllT(t,
			labels.MustNewMatcher(labels.MatchRegexp, "app", "lo.*"),
			labels.MustNewMatcher(labels.MatchEqual, "app", "loki"),
		)

		rows := matchedLabelRows(t, secs, cms)

		require.ElementsMatch(t, []matchedRow{
			{LabelRow: wantRow("app", "loki", 10, 20, 1), matcherIndex: 0},
			{LabelRow: wantRow("app", "loki", 10, 20, 1), matcherIndex: 1},
		}, rows)
	})

	t.Run("reports the streams of a row that lie in different bytes of the bitmap", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 70, obj: "/o", section: 0, minTs: 30, maxTs: 40},
		}, nil)
		defer closer()
		cms := compileAllT(t, labels.MustNewMatcher(labels.MatchEqual, "env", "prod"))

		rows := matchedLabelRows(t, secs, cms)

		require.ElementsMatch(t, []matchedRow{{LabelRow: wantRow("env", "prod", 10, 40, 1, 70), matcherIndex: 0}}, rows)
	})

	t.Run("reports the shard bucket span of the row", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20, shardBuckets: 16, shardBucket: 2},
			{name: "env", value: "prod", streamID: 2, obj: "/o", section: 0, minTs: 10, maxTs: 20, shardBuckets: 16, shardBucket: 5},
		}, nil)
		defer closer()
		cms := compileAllT(t, labels.MustNewMatcher(labels.MatchEqual, "env", "prod"))

		rows := matchedLabelRows(t, secs, cms)

		require.Len(t, rows, 1)
		require.Equal(t, uint32(2), rows[0].MinShardBucket)
		require.Equal(t, uint32(5), rows[0].MaxShardBucket)
	})

	t.Run("returns an error when the readers were built without matchers", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		scanner := scannerFactory(t.Context(), t, nil, nil, nil)(secs[0])

		err := scanner.ForEachMatchingLabelRow(t.Context(), func(postings.LabelRow, int) error { return nil })

		require.EqualError(t, err, "match labels reader not provided")
	})

	t.Run("returns an error when the readers hold a matcher reader but no matchers", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		cms := compileAllT(t, labels.MustNewMatcher(labels.MatchEqual, "env", "prod"))
		readers, err := postings.NewScannerReaders(secs[0], cms, nil, nil, nil, nil, nil, false)
		require.NoError(t, err)
		require.NoError(t, readers.Open(t.Context()))
		t.Cleanup(func() { require.NoError(t, readers.Close()) })
		scanner := postings.NewScanner(secs[0], &postings.ScannerReaders{MatchLabels: readers.MatchLabels})

		err = scanner.ForEachMatchingLabelRow(t.Context(), func(postings.LabelRow, int) error { return nil })

		require.EqualError(t, err, "match labels reader has no matchers")
	})
}

func TestScanner_ForEachLabelRow(t *testing.T) {
	t.Run("stops at the first row and returns the error of the callback", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "dev", streamID: 2, obj: "/o", section: 0, minTs: 30, maxTs: 40},
		}, nil)
		defer closer()
		scanner := scannerFactory(t.Context(), t, nil, filtersNamed(t, "env"), nil)(secs[0])
		calls := 0

		err := scanner.ForEachLabelRow(t.Context(), func(postings.LabelRow) error {
			calls++
			return errors.New("callback failed")
		})

		require.EqualError(t, err, "callback failed")
		require.Equal(t, 1, calls)
	})

	t.Run("reports the rows of every value of the name of a filter", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "dev", streamID: 2, obj: "/o", section: 0, minTs: 30, maxTs: 40},
		}, nil)
		defer closer()

		rows := labelRows(t, secs, "env")

		require.ElementsMatch(t, []postings.LabelRow{
			wantRow("env", "dev", 30, 40, 2),
			wantRow("env", "prod", 10, 20, 1),
		}, rows)
	})

	t.Run("reports only the rows with the name of a filter", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "app", value: "loki", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "app", value: "mimir", streamID: 2, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "dev", streamID: 3, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "tier", value: "gold", streamID: 9, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()

		rows := labelRows(t, secs, "app", "env")

		require.ElementsMatch(t, []postings.LabelRow{
			wantRow("app", "loki", 10, 20, 1),
			wantRow("app", "mimir", 10, 20, 2),
			wantRow("env", "dev", 10, 20, 3),
			wantRow("env", "prod", 10, 20, 1),
		}, rows)
	})

	t.Run("reports no row of a structured metadata column that has the name of a filter", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t,
			[]labelPosting{{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20}},
			[]bloomPosting{{columnName: "env", values: []string{"x"}, streamID: 2, obj: "/o", section: 0}},
		)
		defer closer()

		rows := labelRows(t, secs, "env")

		require.ElementsMatch(t, []postings.LabelRow{wantRow("env", "prod", 10, 20, 1)}, rows)
	})

	t.Run("reports a row once when two filters have the same name", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "dev", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()

		rows := labelRows(t, secs, "env", "env")

		require.ElementsMatch(t, []postings.LabelRow{wantRow("env", "dev", 10, 20, 1)}, rows)
	})

	t.Run("reports the streams of a row that lie in different bytes of the bitmap", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
			{name: "env", value: "prod", streamID: 70, obj: "/o", section: 0, minTs: 30, maxTs: 40},
		}, nil)
		defer closer()

		rows := labelRows(t, secs, "env")

		require.ElementsMatch(t, []postings.LabelRow{wantRow("env", "prod", 10, 40, 1, 70)}, rows)
	})

	t.Run("reports the shard bucket span of the row", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20, shardBuckets: 16, shardBucket: 3},
			{name: "env", value: "prod", streamID: 2, obj: "/o", section: 0, minTs: 10, maxTs: 20, shardBuckets: 16, shardBucket: 9},
		}, nil)
		defer closer()

		rows := labelRows(t, secs, "env")

		require.Len(t, rows, 1)
		require.Equal(t, uint32(3), rows[0].MinShardBucket)
		require.Equal(t, uint32(9), rows[0].MaxShardBucket)
	})

	t.Run("returns an error when the readers were built without filters", func(t *testing.T) {
		secs, closer := buildLabelBloomSection(t, []labelPosting{
			{name: "env", value: "prod", streamID: 1, obj: "/o", section: 0, minTs: 10, maxTs: 20},
		}, nil)
		defer closer()
		scanner := scannerFactory(t.Context(), t, nil, nil, nil)(secs[0])

		err := scanner.ForEachLabelRow(t.Context(), func(postings.LabelRow) error { return nil })

		require.EqualError(t, err, "label streams reader not provided")
	})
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

// scannerFactory returns a function that opens the readers of a section for the matchers, filters
// and predicates, and returns a scanner over them.
func scannerFactory(ctx context.Context, t *testing.T, matchers []postings.CompiledMatcher, filters []postings.CompiledMatcher, predicates []*labels.Matcher) func(*postings.Section) *postings.Scanner {
	t.Helper()
	return func(sec *postings.Section) *postings.Scanner {
		readers, err := postings.NewScannerReaders(sec, matchers, filters, predicates, nil, nil, nil, true)
		require.NoError(t, err)
		require.NoError(t, readers.Open(ctx))
		t.Cleanup(func() { require.NoError(t, readers.Close()) })
		return postings.NewScanner(sec, readers)
	}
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
			}, nil, nil, nil, false)

			require.EqualError(t, err, `duplicate equal-predicate name "app" ("foo", "bar"); PredicateBloomHits assumes distinct names`)
		}
	})

	t.Run("accepts an equality predicate with an empty value that shares its name with another equality predicate", func(t *testing.T) {
		for _, sec := range secs {
			_, err := postings.NewScannerReaders(sec, nil, nil, []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc"),
				labels.MustNewMatcher(labels.MatchEqual, "trace_id", ""),
			}, nil, nil, nil, false)

			require.NoError(t, err)
		}
	})

	t.Run("creates no bloom reader when the only equality predicate has an empty value", func(t *testing.T) {
		for _, sec := range secs {
			readers, err := postings.NewScannerReaders(sec, nil, nil, []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "trace_id", ""),
			}, nil, nil, nil, false)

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
			}, nil, nil, nil, false)

			require.NoError(t, err)
		}
	})

	t.Run("accepts two non-equality predicates that share a name", func(t *testing.T) {
		for _, sec := range secs {
			_, err := postings.NewScannerReaders(sec, nil, nil, []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchRegexp, "provider", "a.*"),
				labels.MustNewMatcher(labels.MatchNotEqual, "provider", "b"),
			}, nil, nil, nil, false)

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

		streamScanWithoutShardBuckets = []postings.ColumnType{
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

	streamScanWithShardBuckets := append(slices.Clone(streamScanWithoutShardBuckets), postings.ColumnTypeMinShardBucket, postings.ColumnTypeMaxShardBucket)

	for _, tc := range []struct {
		name                    string
		bucketRange             *postings.ShardBucketRange
		projectShardBucketSpans bool
		wantStreamScan          []postings.ColumnType
	}{
		{
			name:           "projects only the columns that each scan reads when no shard bucket range is set",
			wantStreamScan: streamScanWithoutShardBuckets,
		},
		{
			name:           "projects only the columns that each scan reads when a shard bucket range is set",
			bucketRange:    &postings.ShardBucketRange{From: 0, To: 3},
			wantStreamScan: streamScanWithoutShardBuckets,
		},
		{
			name:                    "projects the shard bucket span of the label rows when the span projection is on",
			projectShardBucketSpans: true,
			wantStreamScan:          streamScanWithShardBuckets,
		},
		{
			name:                    "projects the shard bucket span of the label rows when a shard bucket range is set and the span projection is on",
			bucketRange:             &postings.ShardBucketRange{From: 0, To: 3},
			projectShardBucketSpans: true,
			wantStreamScan:          streamScanWithShardBuckets,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sec := range secs {
				readers, err := postings.NewScannerReaders(sec, cms, cms, predicates, nil, nil, tc.bucketRange, tc.projectShardBucketSpans)
				require.NoError(t, err)

				requireProjection(t, "MatchLabels", readers.MatchLabels, tc.wantStreamScan)
				requireProjection(t, "LabelStreams", readers.LabelStreams, tc.wantStreamScan)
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

	// shardBuckets and shardBucket are zero when the fixture does not care about shard buckets.
	shardBuckets int64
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
			ShardBuckets: lp.shardBuckets, ShardBucket: lp.shardBucket,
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

// matchedRow is a label row that ForEachMatchingLabelRow reported with the matcher that it satisfies.
type matchedRow struct {
	postings.LabelRow
	matcherIndex int
}

// wantRow returns the label row that a scan reports for the label name and value in the logs section
// "/o" 0 of the fixtures. The row has the given streams and the given time range.
//
// The bitmap of a scanned row is a view of the shortest byte slice that holds its streams, so wantRow
// builds the bitmap the same way.
func wantRow(name, value string, minNS, maxNS int64, streams ...int) postings.LabelRow {
	bits := make([]byte, slices.Max(streams)/8+1)
	for _, stream := range streams {
		bits[stream/8] |= 1 << (stream % 8)
	}
	return postings.LabelRow{
		Section:        postings.SectionRef{ObjectPath: "/o", SectionIndex: 0},
		Name:           name,
		Value:          value,
		StreamIDBitmap: memory.BitmapFrom(bits, 8*len(bits), 0),
		MinNS:          minNS,
		MaxNS:          maxNS,
	}
}

// matchedLabelRows returns the rows that ForEachMatchingLabelRow reports for the sections.
func matchedLabelRows(t *testing.T, secs []*postings.Section, cms []postings.CompiledMatcher) []matchedRow {
	t.Helper()

	var rows []matchedRow
	newScanner := scannerFactory(t.Context(), t, cms, nil, nil)
	for _, sec := range secs {
		err := newScanner(sec).ForEachMatchingLabelRow(t.Context(), func(row postings.LabelRow, matcherIndex int) error {
			rows = append(rows, matchedRow{LabelRow: row, matcherIndex: matcherIndex})
			return nil
		})
		require.NoError(t, err)
	}
	return rows
}

// labelRows returns the rows that ForEachLabelRow reports for the sections.
func labelRows(t *testing.T, secs []*postings.Section, names ...string) []postings.LabelRow {
	t.Helper()

	var rows []postings.LabelRow
	newScanner := scannerFactory(t.Context(), t, nil, filtersNamed(t, names...), nil)
	for _, sec := range secs {
		err := newScanner(sec).ForEachLabelRow(t.Context(), func(row postings.LabelRow) error {
			rows = append(rows, row)
			return nil
		})
		require.NoError(t, err)
	}
	return rows
}

// filtersNamed returns filters on the given label names. The scanner readers only use the names of
// the filters.
func filtersNamed(t *testing.T, names ...string) []postings.CompiledMatcher {
	t.Helper()

	matchers := make([]*labels.Matcher, 0, len(names))
	for _, name := range names {
		matchers = append(matchers, labels.MustNewMatcher(labels.MatchNotEqual, name, "x"))
	}
	return compileAllT(t, matchers...)
}
