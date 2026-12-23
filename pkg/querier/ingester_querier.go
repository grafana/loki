package querier

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/concurrency"
	"github.com/grafana/dskit/user"

	"github.com/grafana/loki/v3/pkg/storage/stores/index/seriesvolume"

	"github.com/gogo/status"
	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/ring"
	ring_client "github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/services"
	"github.com/pkg/errors"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"google.golang.org/grpc/codes"

	"github.com/grafana/loki/v3/pkg/distributor/clientpool"
	"github.com/grafana/loki/v3/pkg/ingester/client"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	index_stats "github.com/grafana/loki/v3/pkg/storage/stores/index/stats"
	"github.com/grafana/loki/v3/pkg/util"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

var defaultQuorumConfig = ring.DoUntilQuorumConfig{
	// Nothing here
}

type responseFromIngesters struct {
	addr     string
	response interface{}
}

// IngesterQuerier helps with querying the ingesters.
type IngesterQuerier struct {
	querierConfig          Config
	ring                   ring.ReadRing
	partitionRing          *ring.PartitionInstanceRing
	getShardCountForTenant func(string) int
	pool                   *ring_client.Pool
	logger                 log.Logger
}

func NewIngesterQuerier(querierConfig Config, clientCfg client.Config, ring ring.ReadRing, partitionRing *ring.PartitionInstanceRing, getShardCountForTenant func(string) int, metricsNamespace string, logger log.Logger) (*IngesterQuerier, error) {
	factory := func(addr string) (ring_client.PoolClient, error) {
		return client.New(clientCfg, addr)
	}

	return newIngesterQuerier(querierConfig, clientCfg, ring, partitionRing, getShardCountForTenant, ring_client.PoolAddrFunc(factory), metricsNamespace, logger)
}

// newIngesterQuerier creates a new IngesterQuerier and allows to pass a custom ingester client factory
// used for testing purposes
func newIngesterQuerier(querierConfig Config, clientCfg client.Config, ring ring.ReadRing, partitionRing *ring.PartitionInstanceRing, getShardCountForTenant func(string) int, clientFactory ring_client.PoolFactory, metricsNamespace string, logger log.Logger) (*IngesterQuerier, error) {
	iq := IngesterQuerier{
		querierConfig:          querierConfig,
		ring:                   ring,
		partitionRing:          partitionRing,
		getShardCountForTenant: getShardCountForTenant, // limits?
		pool:                   clientpool.NewPool("ingester", clientCfg.PoolConfig, ring, clientFactory, util_log.Logger, metricsNamespace),
		logger:                 logger,
	}

	err := services.StartAndAwaitRunning(context.Background(), iq.pool)
	if err != nil {
		return nil, errors.Wrap(err, "querier pool")
	}

	return &iq, nil
}

type ctxKeyType string

const (
	partitionCtxKey ctxKeyType = "partitionCtx"
)

type PartitionContext struct {
	isPartitioned bool
	ingestersUsed map[string]PartitionIngesterUsed
	mtx           sync.Mutex
}

type PartitionIngesterUsed struct {
	client logproto.QuerierClient
	addr   string
}

func (p *PartitionContext) AddClient(client logproto.QuerierClient, addr string) {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	if !p.isPartitioned {
		return
	}
	p.ingestersUsed[addr] = PartitionIngesterUsed{client: client, addr: addr}
}

func (p *PartitionContext) RemoveClient(addr string) {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	if !p.isPartitioned {
		return
	}
	delete(p.ingestersUsed, addr)
}

func (p *PartitionContext) SetIsPartitioned(isPartitioned bool) {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	p.isPartitioned = isPartitioned
}

func (p *PartitionContext) IsPartitioned() bool {
	return p.isPartitioned
}

