package metastore

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

func TestSelectorResult_SectionStreamsInTimeWindow(t *testing.T) {
	section := postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}

	for _, test := range []struct {
		name   string
		window requestTimeWindow
	}{
		{
			name:   "returns streams that do not share memory with the result when the window is bounded",
			window: newRequestTimeWindow(time.Unix(0, 5), time.Unix(0, 25)),
		},
		{
			name:   "returns streams that do not share memory with the result when the window is unbounded",
			window: newRequestTimeWindow(time.Unix(0, 0), time.Unix(0, 0)),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := newSelectorResult(selectorSectionMatches{{
				section:   section,
				streams:   bitmapOfStreams(1, 2),
				timeTerms: []matcherTimeTerm{{minNS: 10, maxNS: 20, keepsAllStreams: true}},
			}}, nil)
			first := result.sectionStreamsInTimeWindow(test.window, &bloomLookupStats{})
			require.Len(t, first, 1)
			first[0].StreamBitmap.Set(1, false)

			second := result.sectionStreamsInTimeWindow(test.window, &bloomLookupStats{})

			require.Len(t, second, 1)
			require.Equal(t, []int64{1, 2}, streamIDs(second[0]))
		})
	}
}

func TestUnionSectionStreams(t *testing.T) {
	sectionA := postings.SectionRef{ObjectPath: "a", SectionIndex: 0}
	sectionB := postings.SectionRef{ObjectPath: "b", SectionIndex: 1}

	t.Run("returns no section when no bucket lists one", func(t *testing.T) {
		require.Empty(t, unionSectionStreams(nil))
	})

	t.Run("returns the sections of the only bucket unchanged", func(t *testing.T) {
		only := []SectionStreams{{Section: sectionA, StreamBitmap: bitmapOfStreams(0, 2), MinTimestamp: 1, MaxTimestamp: 2}}

		got := unionSectionStreams([][]SectionStreams{only})

		require.Equal(t, []sectionSummary{{Section: sectionA, Streams: []int64{0, 2}, MinTimestamp: 1, MaxTimestamp: 2}}, summarizeSections(got))
	})

	t.Run("keeps the sections of disjoint buckets in the order of their keys", func(t *testing.T) {
		got := unionSectionStreams([][]SectionStreams{
			{{Section: sectionB, StreamBitmap: bitmapOfStreams(0)}},
			{{Section: sectionA, StreamBitmap: bitmapOfStreams(1)}},
		})

		require.Equal(t, []sectionSummary{
			{Section: sectionA, Streams: []int64{1}},
			{Section: sectionB, Streams: []int64{0}},
		}, summarizeSections(got))
	})

	t.Run("orders the sections by object path and then by section index", func(t *testing.T) {
		sectionA1 := postings.SectionRef{ObjectPath: "a", SectionIndex: 1}
		sectionB0 := postings.SectionRef{ObjectPath: "b", SectionIndex: 0}

		got := unionSectionStreams([][]SectionStreams{
			{{Section: sectionB0, StreamBitmap: bitmapOfStreams(0)}, {Section: sectionA1, StreamBitmap: bitmapOfStreams(0)}},
			{{Section: sectionA, StreamBitmap: bitmapOfStreams(0)}},
		})

		require.Equal(t, []sectionSummary{
			{Section: sectionA, Streams: []int64{0}},
			{Section: sectionA1, Streams: []int64{0}},
			{Section: sectionB0, Streams: []int64{0}},
		}, summarizeSections(got))
	})

	t.Run("merges a section that several buckets list into the union of streams and times", func(t *testing.T) {
		got := unionSectionStreams([][]SectionStreams{
			{{Section: sectionA, StreamBitmap: bitmapOfStreams(0), MinTimestamp: 10, MaxTimestamp: 20}},
			{{Section: sectionA, StreamBitmap: bitmapOfStreams(2, 8), MinTimestamp: 5, MaxTimestamp: 15}},
			{{Section: sectionA, StreamBitmap: bitmapOfStreams(3), MinTimestamp: 12, MaxTimestamp: 30}},
		})

		require.Equal(t, []sectionSummary{
			{Section: sectionA, Streams: []int64{0, 2, 3, 8}, MinTimestamp: 5, MaxTimestamp: 30},
		}, summarizeSections(got))
	})

	t.Run("merges a longer bitmap into a shorter one and the other way round", func(t *testing.T) {
		for name, streamsInOrder := range map[string][2][]int64{
			"keeps the streams of both when the first bitmap is shorter": {{1}, {1, 70}},
			"keeps the streams of both when the first bitmap is longer":  {{1, 70}, {1}},
		} {
			t.Run(name, func(t *testing.T) {
				got := unionSectionStreams([][]SectionStreams{
					{{Section: sectionA, StreamBitmap: bitmapOfStreams(streamsInOrder[0]...)}},
					{{Section: sectionA, StreamBitmap: bitmapOfStreams(streamsInOrder[1]...)}},
				})

				require.Equal(t, []sectionSummary{{Section: sectionA, Streams: []int64{1, 70}}}, summarizeSections(got))
			})
		}
	})

	t.Run("does not modify the bitmap of the later bucket", func(t *testing.T) {
		later := SectionStreams{Section: sectionA, StreamBitmap: bitmapOfStreams(2, 8)}

		_ = unionSectionStreams([][]SectionStreams{
			{{Section: sectionA, StreamBitmap: bitmapOfStreams(0)}},
			{later},
		})

		require.Equal(t, []int64{2, 8}, streamIDs(later))
	})
}

