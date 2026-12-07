package gateway

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/memory"
)

var testTime = time.Date(2025, 1, 1, 15, 0, 0, 0, time.UTC)

func TestEncodeSectionsFromIndexRunsRequest(t *testing.T) {
	t.Run("copies the protocol version, the time window, the matchers, the predicates and the hash range", func(t *testing.T) {
		req := metastore.SectionsRequest{
			Start:           testTime,
			End:             testTime.Add(time.Hour),
			Matchers:        []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo"), labels.MustNewMatcher(labels.MatchNotRegexp, "env", "dev|test")},
			Predicates:      []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "level", "err.*"), labels.MustNewMatcher(labels.MatchNotEqual, "trace_id", "abc")},
			StreamHashRange: &streams.HashRange{From: 10, To: 20},
		}

		got, err := EncodeSectionsFromIndexRunsRequest(req, nil)

		require.NoError(t, err)
		require.Equal(t, uint32(protocolVersion), got.ProtocolVersion)
		require.Equal(t, testTime.UnixNano(), got.StartUnixNanos)
		require.Equal(t, testTime.Add(time.Hour).UnixNano(), got.EndUnixNanos)
		require.Equal(t, []*gatewaypb.Matcher{
			{Type: gatewaypb.MATCH_TYPE_EQUAL, Name: "app", Value: "foo"},
			{Type: gatewaypb.MATCH_TYPE_NOT_REGEXP, Name: "env", Value: "dev|test"},
		}, got.Matchers)
		require.Equal(t, []*gatewaypb.Matcher{
			{Type: gatewaypb.MATCH_TYPE_REGEXP, Name: "level", Value: "err.*"},
			{Type: gatewaypb.MATCH_TYPE_NOT_EQUAL, Name: "trace_id", Value: "abc"},
		}, got.Predicates)
		require.Equal(t, &gatewaypb.HashRange{From: 10, To: 20}, got.StreamHashRange)
	})

	t.Run("sets no time window and no hash range when the request has none", func(t *testing.T) {
		got, err := EncodeSectionsFromIndexRunsRequest(metastore.SectionsRequest{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}}, nil)

		require.NoError(t, err)
		require.Zero(t, got.StartUnixNanos)
		require.Zero(t, got.EndUnixNanos)
		require.Nil(t, got.StreamHashRange)
	})

	t.Run("skips a nil matcher", func(t *testing.T) {
		got, err := EncodeSectionsFromIndexRunsRequest(metastore.SectionsRequest{Matchers: []*labels.Matcher{nil, labels.MustNewMatcher(labels.MatchEqual, "app", "foo")}}, nil)

		require.NoError(t, err)
		require.Len(t, got.Matchers, 1)
	})

	t.Run("carries the table of contents path and the run ID once for each run, and the shard buckets of each index object", func(t *testing.T) {
		buckets := indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(8))
		runs := [][]metastore.IndexEntry{
			{
				{Path: "index-a", TableOfContentsPath: "toc-1", RunID: 7, ShardBuckets: buckets},
				{Path: "index-b", TableOfContentsPath: "toc-1", RunID: 7},
			},
			{{Path: "index-c"}},
		}

		got, err := EncodeSectionsFromIndexRunsRequest(metastore.SectionsRequest{}, runs)

		require.NoError(t, err)
		require.Equal(t, []*gatewaypb.IndexRun{
			{TableOfContentsPath: "toc-1", RunId: 7, IndexEntries: []*gatewaypb.IndexEntry{{Path: "index-a", ShardBuckets: 8}, {Path: "index-b"}}},
			{IndexEntries: []*gatewaypb.IndexEntry{{Path: "index-c"}}},
		}, got.IndexRuns)
	})

	t.Run("returns an error for a match type that the protocol does not know", func(t *testing.T) {
		unknown := &labels.Matcher{Type: labels.MatchType(99), Name: "app", Value: "foo"}

		_, err := EncodeSectionsFromIndexRunsRequest(metastore.SectionsRequest{Matchers: []*labels.Matcher{unknown}}, nil)
		require.EqualError(t, err, "match type 99 has no protobuf equivalent")

		_, err = EncodeSectionsFromIndexRunsRequest(metastore.SectionsRequest{Predicates: []*labels.Matcher{unknown}}, nil)
		require.EqualError(t, err, "match type 99 has no protobuf equivalent")
	})

	for _, test := range []struct {
		name string
		runs [][]metastore.IndexEntry
		want string
	}{
		{
			name: "returns an error for a run without index objects",
			runs: [][]metastore.IndexEntry{{{Path: "index-a"}}, {}},
			want: "index run 1: at least one index object is required",
		},
		{
			name: "returns an error for index objects of different runs of the same table of contents",
			runs: [][]metastore.IndexEntry{{
				{Path: "index-a", TableOfContentsPath: "toc-1", RunID: 5},
				{Path: "index-b", TableOfContentsPath: "toc-1", RunID: 6},
			}},
			want: `index run 0: index objects "index-a" and "index-b" are not in the same run`,
		},
		{
			name: "returns an error for index objects of different tables of contents",
			runs: [][]metastore.IndexEntry{{
				{Path: "index-a", TableOfContentsPath: "toc-1", RunID: 5},
				{Path: "index-b", TableOfContentsPath: "toc-2", RunID: 5},
			}},
			want: `index run 0: index objects "index-a" and "index-b" are not in the same run`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := EncodeSectionsFromIndexRunsRequest(metastore.SectionsRequest{}, test.runs)

			require.EqualError(t, err, test.want)
		})
	}
}

