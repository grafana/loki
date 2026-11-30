package metastore

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPredicateAdmissionSize(t *testing.T) {
	t.Run("grows with the name and the sections that the admission holds", func(t *testing.T) {
		empty := &predicateAdmission{predicateName: "traceID", bloomHitSections: sectionKeySet{}, streamLabelSections: sectionKeySet{}}
		withBloom := &predicateAdmission{predicateName: "traceID", bloomHitSections: sectionKeySet{{ObjectPath: "obj", SectionIdx: 0}: {}}, streamLabelSections: sectionKeySet{}}
		withBoth := &predicateAdmission{
			predicateName:       "traceID",
			bloomHitSections:    sectionKeySet{{ObjectPath: "obj", SectionIdx: 0}: {}},
			streamLabelSections: sectionKeySet{{ObjectPath: "obj", SectionIdx: 1}: {}},
		}

		require.Positive(t, empty.sizeBytes())
		require.Greater(t, withBloom.sizeBytes(), empty.sizeBytes())
		require.Greater(t, withBoth.sizeBytes(), withBloom.sizeBytes())
	})
}
