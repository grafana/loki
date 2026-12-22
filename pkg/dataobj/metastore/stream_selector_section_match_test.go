package metastore

import (
	"math/rand/v2"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

func TestBucketedSelectorSectionMatches_SizeBytes(t *testing.T) {
	// A bitmap with the bit of stream 8000 set has 8,001 bits. It takes at least 1,000 bytes.
	const wideStreamID = 8000
	matchesOf := func(buckets ...selectorSectionMatches) *bucketedSelectorSectionMatches {
		return &bucketedSelectorSectionMatches{layout: streams.MustShardLayoutFromBuckets(uint32(len(buckets))), byBucket: buckets}
	}
	sectionOf := func(path string, index int64, streamID int64) selectorSectionMatch {
		return newSelectorSectionMatch(postings.SectionRef{ObjectPath: path, SectionIndex: index}, bitmapOfStreams(streamID))
	}

	t.Run("counts the streams of a section", func(t *testing.T) {
		narrow := matchesOf(selectorSectionMatches{sectionOf("obj-a", 0, 1)}).sizeBytes()
		wide := matchesOf(selectorSectionMatches{sectionOf("obj-a", 0, wideStreamID)}).sizeBytes()

		require.GreaterOrEqual(t, wide-narrow, int64(900))
		require.Less(t, wide-narrow, int64(2000))
	})

	t.Run("counts the kept streams of a time term", func(t *testing.T) {
		withTerm := func(term matcherTimeTerm) int64 {
			section := sectionOf("obj-a", 0, 1)
			section.timeTerms = []matcherTimeTerm{term}
			return matchesOf(selectorSectionMatches{section}).sizeBytes()
		}

		keepsAll := withTerm(matcherTimeTerm{minNS: 1, maxNS: 2, keepsAllStreams: true})
		keepsSome := withTerm(matcherTimeTerm{minNS: 1, maxNS: 2, keptStreams: bitmapOfStreams(wideStreamID)})

		require.GreaterOrEqual(t, keepsSome-keepsAll, int64(1000))
	})

	t.Run("counts each time term of a section", func(t *testing.T) {
		withTerms := func(count int) int64 {
			section := sectionOf("obj-a", 0, 1)
			for range count {
				section.timeTerms = append(section.timeTerms, matcherTimeTerm{minNS: 1, maxNS: 2, keepsAllStreams: true})
			}
			return matchesOf(selectorSectionMatches{section}).sizeBytes()
		}

		require.Greater(t, withTerms(2), withTerms(1))
		require.Greater(t, withTerms(1), withTerms(0))
	})

	t.Run("counts the path of an object once for its sections in all shard buckets", func(t *testing.T) {
		const path, otherPath = "objects/aaaaaaaaaaaaaaaaaaaa", "objects/bbbbbbbbbbbbbbbbbbbb"
		samePath := matchesOf(
			selectorSectionMatches{sectionOf(path, 0, 1)},
			selectorSectionMatches{sectionOf(path, 1, 1)},
		).sizeBytes()
		twoPaths := matchesOf(
			selectorSectionMatches{sectionOf(path, 0, 1)},
			selectorSectionMatches{sectionOf(otherPath, 1, 1)},
		).sizeBytes()

		require.Equal(t, int64(len(path)), twoPaths-samePath)
	})

	t.Run("counts each shard bucket and each section", func(t *testing.T) {
		oneBucket := matchesOf(selectorSectionMatches{sectionOf("obj-a", 0, 1)}).sizeBytes()
		twoBuckets := matchesOf(selectorSectionMatches{sectionOf("obj-a", 0, 1)}, nil).sizeBytes()
		twoSections := matchesOf(selectorSectionMatches{sectionOf("obj-a", 0, 1), sectionOf("obj-a", 1, 1)}).sizeBytes()

		require.GreaterOrEqual(t, twoBuckets-oneBucket, int64(unsafe.Sizeof(selectorSectionMatches{})))
		require.GreaterOrEqual(t, twoSections-oneBucket, int64(unsafe.Sizeof(selectorSectionMatch{})))
	})

	t.Run("counts each struct, each array with its spare slots, each bitmap and the path once", func(t *testing.T) {
		terms := make([]matcherTimeTerm, 1, 3)
		terms[0] = matcherTimeTerm{minNS: 1, maxNS: 2, keptStreams: bitmapOfStreams(wideStreamID)}
		sections := make(selectorSectionMatches, 1, 4)
		sections[0] = newSelectorSectionMatch(postings.SectionRef{ObjectPath: "obj-a"}, bitmapOfStreams(wideStreamID))
		sections[0].timeTerms = terms
		buckets := make([]selectorSectionMatches, 1, 2)
		buckets[0] = sections
		matches := &bucketedSelectorSectionMatches{layout: streams.MustShardLayoutFromBuckets(1), byBucket: buckets}

		term := int64(unsafe.Sizeof(matcherTimeTerm{}))
		section := int64(unsafe.Sizeof(selectorSectionMatch{}))
		bucket := int64(unsafe.Sizeof(selectorSectionMatches{}))
		matchesBytes := int64(unsafe.Sizeof(*matches)) + 1*bucket
		bucketBytes := bucket + 3*section
		sectionBytes := section + int64(sections[0].streams.BytesSize()) + 2*term
		termBytes := term + int64(terms[0].keptStreams.BytesSize())
		want := matchesBytes + bucketBytes + sectionBytes + termBytes + int64(len("obj-a"))

		require.Equal(t, want, matches.sizeBytes())
	})

	t.Run("is small for matches without a section", func(t *testing.T) {
		size := newEmptyBucketedSelectorSectionMatches().sizeBytes()

		require.Positive(t, size)
		require.Less(t, size, int64(100))
	})
}

func TestSelectorSectionMatch_HasStreamsInTimeWindow(t *testing.T) {
	matchWith := func(streams []int64, terms ...matcherTimeTerm) selectorSectionMatch {
		return selectorSectionMatch{streams: bitmapOfStreams(streams...), timeTerms: terms}
	}

	t.Run("keeps the section when the window is unbounded", func(t *testing.T) {
		match := matchWith([]int64{1}, matcherTimeTerm{minNS: 10, maxNS: 20, keepsAllStreams: true})

		require.True(t, match.hasStreamsInTimeWindow(requestTimeWindow{}))
	})

	t.Run("drops the section when no time term overlaps the window", func(t *testing.T) {
		match := matchWith([]int64{1}, matcherTimeTerm{minNS: 10, maxNS: 20, keepsAllStreams: true})

		require.False(t, match.hasStreamsInTimeWindow(requestTimeWindow{startNS: 21, endNS: 30}))
		require.False(t, match.hasStreamsInTimeWindow(requestTimeWindow{startNS: 1, endNS: 9}))
	})

	t.Run("keeps the section when a term that keeps every stream overlaps the window", func(t *testing.T) {
		match := matchWith([]int64{1}, matcherTimeTerm{minNS: 10, maxNS: 20, keepsAllStreams: true})

		require.True(t, match.hasStreamsInTimeWindow(requestTimeWindow{startNS: 20, endNS: 30}))
	})

	t.Run("drops the section when the terms that overlap the window keep no stream", func(t *testing.T) {
		match := matchWith([]int64{1, 2},
			matcherTimeTerm{minNS: 10, maxNS: 20},
			matcherTimeTerm{minNS: 100, maxNS: 200, keepsAllStreams: true},
		)

		require.False(t, match.hasStreamsInTimeWindow(requestTimeWindow{startNS: 15, endNS: 30}))
		require.True(t, match.hasStreamsInTimeWindow(requestTimeWindow{startNS: 15, endNS: 150}))
	})

	t.Run("keeps the section when a term that keeps some streams overlaps the window", func(t *testing.T) {
		match := matchWith([]int64{1, 2}, matcherTimeTerm{minNS: 10, maxNS: 20, keptStreams: bitmapOfStreams(2)})

		require.True(t, match.hasStreamsInTimeWindow(requestTimeWindow{startNS: 15, endNS: 30}))
	})

	t.Run("keeps the section when the window starts at the end of a term or ends at the start of a term", func(t *testing.T) {
		for name, term := range map[string]matcherTimeTerm{
			"keeps every stream": {minNS: 10, maxNS: 20, keepsAllStreams: true},
			"keeps some streams": {minNS: 10, maxNS: 20, keptStreams: bitmapOfStreams(2)},
		} {
			match := matchWith([]int64{1, 2}, term)

			require.True(t, match.hasStreamsInTimeWindow(requestTimeWindow{startNS: 20, endNS: 30}), "window starts at the end of a term that %s", name)
			require.True(t, match.hasStreamsInTimeWindow(requestTimeWindow{startNS: 1, endNS: 10}), "window ends at the start of a term that %s", name)
			require.False(t, match.hasStreamsInTimeWindow(requestTimeWindow{startNS: 21, endNS: 30}), "window starts after a term that %s", name)
			require.False(t, match.hasStreamsInTimeWindow(requestTimeWindow{startNS: 1, endNS: 9}), "window ends before a term that %s", name)
		}
	})

	t.Run("gives the answer of streamsInTimeWindow for random matches and windows", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(1, 2))
		windows := []requestTimeWindow{
			{},
			{startNS: -5, endNS: 1},
			{startNS: 0, endNS: 1 << 40},
			{startNS: 50, endNS: 50},
			{startNS: 100, endNS: 300},
			{startNS: 900, endNS: 901},
		}
		for range 2000 {
			ids := make([]int64, 1+rng.IntN(20))
			for i := range ids {
				ids[i] = int64(rng.IntN(100))
			}
			terms := make([]matcherTimeTerm, rng.IntN(4))
			for i := range terms {
				minNS := int64(rng.IntN(1000))
				terms[i] = matcherTimeTerm{minNS: minNS, maxNS: minNS + int64(rng.IntN(200))}
				if rng.IntN(2) == 0 {
					terms[i].keepsAllStreams = true
				} else {
					terms[i].keptStreams = bitmapOfStreams(ids[:rng.IntN(len(ids))]...)
				}
			}
			match := matchWith(ids, terms...)

			for _, window := range windows {
				_, _, _, want := match.streamsInTimeWindow(window)

				require.Equal(t, want, match.hasStreamsInTimeWindow(window), "terms %+v window %+v", terms, window)
			}
		}
	})
}

func TestHashSection(t *testing.T) {
	t.Run("returns the same hash for equal sections", func(t *testing.T) {
		first := hashSection(postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 3})
		second := hashSection(postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 3})

		require.Equal(t, first, second)
	})

	t.Run("returns different hashes for sections that differ in the object path or in the section index", func(t *testing.T) {
		hashes := map[uint64]struct{}{}
		for _, path := range []string{"obj-a", "obj-b"} {
			for index := range int64(4) {
				hashes[hashSection(postings.SectionRef{ObjectPath: path, SectionIndex: index})] = struct{}{}
			}
		}

		require.Len(t, hashes, 8)
	})
}
