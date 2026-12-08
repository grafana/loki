package metastore

import (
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
		return selectorSectionMatch{
			section: postings.SectionRef{ObjectPath: path, SectionIndex: index},
			streams: bitmapOfStreams(streamID),
		}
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
		sections[0] = selectorSectionMatch{
			section:   postings.SectionRef{ObjectPath: "obj-a"},
			streams:   bitmapOfStreams(wideStreamID),
			timeTerms: terms,
		}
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
