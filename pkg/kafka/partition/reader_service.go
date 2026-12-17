package partition

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/client"
)

const (
	phaseStarting = "starting"
	phaseRunning  = "running"
)

// StateProvider provides access to partition ring state.
type StateProvider interface {
	GetPartitionState(ctx context.Context) (ring.PartitionState, time.Time, error)
}

type ConsumerFactory func(committer Committer, logger log.Logger) (Consumer, error)

// StartOffsetFunc picks the offset a ReaderService starts consuming its partition from, in place of the
// one after the consumer group's last committed offset. lastCommitted is that offset, or -1 if the group
// has none. ok false keeps the default. The service calls it once, while starting, and fails to start if
// it returns an error: it should retry the errors that may clear by themselves, until ctx is done.
type StartOffsetFunc func(ctx context.Context, lastCommitted int64) (offset int64, ok bool, err error)

type Consumer interface {
	Start(ctx context.Context, recordsChan <-chan []Record) func()
}

type serviceMetrics struct {
	phase     *prometheus.GaugeVec
	partition *prometheus.GaugeVec
}

func newServiceMetrics(r prometheus.Registerer) *serviceMetrics {
	return &serviceMetrics{
		partition: promauto.With(r).NewGaugeVec(prometheus.GaugeOpts{
			Namespace: client.MetricsPrefix,
			Name:      "partition_reader_partition",
			Help:      "The partition ID assigned to this reader.",
		}, []string{"id"}),
		phase: promauto.With(r).NewGaugeVec(prometheus.GaugeOpts{
			Namespace: client.MetricsPrefix,
			Name:      "partition_reader_phase",
			Help:      "The current phase of the consumer.",
		}, []string{"phase"}),
	}
}

type ReaderService struct {
	services.Service

	cfg             ReaderConfig
	reader          Reader
	offsetManager   OffsetManager
	consumerFactory ConsumerFactory
	logger          log.Logger
	metrics         *serviceMetrics
	committer       *partitionCommitter
	partitionID     int32
	stateProvider   StateProvider
	// closers close the Kafka clients that NewReaderService created, once the
	// service stops or fails to start.
	closers []func()

	// startOffsetFunc is nil unless set by SetStartOffsetFunc, and
	// commitBeforeStartOffset is whether the service commits the offset before
	// the one it picks.
	startOffsetFunc         StartOffsetFunc
	commitBeforeStartOffset bool
	// startOffsetOverridden is true once startOffsetFunc picked the start offset.
	startOffsetOverridden bool

	lastProcessedOffset int64
}

// SetStartOffsetFunc makes the service ask fn where to start consuming, see StartOffsetFunc. It must be
// called before the service starts.
//
// When fn picks an offset, the service catches up from it before it's running, whatever the consumer
// group had committed. With commitBefore, it also commits the offset before it, so that the consumer
// group's lag counts from there; offset 0 has no offset before it to commit. Without, the consumer
// group's commit is left alone, for a consumer whose commits say what it made durable.
func (s *ReaderService) SetStartOffsetFunc(fn StartOffsetFunc, commitBefore bool) {
	s.startOffsetFunc, s.commitBeforeStartOffset = fn, commitBefore
}

type ReaderConfig struct {
	MaxConsumerLagAtStartup       time.Duration
	ConsumerGroupOffsetCommitFreq time.Duration
}

// mimics `NewReader` constructor but builds a reader service using
// a reader.
func NewReaderService(
	kafkaCfg kafka.Config,
	partitionID int32,
	instanceID string,
	consumerFactory ConsumerFactory,
	logger log.Logger,
	reg prometheus.Registerer,
	stateProvider StateProvider,
	readerOpts ...ReaderOption,
) (*ReaderService, error) {
	readerMetrics := NewReaderMetrics(reg)
	reader, err := NewKafkaReader(kafkaCfg, partitionID, logger, readerMetrics, reg, readerOpts...)
	if err != nil {
		return nil, fmt.Errorf("creating kafka reader: %w", err)
	}

	offsetManager, err := NewKafkaOffsetManager(
		kafkaCfg,
		instanceID,
		logger,
		reg,
	)
	if err != nil {
		reader.Close()
		return nil, fmt.Errorf("creating kafka offset manager: %w", err)
	}

	s := newReaderService(
		ReaderConfig{
			MaxConsumerLagAtStartup:       kafkaCfg.MaxConsumerLagAtStartup,
			ConsumerGroupOffsetCommitFreq: kafkaCfg.ConsumerGroupOffsetCommitInterval,
		},
		reader,
		offsetManager,
		partitionID,
		consumerFactory,
		logger,
		reg,
		stateProvider,
	)
	s.closers = []func(){reader.Close, offsetManager.Close}
	return s, nil
}

