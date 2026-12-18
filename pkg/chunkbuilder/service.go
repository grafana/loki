// Package chunkbuilder implements the chunk-builder, an experimental target
// for the backfill path. It consumes one partition of the backfill topic to
// build chunks and a TSDB index in object storage. Unlike an ingester, it keeps
// no WAL, enforces no limits and serves no reads.
//
// So far the chunk-builder builds and uploads chunks, ships their TSDB index
// into the live index tables, as ingesters do, and registers its partition in
// the chunk-builders' partition ring. It commits no offsets yet.
package chunkbuilder

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/modules"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/kafka/partitionring"
	chunkclient "github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/config"
)

const componentName = "chunk-builder"

// stopShipTimeout bounds the shipping of the TSDB head on a stop without
// prepare-shutdown, and the last commit. If either fails, the next start
// consumes more again, which costs time, never data.
const stopShipTimeout = time.Minute

// Service is the chunk-builder. It consumes one partition of a Kafka topic,
// builds chunks from its records, uploads them and ships their TSDB index.
type Service struct {
	services.Service

	// newReader returns the service that consumes the partition into the
	// builder from start, or after the committed offset if start is negative,
	// as for partition ingesters: a [partition.ReaderService], or a fake in
	// tests. starting calls it after the partition check, since the clients of
	// a reader that never starts are never closed.
	newReader func(start int64) (services.Service, error)
	reader    services.Service
	// newOffsets returns what checks the partition and polls the offset lag.
	// starting calls it, and close releases it.
	newOffsets func() (partitionOffsets, error)
	offsets    partitionOffsets
	builder    *builder
	flusher    *flusher
	indexer    *indexer
	// lifecycler registers the chunk-builder as the owner of its partition in
	// the partition ring, as the partition ingester's.
	lifecycler *ring.PartitionInstanceLifecycler
	// ownership flags the streams that the partition ring routes to another
	// partition, as the ingester's recalculateOwnedStreams.
	ownership services.Service
	// next is the next offset to consume, or -1 before the first record. The
	// consumers set it, and the offset lag is measured from it.
	next             *atomic.Int64
	flushCheckPeriod time.Duration
	lagPollInterval  time.Duration
	logger           log.Logger
	watcher          *services.FailureWatcher

	// stopSweep, stopLag, stopRotation and stopPositions stop the sweep, the
	// offset lag polls, the rotations of the TSDB head and the walks for the
	// low watermark, and wait for them.
	stopSweep     func()
	stopLag       func()
	stopRotation  func()
	stopPositions func()
	// positionsInterval is how often the walks run, or 0 for never.
	positionsInterval time.Duration
	// newPositions returns the store of the positions records, or is nil if
	// nothing commits, as in some tests. starting calls it and restores from
	// the store's newest record, and close releases it.
	newPositions func() (positionsStore, error)
	positions    positionsStore
	// committer commits the low watermark once starting restored, or is nil.
	committer *committer
	// topic, run and positionsMaxBytes are what the start and the committer
	// need.
	topic             string
	run               string
	consumerGroup     string
	positionsMaxBytes int
	startFromEnd      bool
	// topicID is the ID of the topic, once starting restored.
	topicID [16]byte
	// checkpointDir is the checkpoint directory, or empty, checkpointInterval
	// how often to checkpoint, and settings the settings that shape chunks.
	// checkpointer writes the checkpoints once starting restored, or is nil,
	// and stopCheckpoints stops its loop.
	checkpointDir      string
	checkpointInterval time.Duration
	settings           checkpointSettings
	checkpointer       *checkpointer
	// blockStore keeps the cut blocks of the chunks off the heap, or is nil.
	blockStore      *blockStore
	stopCheckpoints func()
	// restoredCheckpoint is true once starting restored a checkpoint, the
	// checkpoint restoredSeq.
	restoredCheckpoint bool
	restoredSeq        uint64
	// closers stop the chunk and index clients, once nothing uploads.
	closers []func()

	// shutdownMarkerPath is the directory of the shutdown marker, or empty
	// if the prepare-shutdown endpoint is off.
	shutdownMarkerPath string
	// ownerCheckTimeout bounds how long a prepared stop waits for the
	// partition ring to show that the owner left.
	ownerCheckTimeout time.Duration
	// shutdownPrepared is set after prepare-shutdown, so the stop flushes
	// everything and stops Loki, as the ingester's flush and terminate on
	// shutdown.
	shutdownPrepared atomic.Bool
	// shutdownMtx serializes prepare-shutdown requests with the start of the
	// stop, which reads the preparation once, so a request that arrives
	// later cannot change what the stop does; stoppingStarted is set then.
	shutdownMtx     sync.Mutex
	stoppingStarted bool
	// lost receives the first chunk whose file lost what was written to it,
	// which fails running, and lostChunks is set once any did, so a prepared
	// stop does not look clean.
	lost       chan error
	lostChunks atomic.Bool
	// ringKV is the KV store of the partition ring, where a prepared stop
	// checks that the lifecycler removed instanceID, the owner of
	// partitionID.
	ringKV      kv.Client
	instanceID  string
	partitionID int32
}

