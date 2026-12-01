package distributor

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/grafana/dskit/ring"
	ring_client "github.com/grafana/dskit/ring/client"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/grafana/loki/v3/pkg/limits"
	limits_frontend_client "github.com/grafana/loki/v3/pkg/limits/frontend/client"
	"github.com/grafana/loki/v3/pkg/limits/proto"
)

// The ingestLimitsFrontendClient interface is used to mock calls in tests.
type ingestLimitsFrontendClient interface {
	ExceedsLimits(context.Context, *proto.ExceedsLimitsRequest) (*proto.ExceedsLimitsResponse, error)
	CheckLimitsAndShard(context.Context, *proto.CheckLimitsAndShardRequest) (*proto.CheckLimitsAndShardResponse, error)
}

// ingestLimitsFrontendRingClient uses the ring to discover ingest-limits-frontend
// instances and proxy requests to them.
type ingestLimitsFrontendRingClient struct {
	ring                ring.ReadRing
	pool                *ring_client.Pool
	shuffleShardEnabled bool
	shuffleShardSize    int
}

func newIngestLimitsFrontendRingClient(ring ring.ReadRing, pool *ring_client.Pool, shuffleShardEnabled bool, shuffleShardSize int) *ingestLimitsFrontendRingClient {
	return &ingestLimitsFrontendRingClient{
		ring:                ring,
		pool:                pool,
		shuffleShardEnabled: shuffleShardEnabled,
		shuffleShardSize:    shuffleShardSize,
	}
}

// Implements the [ingestLimitsFrontendClient] interface.
func (c *ingestLimitsFrontendRingClient) ExceedsLimits(ctx context.Context, req *proto.ExceedsLimitsRequest) (*proto.ExceedsLimitsResponse, error) {
	var (
		err  error
		resp *proto.ExceedsLimitsResponse
		// doExceedsLimitsFn is used as a closure to call [ExceedsLimits] and then
		// update the [resp] variable which we can then return to the caller.
		doExceedsLimitsFn = func(ctx context.Context, client proto.IngestLimitsFrontendClient) error {
			var clientErr error
			resp, clientErr = client.ExceedsLimits(ctx, req)
			return clientErr
		}
	)
	if c.shuffleShardEnabled {
		err = c.withTenantShuffleShard(ctx, req.Tenant, doExceedsLimitsFn)
	} else {
		err = c.withRandomShuffle(ctx, doExceedsLimitsFn)
	}
	return resp, err
}

// Implements the [ingestLimitsFrontendClient] interface.
func (c *ingestLimitsFrontendRingClient) CheckLimitsAndShard(ctx context.Context, req *proto.CheckLimitsAndShardRequest) (*proto.CheckLimitsAndShardResponse, error) {
	var (
		err                     error
		resp                    *proto.CheckLimitsAndShardResponse
		doCheckLimitsAndShardFn = func(ctx context.Context, client proto.IngestLimitsFrontendClient) error {
			var clientErr error
			resp, clientErr = client.CheckLimitsAndShard(ctx, req)
			return clientErr
		}
	)
	if c.shuffleShardEnabled {
		err = c.withTenantShuffleShard(ctx, req.Tenant, doCheckLimitsAndShardFn)
	} else {
		err = c.withRandomShuffle(ctx, doCheckLimitsAndShardFn)
	}
	return resp, err
}

// withTenantShuffleShard shuffle shards the tenant over [shuffleShardSize] frontends.
func (c *ingestLimitsFrontendRingClient) withTenantShuffleShard(ctx context.Context, tenant string, f func(ctx context.Context, client proto.IngestLimitsFrontendClient) error) error {
	subring := c.ring.ShuffleShard(tenant, c.shuffleShardSize)
	rs, err := subring.GetAllHealthy(limits_frontend_client.LimitsRead)
	if err != nil {
		return fmt.Errorf("failed to get limits-frontend instances from ring: %w", err)
	}
	if len(rs.Instances) == 0 {
		return errors.New("no healthy instances found")
	}
	// Randomly shuffle instances to evenly distribute requests amongst the shards.
	rand.Shuffle(len(rs.Instances), func(i, j int) {
		rs.Instances[i], rs.Instances[j] = rs.Instances[j], rs.Instances[i]
	})
	return c.walkInstances(ctx, rs.Instances, f)
}

