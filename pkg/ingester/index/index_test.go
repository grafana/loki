package index

import (
	"fmt"
	"sort"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/util"
)

func Test_GetShards(t *testing.T) {
	for _, tt := range []struct {
		total    uint32
		shard    *index.ShardAnnotation
		expected []uint32
	}{
		// equal factors
		{16, &index.ShardAnnotation{Shard: 0, Of: 16}, []uint32{0}},
		{16, &index.ShardAnnotation{Shard: 4, Of: 16}, []uint32{4}},
		{16, &index.ShardAnnotation{Shard: 15, Of: 16}, []uint32{15}},

		// idx factor a larger multiple of schema factor
		{32, &index.ShardAnnotation{Shard: 0, Of: 16}, []uint32{0, 16}},
		{32, &index.ShardAnnotation{Shard: 4, Of: 16}, []uint32{4, 20}},
		{32, &index.ShardAnnotation{Shard: 15, Of: 16}, []uint32{15, 31}},
		{64, &index.ShardAnnotation{Shard: 15, Of: 16}, []uint32{15, 31, 47, 63}},
	} {
		t.Run(tt.shard.String()+fmt.Sprintf("_total_%d", tt.total), func(t *testing.T) {
			ii := NewWithShards(tt.total)
			res := ii.getShards(tt.shard)
			resInt := []uint32{}
			for _, r := range res {
				resInt = append(resInt, r.shard)
			}
			require.Equal(t, tt.expected, resInt)
		})
	}
}

func Test_ValidateShards(t *testing.T) {
	ii := NewWithShards(32)
	_, err := ii.validateShard(
		logql.NewPowerOfTwoShard(index.ShardAnnotation{Shard: 1, Of: 16}).Ptr(),
	)
	require.NoError(t, err)
}

var (
	result uint32
	lbs    = []logproto.LabelAdapter{
		{Name: "foo", Value: "bar"},
	}
	buf = make([]byte, 0, 1024)
)

func BenchmarkHash(b *testing.B) {
	b.Run("sha256", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			result = labelsSeriesIDHash(logproto.FromLabelAdaptersToLabels(lbs)) % 16
		}
	})
	b.Run("xxash", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			var fp uint64
			fp, buf = logproto.FromLabelAdaptersToLabels(lbs).HashWithoutLabels(buf, []string(nil)...)
			result = util.HashFP(model.Fingerprint(fp)) % 16
		}
	})
}

func TestDeleteAddLoopkup(t *testing.T) {
	index := NewWithShards(DefaultIndexShards)

	lbs := logproto.FromLabelsToLabelAdapters(labels.New(
		labels.Label{Name: "foo", Value: "foo"},
		labels.Label{Name: "bar", Value: "bar"},
		labels.Label{Name: "buzz", Value: "buzz"},
	))

	require.Equal(t, uint32(26), labelsSeriesIDHash(logproto.FromLabelAdaptersToLabels(lbs))%32)
	// make sure we consistent
	require.Equal(t, uint32(26), labelsSeriesIDHash(logproto.FromLabelAdaptersToLabels(lbs))%32)
	index.Add(lbs, model.Fingerprint(labels.StableHash(logproto.FromLabelAdaptersToLabels(lbs))))
	index.Delete(logproto.FromLabelAdaptersToLabels(lbs), model.Fingerprint(labels.StableHash(logproto.FromLabelAdaptersToLabels(lbs))))
	ids, err := index.Lookup([]*labels.Matcher{
		labels.MustNewMatcher(labels.MatchEqual, "foo", "foo"),
	}, nil)
	require.NoError(t, err)
	require.Len(t, ids, 0)
}

func Test_hash_mapping(t *testing.T) {
	lbs := labels.FromStrings(
		"compose_project", "loki-tsdb-storage-s3",
		"compose_service", "ingester-2",
		"container_name", "loki-tsdb-storage-s3_ingester-2_1",
		"filename", "/var/log/docker/790fef4c6a587c3b386fe85c07e03f3a1613f4929ca3abaa4880e14caadb5ad1/json.log",
		"host", "docker-desktop",
		"source", "stderr",
	)

	for _, shard := range []uint32{16, 32, 64, 128} {
		t.Run(fmt.Sprintf("%d", shard), func(t *testing.T) {
			ii := NewWithShards(shard)
			ii.Add(logproto.FromLabelsToLabelAdapters(lbs), 1)

			x := logql.NewPowerOfTwoShard(index.ShardAnnotation{Shard: labelsSeriesIDHash(lbs) % 16, Of: 16})
			res, err := ii.Lookup([]*labels.Matcher{{Type: labels.MatchEqual, Name: "compose_project", Value: "loki-tsdb-storage-s3"}}, &x)
			require.NoError(t, err)
			require.Len(t, res, 1)
			require.Equal(t, model.Fingerprint(1), res[0])
		})
	}
}

