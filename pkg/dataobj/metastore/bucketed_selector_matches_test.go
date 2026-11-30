package metastore

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

func TestUnionSectionStreams(t *testing.T) {
	sectionA := postings.SectionRef{ObjectPath: "a", SectionIndex: 0}
	sectionB := postings.SectionRef{ObjectPath: "b", SectionIndex: 1}

	t.Run("returns no section when no bucket lists one", func(t *testing.T) {
		require.Empty(t, unionSectionStreams(nil))
	})

	t.Run("returns the sections of the only bucket unchanged", func(t *testing.T) {
		only := []SectionStreams{{Section: sectionA, StreamBitmap: []byte{0b101}, MinTimestamp: 1, MaxTimestamp: 2}}
		require.Equal(t, only, unionSectionStreams([][]SectionStreams{only}))
	})

	t.Run("keeps the sections of disjoint buckets in the order of their keys", func(t *testing.T) {
		got := unionSectionStreams([][]SectionStreams{
			{{Section: sectionB, StreamBitmap: []byte{0b1}}},
			{{Section: sectionA, StreamBitmap: []byte{0b10}}},
		})
		require.Equal(t, []SectionStreams{
			{Section: sectionA, StreamBitmap: []byte{0b10}},
			{Section: sectionB, StreamBitmap: []byte{0b1}},
		}, got)
	})

	t.Run("merges a section that two buckets list into the union of streams and times", func(t *testing.T) {
		got := unionSectionStreams([][]SectionStreams{
			{{Section: sectionA, StreamBitmap: []byte{0b0001}, MinTimestamp: 10, MaxTimestamp: 20, AmbiguousNames: []string{"x"}}},
			{{Section: sectionA, StreamBitmap: []byte{0b0100, 0b1}, MinTimestamp: 5, MaxTimestamp: 15, AmbiguousNames: []string{"x", "y"}}},
		})
		require.Equal(t, []SectionStreams{
			{Section: sectionA, StreamBitmap: []byte{0b0101, 0b1}, MinTimestamp: 5, MaxTimestamp: 20, AmbiguousNames: []string{"x", "y"}},
		}, got)
	})
}