func TestBucketedSelectorSectionMatches(t *testing.T) {
	layout := streams.DefaultShardLayout()
	const scenarios = 400

	t.Run("lists only streams and sections that the unbucketed scan lists for the same hash range", func(t *testing.T) {
		for seed := range uint64(scenarios) {
			scenario := newStreamSelectorTestScenario(t.Context(), rand.New(rand.NewPCG(seed, 1)), layout, seed%2 == 0)
			request := scenario.randomRequest(rand.New(rand.NewPCG(seed, 2)))

			expected := streamsBySection(scenario.unbucketedResult(request))
			got := streamsBySection(scenario.bucketedResult(request))

			for section, streamIDs := range got {
				require.Subset(t, expected[section], streamIDs, "seed %d, section %v, request %s", seed, section, request)
			}
		}
	})

	t.Run("lists every stream of the hash range that matches the selector and has a row in the time window", func(t *testing.T) {
		for seed := range uint64(scenarios) {
			scenario := newStreamSelectorTestScenario(t.Context(), rand.New(rand.NewPCG(seed, 3)), layout, seed%2 == 0)
			request := scenario.randomRequest(rand.New(rand.NewPCG(seed, 4)))

			got := streamsBySection(scenario.bucketedResult(request))
			for section, streamIDs := range scenario.streamsWithARowInWindow(request) {
				require.Subset(t, got[section], streamIDs, "seed %d, section %v, request %s", seed, section, request)
			}
		}
	})

	t.Run("lists a subset of the unbucketed scan result and every stream with a row in the window for layouts of other sizes", func(t *testing.T) {
		for _, buckets := range []uint32{2, 8, 128} {
			scenarioLayout := streams.MustShardLayoutFromBuckets(buckets)
			for seed := range uint64(scenarios / 2) {
				scenario := newStreamSelectorTestScenario(t.Context(), rand.New(rand.NewPCG(seed, 11)), scenarioLayout, seed%2 == 0)
				request := scenario.randomRequest(rand.New(rand.NewPCG(seed, 12)))

				expected := streamsBySection(scenario.unbucketedResult(request))
				got := streamsBySection(scenario.bucketedResult(request))

				for section, streamIDs := range got {
					require.Subset(t, expected[section], streamIDs, "buckets %d, seed %d, section %v, request %s", buckets, seed, section, request)
				}
				for section, streamIDs := range scenario.streamsWithARowInWindow(request) {
					require.Subset(t, got[section], streamIDs, "buckets %d, seed %d, section %v, request %s", buckets, seed, section, request)
				}
			}
		}
	})

	t.Run("lists only the sections that the predicate admissions admit", func(t *testing.T) {
		sectionA := postings.SectionRef{ObjectPath: "obj", SectionIndex: 0}
		sectionB := postings.SectionRef{ObjectPath: "obj", SectionIndex: 1}
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})
		require.NoError(t, scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{
			rowInBuckets(sectionA, 3, 3),
			rowInBuckets(sectionB, 3, 3),
		}}))
		matches := scan.selectorMatches()
		admissions := newPredicateAdmissions(
			[]*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc")},
			[]map[postings.SectionRef]map[postings.PredicateValue]struct{}{{sectionB: {{Name: "trace_id", Value: "abc"}: {}}}},
			nil,
		)

		got, bloomStats, err := matches.sectionStreams(admissions, nil, requestTimeWindow{})

		require.NoError(t, err)
		require.Equal(t, []sectionSummary{{Section: sectionB, Streams: []int64{0}}}, summarizeSections(got))
		require.Equal(t, bloomLookupSectionStats{checked: 2, pruned: 1}, bloomStats)
	})

	t.Run("lists the streams that the unbucketed scan lists when the request has no hash range and no time window", func(t *testing.T) {
		for seed := range uint64(scenarios) {
			scenario := newStreamSelectorTestScenario(t.Context(), rand.New(rand.NewPCG(seed, 5)), layout, seed%2 == 0)
			request := scenario.randomRequest(rand.New(rand.NewPCG(seed, 6)))
			request.hashRange = nil
			request.window = requestTimeWindow{}

			require.Equal(t, streamsBySection(scenario.unbucketedResult(request)), streamsBySection(scenario.bucketedResult(request)), "seed %d, request %s", seed, request)
		}
	})

	t.Run("reports a time range inside the time range that the unbucketed scan reports", func(t *testing.T) {
		for seed := range uint64(scenarios) {
			scenario := newStreamSelectorTestScenario(t.Context(), rand.New(rand.NewPCG(seed, 7)), layout, seed%2 == 0)
			request := scenario.randomRequest(rand.New(rand.NewPCG(seed, 8)))

			expected := map[postings.SectionRef]SectionStreams{}
			for _, section := range scenario.unbucketedResult(request) {
				expected[section.Section] = section
			}
			for _, section := range scenario.bucketedResult(request) {
				want := expected[section.Section]
				require.GreaterOrEqual(t, section.MinTimestamp, want.MinTimestamp, "seed %d, section %v, request %s", seed, section.Section, request)
				require.LessOrEqual(t, section.MaxTimestamp, want.MaxTimestamp, "seed %d, section %v, request %s", seed, section.Section, request)
			}
		}
	})

	t.Run("reports a time range that covers every row that lists a stream of the section in the time window", func(t *testing.T) {
		checked := 0
		for _, buckets := range []uint32{streams.DefaultShardBuckets, 2, 8, 128} {
			scenarioLayout := streams.MustShardLayoutFromBuckets(buckets)
			for seed := range uint64(scenarios / 2) {
				scenario := newStreamSelectorTestScenario(t.Context(), rand.New(rand.NewPCG(seed, 13)), scenarioLayout, seed%2 == 0)
				request := scenario.randomRequest(rand.New(rand.NewPCG(seed, 14)))
				if request.window.isUnbounded() {
					continue
				}

				for _, section := range scenario.bucketedResult(request) {
					for _, row := range scenario.rowsListingResult(request, section) {
						checked++
						require.LessOrEqual(t, section.MinTimestamp, row.minNS, "buckets %d, seed %d, request %s", buckets, seed, request)
						require.GreaterOrEqual(t, section.MaxTimestamp, row.maxNS, "buckets %d, seed %d, request %s", buckets, seed, request)
					}
				}
			}
		}
		require.NotZero(t, checked)
	})

	t.Run("lists the section when the hash range holds a single hash", func(t *testing.T) {
		section := postings.SectionRef{ObjectPath: "obj", SectionIndex: 0}
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})
		require.NoError(t, scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{rowInBuckets(section, 3, 3)}}))

		got, _, err := scan.selectorMatches().sectionStreams(nil, &streams.HashRange{From: 3 << 59, To: 3 << 59}, requestTimeWindow{})

		require.NoError(t, err)
		require.Len(t, got, 1)
	})

	t.Run("does not change the bucketed matches when it merges the buckets of a hash range", func(t *testing.T) {
		for seed := range uint64(scenarios) {
			scenario := newStreamSelectorTestScenario(t.Context(), rand.New(rand.NewPCG(seed, 9)), layout, seed%2 == 0)
			request := scenario.randomRequest(rand.New(rand.NewPCG(seed, 10)))
			matches := scenario.bucketedMatches(request)
			streamsOfEachBucket := func() []map[postings.SectionRef][]int64 {
				var streams []map[postings.SectionRef][]int64
				for bucket := range layout.Buckets() {
					hashRange := hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: bucket, To: bucket})
					streams = append(streams, streamsBySection(mustSectionStreams(matches, nil, hashRange, request.window)))
				}
				return streams
			}
			before := streamsOfEachBucket()

			_ = mustSectionStreams(matches, nil, nil, request.window)

			require.Equal(t, before, streamsOfEachBucket(), "seed %d, request %s", seed, request)
		}
	})

	t.Run("lists no section for a bucket that no row covers", func(t *testing.T) {
		section := postings.SectionRef{ObjectPath: "obj", SectionIndex: 0}
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})
		require.NoError(t, scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{rowInBuckets(section, 3, 3)}}))

		matches := scan.selectorMatches()

		bucketRange := &postings.ShardBucketRange{From: 4, To: 31}
		require.Empty(t, mustSectionStreams(matches, nil, hashRangeOfBuckets(layout, bucketRange), requestTimeWindow{}))
		require.Len(t, mustSectionStreams(matches, nil, hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 3, To: 3}), requestTimeWindow{}), 1)
	})

	t.Run("returns an error when the hash range starts after it ends", func(t *testing.T) {
		matches := newBucketedSelectorRowScan(layout, 1, selectorFilters{}).selectorMatches()
		hashRange := &streams.HashRange{From: 1 << 63, To: 1 << 62}

		_, _, err := matches.sectionStreams(nil, hashRange, requestTimeWindow{})

		require.EqualError(t, err, "invalid hash range [9223372036854775808, 4611686018427387904]")
	})

	t.Run("returns an error when the hash range starts after it ends inside one bucket", func(t *testing.T) {
		section := postings.SectionRef{ObjectPath: "obj", SectionIndex: 0}
		scan := newBucketedSelectorRowScan(layout, 1, selectorFilters{})
		require.NoError(t, scan.scanMatcherRows(t.Context(), mockScanner{matcherRows: []addedRow{rowInBuckets(section, 8, 8)}}))
		hashRange := &streams.HashRange{From: 1<<62 + 5, To: 1<<62 + 1}

		_, _, err := scan.selectorMatches().sectionStreams(nil, hashRange, requestTimeWindow{})

		require.EqualError(t, err, "invalid hash range [4611686018427387909, 4611686018427387905]")
	})

	t.Run("returns the sections that the admissions keep and counts the sections of the same request without them, for random requests", func(t *testing.T) {
		for _, scenarioLayout := range []streams.ShardLayout{streams.DefaultShardLayout(), streams.MustShardLayoutFromBuckets(4)} {
			for seed := range uint64(scenarios) {
				rng := rand.New(rand.NewPCG(seed, 21))
				scenario := newStreamSelectorTestScenario(t.Context(), rng, scenarioLayout, seed%2 == 0)
				request := scenario.randomRequest(rng)
				matches := scenario.bucketedMatches(request)
				admissions := randomPredicateAdmissions(rng, matches)

				without, noSectionStats, err := matches.sectionStreams(nil, request.hashRange, request.window)
				require.NoError(t, err)
				with, sectionStats, err := matches.sectionStreams(admissions, request.hashRange, request.window)
				require.NoError(t, err)

				require.Zero(t, noSectionStats, "layout %d, seed %d, request %s", scenarioLayout.Buckets(), seed, request)
				require.Equal(t, len(without), sectionStats.checked, "layout %d, seed %d, request %s", scenarioLayout.Buckets(), seed, request)
				require.Equal(t, len(without)-len(with), sectionStats.pruned, "layout %d, seed %d, request %s", scenarioLayout.Buckets(), seed, request)
				var wantAmbiguous int
				var wantSections []SectionStreams
				for _, section := range without {
					switch admissions.checkAdmission(section.Section) {
					case sectionAdmittedByAmbiguity:
						wantAmbiguous++
						wantSections = append(wantSections, section)
					case sectionAdmittedByBloom:
						wantSections = append(wantSections, section)
					}
				}
				require.Equal(t, wantAmbiguous, sectionStats.ambiguous, "layout %d, seed %d, request %s", scenarioLayout.Buckets(), seed, request)
				require.Equal(t, summarizeSections(wantSections), summarizeSections(with), "layout %d, seed %d, request %s", scenarioLayout.Buckets(), seed, request)
			}
		}
	})
}

