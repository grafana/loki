package metastore

import (
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
)

func TestNewPredicateAdmissions(t *testing.T) {
	t.Run("returns one admission for each predicate in the order of the predicates", func(t *testing.T) {
		section := postings.SectionRef{ObjectPath: "obj", SectionIndex: 1}
		predicates := []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc"),
			labels.MustNewMatcher(labels.MatchEqual, "span_id", "xyz"),
		}
		bloomHits := []map[postings.SectionRef]map[postings.PredicateValue]struct{}{
			{section: {{Name: "span_id", Value: "xyz"}: {}}},
		}

		admissions := newPredicateAdmissions(predicates, bloomHits, nil)

		require.Len(t, admissions, 2)
		require.Same(t, predicates[0], admissions[0].predicate)
		require.Same(t, predicates[1], admissions[1].predicate)
		require.Empty(t, admissions[0].bloomHitSections)
		require.Equal(t, map[postings.SectionRef]struct{}{section: {}}, admissions[1].bloomHitSections)
	})

	for _, test := range []struct {
		name      string
		predicate *labels.Matcher
		message   string
	}{
		{
			name:      "panics when a predicate is a negative equality",
			predicate: labels.MustNewMatcher(labels.MatchNotEqual, "trace_id", "abc"),
			message:   `predicate admission needs an equality predicate with a non-empty value, got trace_id!="abc"`,
		},
		{
			name:      "panics when a predicate is a regular expression",
			predicate: labels.MustNewMatcher(labels.MatchRegexp, "trace_id", "abc.*"),
			message:   `predicate admission needs an equality predicate with a non-empty value, got trace_id=~"abc.*"`,
		},
		{
			name:      "panics when an equality predicate has an empty value",
			predicate: labels.MustNewMatcher(labels.MatchEqual, "trace_id", ""),
			message:   `predicate admission needs an equality predicate with a non-empty value, got trace_id=""`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.PanicsWithValue(t, test.message, func() {
				newPredicateAdmissions([]*labels.Matcher{test.predicate}, nil, nil)
			})
		})
	}
}
