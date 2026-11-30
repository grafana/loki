// Package chunkbuilder implements the chunk-builder, an experimental target
// that consumes one partition of a Kafka topic to build chunks and a TSDB index
// in object storage. Unlike an ingester, it keeps no WAL, enforces no limits
// and serves no reads.
//
// So far the chunk-builder builds and uploads chunks, stages their TSDB index,
// which nothing publishes yet, checkpoints what it consumed, and registers its
// partition in the chunk-builders' partition ring.
package chunkbuilder

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/modules"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/thanos-io/objstore"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/kafka/partitionring"
	chunkclient "github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/config"
)

const componentName = "chunk-builder"

// Service is the chunk-builder. It consumes one partition of a Kafka topic,
// builds chunks from its records, uploads them and stages their TSDB index.
type Service struct {
	services.Service

	// newReader returns the service that consumes the partition into the
	// builder, as for partition ingesters: a [partition.ReaderService], or a
	// fake in tests. starting calls it after the partition check, since the
	// clients of a reader that never starts are never closed.
	newReader func() (services.Service, error)
	reader    services.Service
	// newOffsets returns what checks the partition and polls the offset lag.
	// starting calls it, and close releases it.
	newOffsets func() (partitionOffsets, error)
	offsets    partitionOffsets
	builder    *builder
	flusher    *flusher
	indexer    *indexer
	// checkpointer writes the checkpoints, and restores the latest one at
	// start.
	checkpointer *checkpointer
	// lifecycler registers the chunk-builder as the owner of its partition in
	// the partition ring, as the partition ingester's.
	lifecycler *ring.PartitionInstanceLifecycler
	// ownership flags the streams that the partition ring routes to another
	// partition, as the ingester's recalculateOwnedStreams.
	ownership services.Service
	// pos is how far the partition is consumed. The consumers advance it, the
	// offset lag is measured from it and checkpoints cut at it.
	pos              *position
	flushCheckPeriod time.Duration
	lagPollInterval  time.Duration
	logger           log.Logger
	watcher          *services.FailureWatcher
	// fatal receives the first failure of a consumer or the checkpointer, as
	// the watcher receives those of the reader and the lifecycler.
	fatal chan error

	// stopSweep, stopLag and stopCheckpoints stop the sweep, the offset lag
	// polls and the checkpoints, and wait for them.
	stopSweep       func()
	stopLag         func()
	stopCheckpoints func()
	// closers stop the chunk, index and checkpoint clients, once nothing
	// uploads.
	closers []func()

	// shutdownMarkerPath is the directory of the shutdown marker, or empty
	// if the prepare-shutdown endpoint is off.
	shutdownMarkerPath string
	// shutdownPrepared is set after prepare-shutdown, so the stop flushes
	// everything and stops Loki, as the ingester's flush and terminate on
	// shutdown.
	shutdownPrepared atomic.Bool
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
// its schema period in schemaCfg, stages each TSDB file with the client in
// indexClients of its table's period, writes its checkpoints to
// checkpointBucket, which must support conditional writes, and registers the
// partition in the chunk-builders' partition ring, which partitionRing
// watches. Every period needs both clients. The service stops the clients and
// closes the bucket.
func New(kafkaCfg kafka.Config, cfg Config, schemaCfg config.SchemaConfig, chunkClients map[config.DayTime]chunkclient.Client, indexClients map[config.DayTime]chunkclient.ObjectClient, checkpointBucket objstore.Bucket, partitionRing ring.PartitionRingReader, reg prometheus.Registerer, logger log.Logger) (*Service, error) {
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
	// Only checkpoints commit, once they hold every record up to the
	// committed offset. Without a commit interval, the committer of the reader
	// service never commits on its own.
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
	if err := validatePrefixOutsideIndex("checkpoint", cfg.CheckpointPathPrefix, schemaCfg); err != nil {
		return nil, err
	}
	if err := checkConditionalWrites(checkpointBucket); err != nil {
		return nil, err
	}
	// The run ID tells the checkpoints and staged files of this process from
	// those of another one, such as a second chunk-builder of the partition.
	run := ulid.Make().String()
	partitionLogger := log.With(logger, "topic", cfg.Topic, "partition", partitionID)
	metrics := newMetrics(reg)
	// The partition and the run name the staged files, as the uploader name
	// of an ingester names its files. The indexer comes before the lifecycler,
	// which creates a KV client.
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
	f.index = ix.head.append

	// The start sets the next offset from the latest checkpoint.
	pos := newPosition(-1)
	store := newCheckpointStore(checkpointBucket, cfg.CheckpointPathPrefix, cfg.Topic, partitionID)
	cp := newCheckpointer(store, b, f, ix, nil, pos, cfg.Topic, partitionID, run, int64(cfg.CheckpointMaxConsumedBytes), metrics, partitionLogger)
	pos.notify = cp.consumed
	var s *Service
	consumerFactory := newConsumerFactory(b, consumerWorkers(readerCfg.MaxConsumerWorkers), pos, func(err error) { s.fail(err) }, metrics, partitionLogger)
	newReader := func() (services.Service, error) {
		return partition.NewReaderService(
			readerCfg,
			partitionID,
			componentName, // The consumer group is set, so the instance ID is only a fallback.
			consumerFactory,
			partitionLogger,
			kafkaReg,
			lifecycler,
		)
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
	s = newService(newReader, newOffsets, b, f, ix, cp, lifecycler, ownership, pos, cfg.FlushCheckPeriod, partitionLogger)
	s.closers = []func(){writer.stop, ix.stager.stop, func() { _ = checkpointBucket.Close() }}
	s.shutdownMarkerPath = cfg.ShutdownMarkerPath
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
// finalizes, whose indexer stages the index of the uploaded chunks, whose
// checkpointer cp checkpoints them, whose lifecycler registers the partition
// in the partition ring, and whose ownership flags the streams that the ring
// routes to another partition. pos is how far the partition is consumed, which
// the reader's consumers advance.
func newService(
	newReader func() (services.Service, error),
	newOffsets func() (partitionOffsets, error),
	b *builder,
	f *flusher,
	ix *indexer,
	cp *checkpointer,
	lifecycler *ring.PartitionInstanceLifecycler,
	ownership services.Service,
	pos *position,
	flushCheckPeriod time.Duration,
	logger log.Logger,
) *Service {
	s := &Service{
		newReader:        newReader,
		newOffsets:       newOffsets,
		builder:          b,
		flusher:          f,
		indexer:          ix,
		checkpointer:     cp,
		lifecycler:       lifecycler,
		ownership:        ownership,
		pos:              pos,
		flushCheckPeriod: flushCheckPeriod,
		lagPollInterval:  offsetLagPollInterval,
		logger:           logger,
		watcher:          services.NewFailureWatcher(),
		fatal:            make(chan error, 1),
		stopSweep:        func() {},
		stopLag:          func() {},
		stopCheckpoints:  func() {},
	}
	s.Service = services.NewBasicService(s.starting, s.running, s.stopping).WithName(componentName)
	return s
}

// starting implements [services.StartingFn]. It restores the latest
// checkpoint, then starts the offset lag polls, the checkpoints, the flush
// workers and the sweep before the reader, as ingesters do, so the chunks of
// the reader's catch-up upload too, and the lag shows its progress. It starts
// the owned streams checks and then the partition ring lifecycler once the
// reader caught up, as the partition ingester does.
func (s *Service) starting(ctx context.Context) error {
	level.Info(s.logger).Log("msg", "starting")
	offsets, err := s.newOffsets()
	if err != nil {
		s.closeWatcher()
		s.close()
		return err
	}
	s.offsets = offsets
	s.checkpointer.offsets = offsets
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
	if err := s.restore(ctx); err != nil {
		s.closeWatcher()
		s.builder.discard()
		s.close()
		return err
	}
	s.startLag()
	reader, err := s.newReader()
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
	s.startCheckpoints()
	s.flusher.start()
	// The restored finalized chunks flush at once, as at the end of a sweep.
	s.builder.enqueueUnflushed()
	s.startSweep()
	if err := services.StartAndAwaitRunning(ctx, s.reader); err != nil {
		s.abortStart()
		return fmt.Errorf("failed to start the partition reader: %w", err)
	}
	// The ownership checks start once the reader caught up, as in ingesters,
	// so the streams of the catch-up are not flushed as not owned.
	if err := services.StartAndAwaitRunning(ctx, s.ownership); err != nil {
		s.abortStart()
		return fmt.Errorf("failed to start the owned streams checks: %w", err)
	}
	// The lifecycler registers the owner of the partition, and creates the
	// partition in the PENDING state if it is missing. The partition becomes
	// ACTIVE once it has had enough owners for long enough.
	if err := services.StartAndAwaitRunning(ctx, s.lifecycler); err != nil {
		s.abortStart()
		return fmt.Errorf("failed to start the partition ring lifecycler: %w", err)
	}
	return nil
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
	s.flusher.stop()
	s.stopCheckpoints()
	s.builder.discard()
	s.indexer.discard()
	s.close()
}

// restore claims the checkpoints of the partition, restores the builder from
// the latest checkpoint, and makes the consumer group's offset agree with it,
// so the reader resumes right after it. The checkpoint is the source of truth:
// the consumer group's offset only follows it.
func (s *Service) restore(ctx context.Context) error {
	start := time.Now()
	cp := s.checkpointer
	if err := cp.store.probe(ctx); err != nil {
		return err
	}
	latest, err := cp.store.latest(ctx)
	if err != nil {
		return err
	}
	committed, err := s.offsets.committed(ctx)
	if err != nil {
		return err
	}
	first, end, err := s.offsets.bounds(ctx)
	if err != nil {
		return err
	}
	if latest == nil && committed >= 0 {
		// Only checkpoints commit, so the checkpoints were lost or moved, for
		// example to another prefix or store. Resuming would lose the chunks
		// that the last checkpoint held.
		return fmt.Errorf("the consumer group has committed offset %d of the partition, but no checkpoint exists under %s: restore the checkpoints, or delete the committed offset to consume the partition from the start", committed, cp.store.dir)
	}
	// Once the claim exists, a chunk-builder that wrote latest cannot write
	// another checkpoint, and nothing deletes the snapshot of latest.
	claimed, err := cp.claim(ctx, latest, first, time.Now())
	if err != nil {
		return err
	}
	if claimed.NextOffset < first {
		return fmt.Errorf("checkpoint %d holds the records before offset %d, but the partition starts at offset %d, so retention deleted records that the chunk-builder never consumed", claimed.Seq, claimed.NextOffset, first)
	}
	if claimed.NextOffset > end {
		return fmt.Errorf("checkpoint %d holds the records before offset %d, but the partition ends at offset %d, as if the topic was recreated", claimed.Seq, claimed.NextOffset, end)
	}
	// The reader resumes after the consumer group's offset.
	switch want := claimed.NextOffset - 1; {
	case want >= 0 && committed != want:
		if err := s.offsets.commit(ctx, want); err != nil {
			return fmt.Errorf("failed to commit offset %d of checkpoint %d to the consumer group: %w", want, claimed.Seq, err)
		}
		level.Info(s.logger).Log("msg", "committed the offset of the checkpoint to the consumer group", "seq", claimed.Seq, "offset", want, "was", committed)
		cp.kafkaCommitted = want
	case want >= 0:
		cp.kafkaCommitted = want
	case committed >= 0:
		return fmt.Errorf("the consumer group has committed offset %d of the partition, but checkpoint %d holds no record", committed, claimed.Seq)
	}
	stats, err := s.builder.restore(cp.store.openSnapshot(ctx, claimed.Snapshot), claimed, time.Now())
	if err != nil {
		return fmt.Errorf("failed to restore the snapshot of checkpoint %d: %w", claimed.Seq, err)
	}
	s.pos.next.Store(claimed.NextOffset)
	s.builder.metrics.restoreDuration.Set(time.Since(start).Seconds())
	level.Info(s.logger).Log("msg", "restored the latest checkpoint", "seq", claimed.Seq, "next_offset", claimed.NextOffset, "series", stats.series, "streams", stats.streams, "open_chunks", stats.open, "unflushed_chunks", stats.unflushed, "duration", time.Since(start))
	return nil
}

// running implements [services.RunningFn]. The reader logs fetch errors and
// keeps polling, and the builder skips what it cannot append, so only a failed
// reader or partition ring lifecycler fails the service, as for ingesters, and
// a gap in the consumed offsets or another chunk-builder that took over the
// checkpoints.
func (s *Service) running(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case err := <-s.watcher.Chan():
		return err
	case err := <-s.fatal:
		return err
	}
}

// fail fails the service with err, unless it already failed.
func (s *Service) fail(err error) {
	level.Error(s.logger).Log("msg", "the chunk-builder failed", "err", err)
	select {
	case s.fatal <- err:
	default:
	}
}

// stopping implements [services.StoppingFn]. It stops the reader first, so
// nothing pushes or enqueues while the sweep, the checkpoints and the flush
// workers stop, then the owned streams checks and the lifecycler, as the
// partition ingester does.
//
// After prepare-shutdown, it flushes the open and unflushed chunks, then
// checkpoints until a checkpoint lists the files of the TSDB head, removes the
// shutdown marker and stops Loki, as the ingester does. Otherwise it makes one
// last checkpoint, which snapshots the open and unflushed chunks instead of
// cutting them, so the next start consumes little again, then discards them:
// flushing them would add chunks that a run to the end never produces.
func (s *Service) stopping(failureCase error) error {
	level.Info(s.logger).Log("msg", "stopping")
	// stopService logs what fails, and running returned a reader that failed.
	_ = s.stopService(s.reader, "partition reader")
	_ = s.stopService(s.ownership, "owned streams checks")
	// The lifecycler removes the owner of the partition only after
	// prepare-shutdown, as the partition ingester's. It logs a failure to
	// remove it but stops cleanly, so the stop checks the ring itself.
	lifecyclerErr := s.stopService(s.lifecycler, "partition ring lifecycler")
	if lifecyclerErr != nil {
		lifecyclerErr = fmt.Errorf("the partition ring lifecycler failed: %w", lifecyclerErr)
	} else if s.lifecycler.RemoveOwnerOnShutdown() {
		ctx, cancel := context.WithTimeout(context.Background(), ownerCheckTimeout)
		lifecyclerErr = checkOwnerRemoved(ctx, s.ringKV, s.instanceID, s.partitionID)
		cancel()
	}
	// Every watched service is terminated, so the watcher has nothing left to
	// report.
	s.closeWatcher()
	s.stopSweep()
	// The last checkpoints run here, so no attempt of the loop runs with them.
	s.stopCheckpoints()
	prepared := s.shutdownPrepared.Load()
	var checkpointErr error
	if prepared {
		level.Info(s.logger).Log("msg", "flushing the open and unflushed chunks on shutdown")
		s.builder.finalizeAll(s.flusher.enqueueImmediate)
		s.flusher.drain()
		// The flushed chunks are published only once a checkpoint lists the
		// files of their head, as the ingester builds and ships its head on
		// stop.
		if err := s.checkpointer.checkpointUntilCommitted(); err != nil {
			checkpointErr = fmt.Errorf("failed to checkpoint on shutdown: %w", err)
		}
	} else {
		s.flusher.stop()
		if err := s.checkpointer.checkpointOnce(context.Background()); err != nil {
			level.Warn(s.logger).Log("msg", "failed to checkpoint on shutdown, the next start restores the previous checkpoint", "err", err)
		}
	}
	open, unflushed := s.builder.discard()
	indexed, pending := s.indexer.discard()
	s.close()
	level.Info(s.logger).Log("msg", "stopped", "dropped_open_chunks", open, "dropped_unflushed_chunks", unflushed, "dropped_tsdb_head_chunks", indexed, "dropped_tsdb_pending_chunks", pending)

	// A prepared chunk-builder released its resources, so it stops Loki, as
	// the ingester does. The module manager logs modules.ErrStopProcess as a
	// stop, not a failure.
	if prepared && failureCase == nil && lifecyclerErr == nil && checkpointErr == nil {
		s.removeShutdownMarker()
		return modules.ErrStopProcess
	}
	// A failed lifecycler, or an owner that it failed to remove, leaves the
	// owner of the partition in the ring, so the stop fails rather than look
	// clean, and the marker stays for the next start, as the ingester fails
	// with the errors of what it stops. So does a prepared stop whose last
	// chunks no checkpoint lists.
	if failureCase == nil && lifecyclerErr != nil {
		return lifecyclerErr
	}
	if failureCase == nil && checkpointErr != nil {
		return checkpointErr
	}
	return failureCase
}

// stopService stops svc and waits for it, and returns the error it failed
// with. A service that already failed cannot be stopped, and running returned
// its failure.
func (s *Service) stopService(svc services.Service, name string) error {
	if svc.State() == services.Failed {
		return svc.FailureCase()
	}
	if err := services.StopAndAwaitTerminated(context.Background(), svc); err != nil {
		level.Warn(s.logger).Log("msg", "failed to stop the "+name, "err", err)
		return err
	}
	return nil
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

// startCheckpoints starts the TSDB head now, and checkpoints until
// stopCheckpoints.
func (s *Service) startCheckpoints() {
	s.indexer.head.reset(time.Now())
	s.stopCheckpoints = run(func(ctx context.Context) {
		s.checkpointer.loop(ctx, s.fail)
	})
}

// startLag polls the offset lag until stopLag.
func (s *Service) startLag() {
	s.stopLag = run(func(ctx context.Context) {
		m := s.builder.metrics
		lagLoop(ctx, s.offsets, &s.pos.next, m.offsetLag, m.offsetLagFails, s.lagPollInterval, s.logger)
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
// chunk, index and checkpoint clients, if the service owns them.
func (s *Service) close() {
	s.stopLag()
	if s.offsets != nil {
		s.offsets.close()
	}
	for _, c := range s.closers {
		c()
	}
}