func (p *PartitionContext) forQueriedIngesters(ctx context.Context, f func(context.Context, logproto.QuerierClient) (interface{}, error)) ([]responseFromIngesters, error) {
	p.mtx.Lock()
	defer p.mtx.Unlock()

	ingestersUsed := make([]PartitionIngesterUsed, 0, len(p.ingestersUsed))
	for _, ingester := range p.ingestersUsed {
		ingestersUsed = append(ingestersUsed, ingester)
	}

	return concurrency.ForEachJobMergeResults(ctx, ingestersUsed, 0, func(ctx context.Context, job PartitionIngesterUsed) ([]responseFromIngesters, error) {
		resp, err := f(ctx, job.client)
		if err != nil {
			return nil, err
		}
		return []responseFromIngesters{{addr: job.addr, response: resp}}, nil
	})
}

// NewPartitionContext creates a new partition context
// This is used to track which ingesters were used in the query and reuse the same ingesters for consecutive queries
func NewPartitionContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, partitionCtxKey, &PartitionContext{
		ingestersUsed: make(map[string]PartitionIngesterUsed),
	})
}

func ExtractPartitionContext(ctx context.Context) *PartitionContext {
	v, ok := ctx.Value(partitionCtxKey).(*PartitionContext)
	if !ok {
		return &PartitionContext{
			ingestersUsed: make(map[string]PartitionIngesterUsed),
		}
	}
	return v
}

// forAllIngesters runs f, in parallel, for all ingesters
func (q *IngesterQuerier) forAllIngesters(ctx context.Context, f func(context.Context, logproto.QuerierClient) (interface{}, error)) ([]responseFromIngesters, error) {
	if q.querierConfig.QueryPartitionIngesters {
		ExtractPartitionContext(ctx).SetIsPartitioned(true)
		tenantID, err := user.ExtractOrgID(ctx)
		if err != nil {
			return nil, err
		}
		shardSize := q.getShardCountForTenant(tenantID)
		// When the tenant has no configured shard size, share a single subring
		// across all such tenants by using a fixed identifier. The resulting set
		// of partitions is tenant-independent when size == 0, so per-tenant
		// shuffle sharding would just waste CPU and cache memory recomputing the
		// same answer.
		shuffleShardIdentifier := tenantID
		if shardSize == 0 {
			shuffleShardIdentifier = ""
		}
		subring, err := q.partitionRing.ShuffleShardWithLookback(shuffleShardIdentifier, shardSize, q.querierConfig.QueryIngestersWithin, time.Now())
		if err != nil {
			return nil, err
		}
		replicationSets, err := subring.GetReplicationSetsForOperation(ring.Read)
		if err != nil {
			return nil, err
		}
		return q.forGivenIngesterSets(ctx, replicationSets, f)
	}

	replicationSet, err := q.ring.GetReplicationSetForOperation(ring.Read)
	if err != nil {
		return nil, err
	}

	return q.forGivenIngesters(ctx, replicationSet, defaultQuorumConfig, f)
}

// forGivenIngesterSets runs f, in parallel, for given ingester sets
func (q *IngesterQuerier) forGivenIngesterSets(ctx context.Context, replicationSet []ring.ReplicationSet, f func(context.Context, logproto.QuerierClient) (interface{}, error)) ([]responseFromIngesters, error) {
	// Enable minimize requests if we can, so we initially query a single ingester per replication set, as each replication-set is one partition.
	// Ingesters must supply zone information for this to have an effect.
	config := ring.DoUntilQuorumConfig{
		MinimizeRequests: true,
	}
	if util.SampleHashVersionFromContext(ctx) == util.SampleHashV2 {
		// The generic job helper cancels every job context when setup returns.
		// Streaming RPCs must instead retain the successful partition contexts
		// until their iterators close (or the query is canceled).
		return q.forGivenIngesterQuorums(ctx, replicationSet, config, f)
	}
	return concurrency.ForEachJobMergeResults[ring.ReplicationSet, responseFromIngesters](ctx, replicationSet, 0, func(ctx context.Context, set ring.ReplicationSet) ([]responseFromIngesters, error) {
		return q.forGivenIngesters(ctx, set, config, f)
	})
}

// forGivenIngesters runs f, in parallel, for given ingesters until a quorum of responses are received
func (q *IngesterQuerier) forGivenIngesters(ctx context.Context, replicationSet ring.ReplicationSet, quorumConfig ring.DoUntilQuorumConfig, f func(context.Context, logproto.QuerierClient) (interface{}, error)) ([]responseFromIngesters, error) {
	return q.forGivenIngesterQuorums(ctx, []ring.ReplicationSet{replicationSet}, quorumConfig, f)
}

