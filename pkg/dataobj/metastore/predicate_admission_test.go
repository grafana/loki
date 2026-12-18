package metastore

import (
	"runtime"
	"strconv"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
)

func TestPredicateAdmission_SizeBytes(t *testing.T) {
	predicate := labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc")
	ref := func(path string, section int64) postings.SectionRef {
		return postings.SectionRef{ObjectPath: path, SectionIndex: section}
	}

	t.Run("adds a fixed amount for each section that the bloom hits list", func(t *testing.T) {
		one := predicateAdmissionOf("trace_id", []postings.SectionRef{ref("obj-a", 0)}, nil).sizeBytes()
		two := predicateAdmissionOf("trace_id", []postings.SectionRef{ref("obj-a", 0), ref("obj-a", 1)}, nil).sizeBytes()

		require.Equal(t, int64(sectionSetEntryBytes), two-one)
	})

	t.Run("adds a fixed amount for each section that the label name hits list", func(t *testing.T) {
		one := predicateAdmissionOf("trace_id", nil, []postings.SectionRef{ref("obj-a", 0)}).sizeBytes()
		two := predicateAdmissionOf("trace_id", nil, []postings.SectionRef{ref("obj-a", 0), ref("obj-a", 1)}).sizeBytes()

		require.Equal(t, int64(sectionSetEntryBytes), two-one)
	})

	t.Run("counts the path of an object once for its sections in both sets", func(t *testing.T) {
		const path, otherPath = "objects/aaaaaaaaaaaaaaaaaaaa", "objects/bbbbbbbbbbbbbbbbbbbb"
		samePath := predicateAdmissionOf("trace_id", []postings.SectionRef{ref(path, 0)}, []postings.SectionRef{ref(path, 1)}).sizeBytes()
		twoPaths := predicateAdmissionOf("trace_id", []postings.SectionRef{ref(path, 0)}, []postings.SectionRef{ref(otherPath, 1)}).sizeBytes()

		require.Equal(t, int64(len(path)), twoPaths-samePath)
	})

	t.Run("counts the bytes of the predicate name and value", func(t *testing.T) {
		short := &predicateAdmission{predicate: labels.MustNewMatcher(labels.MatchEqual, "a", "b")}
		long := &predicateAdmission{predicate: labels.MustNewMatcher(labels.MatchEqual, "a", "bbbbbbbbbb")}

		require.Equal(t, int64(9), long.sizeBytes()-short.sizeBytes())
	})

	t.Run("estimates the heap that the sections take within 25 percent", func(t *testing.T) {
		if strconv.IntSize != 64 {
			t.Skip("the entry size comes from a measurement on 64-bit platforms")
		}

		// The number of sections fixes the fill of the map, and the size of an entry depends on it.
		const sections = 20_000
		heapBytes := func() float64 {
			runtime.GC()
			runtime.GC()
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			return float64(stats.HeapAlloc)
		}

		before := heapBytes()
		hits := make(map[postings.SectionRef]struct{})
		for i := range sections {
			hits[ref("objects/ab/0123456789abcdef0123456789abcdef0123456789abcdef01234567", int64(i))] = struct{}{}
		}
		admission := &predicateAdmission{predicate: predicate, bloomHitSections: hits}
		after := heapBytes()
		runtime.KeepAlive(admission)

		estimate := float64(admission.sizeBytes())
		require.InDelta(t, after-before, estimate, 0.25*estimate,
			"the heap that one section takes moved away from sectionSetEntryBytes: measure it again and update the constant")
	})
}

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

func TestPredicateAdmissions_CheckAdmission(t *testing.T) {
	section := postings.SectionRef{ObjectPath: "obj", SectionIndex: 0}
	bloomHit := []postings.SectionRef{section}
	labelHit := []postings.SectionRef{section}

	t.Run("removes the section when no predicate has a bloom hit or a label row", func(t *testing.T) {
		admissions := predicateAdmissions{predicateAdmissionOf("trace_id", nil, nil)}

		require.Equal(t, sectionNotAdmitted, admissions.checkAdmission(section))
	})

	t.Run("admits by bloom when every predicate has a bloom hit", func(t *testing.T) {
		admissions := predicateAdmissions{
			predicateAdmissionOf("trace_id", bloomHit, nil),
			predicateAdmissionOf("span_id", bloomHit, nil),
		}

		require.Equal(t, sectionAdmittedByBloom, admissions.checkAdmission(section))
	})

	t.Run("admits by ambiguity when the name of the predicate has a label row and the bloom has no hit", func(t *testing.T) {
		admissions := predicateAdmissions{predicateAdmissionOf("pod", nil, labelHit)}

		require.Equal(t, sectionAdmittedByAmbiguity, admissions.checkAdmission(section))
	})

	t.Run("admits by ambiguity when the name of the predicate has a label row and the bloom hits too", func(t *testing.T) {
		admissions := predicateAdmissions{predicateAdmissionOf("pod", bloomHit, labelHit)}

		require.Equal(t, sectionAdmittedByAmbiguity, admissions.checkAdmission(section))
	})

	t.Run("admits by ambiguity when one predicate has a label row and the other passes by bloom hit", func(t *testing.T) {
		admissions := predicateAdmissions{
			predicateAdmissionOf("trace_id", bloomHit, nil),
			predicateAdmissionOf("pod", nil, labelHit),
		}

		require.Equal(t, sectionAdmittedByAmbiguity, admissions.checkAdmission(section))
	})

	t.Run("removes the section when one predicate passes by label row and the other has neither", func(t *testing.T) {
		admissions := predicateAdmissions{
			predicateAdmissionOf("pod", nil, labelHit),
			predicateAdmissionOf("trace_id", nil, nil),
		}

		require.Equal(t, sectionNotAdmitted, admissions.checkAdmission(section))
	})

	t.Run("admits by bloom when the request has no predicate", func(t *testing.T) {
		require.Equal(t, sectionAdmittedByBloom, predicateAdmissions(nil).checkAdmission(section))
	})

	t.Run("keeps a section with a bloom hit and removes one without", func(t *testing.T) {
		other := postings.SectionRef{ObjectPath: "obj", SectionIndex: 1}
		admissions := predicateAdmissions{predicateAdmissionOf("trace_id", bloomHit, nil)}

		require.NotEqual(t, sectionNotAdmitted, admissions.checkAdmission(section))
		require.Equal(t, sectionNotAdmitted, admissions.checkAdmission(other))
	})
}

// predicateAdmissionOf returns the admission of an equality predicate on name, with the given
// sections hit by the bloom and by the label rows.
func predicateAdmissionOf(name string, bloomHits, labelNameHits []postings.SectionRef) *predicateAdmission {
	admission := &predicateAdmission{
		predicate:            labels.MustNewMatcher(labels.MatchEqual, name, "value"),
		bloomHitSections:     map[postings.SectionRef]struct{}{},
		labelNameHitSections: map[postings.SectionRef]struct{}{},
	}
	for _, hit := range bloomHits {
		admission.bloomHitSections[hit] = struct{}{}
	}
	for _, hit := range labelNameHits {
		admission.labelNameHitSections[hit] = struct{}{}
	}
	return admission
}