func BenchmarkBucketedSelectorSectionMatches_SectionStreams(b *testing.B) {
	rng := rand.New(rand.NewPCG(41, 42))
	matches := benchmarkMatchesOfSectionsInManyBuckets(rng, 2000)
	layout := matches.layout

	hashRanges := []struct {
		name      string
		hashRange *streams.HashRange
	}{
		{"1_bucket", hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 5, To: 5})},
		{"4_buckets", hashRangeOfBuckets(layout, &postings.ShardBucketRange{From: 4, To: 7})},
		{"32_buckets", nil},
	}
	windows := []struct {
		name   string
		window requestTimeWindow
	}{
		{"1h", requestTimeWindow{startNS: 3600, endNS: 7200}},
		{"24h", requestTimeWindow{startNS: 0, endNS: 24 * 3600}},
	}
	admissions := []struct {
		name       string
		admissions predicateAdmissions
	}{
		{name: "no_predicate"},
		{name: "bloom_keeps_70_percent", admissions: benchmarkBloomAdmissions(rng, matches, 0.7)},
		{name: "bloom_keeps_10_percent", admissions: benchmarkBloomAdmissions(rng, matches, 0.1)},
		{name: "bloom_keeps_nothing", admissions: benchmarkBloomAdmissions(rng, matches, 0)},
		{name: "ambiguous", admissions: benchmarkLabelAdmissions(matches)},
	}

	for _, hashRange := range hashRanges {
		for _, window := range windows {
			for _, admission := range admissions {
				b.Run(hashRange.name+"/"+window.name+"/"+admission.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						_, _, err := matches.sectionStreams(admission.admissions, hashRange.hashRange, window.window)
						require.NoError(b, err)
					}
				})
			}
		}
	}
}