// Negotiated sample streams may span multiple partition quorums. Legacy callers
// supply one set at a time and retain their existing cancellation behavior.
func (q *IngesterQuerier) forGivenIngesterQuorums(ctx context.Context, sets []ring.ReplicationSet, quorumConfig ring.DoUntilQuorumConfig, f func(context.Context, logproto.QuerierClient) (interface{}, error)) ([]responseFromIngesters, error) {
	if len(sets) == 0 {
		return nil, nil
	}
	call := func(ctx context.Context, ingester *ring.InstanceDesc) (responseFromIngesters, error) {
		client, err := q.pool.GetClientFor(ingester.Addr)
		if err != nil {
			return responseFromIngesters{addr: ingester.Addr}, err
		}
		resp, err := f(ctx, client.(logproto.QuerierClient))
		if err != nil {
			return responseFromIngesters{addr: ingester.Addr}, err
		}
		ExtractPartitionContext(ctx).AddClient(client.(logproto.QuerierClient), ingester.Addr)
		return responseFromIngesters{ingester.Addr, resp}, nil
	}
	cleanup := func(result responseFromIngesters) {
		ExtractPartitionContext(ctx).RemoveClient(result.addr)
		if stream, ok := result.response.(*sampleHashQueryClient); ok {
			_ = stream.CloseSend()
		}
	}
	var results []responseFromIngesters
	var err error
	if util.SampleHashVersionFromContext(ctx) == util.SampleHashV2 {
		// Acknowledgment can block until the first header. Cancel abandoned
		// attempts promptly, while keeping selected streams alive for iteration.
		results, err = ring.DoMultiUntilQuorumWithoutSuccessfulContextCancellation(ctx, sets, quorumConfig, func(attempt context.Context, ingester *ring.InstanceDesc, cancel context.CancelCauseFunc) (responseFromIngesters, error) {
			result, err := call(attempt, ingester)
			if err != nil {
				cancel(err)
				return result, err
			}
			if stream, ok := result.response.(*sampleHashQueryClient); ok {
				closeRPC := stream.cancel
				stream.cancel = func() { closeRPC(); cancel(nil) }
				// Another partition can fail after this partition returned its
				// selected stream. Close those otherwise unreturned streams too,
				// releasing the multi-quorum helper's in-flight tracking. CloseSend
				// is idempotent, including a race with iterator cleanup.
				context.AfterFunc(attempt, func() { _ = stream.CloseSend() })
			} else {
				cancel(nil) // A unary result has no iterator to release its context.
			}
			return result, nil
		}, cleanup)
	} else {
		results, err = ring.DoUntilQuorum(ctx, sets[0], quorumConfig, call, cleanup)
	}
	if err != nil {
		return nil, err
	}
	return append([]responseFromIngesters(nil), results...), nil
}

func (q *IngesterQuerier) SelectLogs(ctx context.Context, params logql.SelectLogParams) ([]iter.EntryIterator, error) {
	resps, err := q.forAllIngesters(ctx, func(_ context.Context, client logproto.QuerierClient) (interface{}, error) {
		stats.FromContext(ctx).AddIngesterReached(1)
		return client.Query(ctx, params.QueryRequest)
	})
	if err != nil {
		return nil, err
	}

	iterators := make([]iter.EntryIterator, len(resps))
	for i := range resps {
		iterators[i] = iter.NewQueryClientIterator(resps[i].response.(logproto.Querier_QueryClient), params.Direction)
	}
	return iterators, nil
}