func TestBucketedSelectorMatches(t *testing.T) {
	layout := streams.DefaultShardLayout()
	const worlds = 400

	t.Run("lists only streams and sections that the metastore lists for the same hash range", func(t *testing.T) {
		for seed := range uint64(worlds) {
			world := newTestWorld(rand.New(rand.NewPCG(seed, 1)), layout, seed%2 == 0)
			request := world.randomRequest(rand.New(rand.NewPCG(seed, 2)))

			expected := streamsBySection(world.metastoreResult(request))
			got := streamsBySection(world.bucketedResult(request))

			for section, streamIDs := range got {
				require.Subset(t, expected[section], streamIDs, "seed %d, section %v, request %s", seed, section, request)
			}
		}
	})

	t.Run("lists every stream of the hash range that matches the selector and has a row in the time window", func(t *testing.T) {
		for seed := range uint64(worlds) {
			world := newTestWorld(rand.New(rand.NewPCG(seed, 3)), layout, seed%2 == 0)
			request := world.randomRequest(rand.New(rand.NewPCG(seed, 4)))

			got := streamsBySection(world.bucketedResult(request))
			for section, streamIDs := range world.streamsWithARowInWindow(request) {
				require.Subset(t, got[section], streamIDs, "seed %d, section %v, request %s", seed, section, request)
			}
		}
	})

	t.Run("lists the streams that the metastore lists when the request has no hash range and no time range", func(t *testing.T) {
		for seed := range uint64(worlds) {
			world := newTestWorld(rand.New(rand.NewPCG(seed, 5)), layout, seed%2 == 0)
			request := world.randomRequest(rand.New(rand.NewPCG(seed, 6)))
			request.hashRange = nil
			request.window = requestTimeWindow{}

			require.Equal(t, streamsBySection(world.metastoreResult(request)), streamsBySection(world.bucketedResult(request)), "seed %d, request %s", seed, request)
		}
	})

	t.Run("reports a time range inside the time range that the metastore reports", func(t *testing.T) {
		for seed := range uint64(worlds) {
			world := newTestWorld(rand.New(rand.NewPCG(seed, 7)), layout, seed%2 == 0)
			request := world.randomRequest(rand.New(rand.NewPCG(seed, 8)))

			expected := map[postings.SectionRef]SectionStreams{}
			for _, section := range world.metastoreResult(request) {
				expected[section.Section] = section
			}
			for _, section := range world.bucketedResult(request) {
				want := expected[section.Section]
				require.GreaterOrEqual(t, section.MinTimestamp, want.MinTimestamp, "seed %d, section %v, request %s", seed, section.Section, request)
				require.LessOrEqual(t, section.MaxTimestamp, want.MaxTimestamp, "seed %d, section %v, request %s", seed, section.Section, request)
			}
		}
	})

	t.Run("lists no section for a bucket that no row covers", func(t *testing.T) {
		section := postings.SectionRef{ObjectPath: "obj", SectionIndex: 0}
		scan := newBucketedRowScan(layout, []string{"app"}, nil)
		scan.addValueRow(0, postings.LabelRow{Section: section, Matches: true, StreamIDBitmap: []byte{0b1}, MinNS: 1, MaxNS: 2, MinShardBucket: 3, MaxShardBucket: 3})

		matches, err := scan.selectorMatches()
		require.NoError(t, err)

		bucketRange := &postings.ShardBucketRange{From: 4, To: 31}
		require.Empty(t, matches.sectionStreams(nil, hashRangeOfBuckets(layout, bucketRange), requestTimeWindow{}))
		require.Len(t, matches.sectionStreams(nil, hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 3, To: 3}), requestTimeWindow{}), 1)
	})

	t.Run("fails when a row arrives after the scan built its matches", func(t *testing.T) {
		scan := newBucketedRowScan(layout, []string{"app"}, nil)
		_, err := scan.selectorMatches()
		require.NoError(t, err)

		scan.addValueRow(0, postings.LabelRow{Matches: true, StreamIDBitmap: []byte{0b1}})
		_, err = scan.selectorMatches()
		require.Error(t, err)
	})

	t.Run("estimates a size that grows with the sections, the streams, and the time terms", func(t *testing.T) {
		build := func(rows ...postings.LabelRow) *bucketedSelectorMatches {
			scan := newBucketedRowScan(layout, []string{"app"}, nil)

			// Each row comes from its own postings section, so rows of one section make separate time terms.
			for i, row := range rows {
				scan.addValueRow(i, row)
			}
			matches, err := scan.selectorMatches()
			require.NoError(t, err)
			return matches
		}
		row := func(path string, bitmap []byte, minNS, maxNS int64) postings.LabelRow {
			return postings.LabelRow{Section: postings.SectionRef{ObjectPath: path}, Matches: true, StreamIDBitmap: bitmap, MinNS: minNS, MaxNS: maxNS}
		}

		empty := build()
		one := build(row("obj", []byte{0b1}, 1, 2))
		moreStreams := build(row("obj", []byte{0xff, 0xff}, 1, 2))
		moreSections := build(row("obj", []byte{0b1}, 1, 2), row("other", []byte{0b1}, 1, 2))
		moreTerms := build(row("obj", []byte{0b1}, 1, 2), row("obj", []byte{0b1}, 5, 6))

		require.Positive(t, empty.sizeBytes())
		require.Greater(t, one.sizeBytes(), empty.sizeBytes())
		require.Greater(t, moreStreams.sizeBytes(), one.sizeBytes())
		require.Greater(t, moreSections.sizeBytes(), one.sizeBytes())
		require.Greater(t, moreTerms.sizeBytes(), one.sizeBytes())
	})

	t.Run("fails when a row has a span that does not fit the layout", func(t *testing.T) {
		scan := newBucketedRowScan(layout, []string{"app"}, nil)
		scan.addValueRow(0, postings.LabelRow{Matches: true, StreamIDBitmap: []byte{0b1}, MinShardBucket: 2, MaxShardBucket: 32})

		_, err := scan.selectorMatches()
		require.ErrorIs(t, err, ErrCorruptIndex)
		require.ErrorContains(t, err, "shard bucket span [2, 32]")
	})
}