func TestFromProtoSectionsFromIndexRunsRequest(t *testing.T) {
	buckets := indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(8))
	wantRuns := [][]metastore.IndexEntry{
		{
			{Path: "index-a", TableOfContentsPath: "toc-1", RunID: 7, ShardBuckets: buckets},
			{Path: "index-b", TableOfContentsPath: "toc-1", RunID: 7},
		},
		{{Path: "index-c"}},
	}
	validRequest := func() *gatewaypb.SectionsFromIndexRunsRequest {
		return &gatewaypb.SectionsFromIndexRunsRequest{
			ProtocolVersion: protocolVersion,
			Matchers:        []*gatewaypb.Matcher{{Type: gatewaypb.MATCH_TYPE_EQUAL, Name: "app", Value: "foo"}},
			IndexRuns:       []*gatewaypb.IndexRun{{IndexEntries: []*gatewaypb.IndexEntry{{Path: "index-a"}}}},
		}
	}

	t.Run("returns the request and the runs that EncodeSectionsFromIndexRunsRequest encoded", func(t *testing.T) {
		req := metastore.SectionsRequest{
			Start: testTime,
			End:   testTime.Add(time.Hour),
			Matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
				labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"),
				labels.MustNewMatcher(labels.MatchRegexp, "pod", "pod-.*"),
				labels.MustNewMatcher(labels.MatchNotRegexp, "region", "eu-.*"),
			},
			Predicates:      []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc")},
			StreamHashRange: &streams.HashRange{From: 10, To: 20},
		}
		encoded, err := EncodeSectionsFromIndexRunsRequest(req, wantRuns)
		require.NoError(t, err)

		got, runs, err := fromProtoSectionsFromIndexRunsRequest(encoded)

		require.NoError(t, err)
		require.True(t, req.Start.Equal(got.Start))
		require.True(t, req.End.Equal(got.End))
		require.Equal(t, matcherStrings(req.Matchers), matcherStrings(got.Matchers))
		require.Equal(t, matcherStrings(req.Predicates), matcherStrings(got.Predicates))
		require.Equal(t, req.StreamHashRange, got.StreamHashRange)
		require.Equal(t, wantRuns, runs)
	})

	t.Run("returns the zero time for a request without a time window", func(t *testing.T) {
		got, _, err := fromProtoSectionsFromIndexRunsRequest(validRequest())

		require.NoError(t, err)
		require.True(t, got.Start.IsZero())
		require.True(t, got.End.IsZero())
		require.Nil(t, got.StreamHashRange)
	})

	t.Run("gives each index object of a run the table of contents path and the run ID of the run", func(t *testing.T) {
		req := validRequest()
		req.IndexRuns = []*gatewaypb.IndexRun{{
			TableOfContentsPath: "toc-1",
			RunId:               7,
			IndexEntries:        []*gatewaypb.IndexEntry{{Path: "index-a"}, {Path: "index-b"}},
		}}

		_, runs, err := fromProtoSectionsFromIndexRunsRequest(req)

		require.NoError(t, err)
		require.Equal(t, [][]metastore.IndexEntry{{
			{Path: "index-a", TableOfContentsPath: "toc-1", RunID: 7},
			{Path: "index-b", TableOfContentsPath: "toc-1", RunID: 7},
		}}, runs)
	})

	t.Run("returns no runs for a request without runs", func(t *testing.T) {
		req := validRequest()
		req.IndexRuns = nil

		_, runs, err := fromProtoSectionsFromIndexRunsRequest(req)

		require.NoError(t, err)
		require.Empty(t, runs)
	})

	for _, test := range []struct {
		name   string
		change func(*gatewaypb.SectionsFromIndexRunsRequest)
		want   string
	}{
		{
			name:   "returns an error for a matcher without a type",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) { r.Matchers[0].Type = gatewaypb.MATCH_TYPE_UNSPECIFIED },
			want:   `matcher on "app" has the unknown match type 0`,
		},
		{
			name: "returns an error for a predicate of an unknown type",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) {
				r.Predicates = []*gatewaypb.Matcher{{Type: 99, Name: "level"}}
			},
			want: `matcher on "level" has the unknown match type 99`,
		},
		{
			name: "returns an error for a regular expression that does not compile",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) {
				r.Matchers[0] = &gatewaypb.Matcher{Type: gatewaypb.MATCH_TYPE_REGEXP, Name: "app", Value: "("}
			},
			want: "matcher app=~\"(\": error parsing regexp: missing closing ): `(`",
		},
		{
			name:   "returns an error for an empty matcher",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) { r.Matchers = []*gatewaypb.Matcher{nil} },
			want:   "empty matcher",
		},
		{
			name:   "returns an error for an empty index run",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) { r.IndexRuns = []*gatewaypb.IndexRun{nil} },
			want:   "index run 0 is empty",
		},
		{
			name: "returns an error for an empty index entry",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) {
				r.IndexRuns[0].IndexEntries = []*gatewaypb.IndexEntry{nil}
			},
			want: "index run 0 has an empty index entry",
		},
		{
			name:   "returns an error for a negative run ID",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) { r.IndexRuns[0].RunId = -1 },
			want:   "index run 0 has the negative run ID -1",
		},
		{
			name:   "returns an error for a shard bucket count that is not a layout",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) { r.IndexRuns[0].IndexEntries[0].ShardBuckets = 3 },
			want:   `index object "index-a": invalid shard_buckets value: shard bucket count 3 is not a power of two`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := validRequest()
			test.change(req)

			_, _, err := fromProtoSectionsFromIndexRunsRequest(req)

			require.EqualError(t, err, test.want)
		})
	}
}