// New returns the chunk-builder of the partition that the ordinal suffix of
// cfg.InstanceID names, as for partition ingesters. It consumes cfg.Topic with
// the rest of kafkaCfg, uploads each chunk with the client in chunkClients of
// its schema period in schemaCfg, ships each TSDB file with the client in
// indexClients of its table's period, and registers the partition in the
// chunk-builders' partition ring, which partitionRing watches. Every period
// needs both clients. The service stops the clients.
func New(kafkaCfg kafka.Config, cfg Config, schemaCfg config.SchemaConfig, chunkClients map[config.DayTime]chunkclient.Client, indexClients map[config.DayTime]chunkclient.ObjectClient, partitionRing ring.PartitionRingReader, reg prometheus.Registerer, logger log.Logger) (*Service, error) {
	logger = log.With(logger, "component", componentName)

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid chunk-builder config: %w", err)
	}
	// Loki validates the Kafka config only when the ingesters consume Kafka,
	// so validate it here. The chunk-builder topic and consumer group replace
	// those of the ingesters.
	readerCfg := kafkaCfg
	readerCfg.Topic = cfg.Topic
	readerCfg.ConsumerGroup = cfg.ConsumerGroup
	// Nothing commits until a checkpoint holds every record up to the
	// committed offset. Without a commit interval, the committer of the reader
	// service commits nothing.
	readerCfg.ConsumerGroupOffsetCommitInterval = 0
	if err := readerCfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid kafka config: %w", err)
	}

	writer, err := newPeriodWriter(schemaCfg, chunkClients)
	if err != nil {
		return nil, err
	}

	partitionID, err := partitionring.ExtractPartitionID(cfg.InstanceID)
	if err != nil {
		return nil, fmt.Errorf("calculating the chunk-builder partition ID: %w", err)
	}
	if err := checkOrdinalSuffix(cfg.InstanceID, partitionID); err != nil {
		return nil, err
	}
	partitionLogger := log.With(logger, "topic", cfg.Topic, "partition", partitionID)
	metrics := newMetrics(reg)
	// The partition and the run name the shipped files, as the uploader name
	// of an ingester names its files. The run keeps the names of two processes
	// apart, so no file of the live index is ever overwritten with other
	// contents: neither by another owner of the partition, nor after a clock
	// that stepped back across a restart. The indexer comes before the
	// lifecycler, which creates a KV client.
	run := ulid.Make().String()
	ix, err := newIndexer(cfg, schemaCfg, indexClients, fmt.Sprintf("%s-%d-%s", componentName, partitionID, run), metrics, partitionLogger)
	if err != nil {
		return nil, err
	}
	lifecycler, ringKV, err := newPartitionLifecycler(cfg, partitionID, reg, partitionLogger)
	if err != nil {
		return nil, err
	}
	// The reader service and the Kafka clients register the metrics of
	// partition ingesters, so prefix them: an ingester in the same process
	// registers the same names.
	kafkaReg := prometheus.WrapRegistererWithPrefix("loki_chunk_builder_", reg)

	b := newBuilder(cfg, schemaCfg, metrics, partitionLogger)
	f := newFlusher(cfg, b, writer, metrics, partitionLogger)
	b.enqueue = f.enqueue
	b.shipped = ix.shipped.Load
	f.index = ix.head.append

	next := atomic.NewInt64(-1)
	b.consumed = next.Load
	consumerFactory := newConsumerFactory(b, consumerWorkers(readerCfg.MaxConsumerWorkers), next, metrics, partitionLogger)
	newReader := func(start int64) (services.Service, error) {
		r, err := partition.NewReaderService(
			readerCfg,
			partitionID,
			componentName, // The consumer group is set, so the instance ID is only a fallback.
			consumerFactory,
			partitionLogger,
			kafkaReg,
			lifecycler,
		)
		if err != nil {
			return nil, err
		}
		if start >= 0 {
			// The reader starts where the restore resolved, without a
			// commit: a restored checkpoint moves it past the commit, which
			// stays where the positions record says.
			r.SetStartOffsetFunc(func(context.Context, int64) (int64, bool, error) { return start, true, nil }, false)
		}
		return r, nil
	}
	// One Kafka client checks the partition and polls the offset lag, as the
	// partition reader's offset manager fetches offsets.
	newOffsets := func() (partitionOffsets, error) {
		c, err := client.NewReaderClient("chunk-builder-offsets", readerCfg, partitionLogger, kafkaReg)
		if err != nil {
			return nil, fmt.Errorf("failed to create kafka client: %w", err)
		}
		return &kafkaOffsets{
			client:     c,
			manager:    partition.NewKafkaOffsetManagerFromClient(c, readerCfg, componentName, partitionLogger),
			topic:      cfg.Topic,
			partition:  partitionID,
			autoCreate: readerCfg.AutoCreateTopicEnabled,
		}, nil
	}
	ownership := newOwnershipService(partitionID, partitionRing, b, cfg.OwnedStreamsCheckInterval, partitionLogger)
	s := newService(newReader, newOffsets, b, f, ix, lifecycler, ownership, next, cfg.FlushCheckPeriod, partitionLogger)
	s.closers = []func(){writer.stop, ix.shipper.stop}
	s.shutdownMarkerPath = cfg.ShutdownMarkerPath
	s.positionsInterval = cfg.PositionsInterval
	// The positions producer uses the writer's address and client ID, as
	// distributors do, since some clusters serve produces and fetches on
	// different addresses. Partition ingesters never produce, so a config
	// copied from theirs must add them.
	positionsCfg := readerCfg
	positionsCfg.Topic = cfg.positionsTopic()
	s.newPositions = func() (positionsStore, error) {
		return newKafkaPositions(positionsCfg, partitionID, int(cfg.PositionsMaxBytes), cfg.PositionsTopicRetention, cfg.PositionsTopicCreate, kafkaReg, partitionLogger)
	}
	s.topic, s.run, s.consumerGroup = cfg.Topic, run, cfg.ConsumerGroup
	s.positionsMaxBytes = int(cfg.PositionsMaxBytes)
	s.startFromEnd = cfg.StartFromEnd
	s.checkpointDir, s.checkpointInterval = cfg.CheckpointDirectory, cfg.CheckpointInterval
	if cfg.BlockStoreEnabled {
		s.setBlockStore(newBlockStore(filepath.Join(cfg.CheckpointDirectory, blockStoreDir), chunkFileSizesFor(cfg), cfg.BlockStoreMaxFiles, metrics, partitionLogger))
	}
	s.settings = newCheckpointSettings(cfg, schemaCfg)
	s.ringKV, s.instanceID, s.partitionID = ringKV, cfg.InstanceID, partitionID
	return s, nil
}

