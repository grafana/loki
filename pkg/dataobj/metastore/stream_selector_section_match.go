package metastore

import (
	"errors"
	"hash/maphash"
	"sort"
	"unsafe"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/memory"
)

// ErrCorruptIndex marks an index object with a label row that has an invalid shard bucket span. A
// span is invalid when its first bucket is after its last bucket. It is also invalid when its last
// bucket is not in the shard layout.
//
// An index object written with another shard layout can also give an invalid span.
//
// The index object does not change between reads, so a retry fails the same way.
var ErrCorruptIndex = errors.New("corrupt index")

// selectorSectionMatches are the sections whose streams match a stream selector, in the index
// objects that the stream selector reads. They do not depend on the time window or on the equality
// predicates. They depend on those index objects, the stream selector and the shard bucket range of
// the scan.
type selectorSectionMatches []selectorSectionMatch

// sizeBytes estimates the memory that the matches hold, including the slice header.
func (s selectorSectionMatches) sizeBytes() int64 {
	size := int64(unsafe.Sizeof(s))

	// The slots after the last match hold no match, so no match counts them.
	spareMatches := int64(cap(s) - len(s))
	size += spareMatches * int64(unsafe.Sizeof(selectorSectionMatch{}))

	for i := range s {
		size += s[i].sizeBytes()
	}
	return size
}

// selectorSectionMatch is the match of a stream selector in one logs section.
type selectorSectionMatch struct {
	// section is the logs section of the match.
	section postings.SectionRef

	// sectionHash is [hashSection] of section. The same section has the same hash in every shard
	// bucket. [newSelectorSectionMatch] sets it.
	sectionHash uint64

	// streams has bit i set for stream i when the stream matches the stream selector.
	streams memory.Bitmap

	// timeTerms has one term for each time range of each matcher or filter in this logs section.
	timeTerms []matcherTimeTerm
}

// newSelectorSectionMatch returns the match of a stream selector in section, with the streams that
// match. The caller adds the time terms.
func newSelectorSectionMatch(section postings.SectionRef, streams memory.Bitmap) selectorSectionMatch {
	return selectorSectionMatch{
		section:     section,
		sectionHash: hashSection(section),
		streams:     streams,
	}
}

// sectionHashSeed seeds [hashSection]. It changes with each process, so a hash is only valid in the
// process that computed it.
var sectionHashSeed = maphash.MakeSeed()

// hashSection returns a fast non-cryptographic hash of a section. Two sections can share a hash.
// That is rare, and it makes a call count them as one.
func hashSection(section postings.SectionRef) uint64 {
	return maphash.Comparable(sectionHashSeed, section)
}

// sizeBytes estimates the memory that the match holds, including the match itself. It does not
// count the string of the object path, which the sections of one object share.
func (m *selectorSectionMatch) sizeBytes() int64 {
	size := int64(unsafe.Sizeof(*m)) + int64(m.streams.BytesSize())

	// The slots after the last term hold no term, so no term counts them.
	spareTerms := int64(cap(m.timeTerms) - len(m.timeTerms))
	size += spareTerms * int64(unsafe.Sizeof(matcherTimeTerm{}))

	for i := range m.timeTerms {
		size += m.timeTerms[i].sizeBytes()
	}
	return size
}

// matcherTimeTerm is what the label rows of one matcher or filter add to a logs section, for one
// time range. It counts only when the time window overlaps that time range.
type matcherTimeTerm struct {
	minNS, maxNS int64

	// keepsAllStreams is true when the term keeps every stream of the section. keptStreams is
	// empty then.
	keepsAllStreams bool

	// keptStreams has the streams that a term keeps when keepsAllStreams is false. They are a subset
	// of the streams of the section, and can be empty.
	keptStreams memory.Bitmap
}

// overlaps reports whether the time range of the term overlaps the window. Both ends are inclusive.
//
// The window must be bounded. An unbounded window prunes nothing, but overlaps reports false for
// it, because its bounds are not real times.
func (t *matcherTimeTerm) overlaps(window requestTimeWindow) bool {
	return t.maxNS >= window.startNS && t.minNS <= window.endNS
}