// testStream is a stream of a logs section in a test world.
type testStream struct {
	labels map[string]string
	bucket uint32
}

// testRow is a postings label row of a test world.
type testRow struct {
	postingsSection int
	name, value     string
	section         postings.SectionRef
	streamIDs       []int64
	minNS, maxNS    int64
}

// testWorld is a set of logs sections and the postings rows that index them. Its rows follow the
// rules of the index builder: the span of a row is the range of the buckets of its streams.
type testWorld struct {
	layout   streams.ShardLayout
	sections []postings.SectionRef
	streams  map[postings.SectionRef][]testStream
	rows     []testRow
}

// testRequest is a stream selector, a hash range and a time window.
type testRequest struct {
	matchers  []*labels.Matcher
	hashRange *streams.HashRange
	window    requestTimeWindow
}

func (r testRequest) String() string {
	return fmt.Sprintf("%s hash range %v window %v", matchersToString(r.matchers), r.hashRange, r.window)
}

// newTestWorld returns a random world. When sortedBuckets is true, the stream IDs of a section follow
// the order of their buckets, as in a real logs section, so the spans of the rows are short.
func newTestWorld(rng *rand.Rand, layout streams.ShardLayout, sortedBuckets bool) *testWorld {
	world := &testWorld{layout: layout, streams: map[postings.SectionRef][]testStream{}}

	for i := range 1 + rng.IntN(3) {
		section := postings.SectionRef{ObjectPath: fmt.Sprintf("obj-%d", i/2), SectionIndex: int64(i % 2)}
		world.sections = append(world.sections, section)

		sectionStreams := make([]testStream, 1+rng.IntN(40))
		for id := range sectionStreams {
			sectionStreams[id] = testStream{
				labels: map[string]string{
					"app":  fmt.Sprintf("a%d", rng.IntN(3)),
					"env":  []string{"", "e0", "e1"}[rng.IntN(3)],
					"team": []string{"", "t0"}[rng.IntN(2)],
				},
				bucket: uint32(rng.IntN(int(layout.Buckets()))),
			}
		}
		if sortedBuckets {
			slices.SortFunc(sectionStreams, func(a, b testStream) int { return int(a.bucket) - int(b.bucket) })
		}
		world.streams[section] = sectionStreams

		type labelPair struct{ name, value string }
		byPair := map[labelPair][]int64{}
		for id, stream := range sectionStreams {
			for name, value := range stream.labels {
				if value != "" {
					byPair[labelPair{name, value}] = append(byPair[labelPair{name, value}], int64(id))
				}
			}
		}
		for pair, ids := range byPair {
			parts := 1 + rng.IntN(3)
			for part := range parts {
				var partIDs []int64
				for _, id := range ids {
					if int(id)%parts == part {
						partIDs = append(partIDs, id)
					}
				}
				if len(partIDs) == 0 {
					continue
				}
				minNS := int64(1 + rng.IntN(1000))
				world.rows = append(world.rows, testRow{
					postingsSection: rng.IntN(2),
					name:            pair.name,
					value:           pair.value,
					section:         section,
					streamIDs:       partIDs,
					minNS:           minNS,
					maxNS:           minNS + int64(rng.IntN(300)),
				})
			}
		}
	}

	// A fixed order keeps a failing seed reproducible, because the loop above ranges over a map.
	slices.SortFunc(world.rows, func(a, b testRow) int {
		return strings.Compare(fmt.Sprint(a.section, a.name, a.value, a.minNS, a.streamIDs), fmt.Sprint(b.section, b.name, b.value, b.minNS, b.streamIDs))
	})
	return world
}

