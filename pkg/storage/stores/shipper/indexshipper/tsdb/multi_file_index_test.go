package tsdb

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

func TestMultiIndex(t *testing.T) {
	cases := []LoadableSeries{
		{
			Labels: mustParseLabels(`{foo="bar"}`),
			Chunks: []index.ChunkMeta{
				{
					MinTime:  0,
					MaxTime:  3,
					Checksum: 0,
				},
				{
					MinTime:  1,
					MaxTime:  4,
					Checksum: 1,
				},
				{
					MinTime:  2,
					MaxTime:  5,
					Checksum: 2,
				},
			},
		},
		{
			Labels: mustParseLabels(`{foo="bar", bazz="buzz"}`),
			Chunks: []index.ChunkMeta{
				{
					MinTime:  1,
					MaxTime:  10,
					Checksum: 3,
				},
			},
		},
		{
			// should be excluded due to bounds checking
			Labels: mustParseLabels(`{foo="bar", bazz="bozz", bonk="borb"}`),
			Chunks: []index.ChunkMeta{
				{
					MinTime:  8,
					MaxTime:  9,
					Checksum: 4,
				},
			},
		},
	}

	// group 5 indices together, all with duplicate data
	n := 5
	var indices []Index
	dir := t.TempDir()
	for i := 0; i < n; i++ {
		indices = append(indices, BuildIndex(t, dir, cases))
	}

	idx := NewMultiIndex(IndexSlice(indices))

	t.Run("GetChunkRefs", func(t *testing.T) {
		refs, err := idx.GetChunkRefs(context.Background(), "fake", 2, 5, nil, nil, labels.MustNewMatcher(labels.MatchEqual, "foo", "bar"))
		require.Nil(t, err)

		expected := []logproto.ChunkRefWithSizingInfo{
			{
				ChunkRef: logproto.ChunkRef{
					UserID:      "fake",
					Fingerprint: labels.StableHash(mustParseLabels(`{foo="bar"}`)),
					From:        0,
					Through:     3,
					Checksum:    0,
				},
			},
			{
				ChunkRef: logproto.ChunkRef{
					UserID:      "fake",
					Fingerprint: labels.StableHash(mustParseLabels(`{foo="bar"}`)),
					From:        1,
					Through:     4,
					Checksum:    1,
				},
			},
			{
				ChunkRef: logproto.ChunkRef{
					UserID:      "fake",
					Fingerprint: labels.StableHash(mustParseLabels(`{foo="bar"}`)),
					From:        2,
					Through:     5,
					Checksum:    2,
				},
			},
			{
				ChunkRef: logproto.ChunkRef{
					UserID:      "fake",
					Fingerprint: labels.StableHash(mustParseLabels(`{foo="bar", bazz="buzz"}`)),
					From:        1,
					Through:     10,
					Checksum:    3,
				},
			},
		}
		require.Equal(t, expected, refs)
	})

	t.Run("Series", func(t *testing.T) {
		xs, err := idx.Series(context.Background(), "fake", 2, 5, nil, nil, labels.MustNewMatcher(labels.MatchEqual, "foo", "bar"))
		require.Nil(t, err)
		expected := []Series{
			{
				Labels:      mustParseLabels(`{foo="bar"}`),
				Fingerprint: model.Fingerprint(labels.StableHash(mustParseLabels(`{foo="bar"}`))),
			},
			{
				Labels:      mustParseLabels(`{foo="bar", bazz="buzz"}`),
				Fingerprint: model.Fingerprint(labels.StableHash(mustParseLabels(`{foo="bar", bazz="buzz"}`))),
			},
		}

		require.Equal(t, expected, xs)
	})

	t.Run("LabelNames", func(t *testing.T) {
		// request data at the end of the tsdb range, but it should return all labels present
		xs, err := idx.LabelNames(context.Background(), "fake", 8, 10)
		require.Nil(t, err)
		expected := []string{"bazz", "bonk", "foo"}

		require.Equal(t, expected, xs)
	})

	t.Run("LabelNamesWithMatchers", func(t *testing.T) {
		// request data at the end of the tsdb range, but it should return all labels present
		xs, err := idx.LabelNames(context.Background(), "fake", 8, 10, labels.MustNewMatcher(labels.MatchEqual, "bazz", "buzz"))
		require.Nil(t, err)
		expected := []string{"bazz", "foo"}

		require.Equal(t, expected, xs)
	})

	t.Run("LabelValues", func(t *testing.T) {
		xs, err := idx.LabelValues(context.Background(), "fake", 1, 2, "bazz")
		require.Nil(t, err)
		expected := []string{"bozz", "buzz"}

		require.Equal(t, expected, xs)
	})

	t.Run("LabelValuesWithMatchers", func(t *testing.T) {
		xs, err := idx.LabelValues(context.Background(), "fake", 1, 2, "bazz", labels.MustNewMatcher(labels.MatchEqual, "bonk", "borb"))
		require.Nil(t, err)
		expected := []string{"bozz"}

		require.Equal(t, expected, xs)
	})
}

