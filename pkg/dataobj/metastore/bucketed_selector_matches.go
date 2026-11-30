package metastore

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

// bucketedSelectorMatches holds what a stream selector matches in the index objects of one run, for
// every shard bucket of the layout of the run. It does not depend on the time range, on the hash
// range, or on the equality predicates of a request, so one value answers all of them.
//
// Bucket b holds the label rows whose shard bucket span covers b. A row that spans several buckets
// sits in each of them. The value is immutable once built.
type bucketedSelectorMatches struct {
	layout streams.ShardLayout

	// byBucket has one element for each bucket of the layout.
	byBucket []indexSelectorMatches

	// bytes estimates the memory of the value.
	bytes int64
}

func (m *bucketedSelectorMatches) sizeBytes() int64 { return m.bytes }

// sectionStreams returns the sections that a request keeps. It applies the equality predicates
// and the time window to each shard bucket of the hash range alone, then unions the buckets.
//
// A bucket sees only the rows that cover it. A stream is kept when, in at least one bucket of the
// hash range, it matches every matcher and a row that lists it overlaps the time window. A stream
// that lacks the label of a filter matcher matches that matcher without a row.
//
// The result is a subset of what the metastore lists for the same hash range.
func (m *bucketedSelectorMatches) sectionStreams(admissions predicateAdmissions, hashRange *streams.HashRange, window requestTimeWindow) []SectionStreams {
	from, to := uint32(0), m.layout.Buckets()-1
	if hashRange != nil {
		from, to = m.layout.BucketRange(*hashRange)
	}

	var perBucket [][]SectionStreams
	for bucket := from; bucket <= to; bucket++ {
		result := indexLookupResult{selectorMatches: m.byBucket[bucket], predicateAdmissions: admissions}
		if sections := result.sectionStreamsInTimeWindow(window); len(sections) > 0 {
			perBucket = append(perBucket, sections)
		}
	}
	return unionSectionStreams(perBucket)
}

// unionSectionStreams merges the sections of several shard buckets. A section that several buckets
// list gets the union of their streams and of their ambiguous names. It gets the earliest minimum
// time and the latest maximum time. The result is ordered by object path and section index.
//
// It takes ownership of perBucket. The result can share memory with it.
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
			into.StreamBitmap = unionBitmaps(into.StreamBitmap, section.StreamBitmap)
			into.MinTimestamp = min(into.MinTimestamp, section.MinTimestamp)
			into.MaxTimestamp = max(into.MaxTimestamp, section.MaxTimestamp)
			for _, name := range section.AmbiguousNames {
				if !slices.Contains(into.AmbiguousNames, name) {
					into.AmbiguousNames = append(into.AmbiguousNames, name)
				}
			}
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

// unionBitmaps returns the bitmap with the bits of a and b. It writes into the longer argument.
func unionBitmaps(a, b []byte) []byte {
	if len(a) < len(b) {
		a, b = b, a
	}
	for i, v := range b {
		a[i] |= v
	}
	return a
}

// bucketedRowScan folds the label rows of one scan into one selectorRowScan for each shard bucket.
// The scan reads every row once, whatever the hash range of the requests that will use it.
type bucketedRowScan struct {
	layout             streams.ShardLayout
	valueMatcherNames  []string
	filterMatcherNames []string

	// byBucket holds a scan for each bucket that has at least one row. The other elements are nil,
	// and so are all of them after selectorMatches takes the scans.
	byBucket []*selectorRowScan

	// filterPresence holds the rows of the filter matchers of every bucket. Each bucket scan reads
	// it to tell whether a stream has the label of a filter matcher.
	filterPresence rowGroups

	// err is the first error that a row caused: a shard bucket span that does not fit the layout, or a
	// row that arrives after selectorMatches. The scan drops the rows after it.
	err error

	// finished is true after selectorMatches took the scans. The scan accepts no row then.
	finished bool
}

func newBucketedRowScan(layout streams.ShardLayout, valueMatcherNames, filterMatcherNames []string) *bucketedRowScan {
	return &bucketedRowScan{
		layout:             layout,
		valueMatcherNames:  valueMatcherNames,
		filterMatcherNames: filterMatcherNames,
		byBucket:           make([]*selectorRowScan, layout.Buckets()),
		filterPresence:     rowGroups{trackPresent: true},
	}
}