func (q *IngesterQuerier) SelectSample(ctx context.Context, params logql.SelectSampleParams) ([]iter.SampleIterator, error) {
	// Resolve the decoder before the fan-out, so an unknown order fails without opening a gRPC
	// stream per ingester that nothing then reads.
	var newClientIterator func(iter.QuerySampleClient) iter.SampleIterator
	switch params.Order {
	case logproto.SAMPLE_ORDER_BY_TIMESTAMP:
		newClientIterator = iter.NewTimestampFirstSampleQueryClientIterator
	case logproto.SAMPLE_ORDER_BY_STREAM:
		newClientIterator = iter.NewStreamFirstSampleQueryClientIterator
	default:
		return nil, fmt.Errorf("unknown sample order %v", params.Order)
	}

	if util.SampleHashVersionFromContext(ctx) != util.SampleHashV2 {
		// Preserve the established legacy fan-out lifetime, including outstanding
		// quorum requests. Only negotiated requests require abort-and-retry cleanup.
		resps, err := q.forAllIngesters(ctx, func(_ context.Context, client logproto.QuerierClient) (interface{}, error) {
			stats.FromContext(ctx).AddIngesterReached(1)
			return querySampleWithHash(ctx, client, params.SampleQueryRequest)
		})
		if err != nil {
			return nil, err
		}
		iterators := make([]iter.SampleIterator, len(resps))
		for i := range resps {
			iterators[i] = newClientIterator(resps[i].response.(logproto.Querier_QuerySampleClient))
		}
		return iterators, nil
	}

	requestCtx, cancel := context.WithCancel(ctx)
	resps, err := q.forAllIngesters(requestCtx, func(attempt context.Context, client logproto.QuerierClient) (interface{}, error) {
		stats.FromContext(ctx).AddIngesterReached(1)
		return querySampleWithHash(attempt, client, params.SampleQueryRequest)
	})
	if err != nil {
		cancel()
		return nil, err
	}
	if len(resps) == 0 {
		cancel()
		return nil, nil
	}

	var remaining atomic.Int32
	remaining.Store(int32(len(resps)))
	iterators := make([]iter.SampleIterator, len(resps))
	for i := range resps {
		it := newClientIterator(resps[i].response.(logproto.Querier_QuerySampleClient))
		iterators[i] = iter.SampleIteratorWithClose(it, func() error {
			if remaining.Add(-1) == 0 {
				cancel()
			}
			return nil
		})
	}
	return iterators, nil
}

func (q *IngesterQuerier) Label(ctx context.Context, req *logproto.LabelRequest) ([][]string, error) {
	resps, err := q.forAllIngesters(ctx, func(ctx context.Context, client logproto.QuerierClient) (interface{}, error) {
		return client.Label(ctx, req)
	})
	if err != nil {
		return nil, err
	}

	results := make([][]string, 0, len(resps))
	for _, resp := range resps {
		results = append(results, resp.response.(*logproto.LabelResponse).Values)
	}

	return results, nil
}

func (q *IngesterQuerier) Tail(ctx context.Context, req *logproto.TailRequest) (map[string]logproto.Querier_TailClient, error) {
	resps, err := q.forAllIngesters(ctx, func(_ context.Context, client logproto.QuerierClient) (interface{}, error) {
		return client.Tail(ctx, req)
	})
	if err != nil {
		return nil, err
	}

	tailClients := make(map[string]logproto.Querier_TailClient)
	for i := range resps {
		tailClients[resps[i].addr] = resps[i].response.(logproto.Querier_TailClient)
	}

	return tailClients, nil
}

func (q *IngesterQuerier) TailDisconnectedIngesters(ctx context.Context, req *logproto.TailRequest, connectedIngestersAddr []string) (map[string]logproto.Querier_TailClient, error) {
	// Build a map to easily check if an ingester address is already connected
	connected := make(map[string]bool)
	for _, addr := range connectedIngestersAddr {
		connected[addr] = true
	}

	// Get the current replication set from the ring
	replicationSet, err := q.ring.GetReplicationSetForOperation(ring.Read)
	if err != nil {
		return nil, err
	}

	// Look for disconnected ingesters or new one we should (re)connect to
	reconnectIngesters := []ring.InstanceDesc{}

	for _, ingester := range replicationSet.Instances {
		if _, ok := connected[ingester.Addr]; ok {
			continue
		}

		// Skip ingesters which are leaving or joining the cluster
		if ingester.State != ring.ACTIVE {
			continue
		}

		reconnectIngesters = append(reconnectIngesters, ingester)
	}

	if len(reconnectIngesters) == 0 {
		return nil, nil
	}

	// Instance a tail client for each ingester to re(connect)
	reconnectClients, err := q.forGivenIngesters(ctx, ring.ReplicationSet{Instances: reconnectIngesters}, defaultQuorumConfig, func(_ context.Context, client logproto.QuerierClient) (interface{}, error) {
		return client.Tail(ctx, req)
	})
	if err != nil {
		return nil, err
	}

	reconnectClientsMap := make(map[string]logproto.Querier_TailClient)
	for _, client := range reconnectClients {
		reconnectClientsMap[client.addr] = client.response.(logproto.Querier_TailClient)
	}

	return reconnectClientsMap, nil
}

