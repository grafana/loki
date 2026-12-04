package logql

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	logqlmodel "github.com/grafana/loki/v3/pkg/logql/model"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

var (
	nilShardMetrics = NewShardMapperMetrics(nil)
	nilRangeMetrics = NewRangeMapperMetrics(nil)
)

func TestDownstreamEngine_Query_ShouldOnlyPropagateMaxQuerySeriesCutoff(t *testing.T) {
	tests := map[string]struct {
		opts     EngineOpts
		expected queryOpts
	}{
		"the executing query is never logged, even when the options ask for it": {
			opts:     EngineOpts{LogExecutingQuery: true},
			expected: queryOpts{logExecutingQuery: false},
		},
		"max query series cutoff is propagated": {
			opts:     EngineOpts{MaxQuerySeriesCutoff: true},
			expected: queryOpts{maxQuerySeriesCutoff: true},
		},
		"max query series cutoff dry run is propagated": {
			opts:     EngineOpts{MaxQuerySeriesCutoffDryRun: true},
			expected: queryOpts{maxQuerySeriesCutoffDryRun: true},
		},
		"max query series cutoff is off by default": {
			opts:     EngineOpts{},
			expected: queryOpts{},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ng := NewDownstreamEngine(tc.opts, MockDownstreamer{}, NoLimits, log.NewNopLogger())

			q, ok := ng.Query(context.Background(), LiteralParams{}).(*query)
			require.True(t, ok)
			require.Equal(t, tc.expected, q.opts)
		})
	}
}

func TestMappingEquivalence(t *testing.T) {
	var (
		shards   = 3
		nStreams = 60
		rounds   = 20
		streams  = randomStreams(nStreams, rounds+1, shards, []string{"a", "b", "c", "d"}, true)
		start    = time.Unix(0, 0)
		end      = time.Unix(0, int64(time.Second*time.Duration(rounds)))
		step     = time.Second
		interval = time.Duration(0)
		limit    = 100
	)

	for _, tc := range []struct {
		query       string
		approximate bool
		shardAgg    []string
	}{
		{`1`, false, nil},
		{`1 + 1`, false, nil},
		{`{a="1"}`, false, nil},
		{`{a="1"} |= "number: 10"`, false, nil},
		{`rate({a=~".+"}[1s])`, false, nil},
		{`sum by (a) (rate({a=~".+"}[1s]))`, false, nil},
		{`sum(rate({a=~".+"}[1s]))`, false, nil},
		{`max without (a) (rate({a=~".+"}[1s]))`, false, nil},
		{`count(rate({a=~".+"}[1s]))`, false, nil},
		{`avg(rate({a=~".+"}[1s]))`, true, nil},
		{`avg(rate({a=~".+"}[1s])) by (a)`, true, nil},
		{`1 + sum by (cluster) (rate({a=~".+"}[1s]))`, false, nil},
		{`sum(max(rate({a=~".+"}[1s])))`, false, nil},
		{`max(count(rate({a=~".+"}[1s])))`, false, nil},
		{`max(sum by (cluster) (rate({a=~".+"}[1s]))) / count(rate({a=~".+"}[1s]))`, false, nil},
		{`sum(rate({a=~".+"} |= "foo" != "foo"[1s]) or vector(1))`, false, nil},
		{`avg_over_time({a=~".+"} | logfmt | unwrap value [1s])`, false, nil},
		{`avg_over_time({a=~".+"} | logfmt | unwrap value [1s]) by (a)`, true, nil},
		{`avg_over_time({a=~".+"} | logfmt | unwrap value [1s]) without (stream)`, true, nil},
		// avg_over_time() by(<unsorted labels>) needs to sort grouping labels
		// on both side of the legs the avg_over_time() gets decomposed to
		// (sum_over_time() / count_over_time).
		{`avg_over_time({a=~".+"} | logfmt | unwrap value [1s]) by (c, a)`, true, nil},
		// avg_over_time() with "unwrap" and without() grouping gets sharded
		// by adding a filter to ensure the existence of the unwrap field on
		// right side of the legs the avg_over_time() gets decomposed to
		// (sum_over_time() / count_over_time).
		{`avg_over_time({a=~".+"} | logfmt | unwrap value [1s]) without (stream, level)`, true, nil},
		{`avg_over_time({a=~".+"} | logfmt | drop level | unwrap value [1s])`, true, nil},
		{`avg_over_time({a=~".+"} | logfmt | drop level | unwrap value [1s]) without (stream)`, true, nil},
		// outer sum around a non-additive range aggregation with label
		// reduction: sharded plan must fall through to the range-aggr merger
		// so per-shard partials are combined by max/min/... — otherwise the
		// outer sum inflates when the same output labelset lands on multiple
		// shards.
		{`sum(max_over_time({a=~".+"} | logfmt | unwrap value [1s]) by (a))`, true, nil},
		{`sum(max_over_time({a=~".+"} | logfmt | drop level | unwrap value [1s]))`, true, nil},
		{`sum by (a) (max_over_time({a=~".+"} | logfmt | unwrap value [1s]))`, true, nil},
		// outer sum around an additive range aggregation with label reduction:
		// sharded plan must keep the fast per-shard sum-compression path.
		{`sum(count_over_time({a=~".+"} | logfmt | drop level [1s]))`, false, nil},
		{`sum(rate({a=~".+"} | logfmt | drop level [1s]))`, false, nil},
		// outer sum around a nested non-additive vector aggregation (avg)
		// with grouping: the inner avg is non-additive under an outer sum,
		// so per-shard partial averages cannot be combined by an outer sum
		// when the same output labelset lands on multiple shards. Guard
		// must route via avg's own sum/count decomposition.
		{`sum(avg by (a) (rate({a=~".+"}[1s])))`, true, nil},
		{`quantile_over_time(0.99, {a=~".+"} | logfmt | unwrap value [1s])`, true, []string{ShardQuantileOverTime}},
		{`quantile_over_time(0.99, {a=~".+"} | logfmt | unwrap value [1s] offset 2s)`, true, []string{ShardQuantileOverTime}},
		{
			`
			  (quantile_over_time(0.99, {a=~".+"} | logfmt | unwrap value [1s]) by (a) > 1)
			and
			  avg by (a) (rate({a=~".+"}[1s]))
			`,
			false,
			nil,
		},
		{`first_over_time({a=~".+"} | logfmt | unwrap value [1s])`, false, []string{ShardFirstOverTime}},
		{`first_over_time({a=~".+"} | logfmt | unwrap value [1s]) by (a)`, false, []string{ShardFirstOverTime}},
		{`first_over_time({a=~".+"} | logfmt | unwrap value [1s] offset 2s) by (a)`, false, []string{ShardFirstOverTime}},
		{`first_over_time({a=~".+"} | logfmt | unwrap value [1s] offset -2s) by (a)`, false, []string{ShardFirstOverTime}},
		// window wider than step: the range vector selector overlaps across steps, so a
		// grouped, sharded first/last_over_time must reuse the same picked sample across
		// several consecutive output steps instead of matching it to a single one.
		{`first_over_time({a=~".+"} | logfmt | unwrap value [5s]) by (a)`, false, []string{ShardFirstOverTime}},
		{`first_over_time({a=~".+"} | logfmt | unwrap value [5s] offset 2s) by (a)`, false, []string{ShardFirstOverTime}},
		{`last_over_time({a=~".+"} | logfmt | unwrap value [1s])`, false, []string{ShardLastOverTime}},
		{`last_over_time({a=~".+"} | logfmt | unwrap value [1s]) by (a)`, false, []string{ShardLastOverTime}},
		{`last_over_time({a=~".+"} | logfmt | unwrap value [1s] offset 2s) by (a)`, false, []string{ShardLastOverTime}},
		{`last_over_time({a=~".+"} | logfmt | unwrap value [1s] offset -2s) by (a)`, false, []string{ShardLastOverTime}},
		{`last_over_time({a=~".+"} | logfmt | unwrap value [5s]) by (a)`, false, []string{ShardLastOverTime}},
		{`last_over_time({a=~".+"} | logfmt | unwrap value [5s] offset 2s) by (a)`, false, []string{ShardLastOverTime}},
		// topk prefers already-seen values in tiebreakers. Since the test data generates
		// the same log lines for each series & the resulting promql.Vectors aren't deterministically
		// sorted by labels, we don't expect this to pass.
		// We could sort them as stated, but it doesn't seem worth the performance hit.
		// {`topk(3, rate({a=~".+"}[1s]))`, false},
	} {
		q := NewMockQuerier(
			shards,
			streams,
		)

		opts := EngineOpts{}
		regular := NewEngine(opts, q, NoLimits, log.NewNopLogger())
		sharded := NewDownstreamEngine(opts, MockDownstreamer{regular}, NoLimits, log.NewNopLogger())

		t.Run(tc.query+"_range", func(t *testing.T) {
			params, err := NewLiteralParams(
				tc.query,
				start,
				end,
				step,
				interval,
				logproto.FORWARD,
				uint32(limit),
				nil,
				nil,
			)
			require.NoError(t, err)

			qry := regular.Query(params)
			ctx := user.InjectOrgID(context.Background(), "fake")

			strategy := NewPowerOfTwoStrategy(ConstantShards(shards))
			mapper := NewShardMapper(strategy, nilShardMetrics, tc.shardAgg)
			_, _, mapped, err := mapper.Parse(params.GetExpression())
			require.NoError(t, err)

			shardedQry := sharded.Query(ctx, ParamsWithExpressionOverride{Params: params, ExpressionOverride: mapped})

			res, err := qry.Exec(ctx)
			require.NoError(t, err)

			shardedRes, err := shardedQry.Exec(ctx)
			require.NoError(t, err)

			if tc.approximate {
				approximatelyEquals(t, res.Data.(promql.Matrix), shardedRes.Data.(promql.Matrix))
			} else {
				require.Equal(t, res.Data, shardedRes.Data)
			}
		})
		t.Run(tc.query+"_instant", func(t *testing.T) {
			// for an instant query we set the start and end to the same timestamp
			// plus set step and interval to 0
			params, err := NewLiteralParams(
				tc.query,
				time.Unix(0, int64(rounds+1)),
				time.Unix(0, int64(rounds+1)),
				0,
				0,
				logproto.FORWARD,
				uint32(limit),
				nil,
				nil,
			)
			require.NoError(t, err)
			qry := regular.Query(params)
			ctx := user.InjectOrgID(context.Background(), "fake")

			strategy := NewPowerOfTwoStrategy(ConstantShards(shards))
			mapper := NewShardMapper(strategy, nilShardMetrics, tc.shardAgg)
			_, _, mapped, err := mapper.Parse(params.GetExpression())
			require.NoError(t, err)

			shardedQry := sharded.Query(ctx, ParamsWithExpressionOverride{
				Params:             params,
				ExpressionOverride: mapped,
			})

			res, err := qry.Exec(ctx)
			require.NoError(t, err)

			shardedRes, err := shardedQry.Exec(ctx)
			require.NoError(t, err)

			if tc.approximate {
				approximatelyEqualsVector(t, res.Data.(promql.Vector), shardedRes.Data.(promql.Vector)) //, tc.realtiveError)
			} else {
				require.Equal(t, res.Data, shardedRes.Data)
			}
		})
	}
}