// benchmarkMatchesOfSectionsInManyBuckets returns matches of distinctSections sections. A section
// appears in one to eight of the shard buckets, with random streams and one to three time terms.
func benchmarkMatchesOfSectionsInManyBuckets(rng *rand.Rand, distinctSections int) *bucketedSelectorSectionMatches {
	layout := streams.DefaultShardLayout()
	multiplicities := []int{1, 1, 1, 1, 1, 2, 2, 4, 4, 8}

	byBucket := make([]selectorSectionMatches, layout.Buckets())
	for index := range distinctSections {
		section := postings.SectionRef{ObjectPath: fmt.Sprintf("objects/ab/%08d", index/4), SectionIndex: int64(index % 4)}
		for _, bucket := range rng.Perm(int(layout.Buckets()))[:multiplicities[rng.IntN(len(multiplicities))]] {
			ids := make([]int64, 8+rng.IntN(120))
			for i := range ids {
				ids[i] = int64(rng.IntN(2000))
			}
			match := newSelectorSectionMatch(section, bitmapOfStreams(ids...))
			for range 1 + rng.IntN(3) {
				minNS := int64(rng.IntN(24 * 3600))
				term := matcherTimeTerm{minNS: minNS, maxNS: minNS + int64(rng.IntN(3*3600))}
				if rng.IntN(2) == 0 {
					term.keepsAllStreams = true
				} else {
					term.keptStreams = bitmapOfStreams(ids[:rng.IntN(len(ids))]...)
				}
				match.timeTerms = append(match.timeTerms, term)
			}
			byBucket[bucket] = append(byBucket[bucket], match)
		}
	}

	return &bucketedSelectorSectionMatches{layout: layout, byBucket: byBucket}
}

