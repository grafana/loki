package resolver

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/resolver/resolverpb"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

func TestRequestCodec(t *testing.T) {
	buckets, err := indexpointers.ShardBucketsFromCount(32)
	require.NoError(t, err)

	t.Run("parses the request that it builds", func(t *testing.T) {
		start, end := time.Unix(1000, 5), time.Unix(2000, 7)
		req := metastore.SectionsRequest{
			Start: start,
			End:   end,
			Matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
				labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"),
				labels.MustNewMatcher(labels.MatchRegexp, "team", "a|b"),
				labels.MustNewMatcher(labels.MatchNotRegexp, "zone", "eu.*"),
			},
			Predicates:      []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "traceID", "abc")},
			StreamHashRange: &streams.HashRange{From: 3, To: math.MaxUint64},
		}
		runs := [][]metastore.IndexEntry{
			{{Path: "a", ShardBuckets: buckets}},
			{{Path: "b"}, {Path: "c", ShardBuckets: buckets}},
		}

		built, err := newRequest(req, runs, []int{1, 0})
		require.NoError(t, err)
		parsed, parsedRuns, err := parseRequest(built)
		require.NoError(t, err)

		require.True(t, start.Equal(parsed.Start))
		require.True(t, end.Equal(parsed.End))
		require.Equal(t, matchersToStrings(req.Matchers), matchersToStrings(parsed.Matchers))
		require.Equal(t, matchersToStrings(req.Predicates), matchersToStrings(parsed.Predicates))
		require.Equal(t, req.StreamHashRange, parsed.StreamHashRange)

		require.Len(t, parsedRuns, 2)
		require.Equal(t, []metastore.IndexEntry{{Path: "b"}, {Path: "c", ShardBuckets: buckets}}, parsedRuns[0], "the request names the runs in the order of the indices")
		require.Equal(t, []metastore.IndexEntry{{Path: "a", ShardBuckets: buckets}}, parsedRuns[1])
	})

	t.Run("sends no time and no hash range for a request that has none", func(t *testing.T) {
		built, err := newRequest(metastore.SectionsRequest{}, nil, nil)
		require.NoError(t, err)
		parsed, _, err := parseRequest(built)
		require.NoError(t, err)

		require.True(t, parsed.Start.IsZero())
		require.True(t, parsed.End.IsZero())
		require.Nil(t, parsed.StreamHashRange)
	})

	t.Run("fails on a regular expression that does not compile", func(t *testing.T) {
		_, _, err := parseRequest(&resolverpb.ResolveRunsRequest{
			Matchers: []*resolverpb.Matcher{{Type: resolverpb.MATCH_TYPE_REGEXP, Name: "app", Value: "("}},
		})
		require.ErrorContains(t, err, "matcher app=~")
	})

	t.Run("fails to build a request with a match type that has no protobuf equivalent", func(t *testing.T) {
		_, err := newRequest(metastore.SectionsRequest{Matchers: []*labels.Matcher{{Type: labels.MatchType(42), Name: "app", Value: "foo"}}}, nil, nil)
		require.ErrorContains(t, err, "match type 42")
	})

	t.Run("fails on a match type that it does not know", func(t *testing.T) {
		_, _, err := parseRequest(&resolverpb.ResolveRunsRequest{
			Matchers: []*resolverpb.Matcher{{Type: resolverpb.MatchType(42), Name: "app", Value: "foo"}},
		})
		require.ErrorContains(t, err, "unknown match type 42")
	})

	t.Run("fails on a shard bucket count that is not a power of two", func(t *testing.T) {
		_, _, err := parseRequest(&resolverpb.ResolveRunsRequest{
			Runs: []*resolverpb.Run{{Entries: []*resolverpb.IndexEntry{{Path: "a", ShardBuckets: 3}}}},
		})
		require.ErrorContains(t, err, `index object "a"`)
	})
}