// Concurrent queries stamp the same filterer onto shared child indexes.
func TestMultiIndex_ConcurrentChunkFilterer(t *testing.T) {
	dir := t.TempDir()
	file := BuildIndex(t, dir, []LoadableSeries{
		{
			Labels: mustParseLabels(`{foo="bar"}`),
			Chunks: []index.ChunkMeta{
				{MinTime: 0, MaxTime: 10, Checksum: 1},
			},
		},
	})
	idx := NewMultiIndex(IndexSlice{file, file})
	matcher := labels.MustNewMatcher(labels.MatchEqual, "foo", "bar")

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			idx.SetChunkFilterer(&filterAll{})
			_, err := idx.GetChunkRefs(context.Background(), "fake", 0, 10, nil, nil, matcher)
			require.NoError(t, err)
		}()
	}
	wg.Wait()
}

// mergeChunkRefsMap is the previous map-based implementation, kept as a
// reference for equivalence tests and benchmarks.
func mergeChunkRefsMap(res []logproto.ChunkRefWithSizingInfo, groups [][]logproto.ChunkRefWithSizingInfo) []logproto.ChunkRefWithSizingInfo {
	seen := make(map[logproto.ChunkRef]struct{})
	for _, g := range groups {
		for _, ref := range g {
			if _, ok := seen[ref.ChunkRef]; ok {
				continue
			}
			seen[ref.ChunkRef] = struct{}{}
			res = append(res, ref)
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Less(res[j].ChunkRef) })
	return res
}

// genChunkRefGroups builds `groups` overlapping groups of `perGroup` refs, so
// that roughly dupRatio of the refs in each group also appear in the first one.
func genChunkRefGroups(groups, perGroup int, dupRatio float64) [][]logproto.ChunkRefWithSizingInfo {
	rnd := rand.New(rand.NewSource(1))
	mk := func(n int) logproto.ChunkRefWithSizingInfo {
		return logproto.ChunkRefWithSizingInfo{
			ChunkRef: logproto.ChunkRef{
				UserID:      "fake",
				Fingerprint: uint64(n % 997),
				From:        model.Time(n),
				Through:     model.Time(n + 10),
				Checksum:    uint32(n),
			},
			KB:      uint32(n % 64),
			Entries: uint32(n % 1000),
		}
	}
	out := make([][]logproto.ChunkRefWithSizingInfo, groups)
	for g := range out {
		out[g] = make([]logproto.ChunkRefWithSizingInfo, perGroup)
		for i := range out[g] {
			n := g*perGroup + i
			if g > 0 && rnd.Float64() < dupRatio {
				n = i // same ref as in group 0
			}
			out[g][i] = mk(n)
		}
		// Each index returns its refs ordered by fingerprint, like TSDB does.
		sort.Sort(chunkRefsByRef(out[g]))
	}
	return out
}

func cloneGroups(in [][]logproto.ChunkRefWithSizingInfo) [][]logproto.ChunkRefWithSizingInfo {
	out := make([][]logproto.ChunkRefWithSizingInfo, len(in))
	for i := range in {
		out[i] = slices.Clone(in[i])
	}
	return out
}

func TestMergeChunkRefs(t *testing.T) {
	for _, tc := range []struct {
		name             string
		groups, perGroup int
		dupRatio         float64
	}{
		{"empty", 0, 0, 0},
		{"single group", 1, 100, 0},
		{"no duplicates", 3, 100, 0},
		{"some duplicates", 3, 100, 0.5},
		{"all duplicates", 5, 100, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := genChunkRefGroups(tc.groups, tc.perGroup, tc.dupRatio)
			expected := mergeChunkRefsMap(nil, cloneGroups(groups))
			got := mergeChunkRefs(nil, cloneGroups(groups))
			require.Equal(t, len(expected), len(got))
			// Duplicates carry identical sizing info in the generator, so the
			// result must match exactly regardless of which duplicate is kept.
			require.Equal(t, expected, got)
		})
	}
}

func BenchmarkMergeChunkRefs(b *testing.B) {
	for _, n := range []int{1_000, 10_000, 100_000} {
		groups := genChunkRefGroups(4, n/4, 0.5)
		b.Run(fmt.Sprintf("map/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				in := cloneGroups(groups)
				b.StartTimer()
				_ = mergeChunkRefsMap(make([]logproto.ChunkRefWithSizingInfo, 0, n), in)
			}
		})
		b.Run(fmt.Sprintf("sort-compact/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				in := cloneGroups(groups)
				b.StartTimer()
				_ = mergeChunkRefs(make([]logproto.ChunkRefWithSizingInfo, 0, n), in)
			}
		})
	}
}
