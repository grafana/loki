package limits

import (
	"context"
	"strconv"
	"time"

	"github.com/coder/quartz"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/grafana/loki/v3/pkg/distributor/shardstreams"
	"github.com/grafana/loki/v3/pkg/limits/proto"
)

// Limits contains all limits enforced by the limits frontend.
type Limits interface {
	IngestionRateBytes(userID string) float64
	IngestionBurstSizeBytes(userID string) int
	MaxGlobalStreamsPerUser(userID string) int
	PolicyMaxGlobalStreamsPerUser(userID, policy string) (int, bool)
	// PolicyLimitsServiceStreamsExpiry returns how long a stream of the policy may go
	// unseen before it expires, which can be shorter than the active window.
	// It returns false when the policy does not override it.
	PolicyLimitsServiceStreamsExpiry(userID, policy string) (time.Duration, bool)
	// PolicyShardStreams returns the shard-streams config for the policy, or
	// the tenant's config when the policy does not override it. The shard
	// store uses its desired_rate to turn an observed stream rate into a
	// shard count (see stream_shard_store.go).
	PolicyShardStreams(userID, policy string) (shardstreams.Config, bool)
}

type limitsChecker struct {
	store            *usageStore
	producer         *producer
	partitionManager *partitionManager
	numPartitions    int
	logger           log.Logger

	// Metrics.
	tenantIngestedBytesTotal *prometheus.CounterVec
	streamDiscardedTotal     *prometheus.CounterVec

	// Used in tests.
	clock quartz.Clock
}

func newLimitsChecker(store *usageStore, producer *producer, partitionManager *partitionManager, numPartitions int, logger log.Logger, reg prometheus.Registerer) *limitsChecker {
	return &limitsChecker{
		store:            store,
		producer:         producer,
		partitionManager: partitionManager,
		numPartitions:    numPartitions,
		logger:           logger,
		tenantIngestedBytesTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_ingest_limits_tenant_ingested_bytes_total",
			Help: "Total number of bytes ingested per tenant within the active window. This is not a global total, as tenants can be sharded over multiple pods.",
		}, []string{"tenant"}),
		streamDiscardedTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_ingest_limits_streams_discarded_total",
			Help: "Total number of times streams were discarded.",
		}, []string{"partition"}),
		clock: quartz.NewReal(),
	}
}

func (c *limitsChecker) ExceedsLimits(ctx context.Context, req *proto.ExceedsLimitsRequest) (*proto.ExceedsLimitsResponse, error) {
	streams := req.Streams
	// All streams of a tenant are in the same partition, so either this
	// instance consumes it and owns all of the streams, or it owns none.
	partition := PartitionForTenant(req.Tenant, c.numPartitions)
	// TODO(periklis): Do we need to report this as an error to the frontend?
	if assigned := c.partitionManager.Has(partition); !assigned {
		c.streamDiscardedTotal.WithLabelValues(strconv.Itoa(int(partition))).Add(float64(len(streams)))
		streams = nil
	}

	toProduce, accepted, rejected, err := c.store.UpdateCond(req.Tenant, streams, c.clock.Now())
	if err != nil {
		return nil, err
	}

	for _, stream := range toProduce {
		err := c.producer.Produce(context.WithoutCancel(ctx), req.Tenant, stream)
		if err != nil {
			level.Error(c.logger).Log("msg", "failed to send streams", "error", err)
		}
	}

	var ingestedBytes uint64
	for _, stream := range accepted {
		ingestedBytes += stream.TotalSize
	}
	c.tenantIngestedBytesTotal.WithLabelValues(req.Tenant).Add(float64(ingestedBytes))

	results := make([]*proto.ExceedsLimitsResult, 0, len(rejected))
	for _, stream := range rejected {
		results = append(results, &proto.ExceedsLimitsResult{
			StreamHash: stream.StreamHash,
			Reason:     uint32(ReasonMaxStreams),
		})
	}

	return &proto.ExceedsLimitsResponse{Results: results}, nil
}