func newReaderService(
	cfg ReaderConfig,
	reader Reader,
	offsetManager OffsetManager,
	partitionID int32,
	consumerFactory ConsumerFactory,
	logger log.Logger,
	reg prometheus.Registerer,
	stateProvider StateProvider,
) *ReaderService {
	s := &ReaderService{
		cfg:                 cfg,
		reader:              reader,
		offsetManager:       offsetManager,
		partitionID:         partitionID,
		consumerFactory:     consumerFactory,
		logger:              log.With(logger, "partition", partitionID, "consumer_group", offsetManager.ConsumerGroup()),
		metrics:             newServiceMetrics(reg),
		lastProcessedOffset: int64(KafkaEndOffset),
		stateProvider:       stateProvider,
	}

	// Create the committer
	s.committer = newCommitter(offsetManager, partitionID, cfg.ConsumerGroupOffsetCommitFreq, logger, reg)

	s.Service = services.NewBasicService(s.starting, s.running, s.stopping)
	return s
}

func (s *ReaderService) starting(ctx context.Context) error {
	if err := s.start(ctx); err != nil {
		// A service that fails to start never stops, so release its resources
		// here.
		s.committer.Stop()
		s.close()
		return err
	}
	return nil
}

func (s *ReaderService) start(ctx context.Context) error {
	level.Info(s.logger).Log("msg", "starting reader service")
	s.metrics.reportOwnerOfPartition(s.partitionID)
	s.metrics.reportStarting()

	logger := log.With(s.logger, "phase", phaseStarting)
	s.reader.SetPhase(phaseStarting)
	// Fetch the last committed offset to determine where to start reading
	lastCommittedOffset, err := s.offsetManager.LastCommittedOffset(ctx, s.partitionID)
	if err != nil {
		return fmt.Errorf("fetching last committed offset: %w", err)
	}

	if lastCommittedOffset == int64(KafkaEndOffset) {
		level.Warn(logger).Log("msg", fmt.Sprintf("no committed offset found, starting from %d", KafkaStartOffset))
	} else {
		level.Debug(logger).Log("msg", "last committed offset", "offset", lastCommittedOffset)
	}

	consumeOffset := int64(KafkaStartOffset)
	if lastCommittedOffset >= 0 {
		// Read from the next offset.
		consumeOffset = lastCommittedOffset + 1
	}
	if s.startOffsetFunc != nil {
		offset, ok, err := s.startOffsetFunc(ctx, max(lastCommittedOffset, int64(KafkaEndOffset)))
		if err != nil {
			return fmt.Errorf("picking the start offset: %w", err)
		}
		if ok {
			if err := s.overrideStartOffset(ctx, logger, offset, lastCommittedOffset); err != nil {
				return err
			}
			consumeOffset = offset
		}
	}
	level.Debug(logger).Log("msg", "consuming from offset", "offset", consumeOffset)
	s.reader.SetOffsetForConsumption(consumeOffset)

	if err = s.processConsumerLagAtStartup(ctx, logger); err != nil {
		return fmt.Errorf("failed to process consumer lag at startup: %w", err)
	}

	return nil
}

// overrideStartOffset prepares the service to start consuming from offset, which the start offset func
// picked. If the service commits before the start offset, it commits the offset before it, retrying until
// the commit succeeds or ctx is done.
func (s *ReaderService) overrideStartOffset(ctx context.Context, logger log.Logger, offset, lastCommittedOffset int64) error {
	if offset < 0 {
		return fmt.Errorf("the start offset func picked the invalid offset %d", offset)
	}
	level.Info(logger).Log("msg", "starting from the offset the start offset func picked, not from the last committed offset", "offset", offset, "last_committed_offset", lastCommittedOffset)
	s.startOffsetOverridden = true
	// Catching up starts from offset, wherever the consumer group's commit is.
	s.lastProcessedOffset = offset - 1

	if !s.commitBeforeStartOffset || offset == 0 || offset-1 == lastCommittedOffset {
		return nil
	}
	b := backoff.New(ctx, backoff.Config{
		MinBackoff: 100 * time.Millisecond,
		MaxBackoff: 5 * time.Second,
		MaxRetries: 0, // Retry until ctx is done.
	})
	for b.Ongoing() {
		// Commit logs and counts its failures.
		if err := s.committer.Commit(ctx, offset-1); err == nil {
			return nil
		}
		b.Wait()
	}
	return fmt.Errorf("committing the offset before the start offset %d: %w", offset, b.ErrCause())
}