func TestLookupRegexMatchers(t *testing.T) {
	ii := NewWithShards(DefaultIndexShards)
	for i, value := range []string{"a", "b", "c", "d"} {
		ii.Add(
			logproto.FromLabelsToLabelAdapters(labels.FromStrings("foo", value)),
			model.Fingerprint(i+1),
		)
	}

	tests := []struct {
		name     string
		matcher  *labels.Matcher
		expected []model.Fingerprint
	}{
		{
			name:     "set matcher",
			matcher:  labels.MustNewMatcher(labels.MatchRegexp, "foo", "a|b|c"),
			expected: []model.Fingerprint{1, 2, 3},
		},
		{
			name:     "non-set matcher",
			matcher:  labels.MustNewMatcher(labels.MatchRegexp, "foo", "a.*"),
			expected: []model.Fingerprint{1},
		},
		{
			name:    "set matcher without matches",
			matcher: labels.MustNewMatcher(labels.MatchRegexp, "foo", "x|y"),
		},
		{
			name:     "negative regexp",
			matcher:  labels.MustNewMatcher(labels.MatchNotRegexp, "foo", "a|b"),
			expected: []model.Fingerprint{3, 4},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ii.Lookup([]*labels.Matcher{tt.matcher}, nil)
			require.NoError(t, err)

			sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
			if len(got) == 0 {
				got = nil
			}
			require.Equal(t, tt.expected, got)
		})
	}
}

func Test_NoMatcherLookup(t *testing.T) {
	lbs := labels.FromStrings(
		"foo", "bar",
		"hi", "hello",
	)
	// with no shard param
	ii := NewWithShards(16)
	ii.Add(logproto.FromLabelsToLabelAdapters(lbs), 1)
	ids, err := ii.Lookup(nil, nil)
	require.Nil(t, err)
	require.Equal(t, model.Fingerprint(1), ids[0])

	// with shard param
	ii = NewWithShards(16)
	ii.Add(logproto.FromLabelsToLabelAdapters(lbs), 1)
	x := logql.NewPowerOfTwoShard(index.ShardAnnotation{Shard: labelsSeriesIDHash(lbs) % 16, Of: 16})
	ids, err = ii.Lookup(nil, &x)
	require.Nil(t, err)
	require.Equal(t, model.Fingerprint(1), ids[0])
}

func Test_ConsistentMapping(t *testing.T) {
	a := NewWithShards(16)
	b := NewWithShards(32)

	for i := 0; i < 100; i++ {
		lbs := labels.FromStrings(
			"foo", "bar",
			"hi", fmt.Sprint(i),
		)
		a.Add(logproto.FromLabelsToLabelAdapters(lbs), model.Fingerprint(i))
		b.Add(logproto.FromLabelsToLabelAdapters(lbs), model.Fingerprint(i))
	}

	shardMax := 8
	for i := 0; i < shardMax; i++ {
		shard := logql.NewPowerOfTwoShard(index.ShardAnnotation{
			Shard: uint32(i),
			Of:    uint32(shardMax),
		}).Ptr()

		aIDs, err := a.Lookup([]*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "foo", "bar"),
		}, shard)
		require.Nil(t, err)

		bIDs, err := b.Lookup([]*labels.Matcher{
			labels.MustNewMatcher(labels.MatchEqual, "foo", "bar"),
		}, shard)
		require.Nil(t, err)

		sorter := func(xs []model.Fingerprint) {
			sort.Slice(xs, func(i, j int) bool {
				return xs[i] < xs[j]
			})
		}
		sorter(aIDs)
		sorter(bIDs)

		require.Equal(t, aIDs, bIDs, "incorrect shard mapping for shard %v", shard)
	}

}
