package metastore

import (
	"fmt"

	"github.com/grafana/loki/v3/pkg/xcap"
)

// bloomLookupSectionStats holds what the equality predicates did to the sections of one call. Each
// count is a number of distinct sections that the time window keeps. A section counts once,
// whatever the number of shard buckets that list it. Two sections with the same [hashSection] count
// as one, so a count can be one too low. That is rare.
//
// All the counts are zero when the call has no equality predicate with a non-empty value. The call
// removes or returns each checked section, so pruned + ambiguous never exceeds checked.
type bloomLookupSectionStats struct {
	// checked is the number of sections that match the stream selector in the shard buckets of the
	// hash range, and that the time window keeps. The call returns the checked sections that no
	// predicate removes. So they include the sections that have an ambiguous predicate.
	checked int

	// pruned is the number of checked sections that the admissions remove. So checked - pruned is the
	// number of sections that the call returns.
	pruned int

	// ambiguous is the number of returned sections where at least one predicate is ambiguous. A
	// predicate is ambiguous for a section when the section has a label row for its name. The
	// predicate can then mean a stream label or structured metadata. A bloom holds structured
	// metadata only, so the call skips it for that predicate, and its hits do not matter. The count
	// separates these sections from the ones that the bloom filters judged and kept.
	ambiguous int
}

// recordTo adds the counts to region as statistics. It records nothing when region is nil, or when
// no section was checked, for example for a call without an equality predicate. It skips a count
// that is 0, because a statistic that the region lacks reads as 0.
func (s bloomLookupSectionStats) recordTo(region *xcap.Region) {
	if region == nil || s.checked == 0 {
		return
	}
	region.Record(StatMetastoreBloomSectionsChecked.Observe(int64(s.checked)))
	if s.pruned > 0 {
		region.Record(StatMetastoreBloomSectionsPruned.Observe(int64(s.pruned)))
	}
	if s.ambiguous > 0 {
		region.Record(StatMetastoreBloomSectionsAmbiguous.Observe(int64(s.ambiguous)))
	}
}

// bloomLookupStats counts what the admissions did to the sections of one call, while the call goes
// through its shard buckets. The zero value does not deduplicate, so each section must reach it
// once. A bloomLookupStats must not be copied after its first use, because the copies would share
// the maps of its counters.
type bloomLookupStats struct {
	// hasPredicates is true when the call has an equality predicate with a non-empty value. The
	// stats of a call without one are zero.
	hasPredicates bool

	pruned, ambiguous bloomLookupStatCounter
}

// newBloomLookupStats returns the stats for a call with the given admissions. It has one admission
// for each equality predicate with a non-empty value. Set dedup when the call reads more than one
// shard bucket. A section can then reach the stats twice.
func newBloomLookupStats(admissions predicateAdmissions, dedup bool) bloomLookupStats {
	return bloomLookupStats{
		hasPredicates: len(admissions) > 0,
		pruned:        bloomLookupStatCounter{dedup: dedup},
		ambiguous:     bloomLookupStatCounter{dedup: dedup},
	}
}

// sectionStats returns the section stats of a call that returned the given number of distinct
// sections. A section that the admissions keep is in the returned sections. A section that they
// remove is not, so s holds it. The stats are zero when the call has no equality predicate.
//
// It panics when more sections have an ambiguous predicate than the call returned. The counts would
// break the invariant of [bloomLookupSectionStats] then.
func (s *bloomLookupStats) sectionStats(returned int) bloomLookupSectionStats {
	if !s.hasPredicates {
		return bloomLookupSectionStats{}
	}
	if s.ambiguous.uniqueSections > returned {
		panic(fmt.Sprintf("%d sections have an ambiguous predicate, but the call returned %d", s.ambiguous.uniqueSections, returned))
	}
	return bloomLookupSectionStats{
		checked:   returned + s.pruned.uniqueSections,
		pruned:    s.pruned.uniqueSections,
		ambiguous: s.ambiguous.uniqueSections,
	}
}

// bloomLookupStatCounter counts distinct sections by their sectionHash.
type bloomLookupStatCounter struct {
	// uniqueSections is the number of distinct sections that add counted.
	uniqueSections int

	// dedup is true when the same section can reach add more than once. When it is false, add
	// trusts that each section reaches it once, and it does not keep the hashes.
	dedup bool

	// seen holds the hashes that add counted when dedup is true. add allocates it on first use, so
	// a call that counts no section does not allocate it. A call over one shard bucket never does.
	seen map[uint64]struct{}
}

// add counts the section with the given hash. When the counter dedups, it counts a hash once. Two
// sections with the same hash count as one.
func (c *bloomLookupStatCounter) add(sectionHash uint64) {
	if c.dedup {
		if _, ok := c.seen[sectionHash]; ok {
			return
		}
		if c.seen == nil {
			c.seen = make(map[uint64]struct{})
		}
		c.seen[sectionHash] = struct{}{}
	}
	c.uniqueSections++
}