// ordinalSuffix matches the ordinal suffix of a StatefulSet pod name, as
// partitionring.ExtractPartitionID does.
var ordinalSuffix = regexp.MustCompile(`-([0-9]+)$`)

// checkOrdinalSuffix returns an error if instanceID has an ordinal suffix that
// is not partitionID. As for partition ingesters,
// partitionring.ExtractPartitionID maps an ID that contains local to partition
// 0 before it reads the suffix, so every replica of a StatefulSet named
// chunk-builder-local would consume partition 0. Invariant 2 allows one
// chunk-builder per partition, so such an ID fails the start instead.
func checkOrdinalSuffix(instanceID string, partitionID int32) error {
	match := ordinalSuffix.FindStringSubmatch(instanceID)
	if match == nil {
		return nil
	}
	if n, err := strconv.ParseInt(match[1], 10, 32); err == nil && int32(n) == partitionID {
		return nil
	}
	return fmt.Errorf("the instance ID %s has the ordinal suffix %s but maps to partition %d, as for partition ingesters, because it contains local: set -chunk-builder.instance-id to an ID without local", instanceID, match[1], partitionID)
}

// consumerWorkers returns the number of consumer workers for
// -kafka.max-consumer-workers. Below 1 it is the number of CPUs, as the flag
// intends for 0.
func consumerWorkers(configured int) int {
	if configured < 1 {
		return runtime.GOMAXPROCS(0)
	}
	return configured
}

