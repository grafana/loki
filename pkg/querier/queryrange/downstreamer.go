package queryrange

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/grafana/dskit/concurrency"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/grafana/loki/v3/pkg/logql"
	logqlmodel "github.com/grafana/loki/v3/pkg/logql/model"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
)

const (
	DefaultDownstreamConcurrency = 128
)

type DownstreamHandler struct {
	limits Limits
	next   queryrangebase.Handler

	splitAlign bool
}

func ParamsToLokiRequest(params logql.Params) queryrangebase.Request {
	if logql.GetRangeType(params) == logql.InstantType {
		return &LokiInstantRequest{
			Query:     params.QueryString(),
			Limit:     params.Limit(),
			TimeTs:    params.Start(),
			Direction: params.Direction(),
			Path:      "/loki/api/v1/query", // TODO(owen-d): make this derivable
			Shards:    params.Shards(),
			Plan: &plan.QueryPlan{
				AST: params.GetExpression(),
			},
			StoreChunks:    params.GetStoreChunks(),
			HintRanges:     params.GetHintRanges(),
			CachingOptions: params.CachingOptions(),
		}
	}
	return &LokiRequest{
		Query:     params.QueryString(),
		Limit:     params.Limit(),
		Step:      params.Step().Milliseconds(),
		Interval:  params.Interval().Milliseconds(),
		StartTs:   params.Start(),
		EndTs:     params.End(),
		Direction: params.Direction(),
		Path:      "/loki/api/v1/query_range", // TODO(owen-d): make this derivable
		Shards:    params.Shards(),
		Plan: &plan.QueryPlan{
			AST: params.GetExpression(),
		},
		StoreChunks:    params.GetStoreChunks(),
		HintRanges:     params.GetHintRanges(),
		CachingOptions: params.CachingOptions(),
	}
}

// Note: After the introduction of the LimitedRoundTripper,
// bounding concurrency in the downstreamer is mostly redundant
// The reason we don't remove it is to prevent malicious queries
// from creating an unreasonably large number of goroutines, such as
// the case of a query like `a / a / a / a / a ..etc`, which could try
// to shard each leg, quickly dispatching an unreasonable number of goroutines.
// In the future, it's probably better to replace this with a channel based API
// so we don't have to do all this ugly edge case handling/accounting
func (h DownstreamHandler) Downstreamer(ctx context.Context) logql.Downstreamer {
	p := DefaultDownstreamConcurrency

	// We may increase parallelism above the default,
	// ensure we don't end up bottlenecking here.
	if user, err := tenant.TenantID(ctx); err == nil {
		if x := h.limits.MaxQueryParallelism(ctx, user); x > 0 {
			p = x
		}
	}

	locks := make(chan struct{}, p)
	for i := 0; i < p; i++ {
		locks <- struct{}{}
	}
	return &instance{
		parallelism: p,
		locks:       locks,
		handler:     h.next,
		splitAlign:  h.splitAlign,
	}
}

// instance is an intermediate struct for controlling concurrency across a single query
type instance struct {
	parallelism int
	locks       chan struct{}
	handler     queryrangebase.Handler

	splitAlign bool
}

// withoutOffset returns the given query string with offsets removed and timestamp adjusted accordingly. If no offset is present in original query, it will be returned as is.
func withoutOffset(query logql.DownstreamQuery) (string, time.Time, time.Time) {
	expr := query.Params.GetExpression()

	var (
		newStart = query.Params.Start()
		newEnd   = query.Params.End()
	)
	expr.Walk(func(e syntax.Expr) bool {
		switch rng := e.(type) {
		case *syntax.RangeAggregationExpr:
			off := rng.Left.Offset

			if off != 0 {
				rng.Left.Offset = 0 // remove offset

				// adjust start and end time
				newEnd = newEnd.Add(-off)
				newStart = newStart.Add(-off)

			}
		}
		return true
	})
	return expr.String(), newStart, newEnd
}

func (in instance) Downstream(ctx context.Context, queries []logql.DownstreamQuery, acc logql.Accumulator) ([]logqlmodel.Result, error) {
	return in.For(ctx, queries, acc, func(ctx context.Context, qry logql.DownstreamQuery) (logqlmodel.Result, error) {
		var req queryrangebase.Request
		if in.splitAlign {
			qs, newStart, newEnd := withoutOffset(qry)
			req = ParamsToLokiRequest(qry.Params).WithQuery(qs).WithStartEnd(newStart, newEnd)
		} else {
			req = ParamsToLokiRequest(qry.Params).WithQuery(qry.Params.GetExpression().String())
		}
		ctx, sp := tracer.Start(ctx, "DownstreamHandler.instance", trace.WithAttributes(
			attribute.String("shards", fmt.Sprintf("%+v", qry.Params.Shards())),
			attribute.String("query", req.GetQuery()),
			attribute.String("start", req.GetStart().String()),
			attribute.String("end", req.GetEnd().String()),
			attribute.Int64("step", req.GetStep()),
			attribute.String("handler", reflect.TypeOf(in.handler).String()),
			attribute.String("engine", "downstream"),
		))
		defer sp.End()

		res, err := in.handler.Do(ctx, req)
		if err != nil {
			return logqlmodel.Result{}, err
		}
		return ResponseToResult(res)
	})
}

