package limits

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/coder/quartz"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/grafana/loki/v3/pkg/distributor/shardstreams"
	"github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/limits/proto"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
)

const (
	// Ring
	RingKey  = "ingest-limits"
	RingName = "ingest-limits"

	// The maximum amount of time to wait to join the consumer group and be
	// assigned some partitions before giving up and going ready in
	// [Service.CheckReady].
	partitionReadinessWaitAssignPeriod = 30 * time.Second
)

const metadataTopicStartupTimeout = 30 * time.Second

// Reasons for the stream eviction metrics.
const (
	// evictionReasonExpired is for streams not seen within the active window.
	evictionReasonExpired = "expired"
	// evictionReasonPerPolicyExpired is for streams evicted by a policy
	// override for a shorter expiry.
	evictionReasonPerPolicyExpired = "per-policy-expired"
)

type metrics struct {
	streamEvictionsTotal            *prometheus.CounterVec
	streamShardEvictionsTotal       *prometheus.CounterVec
	streamShardStreamsNotOwnedTotal *prometheus.CounterVec
}

func newMetrics(reg prometheus.Registerer) *metrics {
	return &metrics{
		streamEvictionsTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "ingest_limits_stream_evictions_total",
			Help:      "The total number of streams evicted due to age per tenant and reason. This is not a global total, as tenants can be sharded over multiple pods.",
		}, []string{"tenant", "reason"}),
		streamShardEvictionsTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "ingest_limits_stream_shard_evictions_total",
			Help:      "The total number of streams tracked for stream sharding that were evicted due to age per tenant and reason. This is not a global total, as tenants can be sharded over multiple pods.",
		}, []string{"tenant", "reason"}),
		streamShardStreamsNotOwnedTotal: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Namespace: constants.Loki,
			Name:      "ingest_limits_stream_shard_streams_not_owned_total",
			Help:      "The total number of streams CheckLimitsAndShard could not decide a shard count for because their partition is not assigned to this instance. A sustained non-zero rate means frontends are routing streams to the wrong instance.",
		}, []string{"partition"}),
	}
}

// Service is a service that manages stream metadata limits.
type Service struct {
	services.Service
	cfg                 Config
	kafkaReader         *kgo.Client
	kafkaWriter         *kgo.Client
	lifecycler          *ring.Lifecycler
	lifecyclerWatcher   *services.FailureWatcher
	limits              Limits
	limitsChecker       *limitsChecker
	partitionManager    *partitionManager
	partitionLifecycler *partitionLifecycler
	consumer            *consumer
	producer            *producer
	usage               *usageStore
	streamShards        *streamShardStore
	logger              log.Logger

	metrics *metrics

	// Readiness check, see [Service.CheckReady].
	partitionReadinessPassed          bool
	partitionReadinessMtx             sync.Mutex
	partitionReadinessWaitAssignSince time.Time

	// Used for tests.
	clock quartz.Clock
}