// newService returns a Service whose reader, from newReader, applies the
// records of the partition to b, whose flusher uploads the chunks that b
// finalizes, whose indexer ships the index of the uploaded chunks, whose
// lifecycler registers the partition in the partition ring, and whose
// ownership flags the streams that the ring routes to another partition. next
// is the next offset to consume, which the reader's consumers set.
func newService(
	newReader func(start int64) (services.Service, error),
	newOffsets func() (partitionOffsets, error),
	b *builder,
	f *flusher,
	ix *indexer,
	lifecycler *ring.PartitionInstanceLifecycler,
	ownership services.Service,
	next *atomic.Int64,
	flushCheckPeriod time.Duration,
	logger log.Logger,
) *Service {
	s := &Service{
		newReader:         newReader,
		newOffsets:        newOffsets,
		builder:           b,
		flusher:           f,
		indexer:           ix,
		lifecycler:        lifecycler,
		ownership:         ownership,
		next:              next,
		flushCheckPeriod:  flushCheckPeriod,
		lagPollInterval:   offsetLagPollInterval,
		ownerCheckTimeout: ownerCheckTimeout,
		logger:            logger,
		watcher:           services.NewFailureWatcher(),
		lost:              make(chan error, 1),
		stopSweep:         func() {},
		stopPositions:     func() {},
		stopCheckpoints:   func() {},
		stopLag:           func() {},
		stopRotation:      func() {},
	}
	f.onLost = s.chunkLost
	s.Service = services.NewBasicService(s.starting, s.running, s.stopping).WithName(componentName)
	return s
}

// chunkLost learns of a chunk whose file lost what was written to it. Only
// consuming its records again builds it, so the service stops, and a restart
// resumes before it.
func (s *Service) chunkLost(err error) {
	s.lostChunks.Store(true)
	select {
	case s.lost <- err:
	default:
	}
}