func (s *ReaderService) running(ctx context.Context) error {
	level.Info(s.logger).Log("msg", "reader service running")
	s.metrics.reportRunning()
	s.reader.SetPhase(phaseRunning)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Set initial partition state synchronously before starting polling
	if s.stateProvider != nil {
		s.updatePartitionState(ctx)
		// Start monitoring partition state changes in background
		go s.monitorPartitionState(ctx)
	}

	consumer, err := s.consumerFactory(s.committer, log.With(s.logger, "phase", phaseRunning))
	if err != nil {
		return fmt.Errorf("creating consumer: %w", err)
	}

	recordsChan := s.startFetchLoop(ctx)
	wait := consumer.Start(ctx, recordsChan)
	wait()
	return nil
}

// stopping stops the committer, which makes its last commit, then closes the
// Kafka clients that it commits through. The service stops this way whether
// running ran or not: a service stopped right after it started skips running.
func (s *ReaderService) stopping(_ error) error {
	s.committer.Stop()
	s.close()
	return nil
}

// close closes the Kafka clients that NewReaderService created.
func (s *ReaderService) close() {
	for _, c := range s.closers {
		c()
	}
}

func (s *ReaderService) processConsumerLagAtStartup(ctx context.Context, logger log.Logger) error {
	if s.cfg.MaxConsumerLagAtStartup <= 0 {
		level.Debug(logger).Log("msg", "processing consumer lag at startup is disabled")
		return nil
	}

	consumer, err := s.consumerFactory(s.committer, logger)
	if err != nil {
		return fmt.Errorf("failed to create consumer: %w", err)
	}

	recordsCh := make(chan []Record)
	wait := consumer.Start(ctx, recordsCh)
	defer func() {
		close(recordsCh)
		wait()
	}()

	level.Debug(logger).Log("msg", "processing consumer lag at startup")
	_, err = s.fetchUntilLagSatisfied(ctx, s.cfg.MaxConsumerLagAtStartup, logger, recordsCh, time.Since)
	if err != nil {
		level.Error(logger).Log("msg", "failed to catch up", "err", err)
		return err
	}
	level.Debug(logger).Log("msg", "processing consumer lag at startup finished")

	return nil
}

func (s *ReaderService) fetchUntilLagSatisfied(
	ctx context.Context,
	targetLag time.Duration,
	logger log.Logger,
	recordsCh chan<- []Record,
	timeSince func(time.Time) time.Duration,
) (time.Duration, error) {
	b := backoff.New(ctx, backoff.Config{
		MinBackoff: 100 * time.Millisecond,
		MaxBackoff: time.Second,
		// Retry forever (unless context is canceled / deadline exceeded).
		MaxRetries: 0,
	})
	currentLag := time.Duration(0)

	for b.Ongoing() {
		// Send a direct request to the Kafka backend to fetch the partition start offset.
		partitionStartOffset, err := s.offsetManager.PartitionOffset(ctx, s.partitionID, KafkaStartOffset)
		if err != nil {
			level.Warn(logger).Log("msg", "partition reader failed to fetch partition start offset", "err", err)
			b.Wait()
			continue
		}

		consumerGroupLastCommittedOffset, err := s.offsetManager.LastCommittedOffset(ctx, s.partitionID)
		if err != nil {
			level.Warn(logger).Log("msg", "partition reader failed to fetch last committed offset", "err", err)
			b.Wait()
			continue
		}

		// Send a direct request to the Kafka backend to fetch the last produced offset.
		// We intentionally don't use WaitNextFetchLastProducedOffset() to not introduce further
		// latency.
		lastProducedOffsetRequestedAt := time.Now()
		lastProducedOffset, err := s.offsetManager.PartitionOffset(ctx, s.partitionID, KafkaEndOffset)
		if err != nil {
			level.Warn(logger).Log("msg", "partition reader failed to fetch last produced offset", "err", err)
			b.Wait()
			continue
		}

		// Kafka returns the next empty offset so we must subtract 1 to get the oldest written offset.
		lastProducedOffset = lastProducedOffset - 1

		level.Debug(logger).Log(
			"msg",
			"fetched latest offset information",
			"partition_start_offset",
			partitionStartOffset,
			"last_produced_offset",
			lastProducedOffset,
			"last_committed_offset",
			consumerGroupLastCommittedOffset)

		// Ensure there are some records to consume. For example, if the partition has been inactive for a long
		// time and all its records have been deleted, the partition start offset may be > 0 but there are no
		// records to actually consume.
		if partitionStartOffset > lastProducedOffset {
			level.Info(logger).Log("msg", "partition reader found no records to consume because partition is empty", "partition_start_offset", partitionStartOffset, "last_produced_offset", lastProducedOffset)
			return 0, nil
		}

		upToDate := consumerGroupLastCommittedOffset == lastProducedOffset
		if s.startOffsetOverridden {
			// The group's commit may be ahead of the offset consumption started from.
			upToDate = s.lastProcessedOffset >= lastProducedOffset
		}
		if upToDate {
			level.Info(logger).Log("msg", "partition reader found no records to consume because it is already up-to-date", "last_committed_offset", consumerGroupLastCommittedOffset, "last_processed_offset", s.lastProcessedOffset, "last_produced_offset", lastProducedOffset)
			return 0, nil
		}

		// This message is NOT expected to be logged with a very high rate. In this log we display the last measured
		// lag. If we don't have it (lag is zero value), then it will not be logged.
		level.Info(loggerWithCurrentLagIfSet(logger, currentLag)).Log("msg", "partition reader is consuming records to honor target and max consumer lag", "partition_start_offset", partitionStartOffset, "last_produced_offset", lastProducedOffset, "last_processed_offset", s.lastProcessedOffset, "offset_lag", lastProducedOffset-s.lastProcessedOffset)

		for b.Ongoing() {
			// Continue reading until we reached the desired offset.
			if lastProducedOffset <= s.lastProcessedOffset {
				break
			}
			if time.Since(lastProducedOffsetRequestedAt) > time.Minute {
				level.Info(loggerWithCurrentLagIfSet(logger, currentLag)).Log("msg", "partition reader is still consuming records...", "last_processed_offset", s.lastProcessedOffset, "offset_lag", lastProducedOffset-s.lastProcessedOffset)
			}

			timedCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			records, err := s.reader.Poll(timedCtx, -1)
			cancel()

			if err != nil {
				level.Error(logger).Log("msg", "error polling records", "err", err)
				continue
			}
			if len(records) > 0 {
				// A consumer may stop receiving once ctx ends.
				select {
				case recordsCh <- records:
				case <-ctx.Done():
					return 0, ctx.Err()
				}
				s.lastProcessedOffset = records[len(records)-1].Offset
			}
		}

		if b.Err() != nil {
			return 0, b.ErrCause()
		}

		// If it took less than the max desired lag to replay the partition
		// then we can stop here, otherwise we'll have to redo it.
		if currentLag = timeSince(lastProducedOffsetRequestedAt); currentLag <= targetLag {
			return currentLag, nil
		}
	}

	return 0, b.ErrCause()
}