func TestMappingEquivalenceSketches(t *testing.T) {
	var (
		shards   = 3
		nStreams = 10_000
		rounds   = 20
		streams  = randomStreams(nStreams, rounds+1, shards, []string{"a", "b", "c", "d"}, true)
		start    = time.Unix(0, 0)
		end      = time.Unix(0, int64(time.Second*time.Duration(rounds)))
		step     = time.Second
		interval = time.Duration(0)
		limit    = 100
	)

	for _, tc := range []struct {
		query         string
		realtiveError float64
	}{
		{`quantile_over_time(0.70, {a=~".+"} | logfmt | unwrap value [1s]) by (a)`, 0.05},
		{`quantile_over_time(0.99, {a=~".+"} | logfmt | unwrap value [1s]) by (a)`, 0.02},
		{`quantile_over_time(0.99, {a=~".+"} | logfmt | unwrap value [1s] offset 2s) by (a)`, 0.02},
	} {
		q := NewMockQuerier(
			shards,
			streams,
		)

		opts := EngineOpts{
			MaxCountMinSketchHeapSize: 10_000,
		}
		regular := NewEngine(opts, q, NoLimits, log.NewNopLogger())
		sharded := NewDownstreamEngine(opts, MockDownstreamer{regular}, NoLimits, log.NewNopLogger())

		t.Run(tc.query+"_range", func(t *testing.T) {
			params, err := NewLiteralParams(
				tc.query,
				start,
				end,
				step,
				interval,
				logproto.FORWARD,
				uint32(limit),
				nil,
				nil,
			)
			require.NoError(t, err)
			qry := regular.Query(params)
			ctx := user.InjectOrgID(context.Background(), "fake")

			strategy := NewPowerOfTwoStrategy(ConstantShards(shards))
			mapper := NewShardMapper(strategy, nilShardMetrics, []string{ShardQuantileOverTime})
			_, _, mapped, err := mapper.Parse(params.GetExpression())
			require.NoError(t, err)

			shardedQry := sharded.Query(ctx, ParamsWithExpressionOverride{
				Params:             params,
				ExpressionOverride: mapped,
			})

			res, err := qry.Exec(ctx)
			require.NoError(t, err)

			shardedRes, err := shardedQry.Exec(ctx)
			require.NoError(t, err)

			relativeError(t, res.Data.(promql.Matrix), shardedRes.Data.(promql.Matrix), tc.realtiveError)
		})
		t.Run(tc.query+"_instant", func(t *testing.T) {
			// for an instant query we set the start and end to the same timestamp
			// plus set step and interval to 0
			params, err := NewLiteralParams(
				tc.query,
				time.Unix(10, 0),
				time.Unix(10, 0),
				0,
				0,
				logproto.FORWARD,
				uint32(limit),
				nil,
				nil,
			)
			require.NoError(t, err)
			qry := regular.Query(params.Copy())
			ctx := user.InjectOrgID(context.Background(), "fake")

			strategy := NewPowerOfTwoStrategy(ConstantShards(shards))
			mapper := NewShardMapper(strategy, nilShardMetrics, []string{ShardQuantileOverTime, SupportApproxTopk})

			_, _, mapped, err := mapper.Parse(params.GetExpression())
			require.NoError(t, err)

			shardedQry := sharded.Query(ctx, ParamsWithExpressionOverride{
				Params:             params,
				ExpressionOverride: mapped,
			})

			res, err := qry.Exec(ctx)
			require.NoError(t, err)
			require.NotEmpty(t, res.Data.(promql.Vector))

			shardedRes, err := shardedQry.Exec(ctx)
			require.NoError(t, err)

			relativeErrorVector(t, res.Data.(promql.Vector), shardedRes.Data.(promql.Vector), tc.realtiveError)
		})
	}
}