// starting implements [services.StartingFn]. It starts the offset lag polls,
// the flush workers and the sweep before the reader, as ingesters do, so the
// chunks of the reader's catch-up upload too, and the lag shows its progress.
// It starts the owned streams checks and then the partition ring lifecycler
// once the reader caught up, as the partition ingester does.
func (s *Service) starting(ctx context.Context) error {
	level.Info(s.logger).Log("msg", "starting")
	offsets, err := s.newOffsets()
	if err != nil {
		s.closeWatcher()
		s.close()
		return err
	}
	s.offsets = offsets
	if err := offsets.check(ctx); err != nil {
		s.closeWatcher()
		s.close()
		return err
	}
	if err := s.applyShutdownMarker(); err != nil {
		s.closeWatcher()
		s.close()
		return fmt.Errorf("failed to check the chunk-builder shutdown marker: %w", err)
	}
	// Two chunk-builders that share a checkpoint directory would read and
	// remove each other's checkpoints and chunk files, so the second fails.
	if s.checkpointDir != "" {
		unlock, err := lockDirectory(s.checkpointDir)
		if err != nil {
			s.closeWatcher()
			s.close()
			return err
		}
		s.closers = append(s.closers, unlock)
	}
	// The block store starts before the restore, which moves the blocks of
	// a checkpoint into it.
	if s.blockStore != nil {
		if err := s.blockStore.start(); err != nil {
			s.closeWatcher()
			s.close()
			return err
		}
	}
	// The head starts before the restore, which indexes the pending refs of
	// a checkpoint in it.
	s.indexer.head.reset(time.Now())
	if err := s.restore(ctx); err != nil {
		s.closeWatcher()
		s.close()
		return fmt.Errorf("failed to restore the positions of the partition: %w", err)
	}
	if err := s.newCheckpointer(); err != nil {
		s.closeWatcher()
		s.close()
		return err
	}
	if s.restoredCheckpoint {
		// A start uses a checkpoint only with a positions record of its run.
		// So write one of this run before the run's first record, or a
		// crash after that record would find none it can use.
		if err := s.checkpointer.checkpoint(time.Now()); err != nil {
			level.Warn(s.logger).Log("msg", "failed to checkpoint the restored state, so a crash before the next checkpoint consumes again from the low watermark", "err", err)
		}
	}
	s.startLag()
	reader, err := s.newReader(s.next.Load())
	if err != nil {
		s.closeWatcher()
		s.close()
		return fmt.Errorf("failed to create the partition reader: %w", err)
	}
	s.reader = reader
	// Watch the reader and the lifecycler before they start, so no failure is
	// lost. The watcher sends a failure on an unbuffered channel, so its
	// listener blocks until running receives it, or until closeWatcher drains
	// it.
	s.watcher.WatchService(reader)
	s.watcher.WatchService(s.lifecycler)
	s.startRotation()
	s.flusher.start()
	s.startSweep()
	s.startPositions()
	s.startCheckpoints()
	// From here on, a start that is stopped, as by a SIGTERM during the
	// reader's catch-up, returns without an error, so the service stops as
	// a running one does: it ships, commits and checkpoints what the catch-up
	// built, or flushes it after prepare-shutdown. Undoing the start would
	// discard it, which a partition that is being removed never builds again.
	// The reader, the checks and the lifecycler run with contexts of their
	// own, as the ingester's lifecycler does, so only stopping stops them, in
	// its order, once it read the preparation: with the start's context, a
	// SIGTERM would stop the lifecycler before a prepare-shutdown request
	// that was being answered took effect.
	if err := startService(ctx, s.reader); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		s.abortStart()
		return fmt.Errorf("failed to start the partition reader: %w", err)
	}
	// The ownership checks start once the reader caught up, as in ingesters,
	// so the streams of the catch-up are not flushed as not owned.
	if err := startService(ctx, s.ownership); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		s.abortStart()
		return fmt.Errorf("failed to start the owned streams checks: %w", err)
	}
	// The lifecycler registers the owner of the partition, and creates the
	// partition in the PENDING state if it is missing. The partition becomes
	// ACTIVE once it has had enough owners for long enough.
	if err := startService(ctx, s.lifecycler); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		s.abortStart()
		return fmt.Errorf("failed to start the partition ring lifecycler: %w", err)
	}
	return nil
}

// startService starts svc with a context of its own, so that only stopping or
// abortStart stop it, and waits until it runs, fails, or ctx ends.
func startService(ctx context.Context, svc services.Service) error {
	if err := svc.StartAsync(context.Background()); err != nil {
		return err
	}
	return svc.AwaitRunning(ctx)
}

// abortStart undoes a start that failed once the reader exists.
func (s *Service) abortStart() {
	// Wait until the reader stops pushing, since the flusher cannot take
	// flushes once it stops. A service that never started stops at once.
	_ = services.StopAndAwaitTerminated(context.Background(), s.reader)
	_ = services.StopAndAwaitTerminated(context.Background(), s.ownership)
	_ = services.StopAndAwaitTerminated(context.Background(), s.lifecycler)
	s.closeWatcher()
	s.stopSweep()
	s.stopPositions()
	s.stopCheckpoints()
	s.flusher.stop()
	s.stopRotation()
	s.builder.discard()
	s.indexer.discard()
	s.close()
}

// running implements [services.RunningFn]. The reader logs fetch errors and
// keeps polling, and the builder skips what it cannot append, so only a failed
// reader or partition ring lifecycler fails the service, as for ingesters.
func (s *Service) running(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case err := <-s.watcher.Chan():
		return err
	case err := <-s.lost:
		return fmt.Errorf("the block store lost a chunk, so the chunk-builder stops for a restart to build it again from Kafka: %w", err)
	}
}

