package distributor

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/grafana/dskit/ring"
	ring_client "github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/grafana/loki/v3/pkg/limits"
	limits_frontend_client "github.com/grafana/loki/v3/pkg/limits/frontend/client"
	"github.com/grafana/loki/v3/pkg/limits/proto"
)

// The ingestLimitsFrontendClient interface is used to mock calls in tests.
type ingestLimitsFrontendClient interface {
	ExceedsLimits(context.Context, *proto.ExceedsLimitsRequest) (*proto.ExceedsLimitsResponse, error)
}

// ingestLimitsFrontendRingClient uses the ring to discover ingest-limits-frontend
// instances and proxy requests to them.
type ingestLimitsFrontendRingClient struct {
	ring                ring.ReadRing
	pool                *ring_client.Pool
	shuffleShardEnabled bool
	shuffleShardSize    int

	// requestTimeout is the amount of time to wait before failing over to another
	// frontend. If zero then there is no timeout other than the caller's context.
	requestTimeout time.Duration
	requests       prometheus.Counter
	requestsFailed prometheus.Counter

	// maxRetries is the maximum number of other frontends a failed request is
	// retried against, so a request makes at most maxRetries+1 attempts.
	// If zero then it retries until all frontends are exhausted.
	maxRetries int
	retries    prometheus.Counter

	// shuffle is a [rand.Shuffle] which can be replaced in tests.
	shuffle func(n int, swap func(i, j int))
}

func newIngestLimitsFrontendRingClient(ring ring.ReadRing, pool *ring_client.Pool, shuffleShardEnabled bool, shuffleShardSize int, requestTimeout time.Duration, maxRetries int, r prometheus.Registerer) *ingestLimitsFrontendRingClient {
	return &ingestLimitsFrontendRingClient{
		ring:                ring,
		pool:                pool,
		shuffleShardEnabled: shuffleShardEnabled,
		shuffleShardSize:    shuffleShardSize,
		requestTimeout:      requestTimeout,
		maxRetries:          maxRetries,
		shuffle:             rand.Shuffle,
		requests: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_distributor_ingest_limits_requests_total",
			Help: "The total number of requests.",
		}),
		requestsFailed: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_distributor_ingest_limits_requests_failed_total",
			Help: "The total number of requests that failed.",
		}),
		retries: promauto.With(r).NewCounter(prometheus.CounterOpts{
			Name: "loki_distributor_ingest_limits_retries_total",
			Help: "The total number of requests retried.",
		}),
	}
}