// New creates a new IngestLimits service. It initializes the metadata map and sets up a Kafka client
// The client is configured to consume stream metadata from a dedicated topic with the metadata suffix.
func New(cfg Config, limits Limits, logger log.Logger, reg prometheus.Registerer) (*Service, error) {
	var err error
	s := &Service{
		cfg:     cfg,
		limits:  limits,
		logger:  logger,
		metrics: newMetrics(reg),
		clock:   quartz.NewReal(),
	}
	s.partitionManager, err = newPartitionManager(reg)
	if err != nil {
		return nil, fmt.Errorf("failed to create partition manager: %w", err)
	}
	s.usage, err = newUsageStore(cfg.ActiveWindow, cfg.RateWindow, cfg.BucketSize, cfg.NumPartitions, limits, reg)
	if err != nil {
		return nil, fmt.Errorf("failed to create usage store: %w", err)
	}
	s.streamShards, err = newStreamShardStore(cfg.ActiveWindow, cfg.RateWindow, cfg.BucketSize, cfg.NumPartitions, cfg.LifecyclerConfig.Zone, cfg.StreamShardingDurabilityEnabled, limits, reg)
	if err != nil {
		return nil, fmt.Errorf("failed to create stream shard store: %w", err)
	}
	// Initialize lifecycler
	s.lifecycler, err = ring.NewLifecycler(cfg.LifecyclerConfig, s, RingName, RingKey, true, logger, reg)
	if err != nil {
		return nil, fmt.Errorf("failed to create %s lifecycler: %w", RingName, err)
	}
	// Watch the lifecycler
	s.lifecyclerWatcher = services.NewFailureWatcher()
	s.lifecyclerWatcher.WatchService(s.lifecycler)
	// Create a copy of the config to modify the topic
	kCfg := cfg.KafkaConfig
	kCfg.Topic = cfg.Topic
	kCfg.AutoCreateTopicEnabled = false
	offsetManager, err := partition.NewKafkaOffsetManager(
		kCfg,
		cfg.ConsumerGroup,
		logger,
		prometheus.NewRegistry(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create offset manager: %w", err)
	}
	s.partitionLifecycler = newPartitionLifecycler(
		s.partitionManager,
		offsetManager,
		s.usage,
		s.streamShards,
		cfg.ActiveWindow,
		logger,
	)
	s.kafkaReader, err = client.NewReaderClient("ingest-limits-reader", kCfg, logger, reg,
		kgo.ConsumerGroup(cfg.ConsumerGroup),
		kgo.ConsumeTopics(cfg.Topic),
		kgo.Balancers(kgo.CooperativeStickyBalancer()),
		kgo.ConsumeResetOffset(kgo.NewOffset().AfterMilli(s.clock.Now().Add(-s.cfg.ActiveWindow).UnixMilli())),
		kgo.DisableAutoCommit(),
		kgo.OnPartitionsAssigned(s.partitionLifecycler.Assign),
		kgo.OnPartitionsRevoked(s.partitionLifecycler.Revoke),
		kgo.OnPartitionsLost(s.partitionLifecycler.Lost),
		// For now these are hardcoded, but we might choose to make them
		// configurable in the future. We allow up to 10MB to be buffered
		// per broker, and up to 1.5MB per partition. If an instance consumes
		// all partitions, then it can buffer 1.5MB * 64 partitions = 96MB.
		// This allows us to run with less than 512MB of allocated heap using
		// a GOMEMLIMIT of 512MiB.
		kgo.FetchMaxBytes(10_000_000),         // 10MB
		kgo.FetchMaxPartitionBytes(1_500_000), // 1.5MB
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create kafka client: %w", err)
	}
	s.kafkaWriter, err = client.NewWriterClient("ingest-limits-writer", kCfg, logger, reg)
	if err != nil {
		return nil, fmt.Errorf("failed to create kafka client: %w", err)
	}
	var streamShardsConsumer *streamShardStore
	if cfg.StreamShardingDurabilityEnabled {
		streamShardsConsumer = s.streamShards
	}
	s.consumer = newConsumer(
		s.kafkaReader,
		s.partitionManager,
		s.usage,
		streamShardsConsumer,
		newOffsetReadinessCheck(s.partitionManager),
		cfg.LifecyclerConfig.Zone,
		logger,
		reg,
	)
	s.producer = newProducer(
		s.kafkaWriter,
		kCfg.Topic,
		s.cfg.NumPartitions,
		cfg.LifecyclerConfig.Zone,
		logger,
		reg,
	)
	s.limitsChecker = newLimitsChecker(
		s.usage,
		s.producer,
		s.partitionManager,
		s.cfg.NumPartitions,
		logger,
		reg,
	)
	s.Service = services.NewBasicService(s.starting, s.running, s.stopping)
	return s, nil
}

// GetAssignedPartitions implements the [proto.IngestLimitsServer] interface.
func (s *Service) GetAssignedPartitions(
	_ context.Context,
	_ *proto.GetAssignedPartitionsRequest,
) (*proto.GetAssignedPartitionsResponse, error) {
	resp := proto.GetAssignedPartitionsResponse{
		AssignedPartitions: s.partitionManager.ListByState(partitionReady),
	}
	return &resp, nil
}

// ExceedsLimits implements the [proto.IngestLimitsServer] interface.
func (s *Service) ExceedsLimits(
	ctx context.Context,
	req *proto.ExceedsLimitsRequest,
) (*proto.ExceedsLimitsResponse, error) {
	return s.limitsChecker.ExceedsLimits(ctx, req)
}

// CheckLimitsAndShard implements the [proto.IngestLimitsServer] interface.
func (s *Service) CheckLimitsAndShard(
	ctx context.Context,
	req *proto.CheckLimitsAndShardRequest,
) (*proto.CheckLimitsAndShardResponse, error) {
	// A stream whose partition this instance does not consume is answered with
	// an explicit ReasonNotOwned result. The frontend's ring client does not
	// count that as an answer and retries the stream against the next zone.
	// Answering explicitly, rather than leaving the stream out of the response,
	// keeps the two cases apart: a stream that reached an instance that does
	// not own its partition, and an instance that could not be reached at all.
	owned := make([]*proto.StreamMetadata, 0, len(req.Streams))
	results := make([]*proto.StreamShardResult, 0, len(req.Streams))
	for _, stream := range req.Streams {
		partition := s.streamShards.getPartitionForHash(stream.StreamHash)
		if !s.partitionManager.Has(partition) {
			s.metrics.streamShardStreamsNotOwnedTotal.WithLabelValues(strconv.Itoa(int(partition))).Inc()
			results = append(results, &proto.StreamShardResult{
				StreamHash: stream.StreamHash,
				Shards:     1,
				Stats:      &proto.ShardStats{ShardDecisionContext: uint32(ReasonNotOwned)},
			})
			continue
		}
		owned = append(owned, stream)
	}
	now := s.clock.Now()
	shardResults, toProduce := s.streamShards.checkAndShard(ctx, req.Tenant, owned, now)
	results = append(results, shardResults...)
	for _, rec := range toProduce {
		// The record carries the stream's metadata, so it also serves the
		// usage store and there is no need for it to produce its own.
		//
		// In live mode checkAndShard has already decided this stream is
		// accepted (a rejected stream never reaches toProduce), so there is
		// nothing left for the usage store to confirm: live mode skips
		// ExceedsLimits entirely (see the distributor), so the usage store
		// never gets an entry for these streams and the check below would
		// always fail, silently dropping every durability record.
		//
		// In shadow mode (and plain streams, which never reach here) the
		// separate ExceedsLimits call is still the one deciding acceptance, so
		// the usage store stays the source of truth: a stream it does not
		// track was either rejected by ExceedsLimits or has not been checked
		// by it yet, so it is not written, and a record for it would make the
		// consumers in the other zones count a stream that does not exist. The
		// bucket is dropped rather than retried later, which only costs the
		// rate history of a stream that is not being ingested.
		//
		// A failed produce leaves the stream marked, so its metadata is absent
		// from the topic until the produce interval has elapsed.
		if !s.isLiveMode(req.Tenant, rec.Metadata.IngestionPolicy) && !s.usage.markProduced(req.Tenant, rec.Metadata, now) {
			continue
		}
		if err := s.producer.ProduceRecord(context.WithoutCancel(ctx), rec); err != nil {
			level.Error(s.logger).Log("msg", "failed to produce stream sharding record", "err", err.Error())
		}
	}
	return &proto.CheckLimitsAndShardResponse{Results: results}, nil
}

// isLiveMode reports whether the tenant/policy's shard-streams config
// currently has the limits-service-stream-sharding-mode set to "live". It
// mirrors the mode check the distributor makes when building candidates for
// CheckLimitsAndShard (see the distributor's streamSharder.shardByRate), so it tells apart the one mode
// where this service's own shard-count decision is also the acceptance
// decision, with no corresponding ExceedsLimits call to track the stream in
// the usage store.
func (s *Service) isLiveMode(tenant, policy string) bool {
	cfg, _ := s.limits.PolicyShardStreams(tenant, policy)
	return cfg.LimitsServiceStreamShardingMode == shardstreams.LimitsServiceStreamShardingModeLive
}

func (s *Service) CheckReady(ctx context.Context) error {
	if s.State() != services.Running {
		return fmt.Errorf("service is not running: %v", s.State())
	}
	if err := s.lifecycler.CheckReady(ctx); err != nil {
		return fmt.Errorf("lifecycler not ready: %w", err)
	}
	s.partitionReadinessMtx.Lock()
	defer s.partitionReadinessMtx.Unlock()
	// We are ready when all of our assigned partitions have replayed the
	// last active window records. This is referred to as partition readiness.
	// Once we have passed partition readiness we never check it again as
	// otherwise the service could become unready during a partition rebalance.
	if !s.partitionReadinessPassed {
		if s.partitionManager.Count() == 0 {
			// If partition readiness, once passed, is never checked again,
			// we can assume that the service has recently started and is
			// trying to become ready for the first time. If we do not have
			// any assigned partitions we should wait some time in case we
			// eventually get assigned some partitions, and if not, we give
			// up and become ready to guarantee liveness.
			return s.checkPartitionsAssigned(ctx)
		}
		return s.checkPartitionsReady(ctx)
	}
	return nil
}

// checkPartitionsAssigned checks if we either have been assigned some
// partitions or the wait assign period has elapsed. It must not be called
// without a lock on partitionReadinessMtx.
func (s *Service) checkPartitionsAssigned(_ context.Context) error {
	if s.partitionReadinessWaitAssignSince.IsZero() {
		s.partitionReadinessWaitAssignSince = s.clock.Now()
	}
	if s.clock.Since(s.partitionReadinessWaitAssignSince) < partitionReadinessWaitAssignPeriod {
		return errors.New("waiting to be assigned some partitions")
	}
	level.Warn(s.logger).Log("msg", "no partitions assigned, going ready")
	s.partitionReadinessPassed = true
	return nil
}

// checkPartitionsReady checks if all our assigned partitions are ready.
// It must not be called without a lock on partitionReadinessMtx.
func (s *Service) checkPartitionsReady(_ context.Context) error {
	// If we lose our assigned partitions while replaying them we want to
	// wait another complete wait assign period.
	s.partitionReadinessWaitAssignSince = time.Time{}
	if !s.partitionManager.CheckReady() {
		return errors.New("partitions are not ready")
	}
	s.partitionReadinessPassed = true
	return nil
}

// starting implements the Service interface's starting method.
// It is called when the service starts and performs any necessary initialization.
func (s *Service) starting(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			// if starting() fails for any reason (e.g., context canceled),
			// the lifecycler must be stopped.
			_ = services.StopAndAwaitTerminated(context.Background(), s.lifecycler)
		}
	}()
	if err = s.ensureMetadataTopic(ctx); err != nil {
		return err
	}

	// pass new context to lifecycler, so that it doesn't stop automatically when IngestLimits's service context is done
	err = s.lifecycler.StartAsync(context.Background())
	if err != nil {
		return err
	}
	err = s.lifecycler.AwaitRunning(ctx)
	if err != nil {
		return err
	}
	return nil
}