// stopping implements [services.StoppingFn]. It stops the reader first, so
// nothing pushes or enqueues while the sweep and the flush workers stop, then
// the owned streams checks and the lifecycler, as the partition ingester does.
//
// After prepare-shutdown, it flushes the open and unflushed chunks, ships the
// TSDB head, removes the shutdown marker and stops Loki, as the ingester does.
// Otherwise it ships the head once, makes the last commit, checkpoints if it
// checkpoints, and discards the open and unflushed chunks: the next start
// restores them or consumes their entries again from the low watermark, and
// flushing them now would cut chunks where the stop happened.
func (s *Service) stopping(failureCase error) error {
	level.Info(s.logger).Log("msg", "stopping")
	// The preparation is read once, before the lifecycler stops, which
	// removes the owner only if it was prepared, and prepare-shutdown
	// requests answer 503 from now on, so the stop does what it read.
	s.shutdownMtx.Lock()
	s.stoppingStarted = true
	prepared := s.shutdownPrepared.Load()
	s.shutdownMtx.Unlock()
	// stopService logs what fails, and running returned a reader that failed.
	_ = s.stopService(s.reader, "partition reader")
	_ = s.stopService(s.ownership, "owned streams checks")
	lifecyclerErr := s.stopLifecycler()
	// Every watched service is terminated, so the watcher has nothing left to
	// report.
	s.closeWatcher()
	s.stopSweep()
	s.stopPositions()
	s.stopCheckpoints()
	if prepared {
		level.Info(s.logger).Log("msg", "flushing the open and unflushed chunks on shutdown")
		s.builder.finalizeAll(s.flusher.enqueueImmediate)
		s.flusher.drain()
		// The flushed chunks are indexed only if the head is shipped, as the
		// ingester builds and ships its head on stop.
		s.stopRotation()
		s.indexer.rotateUntilShipped()
	} else {
		s.flusher.stop()
		s.stopRotation()
		if s.committer != nil {
			// Ship the refs of the chunks that uploaded, so the last commit
			// covers them, and the next start consumes less again.
			ctx, cancel := context.WithTimeout(context.Background(), stopShipTimeout)
			if _, err := s.indexer.rotate(ctx, time.Now(), true); err != nil {
				level.Warn(s.logger).Log("msg", "failed to ship the TSDB head on stop, so the next start consumes its chunks again", "err", err)
			}
			cancel()
		}
	}
	if s.committer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), stopShipTimeout)
		if err := s.committer.commit(ctx, time.Now()); err != nil {
			level.Warn(s.logger).Log("msg", "failed the last commit of the low watermark, so the next start resumes from the last one", "err", err)
		}
		cancel()
	}
	// The checkpoint follows the last commit, which is small, so a stop that
	// runs out of time loses the checkpoint rather than the commit. A start
	// can use a checkpoint older than the newest record.
	if s.checkpointer != nil {
		if prepared {
			// Everything is durable, and the partition may get another owner.
			s.checkpointer.remove()
		} else if err := s.checkpointer.checkpoint(time.Now()); err != nil {
			// Nothing consumes, flushes or ships any more, so the checkpoint
			// holds what the stop discards.
			level.Warn(s.logger).Log("msg", "failed to checkpoint on stop, so the next start restores an older checkpoint or consumes again from the low watermark", "err", err)
		}
	}
	open, unflushed := s.builder.discard()
	indexed, pending := s.indexer.discard()
	s.close()
	level.Info(s.logger).Log("msg", "stopped", "discarded_open_chunks", open, "discarded_unflushed_chunks", unflushed, "discarded_tsdb_head_chunks", indexed, "discarded_tsdb_pending_chunks", pending)

	// A prepared chunk-builder released its resources, so it stops Loki, as
	// the ingester does. The module manager logs modules.ErrStopProcess as a
	// stop, not a failure.
	if prepared && s.lostChunks.Load() && failureCase == nil {
		// Chunks that the block store lost did not flush, so the stop is not
		// clean, and the marker stays: the next start builds them again
		// from Kafka, and flushes them.
		failureCase = errors.New("the block store lost chunks, which did not flush: the next start builds them again")
	}
	if prepared && failureCase == nil && lifecyclerErr == nil {
		s.removeShutdownMarker()
		return modules.ErrStopProcess
	}
	// A failed lifecycler, or an owner that it failed to remove, leaves the
	// owner of the partition in the ring, so the stop fails rather than look
	// clean, and the marker stays for the next start, as the ingester fails
	// with the errors of what it stops.
	if failureCase == nil && lifecyclerErr != nil {
		return lifecyclerErr
	}
	return failureCase
}

// stopService stops svc and waits for it, and returns the error it failed
// with. A service that already failed cannot be stopped, and running returned
// its failure.
func (s *Service) stopService(svc services.Service, name string) error {
	switch svc.State() {
	case services.Failed:
		return svc.FailureCase()
	case services.Starting:
		// The stop cuts its start short, as a SIGTERM during the reader's
		// catch-up does, which fails it: that is no failure of its own.
		_ = services.StopAndAwaitTerminated(context.Background(), svc)
		return nil
	}
	if err := services.StopAndAwaitTerminated(context.Background(), svc); err != nil {
		level.Warn(s.logger).Log("msg", "failed to stop the "+name, "err", err)
		return err
	}
	return nil
}