func TestResponseCodec(t *testing.T) {
	section := func(path string, index int64, streamIDs []int64, names ...string) metastore.SectionStreams {
		var bitmap []byte
		for _, id := range streamIDs {
			for int(id/8) >= len(bitmap) {
				bitmap = append(bitmap, 0)
			}
			bitmap[id/8] |= 1 << (id % 8)
		}
		return metastore.SectionStreams{
			Section:        postings.SectionRef{ObjectPath: path, SectionIndex: index},
			StreamBitmap:   bitmap,
			MinTimestamp:   10 + index,
			MaxTimestamp:   20 + index,
			AmbiguousNames: names,
		}
	}

	t.Run("decodes the sections that it encodes", func(t *testing.T) {
		sections := []metastore.SectionStreams{
			section("obj-a", 0, []int64{0, 1, 9, 100}, "env"),
			section("obj-a", 1, []int64{7}),
			section("obj-b", 0, []int64{2, 3}, "env", "app"),
		}

		responses := newResponses(4, metastore.RunResolution{Sections: sections, ReadRows: 7, CacheResult: metastore.CacheResultMissFilled})
		require.Len(t, responses, 1)
		require.EqualValues(t, 4, responses[0].RunIndex)
		require.EqualValues(t, 7, responses[0].ReadRows)
		require.Equal(t, resolverpb.CACHE_RESULT_MISS_FILLED, responses[0].CacheResult)
		require.Equal(t, []string{"obj-a", "obj-b"}, responses[0].DataObjectPaths, "a path appears once")
		require.Equal(t, []string{"env", "app"}, responses[0].AmbiguousNames, "a name appears once")

		decoded, err := decodeSections(responses[0])
		require.NoError(t, err)
		require.Equal(t, sections, decoded)
	})

	t.Run("sends one message for a run without a section", func(t *testing.T) {
		responses := newResponses(2, metastore.RunResolution{CacheResult: metastore.CacheResultHit})
		require.Len(t, responses, 1)
		require.EqualValues(t, 2, responses[0].RunIndex)
		require.Empty(t, responses[0].Sections)
	})

	t.Run("splits the sections of a large run into messages that each decode alone", func(t *testing.T) {
		var sections []metastore.SectionStreams
		for i := range 40 {
			ids := make([]int64, 0, 20000)
			for id := int64(0); id < 20000; id++ {
				ids = append(ids, id*3)
			}
			sections = append(sections, section(strings.Repeat("p", 50), int64(i), ids))
		}

		responses := newResponses(0, metastore.RunResolution{Sections: sections, ReadRows: 99, CacheResult: metastore.CacheResultHit})
		require.Greater(t, len(responses), 1)

		var decoded []metastore.SectionStreams
		for i, response := range responses {
			if i == 0 {
				require.EqualValues(t, 99, response.ReadRows)
			} else {
				require.Zero(t, response.ReadRows, "only the first message carries the statistics")
			}
			require.Less(t, response.Size(), 2*maxResponseBytes)

			part, err := decodeSections(response)
			require.NoError(t, err)
			decoded = append(decoded, part...)
		}
		require.Equal(t, sections, decoded)
	})

	t.Run("fails on a section that refers to a path outside the dictionary", func(t *testing.T) {
		_, err := decodeSections(&resolverpb.ResolveRunsResponse{Sections: []*resolverpb.SectionStreams{{DataObjectPath: 1}}, DataObjectPaths: []string{"a"}})
		require.ErrorContains(t, err, "refers to path 1 of 1")
	})

	t.Run("fails on a section that refers to a name outside the dictionary", func(t *testing.T) {
		_, err := decodeSections(&resolverpb.ResolveRunsResponse{
			Sections:        []*resolverpb.SectionStreams{{DataObjectPath: 0, AmbiguousNames: []uint32{2}}},
			DataObjectPaths: []string{"a"},
		})
		require.ErrorContains(t, err, "refers to ambiguous name 2 of 0")
	})

	t.Run("fails on a stream ID that no section can hold instead of allocating its bitmap", func(t *testing.T) {
		_, err := decodeSections(&resolverpb.ResolveRunsResponse{
			Sections:        []*resolverpb.SectionStreams{{StreamIdDeltas: []uint64{math.MaxUint64}}},
			DataObjectPaths: []string{"a"},
		})
		require.ErrorContains(t, err, "out of range")
	})
}

func TestCacheResultLabel(t *testing.T) {
	t.Run("names a value that it does not know as unknown", func(t *testing.T) {
		require.Equal(t, "unknown", cacheResultLabel(resolverpb.CacheResult(42)))
		require.Equal(t, "unknown", cacheResultLabel(resolverpb.CACHE_RESULT_UNSPECIFIED))
	})

	t.Run("names every result of the run resolver", func(t *testing.T) {
		for _, result := range []metastore.CacheResult{
			metastore.CacheResultHit,
			metastore.CacheResultMissJoined,
			metastore.CacheResultMissFilled,
			metastore.CacheResultUncached,
		} {
			require.Equal(t, result.String(), cacheResultLabel(cacheResultOf(result)))
		}
	})
}

func TestAnsweredFromCache(t *testing.T) {
	t.Run("counts a hit and a wait on a flight as an answer from the cache", func(t *testing.T) {
		require.True(t, answeredFromCache(resolverpb.CACHE_RESULT_HIT))
		require.True(t, answeredFromCache(resolverpb.CACHE_RESULT_MISS_JOINED))
		require.True(t, answeredFromCache(resolverpb.CACHE_RESULT_MISS_FILLED))
	})

	t.Run("counts a read without the cache, an unset value and a value that it does not know as no answer from the cache", func(t *testing.T) {
		require.False(t, answeredFromCache(resolverpb.CACHE_RESULT_UNCACHED))
		require.False(t, answeredFromCache(resolverpb.CACHE_RESULT_UNSPECIFIED))
		require.False(t, answeredFromCache(resolverpb.CacheResult(42)))
	})
}

func matchersToStrings(matchers []*labels.Matcher) []string {
	out := make([]string, len(matchers))
	for i, m := range matchers {
		out[i] = m.String()
	}
	return out
}