// benchmarkBloomAdmissions returns the admission of one predicate whose bloom hits the share of the
// distinct sections in hitShare.
func benchmarkBloomAdmissions(rng *rand.Rand, matches *bucketedSelectorSectionMatches, hitShare float64) predicateAdmissions {
	admission := predicateAdmissionOf("trace_id", nil, nil)
	drawn := map[postings.SectionRef]struct{}{}
	for _, list := range matches.byBucket {
		for _, match := range list {
			if _, ok := drawn[match.section]; ok {
				continue
			}
			drawn[match.section] = struct{}{}
			if rng.Float64() < hitShare {
				admission.bloomHitSections[match.section] = struct{}{}
			}
		}
	}
	return predicateAdmissions{admission}
}

// benchmarkLabelAdmissions returns the admission of one predicate whose name is a stream label of
// every section.
func benchmarkLabelAdmissions(matches *bucketedSelectorSectionMatches) predicateAdmissions {
	admission := predicateAdmissionOf("pod", nil, nil)
	for _, list := range matches.byBucket {
		for _, match := range list {
			admission.labelNameHitSections[match.section] = struct{}{}
		}
	}
	return predicateAdmissions{admission}
}

type testStream struct {
	labels map[string]string
	bucket uint32
}

type testRow struct {
	postingsSection int
	name, value     string
	section         postings.SectionRef
	streamIDs       []int64
	minNS, maxNS    int64
}

// streamSelectorTestScenario is a set of logs sections and the postings rows that index them. The
// span of a row bounds the shard buckets of its streams, as the index builder writes it.
type streamSelectorTestScenario struct {
	ctx      context.Context
	layout   streams.ShardLayout
	sections []postings.SectionRef
	streams  map[postings.SectionRef][]testStream
	rows     []testRow
}

type testRequest struct {
	matchers  []*labels.Matcher
	hashRange *streams.HashRange
	window    requestTimeWindow
}

func (r testRequest) String() string {
	return fmt.Sprintf("%s hash range %v window %v", matchersToString(r.matchers), r.hashRange, r.window)
}