// Implements the [ingestLimitsFrontendClient] interface.
func (c *ingestLimitsFrontendRingClient) ExceedsLimits(ctx context.Context, req *proto.ExceedsLimitsRequest) (*proto.ExceedsLimitsResponse, error) {
	var (
		err  error
		resp *proto.ExceedsLimitsResponse
	)
	// doExceedsLimitsFn is used as a closure to call [ExceedsLimits] and then
	// update the [resp] variable which we can then return to the caller.
	doExceedsLimitsFn := func(ctx context.Context, client proto.IngestLimitsFrontendClient) error {
		var clientErr error
		resp, clientErr = client.ExceedsLimits(ctx, req)
		return clientErr
	}
	if c.shuffleShardEnabled {
		err = c.withTenantShuffleShard(ctx, req.Tenant, doExceedsLimitsFn)
	} else {
		err = c.withRandomShuffle(ctx, doExceedsLimitsFn)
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
	c.shuffle(len(rs.Instances), func(i, j int) {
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
	c.shuffle(len(rs.Instances), func(i, j int) {
		rs.Instances[i], rs.Instances[j] = rs.Instances[j], rs.Instances[i]
	})
	return c.walkInstances(ctx, rs.Instances, f)
}

// walkInstances calls f with each instance in turn until one succeeds. If f
// fails, or takes longer than the request timeout, it fails over to the next
// instance. It gives up when there are no more instances, or after maxRetries
// retries.
func (c *ingestLimitsFrontendRingClient) walkInstances(ctx context.Context, instances []ring.InstanceDesc, f func(ctx context.Context, client proto.IngestLimitsFrontendClient) error) error {
	var lastErr error
	// Pass the instance to f. If it fails, failover to the next instance.
	// Repeat until there are no more instances.
	for i, instance := range instances {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if c.maxRetries >= 0 && i > c.maxRetries {
			return fmt.Errorf("max retries exceeded: %d", c.maxRetries)
		}
		c.requests.Inc()
		if i > 0 {
			c.retries.Inc()
		}
		if err := c.attemptInstance(ctx, instance, f); err != nil {
			c.requestsFailed.Inc()
			lastErr = err
			continue
		}
		return nil
	}
	return lastErr
}

// attemptInstance calls f with the client, bounded by requestTimeout.
func (c *ingestLimitsFrontendRingClient) attemptInstance(ctx context.Context, instance ring.InstanceDesc, f func(ctx context.Context, client proto.IngestLimitsFrontendClient) error) error {
	pc, err := c.pool.GetClientFor(instance.Addr)
	if err != nil {
		return err
	}
	client := pc.(proto.IngestLimitsFrontendClient)
	if c.requestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.requestTimeout)
		defer cancel()
	}
	return f(ctx, client)
}

// exceedsLimitsBatch collects the streams of the callers for a tenant so they
// can be sent to the limits service in one request.
//
// The first caller creates the batch and starts a timer that calls doBatch,
// in its own goroutine, once the batch interval has elapsed. Until the batch
// is closed, every other caller for the tenant adds its streams
// to the batch and increments callers. Each caller then waits for done to be
// closed, or for its own context to be canceled, in which case it decrements
// callers.
//
// Then one of two things happens:
//
//  1. All callers left before the interval elapsed. The last caller to leave
//     set closed to true, removed the batch from the map and stopped the
//     timer, so doBatch does not run and done is never closed, as no one is
//     waiting for it. If the timer has fired, doBatch still runs, finds
//     the batch closed, sets err and closes done without sending.
//  2. Otherwise doBatch sets closed to true and removes the batch from the map,
//     so no more callers can join it, and sends the request. It sets results
//     and err from the response and then closes done, which wakes the callers
//     still waiting. A caller that leaves after this point has no effect on
//     the request, which runs to completion.
//
// All fields are protected by batchesMtx, except for results and err. These are
// written by doBatch before it closes done and must not be read until done is
// closed, so closing done is what makes them safe to read without the mutex.
type exceedsLimitsBatch struct {
	tenant string
	// streams contains the metadata of the streams of all callers. Nothing is
	// deduplicated, this happens later when the batch is sent. It holds
	// copies, not the streams of the callers, so the batch never reads the
	// entries of a caller that has left.
	streams []proto.StreamMetadata
	// callers is the total number of callers still waiting for the batch.
	// It is incremented when a caller is added to the batch and decremented
	// when a caller aborts (i.e. its context was canceled). If callers
	// reaches 0 then the entire batch is abandoned.
	callers int
	// closed is true once the batch has been removed from the map of batches,
	// after which no more callers can join it. A batch is closed for one of two
	// reasons: doBatch closed it to send it, or the last caller aborted and
	// closed it to abandon it, in which case callers is zero. As doBatch runs
	// once per batch, if it finds the batch closed when the timer elapses then
	// it was abandoned.
	closed bool
	// timer calls doBatch when the batch interval elapses. It is set when the
	// batch is created and stopped by the last caller to leave.
	timer *time.Timer
	// results and err must not be read until done is closed.
	results []*proto.ExceedsLimitsResult
	err     error
	done    chan struct{}
}

type ingestLimits struct {
	client      ingestLimitsFrontendClient
	calls       *prometheus.CounterVec
	callsFailed *prometheus.CounterVec
	// batchingEnabled is true if concurrent calls for the same tenant are sent
	// as one request. If false, each call sends its own request.
	batchingEnabled bool
	// batchInterval is how long a batch waits for more callers.
	batchInterval time.Duration
	// batchRequestTimeout bounds the ExceedsLimits request sent for a batch,
	// in addition to the batch interval. The request is not tied to the
	// context of any one caller, as the results are shared between callers.
	batchRequestTimeout time.Duration
	batchesMtx          sync.Mutex
	batches             map[string]*exceedsLimitsBatch
}

// If batchingEnabled is true, calls to EnforceLimits for the same tenant within
// batchInterval of each other are sent as one request, and each request is given
// batchRequestTimeout to complete. If batchingEnabled is false, batchInterval and
// batchRequestTimeout are unused.
func newIngestLimits(client ingestLimitsFrontendClient, batchingEnabled bool, batchInterval, batchRequestTimeout time.Duration, r prometheus.Registerer) *ingestLimits {
	return &ingestLimits{
		client:              client,
		batchingEnabled:     batchingEnabled,
		batchInterval:       batchInterval,
		batchRequestTimeout: batchRequestTimeout,
		batches:             make(map[string]*exceedsLimitsBatch),
		calls: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_distributor_ingest_limits_calls_total",
			Help: "The total number of calls.",
		}, []string{"operation"}),
		callsFailed: promauto.With(r).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_distributor_ingest_limits_calls_failed_total",
			Help: "The total number of calls that failed.",
		}, []string{"operation"}),
	}
}