// addValueRow folds a row of a value matcher into every bucket that its span covers.
func (s *bucketedRowScan) addValueRow(postingsSectionIndex int, row postings.LabelRow) {
	s.eachBucketOf(row, func(scan *selectorRowScan) {
		scan.valueMatcherGroups.add(postingsSectionIndex, row)
	})
}

// addFilterRow folds a row of a filter matcher into every bucket that its span covers, and into the
// presence of the filter, which has no bucket.
func (s *bucketedRowScan) addFilterRow(postingsSectionIndex int, row postings.LabelRow) {
	s.eachBucketOf(row, func(scan *selectorRowScan) {
		scan.filterMatcherGroups.add(postingsSectionIndex, row)
	})
	if s.err == nil {
		s.filterPresence.add(postingsSectionIndex, row)
	}
}

func (s *bucketedRowScan) eachBucketOf(row postings.LabelRow, fn func(*selectorRowScan)) {
	if s.err != nil {
		return
	}
	if s.finished {
		s.err = errors.New("a row arrived after the scan built its matches")
		return
	}
	if row.MinShardBucket > row.MaxShardBucket || row.MaxShardBucket >= s.layout.Buckets() {
		s.err = fmt.Errorf("%w: label row of %s section %d has shard bucket span [%d, %d], which does not fit the %d buckets of the layout",
			ErrCorruptIndex, row.Section.ObjectPath, row.Section.SectionIndex, row.MinShardBucket, row.MaxShardBucket, s.layout.Buckets())
		return
	}

	for bucket := row.MinShardBucket; bucket <= row.MaxShardBucket; bucket++ {
		scan := s.byBucket[bucket]
		if scan == nil {
			scan = &selectorRowScan{
				valueMatcherNames:   s.valueMatcherNames,
				filterMatcherNames:  s.filterMatcherNames,
				filterMatcherGroups: rowGroups{trackPresent: true},
			}
			s.byBucket[bucket] = scan
		}
		fn(scan)
	}
}

// hasSectionMatchingEveryValueMatcher reports whether some logs section has a stream that every
// value matcher matches, in at least one bucket.
func (s *bucketedRowScan) hasSectionMatchingEveryValueMatcher() bool {
	for _, scan := range s.byBucket {
		if scan != nil && scan.hasSectionMatchingEveryValueMatcher() {
			return true
		}
	}
	return false
}

// selectorMatches returns the matches of every bucket. It takes the state of the scan, so call it
// once, after the last row. A second call returns an error.
func (s *bucketedRowScan) selectorMatches() (*bucketedSelectorMatches, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.finished {
		return nil, errors.New("the scan already built its matches")
	}
	s.finished = true

	matches := &bucketedSelectorMatches{
		layout:   s.layout,
		byBucket: make([]indexSelectorMatches, len(s.byBucket)),
	}
	for bucket, scan := range s.byBucket {
		if scan == nil {
			continue
		}
		matches.byBucket[bucket] = scan.selectorMatchesWithPresence(&s.filterPresence)
		s.byBucket[bucket] = nil
	}
	matches.bytes = estimateMatchesBytes(matches)
	return matches, nil
}

// Sizes in bytes of the parts of a section match, for the estimate below.
const (
	sectionSelectorMatchOverheadBytes = 120
	matcherTimeTermOverheadBytes      = 56
	sliceHeaderBytes                  = 24
	stringHeaderBytes                 = 16
	streamIDBytes                     = 8
)

// estimateMatchesBytes estimates the memory of the matches. The estimate counts the headers of the
// slices and strings, and the data that they point to. It ignores allocator rounding.
func estimateMatchesBytes(m *bucketedSelectorMatches) int64 {
	total := int64(len(m.byBucket)) * sliceHeaderBytes
	for _, bucket := range m.byBucket {
		for i := range bucket.sections {
			section := &bucket.sections[i]
			total += sectionSelectorMatchOverheadBytes + int64(len(section.dataObjectPath))
			total += int64(len(section.streamIDs)) * streamIDBytes
			for _, name := range section.matcherLabelNames {
				total += stringHeaderBytes + int64(len(name))
			}
			for _, term := range section.timeTerms {
				total += matcherTimeTermOverheadBytes + int64(len(term.keptStreamIDs))*streamIDBytes
			}
		}
	}
	return total
}