// randomRequest returns a stream selector with at least one value matcher.
func (w *testWorld) randomRequest(rng *rand.Rand) testRequest {
	values := []*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "a1"),
		labels.MustNewMatcher(labels.MatchRegexp, "app", "a0|a1"),
		labels.MustNewMatcher(labels.MatchRegexp, "app", ".*"),
		labels.MustNewMatcher(labels.MatchEqual, "env", "e0"),
		labels.MustNewMatcher(labels.MatchNotEqual, "env", "e1"),
		labels.MustNewMatcher(labels.MatchEqual, "team", "t0"),
	}
	filters := []*labels.Matcher{
		labels.MustNewMatcher(labels.MatchNotEqual, "env", "e1"),
		labels.MustNewMatcher(labels.MatchEqual, "team", ""),
		labels.MustNewMatcher(labels.MatchRegexp, "env", "e0|"),
	}

	request := testRequest{matchers: []*labels.Matcher{values[rng.IntN(len(values))]}}
	for range rng.IntN(3) {
		pool := values
		if rng.IntN(2) == 0 {
			pool = filters
		}
		request.matchers = append(request.matchers, pool[rng.IntN(len(pool))])
	}

	if !slices.ContainsFunc(request.matchers, func(m *labels.Matcher) bool { return !isFilter(m) }) {
		request.matchers = append(request.matchers, values[0])
	}

	if rng.IntN(3) > 0 {
		from := uint32(rng.IntN(int(w.layout.Buckets())))
		to := from + uint32(rng.IntN(int(w.layout.Buckets()-from)))
		request.hashRange = hashRangeOfBuckets(w.layout, &postings.ShardBucketRange{From: from, To: to})
	}
	if rng.IntN(3) > 0 {
		start := int64(rng.IntN(1200))
		request.window = requestTimeWindow{startUnixNanos: start, endUnixNanos: start + int64(rng.IntN(400))}
	}
	return request
}

// labelRowOf returns the label row of row, with the span of its streams.
func (w *testWorld) labelRowOf(row testRow, matcherIndex int, matches bool) postings.LabelRow {
	minBucket, maxBucket := w.layout.Buckets(), uint32(0)
	var bitmap streamBitset
	for _, id := range row.streamIDs {
		bucket := w.streams[row.section][id].bucket
		minBucket, maxBucket = min(minBucket, bucket), max(maxBucket, bucket)
		bitmap.union(streamBitsetOf([]int64{id}))
	}
	return postings.LabelRow{
		Section:        row.section,
		MatcherIndex:   matcherIndex,
		Matches:        matches,
		StreamIDBitmap: bitmap,
		MinNS:          row.minNS,
		MaxNS:          row.maxNS,
		MinShardBucket: minBucket,
		MaxShardBucket: maxBucket,
	}
}

// feedRows passes the rows of the matchers of the request to the scan functions, in the order that
// the stream selector reads them. include drops rows, as a pushed down bucket range does.
func (w *testWorld) feedRows(request testRequest, include func(postings.LabelRow) bool, addValue, addFilter func(postingsSection int, row postings.LabelRow), hasSection func() bool) {
	var values, filters []*labels.Matcher
	for _, m := range request.matchers {
		if isFilter(m) {
			filters = append(filters, m)
		} else {
			values = append(values, m)
		}
	}

	for _, row := range w.rows {
		for i, m := range values {
			if row.name == m.Name && m.Matches(row.value) {
				if labelRow := w.labelRowOf(row, i, true); include(labelRow) {
					addValue(row.postingsSection, labelRow)
				}
			}
		}
	}
	if len(filters) == 0 || !hasSection() {
		return
	}
	for _, row := range w.rows {
		for i, m := range filters {
			if row.name == m.Name {
				if labelRow := w.labelRowOf(row, i, m.Matches(row.value)); include(labelRow) {
					addFilter(row.postingsSection, labelRow)
				}
			}
		}
	}
}