// EnforceLimits checks all streams against the per-tenant limits and returns
// two slices that together hold every stream, in input order: one containing
// the streams that are accepted (within the per-tenant limits) and one
// containing the streams that are rejected. A stream is rejected only for
// limits.ReasonMaxStreams, the one reason the limits service rejects a stream
// for. Any other reason, such as limits.ReasonFailed for a stream that could
// not have its limits checked, or a reason this distributor does not know,
// accepts the stream: the limits fail open.
func (l *ingestLimits) EnforceLimits(ctx context.Context, tenant string, streams []KeyedStream) ([]KeyedStream, []KeyedStream, error) {
	results, err := l.ExceedsLimits(ctx, tenant, streams)
	if err != nil {
		return streams, []KeyedStream{}, err
	}
	// Fast path. No results means all streams were accepted and there were
	// no failures, so we can return the input streams.
	if len(results) == 0 {
		return streams, []KeyedStream{}, nil
	}
	// We can do this without allocation if needed, but doing so will modify
	// the original backing array. See "Filtering without allocation" from
	// https://go.dev/wiki/SliceTricks.
	accepted := make([]KeyedStream, 0, len(streams))
	rejected := make([]KeyedStream, 0, len(streams))
	for _, s := range streams {
		// Check each stream to see if it failed.
		// TODO(grobinson): We have an O(N*M) loop here. Need to benchmark if
		// its faster to do this or if we should create a map instead.
		var (
			found  bool
			reason uint32
		)
		for _, res := range results {
			if res.StreamHash == s.HashKeyNoShard {
				found = true
				reason = res.Reason
				break
			}
		}
		if found && reason == uint32(limits.ReasonMaxStreams) {
			rejected = append(rejected, s)
		} else {
			accepted = append(accepted, s)
		}
	}
	return accepted, rejected, nil
}

// ExceedsLimits checks all streams against the per-tenant limits. If batching
// is enabled, the streams are sent to the limits service together with the
// streams of other calls for the same tenant, but only the results for the
// streams passed in are returned.
func (l *ingestLimits) ExceedsLimits(ctx context.Context, tenant string, streams []KeyedStream) ([]*proto.ExceedsLimitsResult, error) {
	metadata := newStreamMetadata(streams)
	if l.batchingEnabled {
		return l.exceedsLimitsBatched(ctx, tenant, metadata)
	}
	return l.exceedsLimits(ctx, tenant, metadata)
}

// exceedsLimits sends the streams to the limits service. It returns an error
// if the client failed to send the request or receive a response from the
// server. Any streams that could not have their limits checked and returned in
// the results with the reason "ReasonFailed".
func (l *ingestLimits) exceedsLimits(ctx context.Context, tenant string, streams []proto.StreamMetadata) ([]*proto.ExceedsLimitsResult, error) {
	l.calls.WithLabelValues("ExceedsLimits").Inc()
	req, err := newExceedsLimitsRequest(tenant, streams)
	if err != nil {
		l.callsFailed.WithLabelValues("ExceedsLimits").Inc()
		return nil, err
	}
	resp, err := l.client.ExceedsLimits(ctx, req)
	if err != nil {
		l.callsFailed.WithLabelValues("ExceedsLimits").Inc()
		return nil, err
	}
	return resp.Results, nil
}

// exceedsLimitsBatched adds the streams to the next batch for the tenant,
// and returns the results for the streams of the caller. The results for the
// streams of other callers in the batch are not returned.
//
// A new goroutine is spawned for each batch: it waits for the batch interval,
// sends the request, and wakes the callers. Callers can abandon their call at
// any time. When the last caller leaves, the entire batch is abandoned.
func (l *ingestLimits) exceedsLimitsBatched(ctx context.Context, tenant string, streams []proto.StreamMetadata) ([]*proto.ExceedsLimitsResult, error) {
	b := l.nextBatch(tenant, streams)
	select {
	case <-b.done:
		if b.err != nil {
			return nil, b.err
		}
		return resultsForStreams(b.results, streams), nil
	case <-ctx.Done():
		l.batchCallerCanceled(b)
		return nil, context.Cause(ctx)
	}
}

// nextBatch adds the streams to the next batch for the tenant and registers
// itself as a caller. If no batch exists, it creates one and spawns the
// goroutine that sends it.
func (l *ingestLimits) nextBatch(tenant string, streams []proto.StreamMetadata) *exceedsLimitsBatch {
	l.batchesMtx.Lock()
	defer l.batchesMtx.Unlock()
	b, ok := l.batches[tenant]
	if !ok {
		b = &exceedsLimitsBatch{
			tenant: tenant,
			done:   make(chan struct{}),
		}
		l.batches[tenant] = b
		// doBatch takes batchesMtx before it reads anything, so it cannot
		// observe the batch until we release the lock, by which time timer is
		// set.
		b.timer = time.AfterFunc(l.batchInterval, func() { l.doBatch(b) })
	}
	b.streams = append(b.streams, streams...)
	b.callers++
	return b
}