// stopLifecycler stops the lifecycler, and returns an error if it failed or,
// after prepare-shutdown, if the owner of the partition is still in the ring.
// The lifecycler removes the owner only after prepare-shutdown, as the
// partition ingester's, in its stopping. It logs a failure to remove it but
// stops cleanly, so the stop checks the ring itself.
//
// A lifecycler whose start the stop cut short, or that never started, as
// after a SIGTERM during the reader's catch-up, never runs its stopping. The
// previous run's owner may then still be in the ring, since a stop without
// prepare-shutdown keeps it, so a prepared stop removes it itself, as the
// lifecycler would.
func (s *Service) stopLifecycler() error {
	state := s.lifecycler.State()
	ran := state != services.New && state != services.Starting
	if err := s.stopService(s.lifecycler, "partition ring lifecycler"); err != nil {
		return fmt.Errorf("the partition ring lifecycler failed: %w", err)
	}
	if !s.lifecycler.RemoveOwnerOnShutdown() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.ownerCheckTimeout)
	defer cancel()
	if !ran {
		if err := removeOwner(ctx, s.ringKV, s.instanceID); err != nil {
			return fmt.Errorf("failed to remove the owner %s of partition %d from the partition ring: %w", s.instanceID, s.partitionID, err)
		}
	}
	return checkOwnerRemoved(ctx, s.ringKV, s.instanceID, s.partitionID)
}

// startSweep runs the sweep until stopSweep. After each sweep, the flush rate
// follows the queued flushes, as in ingesters.
func (s *Service) startSweep() {
	s.stopSweep = run(func(ctx context.Context) {
		sweepLoop(ctx, func(now time.Time) {
			s.builder.sweep(now)
			s.flusher.setFlushRate()
		}, s.flushCheckPeriod, s.logger)
	})
}

// startPositions walks the streams every positions interval until
// stopPositions, and sets the metrics of the low watermark.
func (s *Service) startPositions() {
	if s.positionsInterval <= 0 {
		return
	}
	s.stopPositions = run(func(ctx context.Context) {
		ticker := time.NewTicker(s.positionsInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.positionsTick(ctx, time.Now())
			case <-ctx.Done():
				return
			}
		}
	})
}

// positionsTick commits the low watermark at now, or only walks for its
// metrics if nothing commits. A failure is logged, and the next tick tries
// again.
func (s *Service) positionsTick(ctx context.Context, now time.Time) {
	if s.committer == nil {
		s.walk(now)
		return
	}
	if err := s.committer.commit(ctx, now); err != nil && ctx.Err() == nil {
		level.Warn(s.logger).Log("msg", "failed to commit the low watermark, the next positions interval tries again", "err", err)
	}
}

// walk walks the streams for the low watermark at now, and sets its metrics.
// It returns false before the first record, when nothing was consumed.
func (s *Service) walk(now time.Time) (watermark, bool) {
	next := s.next.Load()
	if next < 0 {
		return watermark{}, false
	}
	wm := s.builder.watermark(next, s.indexer.shipped.Load())
	observeWatermark(s.builder.metrics, wm, now)
	return wm, true
}