func (q *IngesterQuerier) Series(ctx context.Context, req *logproto.SeriesRequest) ([][]logproto.SeriesIdentifier, error) {
	resps, err := q.forAllIngesters(ctx, func(ctx context.Context, client logproto.QuerierClient) (interface{}, error) {
		return client.Series(ctx, req)
	})
	if err != nil {
		return nil, err
	}
	var acc [][]logproto.SeriesIdentifier
	for _, resp := range resps {
		acc = append(acc, resp.response.(*logproto.SeriesResponse).Series)
	}

	return acc, nil
}

func (q *IngesterQuerier) TailersCount(ctx context.Context) ([]uint32, error) {
	replicationSet, err := q.ring.GetAllHealthy(ring.Read)
	if err != nil {
		return nil, err
	}

	// we want to check count of active tailers with only active ingesters
	ingesters := make([]ring.InstanceDesc, 0, 1)
	for i := range replicationSet.Instances {
		if replicationSet.Instances[i].State == ring.ACTIVE {
			ingesters = append(ingesters, replicationSet.Instances[i])
		}
	}

	if len(ingesters) == 0 {
		return nil, httpgrpc.Errorf(http.StatusInternalServerError, "no active ingester found")
	}

	responses, err := q.forGivenIngesters(ctx, replicationSet, defaultQuorumConfig, func(ctx context.Context, querierClient logproto.QuerierClient) (interface{}, error) {
		resp, err := querierClient.TailersCount(ctx, &logproto.TailersCountRequest{})
		if err != nil {
			return nil, err
		}
		return resp.Count, nil
	})
	// We are only checking active ingesters, and any error returned stops checking other ingesters
	// so return that error here as well.
	if err != nil {
		return nil, err
	}

	counts := make([]uint32, 0, len(responses))

	for _, resp := range responses {
		counts = append(counts, resp.response.(uint32))
	}

	return counts, nil
}

func (q *IngesterQuerier) GetChunkIDs(ctx context.Context, from, through model.Time, matchers ...*labels.Matcher) ([]string, error) {
	ingesterQueryFn := q.forAllIngesters

	partitionCtx := ExtractPartitionContext(ctx)
	if partitionCtx.IsPartitioned() {
		// We need to query the same ingesters as the previous query
		ingesterQueryFn = partitionCtx.forQueriedIngesters
	}

	resps, err := ingesterQueryFn(ctx, func(ctx context.Context, querierClient logproto.QuerierClient) (interface{}, error) {
		return querierClient.GetChunkIDs(ctx, &logproto.GetChunkIDsRequest{
			Matchers: convertMatchersToString(matchers),
			Start:    from.Time(),
			End:      through.Time(),
		})
	})

	if err != nil {
		return nil, err
	}

	var chunkIDs []string
	for i := range resps {
		chunkIDs = append(chunkIDs, resps[i].response.(*logproto.GetChunkIDsResponse).ChunkIDs...)
	}

	return chunkIDs, nil
}

