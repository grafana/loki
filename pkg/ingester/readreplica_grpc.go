package ingester

import (
	"context"
	"errors"
	"fmt"

	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/prometheus/model/labels"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/model/metadata"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/plan"
	"github.com/grafana/loki/v3/pkg/util"
	server_util "github.com/grafana/loki/v3/pkg/util/server"
)

// The read replica serves the ingester query API from what it holds, never
// from the store: queriers read the store themselves.
var (
	_ logproto.QuerierServer    = (*ReadReplica)(nil)
	_ logproto.StreamDataServer = (*ReadReplica)(nil)
)

// Query returns the entries the read replica holds that match the request.
func (r *ReadReplica) Query(req *logproto.QueryRequest, queryServer logproto.Querier_QueryServer) error {
	_, ctx := stats.NewContext(queryServer.Context())
	_, ctx = metadata.NewContext(ctx)

	if req.Plan == nil {
		parsed, err := syntax.ParseLogSelector(req.Selector, true)
		if err != nil {
			return err
		}
		req.Plan = &plan.QueryPlan{AST: parsed}
	}
	inst, err := r.instanceFor(ctx)
	if err != nil {
		return err
	}
	it, err := inst.Query(ctx, logql.SelectLogParams{QueryRequest: req})
	if err != nil {
		return err
	}
	defer util.LogErrorWithContext(ctx, "closing iterator", it.Close)

	// sendBatches uses -1 for no limit.
	batchLimit := int32(req.Limit)
	if batchLimit == 0 {
		batchLimit = -1
	}
	return sendBatches(ctx, it, queryServer, batchLimit)
}

// QuerySample returns the samples the read replica holds that match the
// request, in the order it asks for.
func (r *ReadReplica) QuerySample(req *logproto.SampleQueryRequest, queryServer logproto.Querier_QuerySampleServer) error {
	_, ctx := stats.NewContext(queryServer.Context())
	_, ctx = metadata.NewContext(ctx)

	if req.Plan == nil {
		parsed, err := syntax.ParseSampleExpr(req.Selector)
		if err != nil {
			return err
		}
		req.Plan = &plan.QueryPlan{AST: parsed}
	}
	inst, err := r.instanceFor(ctx)
	if err != nil {
		return err
	}
	it, err := inst.QuerySample(ctx, logql.SelectSampleParams{SampleQueryRequest: req})
	if err != nil {
		return err
	}
	defer util.LogErrorWithContext(ctx, "closing iterator", it.Close)
	return sendSampleBatches(ctx, it, queryServer, req.Order)
}

// Label returns the label names or values of the streams the read replica
// holds.
func (r *ReadReplica) Label(ctx context.Context, req *logproto.LabelRequest) (*logproto.LabelResponse, error) {
	inst, err := r.instanceFor(ctx)
	if err != nil {
		return nil, err
	}
	var matchers []*labels.Matcher
	if req.Query != "" {
		matchers, err = syntax.ParseMatchers(req.Query, true)
		if err != nil {
			return nil, err
		}
	}
	return inst.Label(ctx, req, matchers...)
}

// Series returns the streams the read replica holds that match the request.
func (r *ReadReplica) Series(ctx context.Context, req *logproto.SeriesRequest) (*logproto.SeriesResponse, error) {
	inst, err := r.instanceFor(ctx)
	if err != nil {
		return nil, server_util.ClientGrpcStatusAndError(err)
	}
	resp, err := inst.Series(ctx, req)
	return resp, server_util.ClientGrpcStatusAndError(err)
}

// GetStats returns the stats of the chunks the read replica holds in memory.
// Like an ingester, which counts only the chunks it hasn't flushed, it leaves
// out the chunks it moved to disk, so it undercounts the chunks that queriers
// can't see in the store yet.
func (r *ReadReplica) GetStats(ctx context.Context, req *logproto.IndexStatsRequest) (*logproto.IndexStatsResponse, error) {
	inst, err := r.instanceFor(ctx)
	if err != nil {
		return nil, err
	}
	return inst.GetStats(ctx, req)
}

// GetVolume returns the volume of the chunks the read replica holds in
// memory, see GetStats.
func (r *ReadReplica) GetVolume(ctx context.Context, req *logproto.VolumeRequest) (*logproto.VolumeResponse, error) {
	inst, err := r.instanceFor(ctx)
	if err != nil {
		return nil, err
	}
	return inst.GetVolume(ctx, req)
}

// GetChunkIDs always returns no chunk IDs. Queriers ask for them only to
// read the chunks from the store, which the read replica never writes to,
// and fail the query on an error.
func (r *ReadReplica) GetChunkIDs(context.Context, *logproto.GetChunkIDsRequest) (*logproto.GetChunkIDsResponse, error) {
	// No chunk IDs is right only once the replica holds the queriers'
	// ingester lookback.
	if err := r.checkServing(); err != nil {
		return nil, err
	}
	return &logproto.GetChunkIDsResponse{}, nil
}

// GetDetectedFields isn't served by read replicas. Queriers don't ask
// ingesters for it.
func (r *ReadReplica) GetDetectedFields(context.Context, *logproto.DetectedFieldsRequest) (*logproto.DetectedFieldsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "read replicas don't serve detected fields")
}