func TestToProtoSectionsResponses(t *testing.T) {
	t.Run("sends one message without sections for a run without sections", func(t *testing.T) {
		got := toProtoSectionsResponses(3, nil, maxResponseMessageBytes)

		require.Equal(t, []*gatewaypb.SectionsFromIndexRunsResponse{{IndexRun: 3}}, got)
	})

	t.Run("sends the sections of a small run in one message, each with its object path and its stream IDs in ascending order", func(t *testing.T) {
		sections := []metastore.SectionStreams{
			{Section: postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}, StreamBitmap: bitmapOf(4, 1), MinTimestamp: 10, MaxTimestamp: 20},
			{Section: postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 1}, StreamBitmap: bitmapOf(0), MinTimestamp: 11, MaxTimestamp: 21},
			{Section: postings.SectionRef{ObjectPath: "obj-b", SectionIndex: 0}, StreamBitmap: bitmapOf(2)},
		}

		got := toProtoSectionsResponses(2, sections, maxResponseMessageBytes)

		require.Equal(t, []*gatewaypb.SectionsFromIndexRunsResponse{{
			IndexRun: 2,
			Sections: []*gatewaypb.SectionStreams{
				{DataObjectPath: "obj-a", LogsSectionIndex: 0, StreamIds: []uint64{1, 4}, MinUnixNanos: 10, MaxUnixNanos: 20},
				{DataObjectPath: "obj-a", LogsSectionIndex: 1, StreamIds: []uint64{0}, MinUnixNanos: 11, MaxUnixNanos: 21},
				{DataObjectPath: "obj-b", LogsSectionIndex: 0, StreamIds: []uint64{2}},
			},
		}}, got)
	})

	t.Run("starts a new message when the size of the sections reaches the limit", func(t *testing.T) {
		sections := sameSizeSections(3)
		limit := encodedSize(sections[0])

		got := toProtoSectionsResponses(5, sections, limit)

		require.Len(t, got, 3)
		for _, response := range got {
			require.Equal(t, uint32(5), response.IndexRun)
			require.Len(t, response.Sections, 1)
		}
	})

	t.Run("keeps a section in the message of the sections before it while their size is below the limit", func(t *testing.T) {
		sections := sameSizeSections(4)
		limit := encodedSize(sections[0]) + 1

		got := toProtoSectionsResponses(5, sections, limit)

		require.Len(t, got, 2)
		require.Len(t, got[0].Sections, 2)
		require.Len(t, got[1].Sections, 2)
		require.Equal(t, uint32(5), got[1].IndexRun)
	})
}