func (s *Service) ensureMetadataTopic(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, metadataTopicStartupTimeout)
	defer cancel()

	admin := kadm.NewClient(s.kafkaReader)
	const defaultReplicationFactor = -1
	_, err := admin.CreateTopic(ctx, int32(s.cfg.NumPartitions), defaultReplicationFactor, nil, s.cfg.Topic)
	if err == nil {
		return nil
	}

	if !errors.Is(err, kerr.TopicAlreadyExists) {
		return fmt.Errorf("create metadata topic %q with %d partitions: %w", s.cfg.Topic, s.cfg.NumPartitions, err)
	}

	req := kmsg.NewPtrMetadataRequest()
	req.Topics = []kmsg.MetadataRequestTopic{{Topic: &s.cfg.Topic}}

	resp, err := req.RequestWith(ctx, s.kafkaReader)
	if err != nil {
		return fmt.Errorf("describe metadata topic %q: %w", s.cfg.Topic, err)
	}

	if len(resp.Topics) != 1 || resp.Topics[0].Topic == nil || *resp.Topics[0].Topic != s.cfg.Topic {
		return fmt.Errorf("metadata topic %q is missing from the Kafka response", s.cfg.Topic)
	}

	topic := resp.Topics[0]
	if err := kerr.ErrorForCode(topic.ErrorCode); err != nil {
		return fmt.Errorf("describe metadata topic %q: %w", s.cfg.Topic, err)
	}

	if actual := len(topic.Partitions); actual != s.cfg.NumPartitions {
		return fmt.Errorf("metadata topic %q has %d partitions, expected %d", s.cfg.Topic, actual, s.cfg.NumPartitions)
	}

	return nil
}