// withRandomShuffle gets all healthy frontends in the ring, randomly shuffles
// them, and then calls f.
func (c *ingestLimitsFrontendRingClient) withRandomShuffle(ctx context.Context, f func(ctx context.Context, client proto.IngestLimitsFrontendClient) error) error {
	rs, err := c.ring.GetAllHealthy(limits_frontend_client.LimitsRead)
	if err != nil {
		return fmt.Errorf("failed to get limits-frontend instances from ring: %w", err)
	}
	if len(rs.Instances) == 0 {
		return errors.New("no healthy instances found")
	}
	// Randomly shuffle instances to evenly distribute requests.
	rand.Shuffle(len(rs.Instances), func(i, j int) {
		rs.Instances[i], rs.Instances[j] = rs.Instances[j], rs.Instances[i]
	})
	return c.walkInstances(ctx, rs.Instances, f)
}

func (c *ingestLimitsFrontendRingClient) walkInstances(ctx context.Context, instances []ring.InstanceDesc, f func(ctx context.Context, client proto.IngestLimitsFrontendClient) error) error {
	var lastErr error
	// Pass the instance to f. If it fails, failover to the next instance.
	// Repeat until there are no more instances.
	for _, instance := range instances {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		c, err := c.pool.GetClientFor(instance.Addr)
		if err != nil {
			lastErr = err
			continue
		}
		client := c.(proto.IngestLimitsFrontendClient)
		if err = f(ctx, client); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	return lastErr
}

// defaultEnforceLimitsBatchWindow is how long [ingestLimits.EnforceLimits]
// waits for more calls from the same tenant before sending them as a single
// request to the limits-frontend.
const defaultEnforceLimitsBatchWindow = 100 * time.Millisecond

// enforceLimitsResult is the outcome of an [enforceLimitsCall].
type enforceLimitsResult struct {
	// results contains only the results for the streams of the call.
	results []*proto.ExceedsLimitsResult
	err     error
}

// enforceLimitsCall is a single call to [ingestLimits.EnforceLimits] that is
// waiting to be sent as part of a batch.
type enforceLimitsCall struct {
	ctx     context.Context
	streams []KeyedStream
	// done receives exactly one result. It is buffered so the flusher never
	// blocks on callers that have gone away.
	done chan enforceLimitsResult
}

type ingestLimits struct {
	client         ingestLimitsFrontendClient
	requests       *prometheus.CounterVec
	requestsFailed *prometheus.CounterVec

	// batchWindow is how long to batch calls to EnforceLimits for a tenant.
	batchWindow time.Duration
	mtx         sync.Mutex
	// pending are the calls waiting to be flushed, keyed by tenant.
	pending map[string][]*enforceLimitsCall
}

func newIngestLimits(client ingestLimitsFrontendClient, r prometheus.Registerer) *ingestLimits {
	return &ingestLimits{
		client:      client,
		batchWindow: defaultEnforceLimitsBatchWindow,
		pending:     make(map[string][]*enforceLimitsCall),
		requests: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_distributor_ingest_limits_requests_total",
			Help: "The total number of requests.",
		}, []string{"operation"}),
		requestsFailed: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_distributor_ingest_limits_requests_failed_total",
			Help: "The total number of requests that failed.",
		}, []string{"operation"}),
	}
}