func TestDecodeSectionsFromIndexRunsResponse(t *testing.T) {
	t.Run("returns the sections that toProtoSectionsResponses encoded, in the order of the messages", func(t *testing.T) {
		want := []metastore.SectionStreams{
			{Section: postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 0}, StreamBitmap: bitmapOf(0, 3, 6, 9), MinTimestamp: 10, MaxTimestamp: 20},
			{Section: postings.SectionRef{ObjectPath: "obj-a", SectionIndex: 1}, StreamBitmap: bitmapOf(0, 7), MinTimestamp: 11},
			{Section: postings.SectionRef{ObjectPath: "obj-b", SectionIndex: 4}, StreamBitmap: bitmapOf(1_000_000), MaxTimestamp: 30},
		}
		responses := toProtoSectionsResponses(0, want, 1)
		require.Len(t, responses, len(want), "a limit of one byte puts each section in its own message")

		var got []metastore.SectionStreams
		for _, response := range responses {
			sections, err := DecodeSectionsFromIndexRunsResponse(response)
			require.NoError(t, err)
			got = append(got, sections...)
		}

		requireSameSections(t, want, got)
	})

	t.Run("returns no section for a message without sections", func(t *testing.T) {
		got, err := DecodeSectionsFromIndexRunsResponse(&gatewaypb.SectionsFromIndexRunsResponse{})

		require.NoError(t, err)
		require.Empty(t, got)
	})

	for _, test := range []struct {
		name    string
		section *gatewaypb.SectionStreams
		want    string
	}{
		{name: "returns an error for a nil section", section: nil, want: "empty section"},
		{name: "returns an error for a section without fields", section: &gatewaypb.SectionStreams{}, want: "section without a data object path"},
		{name: "returns an error for a section without a data object path", section: &gatewaypb.SectionStreams{StreamIds: []uint64{1}}, want: "section without a data object path"},
		{
			name:    "returns an error for a negative section index",
			section: &gatewaypb.SectionStreams{DataObjectPath: "obj-a", LogsSectionIndex: -1, StreamIds: []uint64{1}},
			want:    `section of "obj-a" has the negative index -1`,
		},
		{
			name:    "returns an error for a section without streams",
			section: &gatewaypb.SectionStreams{DataObjectPath: "obj-a", LogsSectionIndex: 2},
			want:    `section 2 of "obj-a" lists no stream`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeSectionsFromIndexRunsResponse(&gatewaypb.SectionsFromIndexRunsResponse{Sections: []*gatewaypb.SectionStreams{test.section}})

			require.EqualError(t, err, test.want)
		})
	}

	t.Run("returns an error for a stream ID that no logs section can hold", func(t *testing.T) {
		_, err := DecodeSectionsFromIndexRunsResponse(&gatewaypb.SectionsFromIndexRunsResponse{
			Sections: []*gatewaypb.SectionStreams{{DataObjectPath: "obj-a", StreamIds: []uint64{1, maxStreamID + 1}}},
		})

		require.EqualError(t, err, "stream ID 2147483647 is out of range")
	})
}