func TestApproxTopkSketches(t *testing.T) {
	var (
		rounds = 20
		limit  = 100
	)

	limits := &fakeLimits{
		maxSeries: math.MaxInt64,
		timeout:   time.Hour,
	}

	for _, tc := range []struct {
		labelShards   int
		totalStreams  int
		shardedQuery  string
		regularQuery  string
		realtiveError float64
		// cardinalityEstimate int
	}{
		// Note:our data generation results in less spread between topk things for 10k streams than for 100k streams
		// if we have 1k streams, we can get much more accurate results for topk 10 than topk 100
		{
			labelShards:   3,
			totalStreams:  100,
			shardedQuery:  `approx_topk(3, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			regularQuery:  `topk(3, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			realtiveError: 0.0012,
			// cardinalityEstimate: 3,
		},
		{
			labelShards:   10,
			totalStreams:  100,
			shardedQuery:  `approx_topk(3, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			regularQuery:  `topk(3, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			realtiveError: 0.005,
		},
		{
			labelShards:   10,
			totalStreams:  1_000,
			shardedQuery:  `approx_topk(100, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			regularQuery:  `topk(100, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			realtiveError: 0.0015,
		},
		{
			labelShards:   100,
			totalStreams:  1_000,
			shardedQuery:  `approx_topk(100, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			regularQuery:  `topk(100, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			realtiveError: 0.022,
		},
		{
			labelShards:   100,
			totalStreams:  10_000,
			shardedQuery:  `approx_topk(100, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			regularQuery:  `topk(100, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			realtiveError: 0.008,
		},
		{
			labelShards:   100,
			totalStreams:  100_000,
			shardedQuery:  `approx_topk(100, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			regularQuery:  `topk(100, sum by (a) (sum_over_time ({a=~".+"} | logfmt | unwrap value [1s])))`,
			realtiveError: 0.0015,
		},
	} {
		t.Run(fmt.Sprintf("%s/%d/%d", tc.shardedQuery, tc.labelShards, tc.totalStreams), func(t *testing.T) {
			streams := randomStreams(tc.totalStreams, rounds+1, tc.labelShards, []string{"a", "b", "c", "d"}, true)

			q := NewMockQuerier(
				tc.labelShards,
				streams,
			)

			opts := EngineOpts{
				MaxCountMinSketchHeapSize: 10_000,
			}
			regular := NewEngine(opts, q, limits, log.NewNopLogger())
			sharded := NewDownstreamEngine(opts, MockDownstreamer{regular}, limits, log.NewNopLogger())

			// for an instant query we set the start and end to the same timestamp
			// plus set step and interval to 0
			params, err := NewLiteralParams(
				tc.regularQuery,
				time.Unix(1, 0),
				time.Unix(1, 0),
				0,
				0,
				logproto.FORWARD,
				uint32(limit),
				nil,
				nil,
			)
			require.NoError(t, err)
			qry := regular.Query(params.Copy())
			ctx := user.InjectOrgID(context.Background(), "fake")

			strategy := NewPowerOfTwoStrategy(ConstantShards(tc.labelShards))
			mapper := NewShardMapper(strategy, nilShardMetrics, []string{ShardQuantileOverTime, SupportApproxTopk})

			params.queryString = tc.shardedQuery
			params.queryExpr, err = syntax.ParseExpr(params.queryString)
			require.NoError(t, err)

			_, _, mapped, err := mapper.Parse(params.GetExpression())
			require.NoError(t, err)

			shardedQry := sharded.Query(ctx, ParamsWithExpressionOverride{
				Params:             params,
				ExpressionOverride: mapped,
			})

			res, err := qry.Exec(ctx)
			require.NoError(t, err)
			require.NotEmpty(t, res.Data.(promql.Vector))

			shardedRes, err := shardedQry.Exec(ctx)
			require.NoError(t, err)
			relativeErrorVector(t, res.Data.(promql.Vector), shardedRes.Data.(promql.Vector), tc.realtiveError)

			// we can't check this here currently because the CMS vector step evaluators Next function translates
			// each steps probabilistic result into just a promql.Vector
			// require.Equal(t, tc.cardinalityEstimate, res.Data.(CountMinSketchVector).F.HyperLogLog.Estimate())
		})
	}
}

func TestShardCounter(t *testing.T) {
	var (
		shards   = 3
		nStreams = 60
		rounds   = 20
		streams  = randomStreams(nStreams, rounds+1, shards, []string{"a", "b", "c", "d"}, false)
		start    = time.Unix(0, 0)
		end      = time.Unix(0, int64(time.Second*time.Duration(rounds)))
		step     = time.Second
		interval = time.Duration(0)
		limit    = 100
	)

	for _, tc := range []struct {
		query string
	}{
		// Test a few queries which will not shard and shard
		// Avoid testing queries where the shard mapping produces a different query such as avg()
		{`1`},
		{`rate({a=~".+"}[1s])`},
		{`sum by (a) (rate({a=~".+"}[1s]))`},
	} {
		q := NewMockQuerier(
			shards,
			streams,
		)

		opts := EngineOpts{}
		regular := NewEngine(opts, q, NoLimits, log.NewNopLogger())
		sharded := NewDownstreamEngine(opts, MockDownstreamer{regular}, NoLimits, log.NewNopLogger())

		t.Run(tc.query, func(t *testing.T) {
			params, err := NewLiteralParams(
				tc.query,
				start,
				end,
				step,
				interval,
				logproto.FORWARD,
				uint32(limit),
				nil,
				nil,
			)
			require.NoError(t, err)
			ctx := user.InjectOrgID(context.Background(), "fake")

			strategy := NewPowerOfTwoStrategy(ConstantShards(shards))
			mapper := NewShardMapper(strategy, nilShardMetrics, []string{ShardQuantileOverTime})
			noop, _, mapped, err := mapper.Parse(params.GetExpression())
			require.NoError(t, err)

			shardedQry := sharded.Query(ctx, ParamsWithExpressionOverride{Params: params, ExpressionOverride: mapped})

			shardedRes, err := shardedQry.Exec(ctx)
			require.Nil(t, err)

			if noop {
				assert.Equal(t, int64(0), shardedRes.Statistics.Summary.Shards)
			} else {
				assert.Equal(t, int64(shards), shardedRes.Statistics.Summary.Shards)
			}
		})
	}
}

func TestRangeMappingEquivalence(t *testing.T) {
	var (
		shards   = 3
		nStreams = 60
		rounds   = 20
		streams  = randomStreams(nStreams, rounds+1, shards, []string{"a", "b", "c", "d"}, false)
		start    = time.Unix(0, 0)
		end      = time.Unix(0, int64(time.Second*time.Duration(rounds)))
		step     = time.Second
		interval = time.Duration(0)
		limit    = 100
	)

	for _, tc := range []struct {
		query           string
		splitByInterval time.Duration
	}{
		// Range vector aggregators
		{`bytes_over_time({a=~".+"}[2s])`, time.Second},
		{`count_over_time({a=~".+"}[2s])`, time.Second},
		{`sum_over_time({a=~".+"} | unwrap b [2s])`, time.Second},
		{`max_over_time({a=~".+"} | unwrap b [2s])`, time.Second},
		{`max_over_time({a=~".+"} | unwrap b [2s]) by (a)`, time.Second},
		{`min_over_time({a=~".+"} | unwrap b [2s])`, time.Second},
		{`min_over_time({a=~".+"} | unwrap b [2s]) by (a)`, time.Second},
		{`rate({a=~".+"}[2s])`, time.Second},
		{`rate({a=~".+"} | unwrap b [2s])`, time.Second},
		{`bytes_rate({a=~".+"}[2s])`, time.Second},

		// sum
		{`sum(bytes_over_time({a=~".+"}[2s]))`, time.Second},
		{`sum(count_over_time({a=~".+"}[2s]))`, time.Second},
		{`sum(sum_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`sum(max_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`sum(max_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`sum(min_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`sum(min_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`sum(rate({a=~".+"}[2s]))`, time.Second},
		{`sum(rate({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`sum(bytes_rate({a=~".+"}[2s]))`, time.Second},

		// sum by
		{`sum by (a) (bytes_over_time({a=~".+"}[2s]))`, time.Second},
		{`sum by (a) (count_over_time({a=~".+"}[2s]))`, time.Second},
		{`sum by (a) (sum_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`sum by (a) (max_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`sum by (a) (max_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`sum by (a) (min_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`sum by (a) (min_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`sum by (a) (rate({a=~".+"}[2s]))`, time.Second},
		{`sum by (a) (rate({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`sum by (a) (bytes_rate({a=~".+"}[2s]))`, time.Second},

		// count
		{`count(bytes_over_time({a=~".+"}[2s]))`, time.Second},
		{`count(count_over_time({a=~".+"}[2s]))`, time.Second},
		{`count(sum_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`count(max_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`count(max_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`count(min_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`count(min_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`count(rate({a=~".+"}[2s]))`, time.Second},
		{`count(rate({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`count(bytes_rate({a=~".+"}[2s]))`, time.Second},

		// count by
		{`count by (a) (bytes_over_time({a=~".+"}[2s]))`, time.Second},
		{`count by (a) (count_over_time({a=~".+"}[2s]))`, time.Second},
		{`count by (a) (sum_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`count by (a) (max_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`count by (a) (max_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`count by (a) (min_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`count by (a) (min_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`count by (a) (rate({a=~".+"}[2s]))`, time.Second},
		{`count by (a) (rate({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`count by (a) (bytes_rate({a=~".+"}[2s]))`, time.Second},

		// max
		{`max(bytes_over_time({a=~".+"}[2s]))`, time.Second},
		{`max(count_over_time({a=~".+"}[2s]))`, time.Second},
		{`max(sum_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`max(max_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`max(max_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`max(min_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`max(min_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`max(rate({a=~".+"}[2s]))`, time.Second},
		{`max(rate({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`max(bytes_rate({a=~".+"}[2s]))`, time.Second},

		// max by
		{`max by (a) (bytes_over_time({a=~".+"}[2s]))`, time.Second},
		{`max by (a) (count_over_time({a=~".+"}[2s]))`, time.Second},
		{`max by (a) (sum_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`max by (a) (max_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`max by (a) (max_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`max by (a) (min_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`max by (a) (min_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`max by (a) (rate({a=~".+"}[2s]))`, time.Second},
		{`max by (a) (rate({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`max by (a) (bytes_rate({a=~".+"}[2s]))`, time.Second},

		// min
		{`min(bytes_over_time({a=~".+"}[2s]))`, time.Second},
		{`min(count_over_time({a=~".+"}[2s]))`, time.Second},
		{`min(sum_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`min(max_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`min(max_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`min(min_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`min(min_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`min(rate({a=~".+"}[2s]))`, time.Second},
		{`min(rate({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`min(bytes_rate({a=~".+"}[2s]))`, time.Second},

		// min by
		{`min by (a) (bytes_over_time({a=~".+"}[2s]))`, time.Second},
		{`min by (a) (count_over_time({a=~".+"}[2s]))`, time.Second},
		{`min by (a) (sum_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`min by (a) (max_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`min by (a) (max_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`min by (a) (min_over_time({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`min by (a) (min_over_time({a=~".+"} | unwrap b [2s]) by (a))`, time.Second},
		{`min by (a) (rate({a=~".+"}[2s]))`, time.Second},
		{`min by (a) (rate({a=~".+"} | unwrap b [2s]))`, time.Second},
		{`min by (a) (bytes_rate({a=~".+"}[2s]))`, time.Second},

		// Label extraction stage
		{`max_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a)`, time.Second},
		{`min_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a)`, time.Second},

		{`sum(bytes_over_time({a=~".+"} | logfmt | line > 5 [2s]))`, time.Second},
		{`sum(count_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`sum(sum_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`sum(max_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`sum(max_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`sum(min_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`sum(min_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`sum(rate({a=~".+"} | logfmt[2s]))`, time.Second},
		{`sum(rate({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`sum(bytes_rate({a=~".+"} | logfmt[2s]))`, time.Second},
		{`sum by (a) (bytes_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`sum by (a) (count_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`sum by (a) (sum_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`sum by (a) (max_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`sum by (a) (max_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`sum by (a) (min_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`sum by (a) (min_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`sum by (a) (rate({a=~".+"} | logfmt[2s]))`, time.Second},
		{`sum by (a) (rate({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`sum by (a) (bytes_rate({a=~".+"} | logfmt[2s]))`, time.Second},

		{`count(max_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`count(min_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`count by (a) (max_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`count by (a) (min_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},

		{`max(bytes_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`max(count_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`max(sum_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`max(max_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`max(max_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`max(min_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`max(min_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`max by (a) (bytes_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`max by (a) (count_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`max by (a) (sum_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`max by (a) (max_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`max by (a) (max_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`max by (a) (min_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`max by (a) (min_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},

		{`min(bytes_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`min(count_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`min(sum_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`min(max_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`min(max_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`min(min_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`min(min_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`min by (a) (bytes_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`min by (a) (count_over_time({a=~".+"} | logfmt [2s]))`, time.Second},
		{`min by (a) (sum_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`min by (a) (max_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`min by (a) (max_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},
		{`min by (a) (min_over_time({a=~".+"} | logfmt | unwrap line [2s]))`, time.Second},
		{`min by (a) (min_over_time({a=~".+"} | logfmt | unwrap line [2s]) by (a))`, time.Second},

		// Binary operations
		{`2 * bytes_over_time({a=~".+"}[3s])`, time.Second},
		{`count_over_time({a=~".+"}[3s]) * 2`, time.Second},
		{`bytes_over_time({a=~".+"}[3s]) + count_over_time({a=~".+"}[5s])`, time.Second},
		{`sum(count_over_time({a=~".+"}[3s]) * count(sum_over_time({a=~".+"} | unwrap b [5s])))`, time.Second},
		{`sum by (a) (count_over_time({a=~".+"} | logfmt | line > 5 [3s])) / sum by (a) (count_over_time({a=~".+"} [3s]))`, time.Second},

		// Multi vector aggregator layer queries
		{`sum(max(bytes_over_time({a=~".+"}[3s])))`, time.Second},
		{`sum(min by (a)(max(sum by (b) (count_over_time({a=~".+"} [2s])))))`, time.Second},

		// Non-splittable vector aggregators
		// TODO: Fix topk
		//{`topk(2, count_over_time({a=~".+"}[2s]))`, time.Second},
		{`avg(count_over_time({a=~".+"}[2s]))`, time.Second},

		// Uneven split times
		{`bytes_over_time({a=~".+"}[3s])`, 2 * time.Second},
		{`count_over_time({a=~".+"}[5s])`, 2 * time.Second},

		// range with offset
		{`rate({a=~".+"}[2s] offset 2s)`, time.Second},
		{`rate({a=~".+"}[4s] offset 1s)`, 2 * time.Second},
		{`rate({a=~".+"}[3s] offset 1s)`, 2 * time.Second},
		{`rate({a=~".+"}[5s] offset 0s)`, 2 * time.Second},
		{`rate({a=~".+"}[3s] offset -1s)`, 2 * time.Second},

		// label_replace
		{`label_replace(sum by (a) (count_over_time({a=~".+"}[3s])), "", "", "", "")`, time.Second},
		{`label_replace(sum by (a) (count_over_time({a=~".+"}[3s])), "foo", "$1", "a", "(.*)")`, time.Second},
	} {
		q := NewMockQuerier(
			shards,
			streams,
		)

		opts := EngineOpts{}
		regularEngine := NewEngine(opts, q, NoLimits, log.NewNopLogger())
		downstreamEngine := NewDownstreamEngine(opts, MockDownstreamer{regularEngine}, NoLimits, log.NewNopLogger())

		t.Run(tc.query, func(t *testing.T) {
			ctx := user.InjectOrgID(context.Background(), "fake")

			params, err := NewLiteralParams(
				tc.query,
				start,
				end,
				step,
				interval,
				logproto.FORWARD,
				uint32(limit),
				nil,
				nil,
			)
			require.NoError(t, err)

			// Regular engine
			qry := regularEngine.Query(params)
			res, err := qry.Exec(ctx)
			require.NoError(t, err)

			// Downstream engine - split by range
			rangeMapper, err := NewRangeMapper(tc.splitByInterval, nilRangeMetrics, NewMapperStats())
			require.NoError(t, err)
			noop, rangeExpr, err := rangeMapper.Parse(syntax.MustParseExpr(tc.query))
			require.NoError(t, err)

			require.False(t, noop, "downstream engine cannot execute noop")

			rangeQry := downstreamEngine.Query(ctx, ParamsWithExpressionOverride{Params: params, ExpressionOverride: rangeExpr})
			rangeRes, err := rangeQry.Exec(ctx)
			require.NoError(t, err)

			require.Equal(t, res.Data, rangeRes.Data)
		})
	}
}

// recordingDownstreamer records the expression and the start of every query it runs.
type recordingDownstreamer struct {
	MockDownstreamer
	mu      sync.Mutex
	queries []string
}

func (d *recordingDownstreamer) Downstreamer(context.Context) Downstreamer { return d }

func (d *recordingDownstreamer) Downstream(ctx context.Context, queries []DownstreamQuery, acc Accumulator) ([]logqlmodel.Result, error) {
	d.mu.Lock()
	for _, q := range queries {
		d.queries = append(d.queries, fmt.Sprintf("%s @ %s", q.Params.GetExpression(), q.Params.Start().UTC().Format(time.TimeOnly)))
	}
	d.mu.Unlock()
	return d.MockDownstreamer.Downstream(ctx, queries, acc)
}

func TestRangeMappingSharesOffsetLegs(t *testing.T) {
	streams := randomStreams(60, 30, 3, []string{"a", "b", "c", "d"}, false)

	for _, tc := range []struct {
		name            string
		query           string
		splitByInterval time.Duration
		start, end      time.Time
		step            time.Duration
		expected        []string
	}{
		{
			name:            "legs share one query that starts earlier by the range they span",
			query:           `sum(count_over_time({a=~".+"}[5s]))`,
			splitByInterval: time.Second,
			start:           time.Unix(10, 0),
			end:             time.Unix(20, 0),
			step:            time.Second,
			expected:        []string{`sum(count_over_time({a=~".+"}[1s])) @ 00:00:06`},
		},
		{
			name:            "the shared query keeps the offset of the query",
			query:           `rate({a=~".+"}[4s] offset 2s)`,
			splitByInterval: time.Second,
			start:           time.Unix(10, 0),
			end:             time.Unix(20, 0),
			step:            time.Second,
			expected:        []string{`count_over_time({a=~".+"}[1s] offset 2s) @ 00:00:07`},
		},
		{
			name:            "legs of different ranges do not share a query",
			query:           `sum(count_over_time({a=~".+"}[3s]))`,
			splitByInterval: 2 * time.Second,
			start:           time.Unix(10, 0),
			end:             time.Unix(20, 0),
			step:            time.Second,
			expected: []string{
				`sum(count_over_time({a=~".+"}[1s] offset 2s)) @ 00:00:10`,
				`sum(count_over_time({a=~".+"}[2s])) @ 00:00:10`,
			},
		},
		{
			name:            "legs do not share a query when the window is shorter than the gap between them",
			query:           `sum(count_over_time({a=~".+"}[4s]))`,
			splitByInterval: 2 * time.Second,
			start:           time.Unix(10, 0),
			end:             time.Unix(10, 0),
			step:            time.Second,
			expected: []string{
				`sum(count_over_time({a=~".+"}[2s] offset 2s)) @ 00:00:10`,
				`sum(count_over_time({a=~".+"}[2s])) @ 00:00:10`,
			},
		},
		{
			name:            "legs do not share a query when their offsets are not whole steps",
			query:           `sum(count_over_time({a=~".+"}[2s]))`,
			splitByInterval: time.Second,
			start:           time.Unix(10, 0),
			end:             time.Unix(20, 0),
			step:            2 * time.Second,
			expected: []string{
				`sum(count_over_time({a=~".+"}[1s] offset 1s)) @ 00:00:10`,
				`sum(count_over_time({a=~".+"}[1s])) @ 00:00:10`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := user.InjectOrgID(context.Background(), "fake")
			regularEngine := NewEngine(EngineOpts{}, NewMockQuerier(3, streams), NoLimits, log.NewNopLogger())
			downstreamer := &recordingDownstreamer{MockDownstreamer: MockDownstreamer{regularEngine}}
			downstreamEngine := NewDownstreamEngine(EngineOpts{}, downstreamer, NoLimits, log.NewNopLogger())

			params, err := NewLiteralParams(tc.query, tc.start, tc.end, tc.step, 0, logproto.FORWARD, 100, nil, nil)
			require.NoError(t, err)

			res, err := regularEngine.Query(params).Exec(ctx)
			require.NoError(t, err)

			rangeMapper, err := NewRangeMapper(tc.splitByInterval, nilRangeMetrics, NewMapperStats())
			require.NoError(t, err)
			noop, rangeExpr, err := rangeMapper.Parse(syntax.MustParseExpr(tc.query))
			require.NoError(t, err)
			require.False(t, noop)

			rangeRes, err := downstreamEngine.Query(ctx, ParamsWithExpressionOverride{Params: params, ExpressionOverride: rangeExpr}).Exec(ctx)
			require.NoError(t, err)

			require.Equal(t, res.Data, rangeRes.Data)
			require.ElementsMatch(t, tc.expected, downstreamer.queries)
		})
	}
}

// unevenStreams returns streams whose number of entries, line sizes and values differ between
// streams and over time, so that a different stream has the most entries in different seconds.
// Streams start and stop at different times in [0, seconds).
func unevenStreams(nStreams, seconds int) []logproto.Stream {
	r := rand.New(rand.NewSource(7)) //#nosec G404 -- Generation of test data only, no need for a cryptographic PRNG -- nosemgrep: math-random-used
	msgs := []string{"a", "bbbbbbbbbb", "cccccccccccccccccccccccccccccc"}

	streams := make([]logproto.Stream, 0, nStreams)
	for i := 0; i < nStreams; i++ {
		ls := labels.FromStrings("app", fmt.Sprint(i%3), "index", fmt.Sprint(i))
		stream := logproto.Stream{Labels: ls.String(), Hash: labels.StableHash(ls)}

		from, through := r.Intn(seconds/2), seconds/2+r.Intn(seconds/2)
		for sec := from; sec < through; sec++ {
			nanos := make([]int64, r.Intn(4))
			for j := range nanos {
				nanos[j] = r.Int63n(time.Second.Nanoseconds())
			}
			slices.Sort(nanos)
			for _, n := range nanos {
				stream.Entries = append(stream.Entries, logproto.Entry{
					Timestamp: time.Unix(int64(sec), n),
					Line:      fmt.Sprintf("v=%d msg=%s", r.Intn(10), msgs[r.Intn(len(msgs))]),
				})
			}
		}
		streams = append(streams, stream)
	}
	return streams
}

func TestRangeMappingEquivalenceRangeQueries(t *testing.T) {
	streams := unevenStreams(12, 60)
	regularEngine := NewEngine(EngineOpts{}, NewMockQuerier(3, streams), NoLimits, log.NewNopLogger())
	downstreamEngine := NewDownstreamEngine(EngineOpts{}, MockDownstreamer{regularEngine}, NoLimits, log.NewNopLogger())

	const unwrap = `| regexp "v=(?P<v>[0-9]+)" | unwrap v`
	rangeAggs := []string{
		`count_over_time({app=~".+"} %s)`,
		`bytes_over_time({app=~".+"} %s)`,
		`rate({app=~".+"} %s)`,
		`bytes_rate({app=~".+"} %s)`,
		`sum_over_time({app=~".+"} ` + unwrap + ` %s)`,
		`rate({app=~".+"} ` + unwrap + ` %s)`,
		`max_over_time({app=~".+"} ` + unwrap + ` %s)`,
		`max_over_time({app=~".+"} ` + unwrap + ` %s) by (app)`,
		`min_over_time({app=~".+"} ` + unwrap + ` %s)`,
		`avg_over_time({app=~".+"} ` + unwrap + ` %s)`,
		`count_over_time({app=~".+"} | logfmt %s)`,
		`bytes_over_time({app=~".+"} | logfmt %s)`,
		`rate({app=~".+"} | logfmt %s)`,
		`sum_over_time({app=~".+"} | logfmt | unwrap v %s)`,
		`max_over_time({app=~".+"} | logfmt | unwrap v %s)`,
	}
	vectorAggs := []string{
		`%s`,
		`sum(%s)`,
		`sum by (app) (%s)`,
		`count(%s)`,
		`count by (app) (%s)`,
		`max(%s)`,
		`max by (app) (%s)`,
		`min(%s)`,
		`min without (index) (%s)`,
		`avg(%s)`,
		`avg by (app) (%s)`,
		`topk(2, %s)`,
		`sort_desc(%s)`,
		`stddev(%s) * 1`,
		`bottomk(2, %s) * 1`,
		`max(sum by (app) (%s))`,
		`sum(max by (app) (%s))`,
		`label_replace(%s, "dst", "$1", "app", "(.*)")`,
		`sum by (dst) (label_replace(%s, "dst", "$1", "app", "(.*)"))`,
	}
	ranges := []string{`[6s]`, `[7s]`, `[6s] offset 3s`}

	for _, p := range []struct {
		name                       string
		start, end, step, interval time.Duration
	}{
		{"step smaller than the split interval", 20 * time.Second, 40 * time.Second, time.Second, 2 * time.Second},
		{"step equal to the split interval", 20 * time.Second, 40 * time.Second, 2 * time.Second, 2 * time.Second},
		{"offsets that are not whole steps", 21 * time.Second, 45 * time.Second, 3 * time.Second, 2 * time.Second},
		{"split interval of whole steps", 20 * time.Second, 50 * time.Second, 2 * time.Second, 4 * time.Second},
		{"one step", 30 * time.Second, 30 * time.Second, time.Second, 2 * time.Second},
		{"window shorter than a leg", 30 * time.Second, 31 * time.Second, time.Second, 4 * time.Second},
	} {
		mapped := 0
		for _, rangeAgg := range rangeAggs {
			for _, vectorAgg := range vectorAggs {
				for _, rng := range ranges {
					query := fmt.Sprintf(vectorAgg, fmt.Sprintf(rangeAgg, rng))
					t.Run(fmt.Sprintf("%s/%s", p.name, query), func(t *testing.T) {
						ctx := user.InjectOrgID(context.Background(), "fake")
						params, err := NewLiteralParams(query, time.Unix(0, int64(p.start)), time.Unix(0, int64(p.end)), p.step, 0, logproto.FORWARD, 1000, nil, nil)
						require.NoError(t, err)

						rangeMapper, err := NewRangeMapper(p.interval, nilRangeMetrics, NewMapperStats())
						require.NoError(t, err)
						noop, rangeExpr, err := rangeMapper.ParseExact(syntax.MustParseExpr(query))
						require.NoError(t, err)
						if noop {
							return
						}
						mapped++

						res, err := regularEngine.Query(params).Exec(ctx)
						require.NoError(t, err)
						rangeRes, err := downstreamEngine.Query(ctx, ParamsWithExpressionOverride{Params: params, ExpressionOverride: rangeExpr}).Exec(ctx)
						require.NoError(t, err)

						want, got := res.Data.(promql.Matrix), rangeRes.Data.(promql.Matrix)
						if strings.HasPrefix(query, "topk") {
							// topk picks any of the series whose values tie, so only its values are
							// deterministic.
							require.Equal(t, valuesByTimestamp(want), valuesByTimestamp(got))
							return
						}
						sort.Sort(want)
						sort.Sort(got)
						approximatelyEquals(t, want, got)
					})
				}
			}
		}
		// Guards against a test that passes because nothing is mapped.
		require.Greater(t, mapped, len(rangeAggs)*len(ranges), p.name)
	}
}

// valuesByTimestamp returns the sorted values of the series of m at every timestamp.
func valuesByTimestamp(m promql.Matrix) map[int64][]float64 {
	values := map[int64][]float64{}
	for _, s := range m {
		for _, p := range s.Floats {
			values[p.T] = append(values[p.T], math.Round(p.F*1e6)/1e6)
		}
	}
	for _, vs := range values {
		slices.Sort(vs)
	}
	return values
}

// approximatelyEquals ensures two responses are approximately equal,
// up to 6 decimals precision per sample
func approximatelyEquals(t *testing.T, as, bs promql.Matrix) {
	require.Len(t, bs, len(as))

	for i := 0; i < len(as); i++ {
		a := as[i]
		b := bs[i]
		require.Equal(t, a.Metric, b.Metric)
		require.Lenf(t, b.Floats, len(a.Floats), "at step %d", i)

		for j := 0; j < len(a.Floats); j++ {
			aSample := &a.Floats[j]
			aSample.F = math.Round(aSample.F*1e6) / 1e6
			bSample := &b.Floats[j]
			bSample.F = math.Round(bSample.F*1e6) / 1e6
		}
		require.Equalf(t, a, b, "metric %s differs from %s at %d", a.Metric, b.Metric, i)
	}
}

// approximatelyEqualsVector ensures two responses are approximately equal,
// up to 6 decimals precision per sample
func approximatelyEqualsVector(t *testing.T, as, bs promql.Vector) {
	require.Len(t, bs, len(as))

	for i := 0; i < len(as); i++ {
		a := as[i]
		b := bs[i]
		require.Equal(t, a.Metric, b.Metric)

		aSample := a.F
		aSample = math.Round(aSample*1e6) / 1e6
		bSample := b.F
		bSample = math.Round(bSample*1e6) / 1e6
		require.Equalf(t, aSample, bSample, "metric %s differs from %s at %d", a.Metric, b.Metric, i)
	}
}

func relativeError(t *testing.T, expected, actual promql.Matrix, alpha float64) {
	require.Len(t, actual, len(expected))

	for i := 0; i < len(expected); i++ {
		expectedSeries := expected[i]
		actualSeries := actual[i]
		require.Equal(t, expectedSeries.Metric, actualSeries.Metric)
		require.Lenf(t, actualSeries.Floats, len(expectedSeries.Floats), "for series %s", expectedSeries.Metric)

		e := make([]float64, len(expectedSeries.Floats))
		a := make([]float64, len(expectedSeries.Floats))
		for j := 0; j < len(expectedSeries.Floats); j++ {
			e[j] = expectedSeries.Floats[j].F
			a[j] = actualSeries.Floats[j].F
		}
		require.InEpsilonSlice(t, e, a, alpha)
	}
}

func relativeErrorVector(t *testing.T, expected, actual promql.Vector, alpha float64) {
	require.Len(t, actual, len(expected))

	e := make([]float64, len(expected))
	a := make([]float64, len(expected))
	inTopk := 0
	for i := 0; i < len(expected); i++ {
		if labels.Equal(expected[i].Metric, actual[i].Metric) {
			e[i] = expected[i].F
			a[i] = actual[i].F
			inTopk++
		}
	}
	require.True(t, float64(inTopk/len(expected)) > 0.9, "not enough of the real topk elements were in the output %f", float64(inTopk/len(expected)))
	require.InEpsilonSlice(t, e, a, alpha)
}

func TestFormat_ShardedExpr(t *testing.T) {
	oldMax := syntax.MaxCharsPerLine
	syntax.MaxCharsPerLine = 20

	oldDefaultDepth := defaultMaxDepth
	defaultMaxDepth = 2
	defer func() {
		syntax.MaxCharsPerLine = oldMax
		defaultMaxDepth = oldDefaultDepth
	}()

	cases := []struct {
		name string
		in   syntax.Expr
		exp  string
	}{
		{
			name: "ConcatSampleExpr",
			in: &ConcatSampleExpr{
				DownstreamSampleExpr: DownstreamSampleExpr{
					shard: NewPowerOfTwoShard(index.ShardAnnotation{
						Shard: 0,
						Of:    3,
					}).Bind(nil),
					SampleExpr: &syntax.RangeAggregationExpr{
						Operation: syntax.OpRangeTypeRate,
						Left: &syntax.LogRangeExpr{
							Left: &syntax.MatchersExpr{
								Mts: []*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")},
							},
							Interval: time.Minute,
						},
					},
				},
				next: &ConcatSampleExpr{
					DownstreamSampleExpr: DownstreamSampleExpr{
						shard: NewPowerOfTwoShard(index.ShardAnnotation{
							Shard: 1,
							Of:    3,
						}).Bind(nil),
						SampleExpr: &syntax.RangeAggregationExpr{
							Operation: syntax.OpRangeTypeRate,
							Left: &syntax.LogRangeExpr{
								Left: &syntax.MatchersExpr{
									Mts: []*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")},
								},
								Interval: time.Minute,
							},
						},
					},
					next: &ConcatSampleExpr{
						DownstreamSampleExpr: DownstreamSampleExpr{
							shard: NewPowerOfTwoShard(index.ShardAnnotation{
								Shard: 1,
								Of:    3,
							}).Bind(nil),
							SampleExpr: &syntax.RangeAggregationExpr{
								Operation: syntax.OpRangeTypeRate,
								Left: &syntax.LogRangeExpr{
									Left: &syntax.MatchersExpr{
										Mts: []*labels.Matcher{mustNewMatcher(labels.MatchEqual, "foo", "bar")},
									},
									Interval: time.Minute,
								},
							},
						},
						next: nil,
					},
				},
			},
			exp: `concat(
  downstream<
    rate(
      {foo="bar"} [1m]
    ),
    shard=0_of_3
  >
  ++
  downstream<
    rate(
      {foo="bar"} [1m]
    ),
    shard=1_of_3
  >
  ++ ...
)`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := syntax.Prettify(c.in)
			assert.Equal(t, c.exp, got)
		})
	}
}

func TestPrettierWithoutShards(t *testing.T) {
	q := `((quantile_over_time(0.5,{foo="bar"} | json | unwrap bytes[1d]) by (cluster) > 42) and (count by (cluster)(max_over_time({foo="baz"} |= "error" | json | unwrap bytes[1d]) by (cluster,namespace)) > 10))`
	e := syntax.MustParseExpr(q)

	strategy := NewPowerOfTwoStrategy(ConstantShards(4))
	mapper := NewShardMapper(strategy, nilShardMetrics, []string{})
	_, _, mapped, err := mapper.Parse(e)
	require.NoError(t, err)
	got := syntax.Prettify(mapped)
	expected := `    downstream<quantile_over_time(0.5,{foo="bar"} | json | unwrap bytes[1d]) by (cluster), shard=<nil>>
  >
    42
and
    count by (cluster)(
      max by (cluster, namespace)(
        concat(
          downstream<
            max_over_time({foo="baz"} |= "error" | json | unwrap bytes[1d]) by (cluster,namespace),
            shard=0_of_4
          >
          ++
          downstream<
            max_over_time({foo="baz"} |= "error" | json | unwrap bytes[1d]) by (cluster,namespace),
            shard=1_of_4
          >
          ++
          downstream<
            max_over_time({foo="baz"} |= "error" | json | unwrap bytes[1d]) by (cluster,namespace),
            shard=2_of_4
          >
          ++
          downstream<
            max_over_time({foo="baz"} |= "error" | json | unwrap bytes[1d]) by (cluster,namespace),
            shard=3_of_4
          >
        )
      )
    )
  >
    10`
	assert.Equal(t, expected, got)
}

// partialResultDownstreamer returns the results of the shards that completed
// together with the error of the one that failed, as instance.For does.
type partialResultDownstreamer struct {
	results []logqlmodel.Result
	err     error
}

func (d partialResultDownstreamer) Downstream(_ context.Context, _ []DownstreamQuery, _ Accumulator) ([]logqlmodel.Result, error) {
	return d.results, d.err
}

// TestDownstreamEvaluator_KeepsCompletedShardUsageOnError covers a single
// Downstream call where one shard completed and another failed: the completed
// shard's usage must still reach the discarded-work context, since the engine drops
// the results along with the error.
func TestDownstreamEvaluator_KeepsCompletedShardUsageOnError(t *testing.T) {
	const shardABytes = 4096

	discardedWork, ctx := stats.NewDiscardedWorkContext(context.Background())

	ev := DownstreamEvaluator{Downstreamer: partialResultDownstreamer{
		// Shard A completed; shard B failed and contributed no result.
		results: []logqlmodel.Result{{
			Statistics: stats.Result{
				Querier: stats.Querier{Store: stats.Store{Chunk: stats.Chunk{DecompressedBytes: shardABytes}}},
			},
		}},
		err: errors.New("shard B failed"),
	}}

	res, err := ev.Downstream(ctx, []DownstreamQuery{{}, {}}, nil)
	require.Error(t, err)
	require.Nil(t, res)
	require.Equal(t, int64(shardABytes), discardedWork.Result().Querier.Store.Chunk.DecompressedBytes)
}
