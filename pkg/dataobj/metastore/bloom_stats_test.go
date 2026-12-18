package metastore

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBloomLookupStats_SectionStats(t *testing.T) {
	admissions := predicateAdmissions{predicateAdmissionOf("trace_id", nil, nil)}

	t.Run("adds the returned sections to the pruned sections to get the checked sections", func(t *testing.T) {
		bloomStats := newBloomLookupStats(admissions, true)
		bloomStats.pruned.add(0)
		bloomStats.pruned.add(0)
		bloomStats.pruned.add(1)
		bloomStats.ambiguous.add(2)

		sectionStats := bloomStats.sectionStats(2)

		require.Equal(t, bloomLookupSectionStats{checked: 4, pruned: 2, ambiguous: 1}, sectionStats)
	})

	t.Run("returns zero stats when the call has no equality predicate", func(t *testing.T) {
		bloomStats := newBloomLookupStats(nil, true)
		bloomStats.pruned.add(0)

		sectionStats := bloomStats.sectionStats(2)

		require.Zero(t, sectionStats)
	})

	t.Run("panics when more sections have an ambiguous predicate than the call returned", func(t *testing.T) {
		bloomStats := newBloomLookupStats(admissions, true)
		bloomStats.ambiguous.add(0)
		bloomStats.ambiguous.add(1)

		require.PanicsWithValue(t, "2 sections have an ambiguous predicate, but the call returned 1", func() { bloomStats.sectionStats(1) })
	})
}

func TestBloomLookupStatCounter_Add(t *testing.T) {
	t.Run("counts each section without keeping its hash when the counter does not dedup", func(t *testing.T) {
		var counter bloomLookupStatCounter

		counter.add(0)
		counter.add(1)

		require.Equal(t, 2, counter.uniqueSections)
		require.Nil(t, counter.seen)
	})

	t.Run("counts a hash once when the counter dedups", func(t *testing.T) {
		counter := bloomLookupStatCounter{dedup: true}

		for _, hash := range []uint64{0, 0, 7, 8, 8, 9, 9, 1} {
			counter.add(hash)
		}

		require.Equal(t, 5, counter.uniqueSections)
	})
}