// For runs a function against a list of queries, collecting the results or returning an error. The indices are preserved such that input[i] maps to output[i].
func (in instance) For(
	ctx context.Context,
	queries []logql.DownstreamQuery,
	acc logql.Accumulator,
	fn func(context.Context, logql.DownstreamQuery) (logqlmodel.Result, error),
) ([]logqlmodel.Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	discardedUsage := &discardedResponseStats[int]{}
	defer func() {
		cancel()
		uncollectedStats, hasUncollectedStats := discardedUsage.finalize()
		if hasUncollectedStats {
			// DownstreamEvaluator records the statistics returned by acc.Result().
			// Add only responses that were never passed to acc.Accumulate here.
			stats.JoinDiscardedWork(ctx, uncollectedStats)
		}
	}()

	ch := make(chan logql.Resp)

	// ForEachJob blocks until all are done. However, we want to process the
	// results as they come in. That's why we start everything in another
	// gorouting.
	go func() {
		err := concurrency.ForEachJob(ctx, len(queries), in.parallelism, func(ctx context.Context, i int) error {
			res, err := fn(ctx, queries[i])
			if err != nil {
				return err
			}
			// Retain usage before delivery: a sibling failure or cancellation can
			// discard this completed result before it reaches the accumulator.
			responseStats := res.Statistics
			// Match the accumulators: default to one shard only if no count was
			// supplied. Preserve existing counts so the number of accounted shards
			// does not depend on whether this result reaches the accumulator.
			if responseStats.Summary.Shards == 0 {
				responseStats.Summary.Shards = 1
			}
			discardedUsage.recordStatistics(i, responseStats)
			response := logql.Resp{
				I:   i,
				Res: res,
			}

			// Feed the result into the channel unless the work has completed.
			select {
			case <-ctx.Done():
			case ch <- response:
			}
			return nil
		})
		if err != nil {
			// Send the error unless the context has been canceled and the
			// reader has already exited. Without this select, a canceled
			// context causes this goroutine to block on the channel send
			// forever, leaking the goroutine.
			select {
			case ch <- logql.Resp{
				I:   -1,
				Err: err,
			}:
			case <-ctx.Done():
			}
		}
		close(ch)
	}()

	var err error
	for {
		select {
		case <-ctx.Done():
			// Report the cancellation cause so a real failure wins over a generic cancellation.
			return acc.Result(), context.Cause(ctx)
		case resp, ok := <-ch:
			if !ok {
				// Channel closed, we're done
				return acc.Result(), err
			}
			if err != nil {
				continue
			}
			if resp.Err != nil {
				err = resp.Err
				continue
			}
			err = acc.Accumulate(ctx, resp.Res, resp.I)
			// Accumulate retains the statistics even when it returns an error.
			// Remove them from the tracker to avoid counting them again. Responses
			// skipped by the error check above stay in the tracker until finalization.
			discardedUsage.markResponseCollected(resp.I)
		}
	}
}

// convert to matrix
func sampleStreamToMatrix(streams []queryrangebase.SampleStream) parser.Value {
	xs := make(promql.Matrix, 0, len(streams))
	for _, stream := range streams {
		x := promql.Series{}
		lblsBuilder := labels.NewScratchBuilder(len(stream.Labels))
		for _, l := range stream.Labels {
			lblsBuilder.Add(l.Name, l.Value)
		}
		x.Metric = lblsBuilder.Labels()

		x.Floats = make([]promql.FPoint, 0, len(stream.Samples))
		for _, sample := range stream.Samples {
			x.Floats = append(x.Floats, promql.FPoint{
				T: sample.TimestampMs,
				F: sample.Value,
			})
		}

		xs = append(xs, x)
	}
	return xs
}

func sampleStreamToVector(streams []queryrangebase.SampleStream) parser.Value {
	xs := make(promql.Vector, 0, len(streams))
	for _, stream := range streams {
		x := promql.Sample{}
		lblsBuilder := labels.NewScratchBuilder(len(stream.Labels))
		for _, l := range stream.Labels {
			lblsBuilder.Add(l.Name, l.Value)
		}
		x.Metric = lblsBuilder.Labels()

		x.T = stream.Samples[0].TimestampMs
		x.F = stream.Samples[0].Value

		xs = append(xs, x)
	}
	return xs
}