// restore finds where the partition resumes, with resolveRestore, applies it
// to the builder and creates the committer.
func (s *Service) restore(ctx context.Context) error {
	if s.newPositions == nil {
		return nil
	}
	store, err := s.newPositions()
	if err != nil {
		return err
	}
	s.positions = store
	topicID, partitions, err := s.offsets.describe(ctx)
	if err != nil {
		return err
	}
	if err := store.ensure(ctx, partitions); err != nil {
		return err
	}
	// A topic that the chunk-builder did not create may accept smaller
	// messages than the max record, which would fail every commit.
	maxBytes := s.positionsMaxBytes
	if limit, err := store.maxMessageBytes(ctx); err != nil {
		level.Warn(s.logger).Log("msg", "failed to read the max message size of the positions topic, so records keep their max size until the topic refuses one", "err", err)
	} else if limit > 0 && recordBytesFor(limit, maxBytes) < maxBytes {
		maxBytes = recordBytesFor(limit, maxBytes)
		level.Warn(s.logger).Log("msg", "the positions topic accepts smaller messages than -chunk-builder.positions-max-bytes, so records are smaller", "max_message_bytes", limit, "max_bytes", maxBytes)
	}
	s.topicID = topicID
	header := positionsRecord{topic: s.topic, topicID: topicID, partition: s.partitionID, run: s.run, group: s.consumerGroup}
	var checkpoints *checkpointLoader
	if s.checkpointDir != "" {
		checkpoints = &checkpointLoader{
			dir:  s.checkpointDir,
			want: checkpointHeader{topic: s.topic, topicID: topicID, partition: s.partitionID, settings: s.settings},
			now:  time.Now,
		}
	}
	var restored *restoredCheckpoint
	s.committer, restored, err = resolveRestore(ctx, s.offsets, store, header, s.builder, s.indexer, s.next, maxBytes, s.startFromEnd, checkpoints, s.logger)
	s.restoredCheckpoint = restored != nil
	if restored != nil {
		s.restoredSeq = restored.seq
	}
	return err
}

// newCheckpointer creates the checkpointer, if the chunk-builder checkpoints.
func (s *Service) newCheckpointer() error {
	if s.checkpointDir == "" {
		return nil
	}
	header := checkpointHeader{topic: s.topic, topicID: s.topicID, partition: s.partitionID, run: s.run, settings: s.settings}
	c, err := newCheckpointer(s.checkpointDir, header, s.builder, s.next, s.indexer.shipped.Load, s.builder.metrics, s.logger)
	if err != nil {
		return err
	}
	if s.restoredCheckpoint && s.committer != nil {
		c.keepRestored(s.restoredSeq, s.committer.recorded)
	}
	if s.blockStore != nil {
		// A checkpoint never copies what a chunk file lost, and it reads the
		// blocks of the open chunks, which makes their pages recently used
		// again.
		c.beforeCheckpoint = s.blockStore.checkWriteback
		c.afterCheckpoint = s.blockStore.cool
	}
	s.checkpointer = c
	return nil
}

// startCheckpoints checkpoints every checkpoint interval until
// stopCheckpoints. A failure is logged, and the next interval tries again.
func (s *Service) startCheckpoints() {
	if s.checkpointer == nil {
		return
	}
	s.stopCheckpoints = run(func(ctx context.Context) {
		ticker := time.NewTicker(s.checkpointInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := s.checkpointer.checkpoint(time.Now()); err != nil {
					level.Warn(s.logger).Log("msg", "failed to checkpoint, the next checkpoint interval tries again", "err", err)
				}
			case <-ctx.Done():
				return
			}
		}
	})
}

// setBlockStore makes the builder keep the cut blocks of its chunks in store,
// which starting starts and the service closes once every chunk is released.
func (s *Service) setBlockStore(store *blockStore) {
	s.blockStore = store
	s.builder.blockStores = store
	s.closers = append(s.closers, store.close)
}

// startRotation rotates the TSDB head, which starting reset, until
// stopRotation.
func (s *Service) startRotation() {
	s.stopRotation = run(s.indexer.loop)
}

// startLag polls the offset lag until stopLag.
func (s *Service) startLag() {
	s.stopLag = run(func(ctx context.Context) {
		m := s.builder.metrics
		lagLoop(ctx, s.offsets, s.next, m.offsetLag, m.offsetLagFails, s.lagPollInterval, s.logger)
	})
}

// run runs fn in a goroutine, and returns a function that ends fn's context
// and waits for fn to return.
func run(fn func(ctx context.Context)) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// closeWatcher stops the watcher. It drains a failure that running did not
// receive, since closing waits for the listener, which blocks until its failure
// is received.
func (s *Service) closeWatcher() {
	go func() {
		for range s.watcher.Chan() { // Drain until Close closes the channel.
		}
	}()
	s.watcher.Close()
}

// close stops the offset lag polls, closes their Kafka client and stops the
// chunk clients, if the service owns them.
func (s *Service) close() {
	s.stopLag()
	if s.positions != nil {
		s.positions.close()
	}
	if s.offsets != nil {
		s.offsets.close()
	}
	for _, c := range s.closers {
		c()
	}
}