func (q *IngesterQuerier) Stats(ctx context.Context, _ string, from, through model.Time, matchers ...*labels.Matcher) (*index_stats.Stats, error) {
	resps, err := q.forAllIngesters(ctx, func(ctx context.Context, querierClient logproto.QuerierClient) (interface{}, error) {
		return querierClient.GetStats(ctx, &logproto.IndexStatsRequest{
			From:     from,
			Through:  through,
			Matchers: syntax.MatchersString(matchers),
		})
	})
	if err != nil {
		if isUnimplementedCallError(err) {
			// Handle communication with older ingesters gracefully
			return &index_stats.Stats{}, nil
		}
		return nil, err
	}

	casted := make([]*index_stats.Stats, 0, len(resps))
	for _, resp := range resps {
		casted = append(casted, resp.response.(*index_stats.Stats))
	}

	merged := index_stats.MergeStats(casted...)
	return &merged, nil
}

func (q *IngesterQuerier) Volume(ctx context.Context, _ string, from, through model.Time, limit int32, targetLabels []string, aggregateBy string, matchers ...*labels.Matcher) (*logproto.VolumeResponse, error) {
	matcherString := "{}"
	if len(matchers) > 0 {
		matcherString = syntax.MatchersString(matchers)
	}

	resps, err := q.forAllIngesters(ctx, func(ctx context.Context, querierClient logproto.QuerierClient) (interface{}, error) {
		return querierClient.GetVolume(ctx, &logproto.VolumeRequest{
			From:         from,
			Through:      through,
			Matchers:     matcherString,
			Limit:        limit,
			TargetLabels: targetLabels,
			AggregateBy:  aggregateBy,
		})
	})
	if err != nil {
		if isUnimplementedCallError(err) {
			// Handle communication with older ingesters gracefully
			return &logproto.VolumeResponse{}, nil
		}
		return nil, err
	}

	casted := make([]*logproto.VolumeResponse, 0, len(resps))
	for _, resp := range resps {
		casted = append(casted, resp.response.(*logproto.VolumeResponse))
	}

	merged := seriesvolume.Merge(casted, limit)
	return merged, nil
}

func (q *IngesterQuerier) DetectedLabel(ctx context.Context, req *logproto.DetectedLabelsRequest) (*logproto.LabelToValuesResponse, error) {
	ingesterResponses, err := q.forAllIngesters(ctx, func(ctx context.Context, client logproto.QuerierClient) (interface{}, error) {
		return client.GetDetectedLabels(ctx, req)
	})
	if err != nil {
		level.Error(q.logger).Log("msg", "error getting detected labels", "err", err)
		return nil, err
	}

	labelMap := make(map[string][]string)
	for _, resp := range ingesterResponses {
		thisIngester, ok := resp.response.(*logproto.LabelToValuesResponse)
		if !ok {
			level.Warn(q.logger).Log("msg", "Cannot convert response to LabelToValuesResponse in detectedlabels",
				"response", resp)
		}

		if thisIngester == nil {
			continue
		}

		for label, thisIngesterValues := range thisIngester.Labels {
			var combinedValues []string
			allIngesterValues, isLabelPresent := labelMap[label]
			if isLabelPresent {
				combinedValues = append(allIngesterValues, thisIngesterValues.Values...)
			} else {
				combinedValues = thisIngesterValues.Values
			}
			labelMap[label] = combinedValues
		}
	}

	// Dedupe all ingester values
	mergedResult := make(map[string]*logproto.UniqueLabelValues)
	for label, val := range labelMap {
		slices.Sort(val)
		uniqueValues := slices.Compact(val)

		mergedResult[label] = &logproto.UniqueLabelValues{
			Values: uniqueValues,
		}
	}

	return &logproto.LabelToValuesResponse{Labels: mergedResult}, nil
}

func convertMatchersToString(matchers []*labels.Matcher) string {
	out := strings.Builder{}
	out.WriteRune('{')

	for idx, m := range matchers {
		if idx > 0 {
			out.WriteRune(',')
		}

		out.WriteString(m.String())
	}

	out.WriteRune('}')
	return out.String()
}

// isUnimplementedCallError tells if the GRPC error is a gRPC error with code Unimplemented.
func isUnimplementedCallError(err error) bool {
	if err == nil {
		return false
	}

	s, ok := status.FromError(err)
	if !ok {
		return false
	}
	return (s.Code() == codes.Unimplemented)
}
