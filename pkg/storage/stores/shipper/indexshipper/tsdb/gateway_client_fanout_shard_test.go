package tsdb

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/indexgateway"
	"github.com/grafana/loki/v3/pkg/logproto"
)

const fanoutShardFactor = 4

func TestGatewayClientPerShard_ShardsConcatenateToSinglePlanCoverage(t *testing.T) {
	e := newFanoutEnvWithShards(t, fanoutShardFactor)
	ctx := user.InjectOrgID(context.Background(), fanoutTenant)
	d := fanoutDayStart

	for _, tc := range []struct {
		name                string
		from, through       model.Time
		targetBytesPerShard uint64
	}{
		{name: "one shard per stream", from: d(1), through: d(2) - 1, targetBytesPerShard: 1},
		{name: "one big shard", from: d(1), through: d(2) - 1, targetBytesPerShard: 1 << 30},
		{name: "a few streams", from: d(3), through: d(4) - 1, targetBytesPerShard: 1},
		{name: "nothing matches", from: d(1) + 10*fanoutHour, through: d(1) + 11*fanoutHour, targetBytesPerShard: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &logproto.ShardsRequest{From: tc.from, Through: tc.through, Query: `{app=~".+"}`, TargetBytesPerShard: tc.targetBytesPerShard}
			want, err := e.single.GetShards(ctx, req)
			require.NoError(t, err)
			e.calls.take()

			got, err := e.perIndex.GetShards(ctx, req)
			require.NoError(t, err)

			// one part per shard, each to an owner of that shard
			calls := e.calls.take()
			require.Len(t, calls, fanoutShardFactor)
			table := fmt.Sprintf("index_%d", int64(tc.from/fanoutDay))
			owners := map[string]struct{}{}
			for _, shard := range indexgateway.IndexShards(fanoutShardFactor) {
				rs, err := e.ownership.Owners(fanoutTenant, table, shard, indexgateway.IndexOwnersRead)
				require.NoError(t, err)
				for _, a := range rs.GetAddresses() {
					owners[a] = struct{}{}
				}
			}
			for _, c := range calls {
				require.Contains(t, owners, c.addr)
			}

			// the plan covers the fingerprint space once, in order
			require.NotEmpty(t, got.Shards)
			require.Equal(t, model.Fingerprint(0), got.Shards[0].Bounds.Min)
			for i := 1; i < len(got.Shards); i++ {
				require.Equal(t, got.Shards[i-1].Bounds.Max+1, got.Shards[i].Bounds.Min, "shards %d and %d are not contiguous", i-1, i)
			}
			require.Equal(t, model.Fingerprint(math.MaxUint64), got.Shards[len(got.Shards)-1].Bounds.Max)

			// with the same totals as the single plan
			require.Equal(t, sumShardStats(want.Shards), sumShardStats(got.Shards))

			// and every series in exactly one shard
			series, err := e.single.GetSeries(ctx, &logproto.GetSeriesRequest{From: tc.from, Through: tc.through, Matchers: `{app=~".+"}`})
			require.NoError(t, err)
			for _, s := range series.Series {
				fp := model.Fingerprint(labels.StableHash(logproto.FromLabelAdaptersToLabels(s.Labels)))
				n := 0
				for _, shard := range got.Shards {
					if fp >= shard.Bounds.Min && fp <= shard.Bounds.Max {
						n++
					}
				}
				require.Equal(t, 1, n, "series %v in %d shards", s.Labels, n)
			}
			e.calls.take()
		})
	}
}

func sumShardStats(shards []logproto.Shard) logproto.IndexStatsResponse {
	var sum logproto.IndexStatsResponse
	for _, s := range shards {
		if s.Stats == nil {
			continue
		}
		sum.Streams += s.Stats.Streams
		sum.Chunks += s.Stats.Chunks
		sum.Bytes += s.Stats.Bytes
		sum.Entries += s.Stats.Entries
	}
	return sum
}
