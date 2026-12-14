package metastore

import (
	"fmt"
	"unsafe"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
)

// sectionSetEntryBytes estimates the memory of one entry of a map from a [postings.SectionRef] to
// an empty struct. It counts the key, the control byte, and the spare slots that the map keeps.
//
// On 64-bit platforms the measured size is between 50 and 90 bytes. It changes with the load of
// the map. The constant lies near the typical size of 66 bytes.
const sectionSetEntryBytes = 64

// predicateAdmission is the answer of the index objects that a stream selector reads to one
// equality predicate. It does not depend on the stream selector, on the shard, or on the time
// window.
type predicateAdmission struct {
	// predicate is the equality predicate that the admission answers.
	predicate *labels.Matcher

	// bloomHitSections are the sections where the bloom of the predicate name hits the pair (name,
	// value) of the predicate.
	bloomHitSections map[postings.SectionRef]struct{}

	// labelNameHitSections are the sections that have a label row for the predicate name.
	labelNameHitSections map[postings.SectionRef]struct{}

	// bloomRowSections are the sections that have a bloom row for the predicate name, whatever the
	// result of the test. Only a load in the lazy bloom read mode sets it, and it is then not nil.
	// The other loads never see the rows that the test rejects.
	bloomRowSections map[postings.SectionRef]struct{}
}

// sizeBytes estimates the memory that a holds. It counts each distinct object path once, because
// the sections of one object share the string.
func (a *predicateAdmission) sizeBytes() int64 {
	size := int64(unsafe.Sizeof(*a)) + int64(unsafe.Sizeof(*a.predicate)) + int64(len(a.predicate.Name)+len(a.predicate.Value))
	size += int64(len(a.bloomHitSections)+len(a.labelNameHitSections)+len(a.bloomRowSections)) * sectionSetEntryBytes

	objectPaths := make(map[string]struct{})
	for _, sections := range []map[postings.SectionRef]struct{}{a.bloomHitSections, a.labelNameHitSections, a.bloomRowSections} {
		for ref := range sections {
			if _, ok := objectPaths[ref.ObjectPath]; !ok {
				objectPaths[ref.ObjectPath] = struct{}{}
				size += int64(len(ref.ObjectPath))
			}
		}
	}
	return size
}

// predicateAdmissions has one admission for each equality predicate with a non-empty value, in the
// order of the request. Each admission covers every index object that the stream selector reads.
// The slice is empty when the request has no such predicate.
type predicateAdmissions []*predicateAdmission

// newPredicateAdmissions returns the admissions of predicates from the hits that the postings
// scanners report. predicateBloomHits and predicateLabelNameHits hold one map per postings section.
//
// It panics when a predicate is not an equality predicate, or when its value is empty.
func newPredicateAdmissions(predicates []*labels.Matcher, predicateBloomHits []map[postings.SectionRef]map[postings.PredicateValue]struct{}, predicateLabelNameHits []map[postings.SectionRef]map[string]struct{}) predicateAdmissions {
	admissions := make(predicateAdmissions, 0, len(predicates))
	for _, predicate := range predicates {
		// A bloom holds only the pairs (name, value) of structured metadata. It cannot answer a
		// predicate that is not an equality. It cannot answer an equality with an empty value
		// either, because that predicate matches the lines that lack the label. The admission of such
		// a predicate would drop sections that hold matching lines. Such a predicate is a logic bug,
		// so the function panics.
		if predicate.Type != labels.MatchEqual || predicate.Matches("") {
			panic(fmt.Sprintf("predicate admission needs an equality predicate with a non-empty value, got %s", predicate))
		}

		admission := &predicateAdmission{
			predicate:            predicate,
			bloomHitSections:     map[postings.SectionRef]struct{}{},
			labelNameHitSections: map[postings.SectionRef]struct{}{},
		}

		predicateValue := postings.PredicateValue{Name: predicate.Name, Value: predicate.Value}
		for _, hits := range predicateBloomHits {
			for ref, values := range hits {
				if _, ok := values[predicateValue]; ok {
					admission.bloomHitSections[ref] = struct{}{}
				}
			}
		}
		for _, hits := range predicateLabelNameHits {
			for ref, names := range hits {
				if _, ok := names[predicate.Name]; ok {
					admission.labelNameHitSections[ref] = struct{}{}
				}
			}
		}
		admissions = append(admissions, admission)
	}
	return admissions
}

// admitSection reports whether the section can hold a line that satisfies every predicate. It
// returns false only when the section cannot hold such a line.
func (a predicateAdmissions) admitSection(section postings.SectionRef) bool {
	// A line must satisfy every predicate, so one predicate that fails rules the section out.
	//
	// A name with a label row is a stream label of the section. Its predicate passes without a bloom
	// hit. A bloom holds only structured metadata, so it cannot judge a stream label. The check
	// ignores the label value.
	//
	// The writer adds a label row for every label of every stream with a record in the section. So a
	// name without a label row can only be structured metadata. The bloom of that name holds every
	// value of the name in the section. A bloom has no false negatives. So with no bloom hit, no line
	// has the pair, and the predicate fails.
	//
	// A bloom hit means that a line may have the pair, so the predicate passes. A bloom hit is not a
	// proof, because a bloom has false positives.
	for _, admission := range a {
		if _, ok := admission.labelNameHitSections[section]; ok {
			continue
		}
		if _, ok := admission.bloomHitSections[section]; !ok {
			return false
		}
	}
	return true
}