// sizeBytes estimates the memory that the term holds, including the term itself.
func (t *matcherTimeTerm) sizeBytes() int64 {
	return int64(unsafe.Sizeof(*t)) + int64(t.keptStreams.BytesSize())
}

// streamsInTimeWindow returns the streams of the section that the time window keeps. It also
// returns the time range that spans the terms that overlap the window. ok is false when the window
// drops the section.
//
// The time range is 0 when the window is unbounded. The caller owns the returned streams. They do
// not share memory with the section.
func (m *selectorSectionMatch) streamsInTimeWindow(window requestTimeWindow) (streams memory.Bitmap, startNS, endNS int64, ok bool) {
	// An unbounded window prunes nothing and reports no time range.
	if window.isUnbounded() {
		return *m.streams.Clone(nil), 0, 0, m.streams.SetCount() > 0
	}

	// A term counts when its time range overlaps the window. The section stays when at least one
	// term counts and the terms that count keep at least one stream. The streams that the window
	// keeps are the streams that those terms keep.
	//
	// A term whose range does not overlap the window adds neither streams nor time range. So a
	// filter whose label rows lie in another part of the day cannot keep a section alive.
	var (
		allStreams bool
		keptUnion  memory.Bitmap
	)
	for _, term := range m.timeTerms {
		if !term.overlaps(window) {
			continue
		}

		if !ok {
			startNS, endNS, ok = term.minNS, term.maxNS, true
		} else {
			startNS = min(startNS, term.minNS)
			endNS = max(endNS, term.maxNS)
		}

		switch {
		case term.keepsAllStreams:
			allStreams = true
		case !allStreams:
			keptUnion.Or(term.keptStreams)
		}
	}
	if !ok {
		return memory.Bitmap{}, 0, 0, false
	}
	if allStreams {
		return *m.streams.Clone(nil), startNS, endNS, m.streams.SetCount() > 0
	}
	return keptUnion, startNS, endNS, keptUnion.SetCount() > 0
}

// hasStreamsInTimeWindow reports whether the time window keeps at least one stream of the section.
// For a match that holds at least one stream, it returns the same answer as the ok result of
// [selectorSectionMatch.streamsInTimeWindow]. The scans drop the sections that have no stream. It
// allocates nothing.
func (m *selectorSectionMatch) hasStreamsInTimeWindow(window requestTimeWindow) bool {
	if window.isUnbounded() {
		return true
	}
	for i := range m.timeTerms {
		term := &m.timeTerms[i]
		if !term.overlaps(window) {
			continue
		}
		if term.keepsAllStreams || term.keptStreams.SetCount() > 0 {
			return true
		}
	}
	return false
}

// bucketedSelectorSectionMatches holds what a stream selector matches in the index objects that it
// reads. Those index objects share one shard layout. It has one selectorSectionMatches for each
// shard bucket of the layout.
//
// It does not depend on the time window, the hash range, or the equality predicates of a request.
// One value answers every request with the same stream selector.
//
// Bucket b holds the matcher rows whose shard bucket span covers b. It also holds the time ranges of
// the filter rows that cover b. Two sets of streams come from the filter rows of every shard bucket.
// One set has the streams with the label of a filter. The other has the streams whose label value
// satisfies the filter. A matcher row that spans several buckets sits in each of them. The value is
// immutable once built.
type bucketedSelectorSectionMatches struct {
	layout streams.ShardLayout

	// byBucket has one element for each bucket of the layout. A bucket where no section matches
	// holds the zero value.
	byBucket []selectorSectionMatches
}

// newEmptyBucketedSelectorSectionMatches returns matches without any section, for index objects
// that have no postings section to scan. It has one shard bucket, because the index objects record
// no layout.
func newEmptyBucketedSelectorSectionMatches() *bucketedSelectorSectionMatches {
	return &bucketedSelectorSectionMatches{byBucket: make([]selectorSectionMatches, 1)}
}