func namesOf(matchers []*labels.Matcher, filter bool) []string {
	var names []string
	for _, m := range matchers {
		if isFilter(m) == filter {
			names = append(names, m.Name)
		}
	}
	return names
}

// metastoreResult returns the streams of each section that the metastore lists for the request: one
// scan over the rows that overlap the hash range of the request.
func (w *testWorld) metastoreResult(request testRequest) []SectionStreams {
	scan := &selectorRowScan{
		valueMatcherNames:   namesOf(request.matchers, false),
		filterMatcherNames:  namesOf(request.matchers, true),
		filterMatcherGroups: rowGroups{trackPresent: true},
	}

	include := func(postings.LabelRow) bool { return true }
	if request.hashRange != nil {
		from, to := w.layout.BucketRange(*request.hashRange)
		if !w.layout.CoversAllShardBuckets(from, to) {
			include = func(row postings.LabelRow) bool { return row.MinShardBucket <= to && row.MaxShardBucket >= from }
		}
	}
	w.feedRows(request, include,
		func(i int, row postings.LabelRow) { scan.valueMatcherGroups.add(i, row) },
		func(i int, row postings.LabelRow) { scan.filterMatcherGroups.add(i, row) },
		scan.hasSectionMatchingEveryValueMatcher,
	)

	result := indexLookupResult{selectorMatches: scan.selectorMatches()}
	return result.sectionStreamsInTimeWindow(request.window)
}

// bucketedResult returns the streams of each section that the bucketed entry lists for the request.
func (w *testWorld) bucketedResult(request testRequest) []SectionStreams {
	scan := newBucketedRowScan(w.layout, namesOf(request.matchers, false), namesOf(request.matchers, true))
	w.feedRows(request, func(postings.LabelRow) bool { return true }, scan.addValueRow, scan.addFilterRow, scan.hasSectionMatchingEveryValueMatcher)

	matches, err := scan.selectorMatches()
	if err != nil {
		panic(err)
	}
	return matches.sectionStreams(nil, request.hashRange, request.window)
}

// streamsWithARowInWindow returns the streams of the hash range that match every matcher and have a
// row of a matcher that overlaps the time window. It reads the labels of the streams, not the rows
// of the entry, so it does not share the logic that it checks.
func (w *testWorld) streamsWithARowInWindow(request testRequest) map[postings.SectionRef][]int64 {
	from, to := uint32(0), w.layout.Buckets()-1
	if request.hashRange != nil {
		from, to = w.layout.BucketRange(*request.hashRange)
	}

	result := map[postings.SectionRef][]int64{}
	for _, section := range w.sections {
		for id, stream := range w.streams[section] {
			if stream.bucket < from || stream.bucket > to {
				continue
			}
			matchesAll := true
			for _, m := range request.matchers {
				matchesAll = matchesAll && m.Matches(stream.labels[m.Name])
			}
			if !matchesAll {
				continue
			}

			for _, row := range w.rows {
				if row.section != section || !slices.Contains(row.streamIDs, int64(id)) {
					continue
				}
				inWindow := request.window.isUnbounded() || (row.maxNS >= request.window.startUnixNanos && row.minNS <= request.window.endUnixNanos)
				readByMatcher := slices.ContainsFunc(request.matchers, func(m *labels.Matcher) bool {
					return m.Name == row.name && (isFilter(m) || m.Matches(row.value))
				})
				if inWindow && readByMatcher {
					result[section] = append(result[section], int64(id))
					break
				}
			}
		}
	}
	return result
}

func streamsBySection(sections []SectionStreams) map[postings.SectionRef][]int64 {
	out := map[postings.SectionRef][]int64{}
	for _, section := range sections {
		out[section.Section] = streamBitset(section.StreamBitmap).ids()
	}
	return out
}