// EnforceLimits checks all streams against the per-tenant limits and returns
// two slices: one containing the streams that are accepted (within the per-tenant
// limits) and one containing the streams that are rejected. Any streams that
// could not have their limits checked are also accepted.
//
// Calls for the same tenant that arrive within the batch window are combined
// into a single request to the limits-frontend. The response is then split and
// each call receives only the results for its own streams.
func (l *ingestLimits) EnforceLimits(ctx context.Context, tenant string, streams []KeyedStream) ([]KeyedStream, []KeyedStream, error) {
	call := &enforceLimitsCall{
		ctx:     ctx,
		streams: streams,
		done:    make(chan enforceLimitsResult, 1),
	}
	l.enqueue(tenant, call)
	var res enforceLimitsResult
	select {
	case res = <-call.done:
	case <-ctx.Done():
		res.err = context.Cause(ctx)
	}
	if res.err != nil {
		return streams, []KeyedStream{}, res.err
	}
	// Fast path. No results means all streams were accepted and there were
	// no failures, so we can return the input streams.
	if len(res.results) == 0 {
		return streams, []KeyedStream{}, nil
	}
	// The results contain only streams from this call, so this map is no
	// larger than the call itself.
	reasons := make(map[uint64]uint32, len(res.results))
	for _, r := range res.results {
		reasons[r.StreamHash] = r.Reason
	}
	accepted := make([]KeyedStream, 0, len(streams))
	rejected := make([]KeyedStream, 0, len(streams))
	for _, s := range streams {
		reason, found := reasons[s.HashKeyNoShard]
		if !found || reason == uint32(limits.ReasonFailed) {
			accepted = append(accepted, s)
		} else {
			rejected = append(rejected, s)
		}
	}
	return accepted, rejected, nil
}

// enqueue adds the call to the tenant's pending batch. The first call for a
// tenant starts the batch window, after which the batch is flushed.
func (l *ingestLimits) enqueue(tenant string, call *enforceLimitsCall) {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	calls := l.pending[tenant]
	l.pending[tenant] = append(calls, call)
	if len(calls) == 0 {
		time.AfterFunc(l.batchWindow, func() { l.flush(tenant) })
	}
}

// flush sends all pending calls for the tenant as a single request and
// delivers to each call the results for its own streams.
func (l *ingestLimits) flush(tenant string) {
	l.mtx.Lock()
	calls := l.pending[tenant]
	delete(l.pending, tenant)
	l.mtx.Unlock()
	if len(calls) == 0 {
		return
	}
	// The request outlives any single caller, so it keeps the values of the
	// first call's context (such as tracing) but not its cancellation. It is
	// canceled once every caller has given up.
	ctx, cancel := context.WithCancel(context.WithoutCancel(calls[0].ctx))
	defer cancel()
	var remaining atomic.Int64
	remaining.Store(int64(len(calls)))
	for _, c := range calls {
		stop := context.AfterFunc(c.ctx, func() {
			if remaining.Add(-1) == 0 {
				cancel()
			}
		})
		defer stop()
	}
	req, err := newBatchedExceedsLimitsRequest(tenant, calls)
	if err != nil {
		for _, c := range calls {
			c.done <- enforceLimitsResult{err: err}
		}
		return
	}
	results, err := l.exceedsLimits(ctx, req)
	if err != nil {
		for _, c := range calls {
			c.done <- enforceLimitsResult{err: err}
		}
		return
	}
	// Streams with the same hash share the same result, regardless of which
	// call they came from.
	byHash := make(map[uint64]*proto.ExceedsLimitsResult, len(results))
	for _, r := range results {
		if _, ok := byHash[r.StreamHash]; !ok {
			byHash[r.StreamHash] = r
		}
	}
	for _, c := range calls {
		var callResults []*proto.ExceedsLimitsResult
		seen := make(map[uint64]struct{})
		for _, s := range c.streams {
			r, ok := byHash[s.HashKeyNoShard]
			if !ok {
				continue
			}
			if _, dup := seen[s.HashKeyNoShard]; dup {
				continue
			}
			seen[s.HashKeyNoShard] = struct{}{}
			callResults = append(callResults, r)
		}
		c.done <- enforceLimitsResult{results: callResults}
	}
}

// ExceedsLimits checks all streams against the per-tenant limits. It returns
// an error if the client failed to send the request or receive a response
// from the server. Any streams that could not have their limits checked
// and returned in the results with the reason "ReasonFailed".
func (l *ingestLimits) ExceedsLimits(ctx context.Context, tenant string, streams []KeyedStream) ([]*proto.ExceedsLimitsResult, error) {
	req, err := newExceedsLimitsRequest(tenant, streams)
	if err != nil {
		l.requests.WithLabelValues("ExceedsLimits").Inc()
		l.requestsFailed.WithLabelValues("ExceedsLimits").Inc()
		return nil, err
	}
	return l.exceedsLimits(ctx, req)
}