// sizeBytes estimates the memory that m holds. It counts the string of an object path once, because
// the sections of one object share it.
func (m *bucketedSelectorSectionMatches) sizeBytes() int64 {
	size := int64(unsafe.Sizeof(*m))

	// The slots after the last bucket hold no bucket, so no bucket counts them.
	spareBuckets := int64(cap(m.byBucket) - len(m.byBucket))
	size += spareBuckets * int64(unsafe.Sizeof(selectorSectionMatches{}))

	objectPaths := make(map[string]struct{})
	for _, bucket := range m.byBucket {
		size += bucket.sizeBytes()
		for i := range bucket {
			objectPath := bucket[i].section.ObjectPath
			if _, ok := objectPaths[objectPath]; !ok {
				objectPaths[objectPath] = struct{}{}
				size += int64(len(objectPath))
			}
		}
	}
	return size
}

// sectionStreams returns the sections that a request keeps. A nil hashRange covers every shard
// bucket.
//
// It applies the equality predicates and the time window to each shard bucket of the hash range
// alone. Then it unions the shard buckets.
//
// A shard bucket lists the streams of the matcher rows that cover it. A stream lacks the label of a
// filter only when no filter row of any shard bucket lists it. A stream is kept when some shard
// bucket of the hash range lists it, and the stream:
//
//   - Passes every selector. A stream that lacks the label of a filter passes it without a label row.
//   - Has a label row of a selector whose time range overlaps the time window.
//
// The result can include streams outside the hash range. A label row that covers a shard bucket of
// the range can list streams of other shard buckets.
//
// The result is a subset of what [streamSelector.selectStreams] returns when its shard bucket range
// covers the same shard buckets.
//
// It also returns what the admissions did to the sections of the call. The stats are zero when
// admissions is empty.
//
// It returns an error when the first hash of hashRange is after its last hash.
func (m *bucketedSelectorSectionMatches) sectionStreams(admissions predicateAdmissions, hashRange *streams.HashRange, window requestTimeWindow) ([]SectionStreams, bloomLookupSectionStats, error) {
	from, to := uint32(0), m.layout.Buckets()-1
	if hashRange != nil {
		if err := hashRange.Validate(); err != nil {
			return nil, bloomLookupSectionStats{}, err
		}
		from, to = m.layout.BucketRange(*hashRange)
	}

	var (
		perBucket [][]SectionStreams

		// Several shard buckets can list the same section, so the stats deduplicate them.
		bloomStats = newBloomLookupStats(admissions, from != to)
	)
	for bucket := from; bucket <= to; bucket++ {
		result := newSelectorResult(m.byBucket[bucket], admissions)
		if sections := result.sectionStreamsInTimeWindow(window, &bloomStats); len(sections) > 0 {
			perBucket = append(perBucket, sections)
		}
	}
	union := unionSectionStreams(perBucket)
	return union, bloomStats.sectionStats(len(union)), nil
}

// unionSectionStreams merges the sections of several shard buckets. A section that several buckets
// list gets the union of their streams. It gets the earliest minimum time and the latest maximum
// time. The result is ordered by object path and section index.
//
// It takes ownership of perBucket, and writes into the stream bitmaps of its sections. The result
// can share memory with it.
func unionSectionStreams(perBucket [][]SectionStreams) []SectionStreams {
	switch len(perBucket) {
	case 0:
		return nil
	case 1:
		return perBucket[0]
	}

	var (
		merged   []SectionStreams
		position = make(map[postings.SectionRef]int)
	)
	for _, sections := range perBucket {
		for _, section := range sections {
			i, ok := position[section.Section]
			if !ok {
				position[section.Section] = len(merged)
				merged = append(merged, section)
				continue
			}

			into := &merged[i]
			into.StreamBitmap.Or(section.StreamBitmap)
			into.MinTimestamp = min(into.MinTimestamp, section.MinTimestamp)
			into.MaxTimestamp = max(into.MaxTimestamp, section.MaxTimestamp)
		}
	}

	sort.Slice(merged, func(i, j int) bool {
		a, b := merged[i].Section, merged[j].Section
		if a.ObjectPath != b.ObjectPath {
			return a.ObjectPath < b.ObjectPath
		}
		return a.SectionIndex < b.SectionIndex
	})
	return merged
}