func (s *ReaderService) startFetchLoop(ctx context.Context) chan []Record {
	records := make(chan []Record)
	go func() {
		defer close(records)
		for {
			select {
			case <-ctx.Done():
				return
			default:
				res, err := s.reader.Poll(ctx, -1)
				if err != nil {
					level.Error(s.logger).Log("msg", "error polling records", "err", err)
					continue
				}
				if len(res) > 0 {
					// A consumer may stop receiving once ctx ends, and then
					// nothing would receive this batch.
					select {
					case records <- res:
					case <-ctx.Done():
						return
					}
					s.lastProcessedOffset = res[len(res)-1].Offset
				}
			}
		}
	}()
	return records
}

func (s *serviceMetrics) reportOwnerOfPartition(id int32) {
	s.partition.WithLabelValues(strconv.Itoa(int(id))).Set(1)
}

func (s *serviceMetrics) reportStarting() {
	s.phase.WithLabelValues(phaseStarting).Set(1)
	s.phase.WithLabelValues(phaseRunning).Set(0)
}

func (s *serviceMetrics) reportRunning() {
	s.phase.WithLabelValues(phaseStarting).Set(0)
	s.phase.WithLabelValues(phaseRunning).Set(1)
}

func loggerWithCurrentLagIfSet(logger log.Logger, currentLag time.Duration) log.Logger {
	if currentLag <= 0 {
		return logger
	}

	return log.With(logger, "current_lag", currentLag)
}

func (s *ReaderService) monitorPartitionState(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.updatePartitionState(ctx)
		}
	}
}

func (s *ReaderService) updatePartitionState(ctx context.Context) {
	state, _, err := s.stateProvider.GetPartitionState(ctx)
	if err != nil {
		level.Warn(s.logger).Log("msg", "failed to get partition state", "err", err)
		s.reader.SetPartitionState("unknown")
		return
	}

	var stateStr string
	switch state {
	case ring.PartitionActive:
		stateStr = "active"
	case ring.PartitionInactive:
		stateStr = "inactive"
	case ring.PartitionPending:
		stateStr = "pending"
	default:
		stateStr = "unknown"
	}

	// Get current state to detect changes
	currentReader, ok := s.reader.(*KafkaReader)
	if ok {
		currentReader.partitionStateMu.RLock()
		oldState := currentReader.partitionState
		currentReader.partitionStateMu.RUnlock()

		if oldState != stateStr {
			level.Info(s.logger).Log("msg", "partition state changed", "old_state", oldState, "new_state", stateStr)
		}
	}

	s.reader.SetPartitionState(stateStr)
}