// exceedsLimits sends the request to the limits-frontend.
func (l *ingestLimits) exceedsLimits(ctx context.Context, req *proto.ExceedsLimitsRequest) ([]*proto.ExceedsLimitsResult, error) {
	l.requests.WithLabelValues("ExceedsLimits").Inc()
	resp, err := l.client.ExceedsLimits(ctx, req)
	if err != nil {
		l.requestsFailed.WithLabelValues("ExceedsLimits").Inc()
		return nil, err
	}
	return resp.Results, nil
}

// CheckLimitsAndShard asks the limits service for a shard count for each
// candidate stream. It returns a map from each candidate's pre-shard stream
// hash to its result. A candidate absent from the map, because the call
// failed or the frontend never got an answer for it, must be treated as
// accepted with one shard, never as rejected.
func (l *ingestLimits) CheckLimitsAndShard(ctx context.Context, tenant string, candidates []limitsServiceShardCandidate) (map[uint64]*proto.StreamShardResult, error) {
	l.requests.WithLabelValues("CheckLimitsAndShard").Inc()
	resp, err := l.client.CheckLimitsAndShard(ctx, newCheckLimitsAndShardRequest(tenant, candidates))
	if err != nil {
		l.requestsFailed.WithLabelValues("CheckLimitsAndShard").Inc()
		return nil, err
	}
	results := make(map[uint64]*proto.StreamShardResult, len(resp.Results))
	for _, r := range resp.Results {
		results[r.StreamHash] = r
	}
	return results, nil
}

func newCheckLimitsAndShardRequest(tenant string, candidates []limitsServiceShardCandidate) *proto.CheckLimitsAndShardRequest {
	streamMetadata := make([]*proto.StreamMetadata, 0, len(candidates))
	for _, c := range candidates {
		// Use the same expanded size as the rate store, including shared metadata per entry.
		streamMetadata = append(streamMetadata, &proto.StreamMetadata{
			StreamHash:      c.stream.Hash,
			TotalSize:       c.totalSize,
			IngestionPolicy: c.policy,
		})
	}
	return &proto.CheckLimitsAndShardRequest{
		Tenant:  tenant,
		Streams: streamMetadata,
	}
}

// newBatchedExceedsLimitsRequest combines the streams of all calls into one
// request with a single entry per stream hash. When the same hash appears more
// than once its sizes are summed, as all of its entries will be ingested.
func newBatchedExceedsLimitsRequest(tenant string, calls []*enforceLimitsCall) (*proto.ExceedsLimitsRequest, error) {
	var (
		metadata []*proto.StreamMetadata
		byHash   = make(map[uint64]*proto.StreamMetadata)
	)
	for _, c := range calls {
		req, err := newExceedsLimitsRequest(tenant, c.streams)
		if err != nil {
			return nil, err
		}
		for _, m := range req.Streams {
			if existing, ok := byHash[m.StreamHash]; ok {
				existing.TotalSize += m.TotalSize
				continue
			}
			byHash[m.StreamHash] = m
			metadata = append(metadata, m)
		}
	}
	return &proto.ExceedsLimitsRequest{Tenant: tenant, Streams: metadata}, nil
}

func newExceedsLimitsRequest(tenant string, streams []KeyedStream) (*proto.ExceedsLimitsRequest, error) {
	// The distributor sends the hashes of all streams in the request to the
	// limits-frontend. The limits-frontend is responsible for deciding if
	// the request would exceed the tenants limits, and if so, which streams
	// from the request caused it to exceed its limits.
	streamMetadata := make([]*proto.StreamMetadata, 0, len(streams))
	for _, stream := range streams {
		entriesSize, structuredMetadataSize := calculateStreamSizes(stream.Stream)
		streamMetadata = append(streamMetadata, &proto.StreamMetadata{
			StreamHash:      stream.HashKeyNoShard,
			TotalSize:       entriesSize + structuredMetadataSize,
			IngestionPolicy: stream.Policy,
		})
	}
	return &proto.ExceedsLimitsRequest{
		Tenant:  tenant,
		Streams: streamMetadata,
	}, nil
}