// batchCallerCanceled removes a caller whose context was canceled from the
// batch. If it was the last caller, the batch is abandoned.
func (l *ingestLimits) batchCallerCanceled(b *exceedsLimitsBatch) {
	l.batchesMtx.Lock()
	defer l.batchesMtx.Unlock()
	b.callers--
	if b.callers == 0 && !b.closed {
		// This is the last caller and the batch is still open, so no one is
		// waiting for it and doBatch has not sent it. Close it and remove it
		// from the map so no one else can join it, and stop the timer so
		// doBatch does not run. If the timer already fired, Stop returns false
		// and doBatch runs, but it finds the batch closed and exits without
		// sending.
		//
		// If the batch is already closed we must not remove anything from
		// the map. doBatch closed it to send it, and by now the map can hold
		// a newer batch for the same tenant, which is not ours to delete.
		b.closed = true
		delete(l.batches, b.tenant)
		b.timer.Stop()
	}
}

// resultsForStreams returns the results for the streams, dropping the results
// for the streams of other callers.
func resultsForStreams(results []*proto.ExceedsLimitsResult, streams []proto.StreamMetadata) []*proto.ExceedsLimitsResult {
	if len(results) == 0 {
		return nil
	}
	hashes := make(map[uint64]struct{}, len(streams))
	for _, s := range streams {
		hashes[s.StreamHash] = struct{}{}
	}
	filtered := make([]*proto.ExceedsLimitsResult, 0, len(results))
	for _, res := range results {
		if _, ok := hashes[res.StreamHash]; ok {
			filtered = append(filtered, res)
		}
	}
	return filtered
}

// doBatch is called when the batch interval elapses. It closes the batch,
// sends the request, and publishes the results to all callers. The batch is
// not sent if its last caller left before the interval elapsed. Once the request has been
// sent, it runs to completion or until the request timeout, even if all
// callers leave.
func (l *ingestLimits) doBatch(b *exceedsLimitsBatch) {
	defer close(b.done)
	// Close the batch. Once removed, no more callers can join it.
	l.batchesMtx.Lock()
	if b.closed {
		// The last caller left, and removed the batch when it did.
		l.batchesMtx.Unlock()
		b.err = context.Canceled
		return
	}
	b.closed = true
	delete(l.batches, b.tenant)
	streams := b.streams
	l.batchesMtx.Unlock()
	// The batch is closed, so its streams are no longer modified. The context
	// is not derived from the context of any caller, so it does not carry the
	// org ID that the client sends to the limits service.
	ctx, cancel := context.WithTimeout(
		user.InjectOrgID(context.Background(), b.tenant),
		l.batchRequestTimeout,
	)
	defer cancel()
	b.results, b.err = l.exceedsLimits(ctx, b.tenant, streams)
}

// newStreamMetadata returns the metadata for each stream, in order. Streams are
// not deduplicated.
func newStreamMetadata(streams []KeyedStream) []proto.StreamMetadata {
	metadata := make([]proto.StreamMetadata, 0, len(streams))
	for _, stream := range streams {
		entriesSize, structuredMetadataSize := calculateStreamSizes(stream.Stream)
		metadata = append(metadata, proto.StreamMetadata{
			StreamHash:      stream.HashKeyNoShard,
			TotalSize:       entriesSize + structuredMetadataSize,
			IngestionPolicy: stream.Policy,
		})
	}
	return metadata
}

// newExceedsLimitsRequest returns the request for the streams. The same stream
// can appear more than once, such as when the streams of a batch of requests
// are sent together. It is sent once, with the sizes added together as all of
// them are being ingested, and with the policy of its first occurrence. The
// streams are in the order of their first occurrence.
//
// The streams are copied into one backing slice, which the request points
// into, instead of allocating each one.
func newExceedsLimitsRequest(tenant string, streams []proto.StreamMetadata) (*proto.ExceedsLimitsRequest, error) {
	// The backing slice must never grow, or the pointers would point at the old
	// slice. Its capacity is len(streams), so it should not.
	//
	// This trades lots of small allocations, one per unique stream, for 3 larger
	// allocations.
	backing := make([]proto.StreamMetadata, 0, len(streams))
	index := make(map[uint64]int, len(streams))
	for _, stream := range streams {
		if i, ok := index[stream.StreamHash]; ok {
			backing[i].TotalSize += stream.TotalSize
			continue
		}
		index[stream.StreamHash] = len(backing)
		backing = append(backing, stream)
	}
	tmp := make([]*proto.StreamMetadata, len(backing))
	for i := range backing {
		tmp[i] = &backing[i]
	}
	return &proto.ExceedsLimitsRequest{
		Tenant:  tenant,
		Streams: tmp,
	}, nil
}
