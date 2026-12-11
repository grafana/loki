package tsdb

import (
	"context"
	"math/rand"
	"slices"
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

func TestMergeChunkRefs(t *testing.T) {
	ref := func(fp uint64, from, through model.Time, checksum uint32, kb uint32) logproto.ChunkRefWithSizingInfo {
		return logproto.ChunkRefWithSizingInfo{
			ChunkRef: logproto.ChunkRef{UserID: "fake", Fingerprint: fp, From: from, Through: through, Checksum: checksum},
			KB:       kb,
			Entries:  kb * 10,
		}
	}

	for _, tc := range []struct {
		name     string
		groups   [][]logproto.ChunkRefWithSizingInfo
		expected []logproto.ChunkRefWithSizingInfo
	}{
		{
			name:     "no groups",
			expected: []logproto.ChunkRefWithSizingInfo{},
		},
		{
			name: "single group is sorted",
			groups: [][]logproto.ChunkRefWithSizingInfo{
				{ref(2, 0, 1, 1, 1), ref(1, 5, 6, 2, 2), ref(1, 0, 1, 3, 3)},
			},
			expected: []logproto.ChunkRefWithSizingInfo{ref(1, 0, 1, 3, 3), ref(1, 5, 6, 2, 2), ref(2, 0, 1, 1, 1)},
		},
		{
			name: "duplicates across groups are removed",
			groups: [][]logproto.ChunkRefWithSizingInfo{
				{ref(1, 0, 1, 1, 1), ref(2, 0, 1, 2, 2)},
				{ref(2, 0, 1, 2, 2), ref(3, 0, 1, 3, 3)},
				{ref(1, 0, 1, 1, 1), ref(3, 0, 1, 3, 3)},
			},
			expected: []logproto.ChunkRefWithSizingInfo{ref(1, 0, 1, 1, 1), ref(2, 0, 1, 2, 2), ref(3, 0, 1, 3, 3)},
		},
		{
			name: "first duplicate wins when sizing differs",
			groups: [][]logproto.ChunkRefWithSizingInfo{
				{ref(1, 0, 1, 1, 10), ref(2, 0, 1, 1, 1)},
				{ref(1, 0, 1, 1, 20)},
				{ref(1, 0, 1, 1, 30), ref(1, 0, 1, 1, 40)},
			},
			expected: []logproto.ChunkRefWithSizingInfo{ref(1, 0, 1, 1, 10), ref(2, 0, 1, 1, 1)},
		},
		{
			name: "refs differing only by checksum are kept",
			groups: [][]logproto.ChunkRefWithSizingInfo{
				{ref(1, 0, 1, 2, 1)},
				{ref(1, 0, 1, 1, 1)},
			},
			expected: []logproto.ChunkRefWithSizingInfo{ref(1, 0, 1, 1, 1), ref(1, 0, 1, 2, 1)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeChunkRefs(make([]logproto.ChunkRefWithSizingInfo, 0), tc.groups)
			require.Equal(t, tc.expected, got)
		})
	}
}

// TestMergeChunkRefs_Randomized compares the merge against a simple reference
// (concatenate, stable sort, keep the first of equal refs) on small key spaces
// that produce many duplicates, empty groups and, sometimes, unsorted groups.
func TestMergeChunkRefs_Randomized(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	cmpValues := func(a, b logproto.ChunkRefWithSizingInfo) int { return compareChunkRefs(&a, &b) }

	for iter := 0; iter < 2000; iter++ {
		groups := make([][]logproto.ChunkRefWithSizingInfo, rnd.Intn(14))
		for g := range groups {
			for i, n := 0, rnd.Intn(30); i < n; i++ {
				k := rnd.Intn(40)
				groups[g] = append(groups[g], logproto.ChunkRefWithSizingInfo{
					ChunkRef: logproto.ChunkRef{UserID: "fake", Fingerprint: uint64(k / 5), From: model.Time(k % 5), Through: 10, Checksum: 1},
					// Different sizing for equal refs shows which copy was kept.
					KB:      uint32(rnd.Intn(1000)),
					Entries: uint32(rnd.Intn(1000)),
				})
			}
			if rnd.Intn(5) != 0 {
				slices.SortStableFunc(groups[g], cmpValues)
			}
		}

		var want []logproto.ChunkRefWithSizingInfo
		for _, g := range groups {
			want = append(want, g...)
		}
		slices.SortStableFunc(want, cmpValues)
		want = slices.CompactFunc(want, func(a, b logproto.ChunkRefWithSizingInfo) bool { return cmpValues(a, b) == 0 })

		got := mergeChunkRefs(nil, groups)
		if len(want) == 0 {
			require.Empty(t, got, "iteration %d", iter)
			continue
		}
		require.Equal(t, want, got, "iteration %d", iter)
	}
}

// TestMergeChunkRefs_AppendsToRes checks that existing content in res is kept
// and that the first merged ref is not compared against it.
func TestMergeChunkRefs_AppendsToRes(t *testing.T) {
	ref := func(fp uint64) logproto.ChunkRefWithSizingInfo {
		return logproto.ChunkRefWithSizingInfo{ChunkRef: logproto.ChunkRef{UserID: "fake", Fingerprint: fp, From: 0, Through: 1, Checksum: 1}}
	}
	res := []logproto.ChunkRefWithSizingInfo{ref(1)}
	got := mergeChunkRefs(res, [][]logproto.ChunkRefWithSizingInfo{{ref(1), ref(2)}, {ref(2)}})
	require.Equal(t, []logproto.ChunkRefWithSizingInfo{ref(1), ref(1), ref(2)}, got)
}