// newStreamSelectorTestScenario returns a random scenario. When sortedBuckets is true, stream IDs
// follow the order of their shard buckets, as in a real logs section.
func newStreamSelectorTestScenario(ctx context.Context, rng *rand.Rand, layout streams.ShardLayout, sortedBuckets bool) *streamSelectorTestScenario {
	scenario := &streamSelectorTestScenario{ctx: ctx, layout: layout, streams: map[postings.SectionRef][]testStream{}}

	for i := range 1 + rng.IntN(3) {
		section := postings.SectionRef{ObjectPath: fmt.Sprintf("obj-%d", i/2), SectionIndex: int64(i % 2)}
		scenario.sections = append(scenario.sections, section)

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
		scenario.streams[section] = sectionStreams

		type labelPair struct{ name, value string }
		byPair := map[labelPair][]int64{}
		for id, stream := range sectionStreams {
			for name, value := range stream.labels {
				if value != "" {
					byPair[labelPair{name, value}] = append(byPair[labelPair{name, value}], int64(id))
				}
			}
		}
		// The loop draws from the seeded generator, so it must visit the pairs in a fixed order.
		pairs := make([]labelPair, 0, len(byPair))
		for pair := range byPair {
			pairs = append(pairs, pair)
		}
		slices.SortFunc(pairs, func(a, b labelPair) int {
			return strings.Compare(a.name+"="+a.value, b.name+"="+b.value)
		})
		for _, pair := range pairs {
			ids := byPair[pair]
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
				scenario.rows = append(scenario.rows, testRow{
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

	slices.SortFunc(scenario.rows, func(a, b testRow) int {
		return strings.Compare(fmt.Sprint(a.section, a.name, a.value, a.minNS, a.streamIDs), fmt.Sprint(b.section, b.name, b.value, b.minNS, b.streamIDs))
	})
	return scenario
}

// randomRequest returns a stream selector with at least one matcher. It can also hold filters, and
// match-all selectors that the stream selector ignores.
func (s *streamSelectorTestScenario) randomRequest(rng *rand.Rand) testRequest {
	values := []*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "app", "a1"),
		labels.MustNewMatcher(labels.MatchRegexp, "app", "a0|a1"),
		labels.MustNewMatcher(labels.MatchEqual, "env", "e0"),
		labels.MustNewMatcher(labels.MatchNotEqual, "env", "e1"),
		labels.MustNewMatcher(labels.MatchEqual, "team", "t0"),
	}
	filters := []*labels.Matcher{
		labels.MustNewMatcher(labels.MatchNotEqual, "env", "e1"),
		labels.MustNewMatcher(labels.MatchEqual, "team", ""),
		labels.MustNewMatcher(labels.MatchRegexp, "env", "e0|"),
		labels.MustNewMatcher(labels.MatchRegexp, "env", ".*"),
		labels.MustNewMatcher(labels.MatchRegexp, "team", ".*"),
	}

	request := testRequest{matchers: []*labels.Matcher{values[rng.IntN(len(values))]}}
	for range rng.IntN(3) {
		pool := values
		if rng.IntN(2) == 0 {
			pool = filters
		}
		request.matchers = append(request.matchers, pool[rng.IntN(len(pool))])
	}

	if _, matchers := splitSelectors(request.matchers); len(matchers) == 0 {
		request.matchers = append(request.matchers, values[0])
	}

	if rng.IntN(3) > 0 {
		from := uint32(rng.IntN(int(s.layout.Buckets())))
		to := from + uint32(rng.IntN(int(s.layout.Buckets()-from)))
		request.hashRange = hashRangeOfBuckets(s.layout, &postings.ShardBucketRange{From: from, To: to})
	}
	if rng.IntN(3) > 0 {
		start := int64(rng.IntN(1200))
		request.window = requestTimeWindow{startNS: start, endNS: start + int64(rng.IntN(400))}
	}
	return request
}

// labelRowOf returns the label row of row, with the span of its streams.
func (s *streamSelectorTestScenario) labelRowOf(row testRow) postings.LabelRow {
	minBucket, maxBucket := s.layout.Buckets(), uint32(0)
	for _, id := range row.streamIDs {
		bucket := s.streams[row.section][id].bucket
		minBucket, maxBucket = min(minBucket, bucket), max(maxBucket, bucket)
	}
	return postings.LabelRow{
		Section:        row.section,
		Name:           row.name,
		Value:          row.value,
		StreamIDBitmap: bitmapOfStreams(row.streamIDs...),
		MinNS:          row.minNS,
		MaxNS:          row.maxNS,
		MinShardBucket: minBucket,
		MaxShardBucket: maxBucket,
	}
}

// feedRows passes the label rows of the request to the scan, one postings section at a time. It
// follows the read order of the stream selector. include drops rows, as a pushed down shard bucket
// range does.
func (s *streamSelectorTestScenario) feedRows(request testRequest, include func(postings.LabelRow) bool, scan rowScan) {
	_, values := splitSelectors(request.matchers)
	filterNames := filtersOf(request.matchers).names
	const postingsSections = 2

	for postingsSection := range postingsSections {
		var matcherRows []addedRow
		for _, row := range s.rows {
			labelRow := s.labelRowOf(row)
			for i, m := range values {
				if row.postingsSection == postingsSection && row.name == m.Name && m.Matches(row.value) && include(labelRow) {
					matcherRows = append(matcherRows, addedRow{row: labelRow, matcherIndex: i})
				}
			}
		}
		mustNotFail(scan.scanMatcherRows(s.ctx, mockScanner{matcherRows: matcherRows}))
	}
	if len(filterNames) == 0 || !scan.matchersSelectAnySection() {
		return
	}

	for postingsSection := range postingsSections {
		var filterRows []postings.LabelRow
		for _, row := range s.rows {
			// The scanner reports a row once, whatever the number of filters with its name.
			if labelRow := s.labelRowOf(row); row.postingsSection == postingsSection && slices.Contains(filterNames, row.name) && include(labelRow) {
				filterRows = append(filterRows, labelRow)
			}
		}
		mustNotFail(scan.scanFilterRows(s.ctx, mockScanner{filterRows: filterRows}))
	}
}

func filtersOf(selectors []*labels.Matcher) selectorFilters {
	filters, _ := splitSelectors(selectors)
	compiled, err := compileAll(filters)
	if err != nil {
		panic(err)
	}
	return newSelectorFilters(compiled)
}

// matcherCountOf returns the number of matchers of the request. A filter or a match-all selector is
// not a matcher.
func matcherCountOf(selectors []*labels.Matcher) int {
	_, matchers := splitSelectors(selectors)
	return len(matchers)
}

// unbucketedResult returns the streams of each section that an unbucketed scan lists for the
// request. The scan reads only the label rows that overlap the shard bucket range of the hash range.
func (s *streamSelectorTestScenario) unbucketedResult(request testRequest) []SectionStreams {
	scan := newSelectorRowScan(matcherCountOf(request.matchers), filtersOf(request.matchers))

	include := func(postings.LabelRow) bool { return true }
	if request.hashRange != nil {
		from, to := s.layout.BucketRange(*request.hashRange)
		if !s.layout.CoversAllShardBuckets(from, to) {
			include = func(row postings.LabelRow) bool { return row.MinShardBucket <= to && row.MaxShardBucket >= from }
		}
	}
	s.feedRows(request, include, scan)

	return newSelectorResult(scan.selectorMatches(), nil).sectionStreamsInTimeWindow(request.window, &bloomLookupStats{})
}

func (s *streamSelectorTestScenario) bucketedResult(request testRequest) []SectionStreams {
	return mustSectionStreams(s.bucketedMatches(request), nil, request.hashRange, request.window)
}

func (s *streamSelectorTestScenario) bucketedMatches(request testRequest) *bucketedSelectorSectionMatches {
	scan := newBucketedSelectorRowScan(s.layout, matcherCountOf(request.matchers), filtersOf(request.matchers))
	s.feedRows(request, func(postings.LabelRow) bool { return true }, scan)

	return scan.selectorMatches()
}

// streamsWithARowInWindow returns the streams that the bucketed scan must list for the request. A
// stream qualifies when it lies in a shard bucket of the hash range and passes every selector. It
// also needs a label row of a selector with a time range that overlaps the time window. A filter
// accepts a row with any value.
//
// It reads the labels of the streams, not the rows of the bucketed matches. So it does not reuse the
// row scan code that it checks.
func (s *streamSelectorTestScenario) streamsWithARowInWindow(request testRequest) map[postings.SectionRef][]int64 {
	from, to := uint32(0), s.layout.Buckets()-1
	if request.hashRange != nil {
		from, to = s.layout.BucketRange(*request.hashRange)
	}

	result := map[postings.SectionRef][]int64{}
	for _, section := range s.sections {
		for id, stream := range s.streams[section] {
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

			for _, row := range s.rows {
				if row.section != section || !slices.Contains(row.streamIDs, int64(id)) {
					continue
				}
				inWindow := request.window.isUnbounded() || (row.maxNS >= request.window.startNS && row.minNS <= request.window.endNS)
				if inWindow && readsRow(request.matchers, row) {
					result[section] = append(result[section], int64(id))
					break
				}
			}
		}
	}
	return result
}

// rowsListingResult returns the rows that the request reads in the section of result. A row must
// overlap the time window and the shard buckets of the hash range. It must also list a stream of
// result.
func (s *streamSelectorTestScenario) rowsListingResult(request testRequest, result SectionStreams) []testRow {
	from, to := uint32(0), s.layout.Buckets()-1
	if request.hashRange != nil {
		from, to = s.layout.BucketRange(*request.hashRange)
	}
	listed := streamIDs(result)

	var rows []testRow
	for _, row := range s.rows {
		span := s.labelRowOf(row)
		overlapsWindow := row.maxNS >= request.window.startNS && row.minNS <= request.window.endNS
		listsStream := slices.ContainsFunc(row.streamIDs, func(id int64) bool { return slices.Contains(listed, id) })
		if row.section == result.Section && readsRow(request.matchers, row) && overlapsWindow && span.MaxShardBucket >= from && span.MinShardBucket <= to && listsStream {
			rows = append(rows, row)
		}
	}
	return rows
}

// splitSelectors splits the selectors as the stream selector does. It drops the match-all
// selectors.
func splitSelectors(selectors []*labels.Matcher) (filters, matchers []*labels.Matcher) {
	return newBucketedStreamSelector(selectors, nil).splitFiltersAndMatchers()
}

// readsRow reports whether the stream selector of the request reads the label row. A filter reads
// every row of its label. A matcher reads the rows with a value that it matches. A match-all
// selector reads no row.
func readsRow(selectors []*labels.Matcher, row testRow) bool {
	filters, matchers := splitSelectors(selectors)
	return slices.ContainsFunc(filters, func(m *labels.Matcher) bool { return m.Name == row.name }) ||
		slices.ContainsFunc(matchers, func(m *labels.Matcher) bool { return m.Name == row.name && m.Matches(row.value) })
}

// mustNotFail panics when err is not nil. The label rows of a stream selector test scenario are valid.
func mustNotFail(err error) {
	if err != nil {
		panic(err)
	}
}

// mustSectionStreams returns the sections that the matches keep for a request. It panics when the
// request is invalid, which no stream selector test scenario builds.
func mustSectionStreams(matches *bucketedSelectorSectionMatches, admissions predicateAdmissions, hashRange *streams.HashRange, window requestTimeWindow) []SectionStreams {
	sections, _, err := matches.sectionStreams(admissions, hashRange, window)
	if err != nil {
		panic(err)
	}
	return sections
}

func streamsBySection(sections []SectionStreams) map[postings.SectionRef][]int64 {
	out := map[postings.SectionRef][]int64{}
	for _, section := range sections {
		out[section.Section] = streamIDs(section)
	}
	return out
}

// sectionSummary is the part of a [SectionStreams] that the tests compare. Two bitmaps with the same
// streams can differ in length and capacity, so the tests compare the streams.
type sectionSummary struct {
	Section      postings.SectionRef
	Streams      []int64
	MinTimestamp int64
	MaxTimestamp int64
}

func summarizeSections(sections []SectionStreams) []sectionSummary {
	summaries := make([]sectionSummary, 0, len(sections))
	for _, section := range sections {
		summaries = append(summaries, sectionSummary{
			Section:      section.Section,
			Streams:      streamIDs(section),
			MinTimestamp: section.MinTimestamp,
			MaxTimestamp: section.MaxTimestamp,
		})
	}
	return summaries
}

// randomPredicateAdmissions returns one or two admissions. For each distinct section of the matches,
// it draws a bloom hit and a label row at random.
func randomPredicateAdmissions(rng *rand.Rand, matches *bucketedSelectorSectionMatches) predicateAdmissions {
	var admissions predicateAdmissions
	for i := range 1 + rng.IntN(2) {
		admission := predicateAdmissionOf(fmt.Sprintf("name%d", i), nil, nil)
		drawn := map[postings.SectionRef]struct{}{}
		for _, list := range matches.byBucket {
			for _, match := range list {
				if _, ok := drawn[match.section]; ok {
					continue
				}
				drawn[match.section] = struct{}{}
				if rng.IntN(2) == 0 {
					admission.bloomHitSections[match.section] = struct{}{}
				}
				if rng.IntN(4) == 0 {
					admission.labelNameHitSections[match.section] = struct{}{}
				}
			}
		}
		admissions = append(admissions, admission)
	}
	return admissions
}