func TestFromProtoStreamIDs(t *testing.T) {
	t.Run("returns an empty bitmap for no IDs", func(t *testing.T) {
		got, err := fromProtoStreamIDs(nil)

		require.NoError(t, err)
		require.Zero(t, got.Len())
	})

	t.Run("returns the bitmap that toProtoStreamIDs encoded, for streams that start at 0 and are far apart", func(t *testing.T) {
		for _, ids := range [][]int{{0}, {0, 1, 2}, {5}, {3, 700, 70_000}, {1_000_000}} {
			bitmap := bitmapOf(ids...)

			got, err := fromProtoStreamIDs(toProtoStreamIDs(&bitmap))

			require.NoError(t, err)
			require.Equal(t, ids, idsOf(&got))
		}
	})

	t.Run("returns a bitmap as long as the highest ID plus one", func(t *testing.T) {
		got, err := fromProtoStreamIDs([]uint64{1, 3, 5})

		require.NoError(t, err)
		require.Equal(t, 6, got.Len())
	})

	for _, test := range []struct {
		name string
		ids  []uint64
		want string
	}{
		{name: "returns an error for an ID that repeats", ids: []uint64{1, 1}, want: "stream IDs are not in ascending order at position 1"},
		{name: "returns an error for a list that descends", ids: []uint64{3, 1}, want: "stream IDs are not in ascending order at position 0"},
		{name: "returns an error for an ID below the one before it in the middle of the list", ids: []uint64{1, 5, 3, 9}, want: "stream IDs are not in ascending order at position 2"},
		{name: "returns an error for an ID above the last one", ids: []uint64{1, 9, 3}, want: "stream IDs are not in ascending order at position 1"},
		{name: "returns an error for the ID 0 after another ID", ids: []uint64{2, 0}, want: "stream IDs are not in ascending order at position 0"},
		{name: "returns an error for a huge ID before the last one", ids: []uint64{math.MaxUint64, 1}, want: "stream IDs are not in ascending order at position 0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := fromProtoStreamIDs(test.ids)

			require.EqualError(t, err, test.want)
		})
	}

	t.Run("returns an error for an ID above the largest stream ID", func(t *testing.T) {
		_, err := fromProtoStreamIDs([]uint64{maxStreamID + 1})
		require.EqualError(t, err, "stream ID 2147483647 is out of range")

		_, err = fromProtoStreamIDs([]uint64{1, math.MaxUint64})
		require.EqualError(t, err, "stream ID 18446744073709551615 is out of range")
	})
}

// bitmapOf returns a bitmap with the bits of ids set.
func bitmapOf(ids ...int) memory.Bitmap {
	var bitmap memory.Bitmap
	for _, id := range ids {
		if missing := id + 1 - bitmap.Len(); missing > 0 {
			bitmap.AppendCount(false, missing)
		}
		bitmap.Set(id, true)
	}
	return bitmap
}

// sameSizeSections returns n sections that take the same number of bytes once encoded.
func sameSizeSections(n int) []metastore.SectionStreams {
	sections := make([]metastore.SectionStreams, n)
	for i := range sections {
		sections[i] = metastore.SectionStreams{Section: postings.SectionRef{ObjectPath: "obj-a", SectionIndex: int64(i + 1)}, StreamBitmap: bitmapOf(1, 2, 3)}
	}
	return sections
}

// encodedSize returns the number of bytes that section takes once encoded.
func encodedSize(section metastore.SectionStreams) int {
	return toProtoSectionsResponses(0, []metastore.SectionStreams{section}, math.MaxInt)[0].Sections[0].Size()
}

// idsOf returns the positions of the bits that are set in bitmap.
func idsOf(bitmap *memory.Bitmap) []int {
	return slices.Collect(bitmap.IterValues(true))
}

// matcherStrings returns the text of each matcher.
func matcherStrings(matchers []*labels.Matcher) []string {
	out := make([]string, len(matchers))
	for i, matcher := range matchers {
		out[i] = matcher.String()
	}
	return out
}

// requireSameSections fails the test when got differs from want in a section reference, a stream or
// a time range.
func requireSameSections(t *testing.T, want, got []metastore.SectionStreams) {
	t.Helper()

	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, want[i].Section, got[i].Section, "section %d", i)
		require.Equal(t, idsOf(&want[i].StreamBitmap), idsOf(&got[i].StreamBitmap), "streams of section %d", i)
		require.Equal(t, want[i].MinTimestamp, got[i].MinTimestamp, "minimum timestamp of section %d", i)
		require.Equal(t, want[i].MaxTimestamp, got[i].MaxTimestamp, "maximum timestamp of section %d", i)
	}
}