// running implements the Service interface's running method.
// It runs the main service loop that consumes stream metadata from Kafka and manages
// the metadata map. The method also starts a goroutine to periodically evict old streams from the metadata map.
func (s *Service) running(ctx context.Context) error {
	// Start the eviction goroutine
	go s.evictOldStreamsPeriodic(ctx)
	go s.consumer.Run(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		// stop
		case err := <-s.lifecyclerWatcher.Chan():
			return fmt.Errorf("lifecycler failed: %w", err)
		}
	}
}

// evictOldStreamsPeriodic runs a periodic job that evicts old streams.
// It runs two evictions per window size. It also evicts the idle streams of
// policies with a custom idle expiry, more often, as these expiries are
// shorter than the active window.
func (s *Service) evictOldStreamsPeriodic(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.EvictionInterval)
	defer ticker.Stop()
	idleTicker := time.NewTicker(s.cfg.PoliciesCustomEvictionInterval)
	defer idleTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.recordEvictions(evictionReasonExpired, s.usage.Evict(), s.streamShards.Evict())
		case <-idleTicker.C:
			s.recordEvictions(evictionReasonPerPolicyExpired, s.usage.EvictIdle(), s.streamShards.EvictIdle())
		}
	}
}

// recordEvictions adds the per-tenant numbers of streams evicted from the
// usage and stream shard stores to the eviction metrics.
func (s *Service) recordEvictions(reason string, usage, streamShards map[string]int) {
	for tenant, numEvicted := range usage {
		s.metrics.streamEvictionsTotal.WithLabelValues(tenant, reason).Add(float64(numEvicted))
	}
	for tenant, numEvicted := range streamShards {
		s.metrics.streamShardEvictionsTotal.WithLabelValues(tenant, reason).Add(float64(numEvicted))
	}
}

// stopping implements the Service interface's stopping method.
// It performs cleanup when the service is stopping, including closing the Kafka client.
// It returns nil for expected termination cases (context cancellation or client closure)
// and returns the original error for other failure cases.
func (s *Service) stopping(failureCase error) error {
	if s.kafkaReader != nil {
		s.kafkaReader.Close()
	}
	if s.kafkaWriter != nil {
		s.kafkaWriter.Close()
	}
	if errors.Is(failureCase, context.Canceled) || errors.Is(failureCase, kgo.ErrClientClosed) {
		return nil
	}
	var allErrs util.MultiError
	allErrs.Add(services.StopAndAwaitTerminated(context.Background(), s.lifecycler))
	allErrs.Add(failureCase)

	return allErrs.Err()
}

// Flush implements ring.FlushTransferer. It transfers state to another ingest limits instance.
func (s *Service) Flush() {}

// TransferOut implements ring.FlushTransferer. It transfers state to another ingest limits instance.
func (s *Service) TransferOut(_ context.Context) error {
	return nil
}