// GetDetectedLabels returns the labels and values of the streams the read
// replica holds.
func (r *ReadReplica) GetDetectedLabels(ctx context.Context, req *logproto.DetectedLabelsRequest) (*logproto.LabelToValuesResponse, error) {
	inst, err := r.instanceFor(ctx)
	if err != nil {
		return nil, server_util.ClientGrpcStatusAndError(err)
	}
	var matchers []*labels.Matcher
	if req.Query != "" {
		matchers, err = syntax.ParseMatchers(req.Query, true)
		if err != nil {
			return nil, server_util.ClientGrpcStatusAndError(err)
		}
	}
	labelMap, err := inst.LabelsWithValues(ctx, req.Start, matchers...)
	if err != nil {
		return nil, server_util.ClientGrpcStatusAndError(err)
	}
	result := make(map[string]*logproto.UniqueLabelValues, len(labelMap))
	for label, values := range labelMap {
		uniqueValues := make([]string, 0, len(values))
		for v := range values {
			uniqueValues = append(uniqueValues, v)
		}
		result[label] = &logproto.UniqueLabelValues{Values: uniqueValues}
	}
	return &logproto.LabelToValuesResponse{Labels: result}, nil
}

// Tail streams the entries the read replica consumes from now on that match
// the request.
func (r *ReadReplica) Tail(req *logproto.TailRequest, queryServer logproto.Querier_TailServer) error {
	return server_util.ClientGrpcStatusAndError(r.tail(req, queryServer))
}

func (r *ReadReplica) tail(req *logproto.TailRequest, queryServer logproto.Querier_TailServer) error {
	select {
	case <-r.tailersQuit:
		return errors.New("the read replica is stopping")
	default:
	}

	if req.Plan == nil {
		parsed, err := syntax.ParseLogSelector(req.Query, true)
		if err != nil {
			return err
		}
		req.Plan = &plan.QueryPlan{AST: parsed}
	}
	inst, err := r.instanceFor(queryServer.Context())
	if err != nil {
		return err
	}
	expr, ok := req.Plan.AST.(syntax.LogSelectorExpr)
	if !ok {
		return fmt.Errorf("unsupported query expression: want (LogSelectorExpr), got (%T)", req.Plan.AST)
	}
	tailer, err := newTailer(inst.instanceID, expr, queryServer, r.ingesterCfg.MaxDroppedStreams)
	if err != nil {
		return err
	}
	if err := inst.addNewTailer(queryServer.Context(), tailer); err != nil {
		return err
	}
	tailer.loop()
	return nil
}

// TailersCount returns how many tail requests of the tenant are open.
func (r *ReadReplica) TailersCount(ctx context.Context, _ *logproto.TailersCountRequest) (*logproto.TailersCountResponse, error) {
	tenantID, err := tenant.TenantID(ctx)
	if err != nil {
		return nil, server_util.ClientGrpcStatusAndError(err)
	}
	resp := &logproto.TailersCountResponse{}
	if inst, ok := r.getInstance(tenantID); ok {
		resp.Count = inst.openTailersCount()
	}
	return resp, nil
}

// GetStreamRates returns the rates of the streams the read replica consumes,
// which distributors ask every member of the ingesters' ring for.
func (r *ReadReplica) GetStreamRates(context.Context, *logproto.StreamRatesRequest) (*logproto.StreamRatesResponse, error) {
	allRates := r.streamRateCalculator.Rates()
	rates := make([]*logproto.StreamRate, len(allRates))
	for i := range allRates {
		rates[i] = &allRates[i]
	}
	return &logproto.StreamRatesResponse{StreamRates: rates}, nil
}

// errNotServing answers the queries a read replica in the rings gets before
// it caught up with its partition, or after it stopped. It's a server error,
// so queriers ask another zone for the partition.
var errNotServing = status.Error(codes.Unavailable, "the read replica isn't serving: it's catching up with its partition, or it stopped")

// errBehindAfterDiskFull answers the queries a read replica in the rings gets
// while its disk is full, which pauses its consumption, and until it caught
// up afterwards. Queriers then ask another zone.
var errBehindAfterDiskFull = status.Error(codes.Unavailable, "the read replica isn't serving: its disk was full, so it fell behind its partition")

// checkServing returns errNotServing unless the replica caught up with its
// partition and hasn't stopped, if it's in the rings. The replica joins them
// only once it caught up, but after a crash its previous run's entries can
// route queries to it until they time out. It returns errBehindAfterDiskFull
// while a full disk pauses consumption, and until the replica caught up
// afterwards. With the rings off, nothing routes queries to the replica.
func (r *ReadReplica) checkServing() error {
	if !r.cfg.Ring.Enabled {
		return nil
	}
	switch r.State() {
	case services.Running, services.Stopping:
	default:
		return errNotServing
	}
	if r.diskFull.Load() || r.behindAfterDiskFull.Load() {
		return errBehindAfterDiskFull
	}
	return nil
}

// instanceFor returns the instance of the request's tenant, once the replica
// can answer queries.
func (r *ReadReplica) instanceFor(ctx context.Context) (*instance, error) {
	if err := r.checkServing(); err != nil {
		return nil, err
	}
	tenantID, err := tenant.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	return r.getOrCreateInstance(tenantID)
}
