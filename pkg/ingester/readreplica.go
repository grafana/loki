package ingester

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kadm"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/compactor/retention"
	"github.com/grafana/loki/v3/pkg/distributor/writefailures"
	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/kafka/partitionring"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/validation"
)

// readReplicaStartMargin is how much older than the retain period the records
// are that a read replica consumes when it has nothing to resume from, so
// that it holds every chunk the retain period covers.
const readReplicaStartMargin = 15 * time.Minute

// ReadReplicaConfig configures the read-replica target.
type ReadReplicaConfig struct {
	InstanceID         string        `yaml:"instance_id" doc:"default=<hostname>"`
	ConsumerGroup      string        `yaml:"consumer_group"`
	Directory          string        `yaml:"directory"`
	RetainPeriod       time.Duration `yaml:"retain_period"`
	SweepInterval      time.Duration `yaml:"sweep_interval"`
	CheckpointInterval time.Duration `yaml:"checkpoint_interval"`
	DiskFullThreshold  float64       `yaml:"disk_full_threshold"`
	StartFromEnd       bool          `yaml:"start_from_end"`
	ConcurrentSpills   int           `yaml:"concurrent_spills"`

	Ring ReadReplicaRingConfig `yaml:"ring"`
}

// RegisterFlags registers the read replica's flags.
func (cfg *ReadReplicaConfig) RegisterFlags(f *flag.FlagSet) {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = ""
	}
	f.StringVar(&cfg.InstanceID, "read-replica.instance-id", hostname, "The ID of the read replica. Its trailing number is the Kafka partition it consumes, as for partition ingesters.")
	f.StringVar(&cfg.ConsumerGroup, "read-replica.kafka.consumer-group", "read-replica", "The Kafka consumer group the read replica commits its offsets to, to report its lag. It must differ from the ingesters' consumer groups. The read replica never resumes from its commits.")
	f.StringVar(&cfg.Directory, "read-replica.directory", "read-replica", "The directory where the read replica keeps its closed chunks, in the chunks subdirectory. Put it on a persistent volume, so that a restarted read replica serves its chunks without consuming them again.")
	f.DurationVar(&cfg.RetainPeriod, "read-replica.retain-period", 3*time.Hour, "How long the read replica keeps a chunk after it was cut. A chunk is cut when it's full, past its max age, or idle; an idle chunk counts as cut one idle period after its newest Kafka record. It should cover -querier.query-ingesters-within.")
	f.DurationVar(&cfg.SweepInterval, "read-replica.sweep-interval", 30*time.Second, "How often the read replica closes idle chunks, moves the closed chunks to its directory, and evicts the chunks past the retain period.")
	f.DurationVar(&cfg.CheckpointInterval, "read-replica.checkpoint-interval", 5*time.Minute, "How often the read replica checkpoints the chunks it has in memory, and where each stream resumes, to its directory. It also checkpoints when it stops. A restarted read replica consumes its partition again from its latest checkpoint.")
	f.Float64Var(&cfg.DiskFullThreshold, "read-replica.disk-full-threshold", 0.90, "The usage (0.0 to 1.0) of the directory's filesystem at which the read replica stops consuming its partition, until eviction frees space. Set to 0 to never stop.")
	f.IntVar(&cfg.ConcurrentSpills, "read-replica.concurrent-spills", 8, "How many closed chunks the read replica moves to chunk files at once. Sweeps queue the streams with closed chunks, and as many workers move them, each stream's oldest first. Set to 0 to move them during the sweeps, one at a time.")
	f.BoolVar(&cfg.StartFromEnd, "read-replica.start-from-end", false, "Without a checkpoint to resume from, start consuming the partition at its end, instead of consuming the last retain period again. The read replica then holds less than the retain period until it has run that long, so it can't be used with -read-replica.ring.enabled.")
	cfg.Ring.RegisterFlags(f)
}

// chunksDir returns the directory of the chunk files.
func (cfg *ReadReplicaConfig) chunksDir() string {
	return filepath.Join(cfg.Directory, "chunks")
}

// Validate validates the config.
func (cfg *ReadReplicaConfig) Validate() error {
	if cfg.ConsumerGroup == "" {
		return errors.New("the read replica's consumer group must be set")
	}
	if cfg.Directory == "" {
		return errors.New("the read replica's directory must be set")
	}
	if cfg.DiskFullThreshold < 0 || cfg.DiskFullThreshold > 1 {
		return fmt.Errorf("the read replica's disk full threshold %v must be between 0 and 1", cfg.DiskFullThreshold)
	}
	if cfg.RetainPeriod <= 0 {
		return errors.New("the read replica's retain period must be positive")
	}
	if cfg.SweepInterval <= 0 {
		return errors.New("the read replica's sweep interval must be positive")
	}
	if cfg.CheckpointInterval <= 0 {
		return errors.New("the read replica's checkpoint interval must be positive")
	}
	if cfg.ConcurrentSpills < 0 {
		return errors.New("the read replica's concurrent spills must not be negative")
	}
	if _, err := partitionring.ExtractPartitionID(cfg.InstanceID); err != nil {
		return fmt.Errorf("the read replica's instance ID: %w", err)
	}
	if cfg.StartFromEnd && cfg.Ring.Enabled {
		return errors.New("a read replica that starts from the end of its partition can't join the rings: queriers would miss what it didn't consume")
	}
	return cfg.Ring.Validate()
}

// A ReadReplica consumes a Kafka partition, as a partition ingester does, and
// serves the ingester query API from what it consumed. It never writes to
// object storage or to an index, and has no WAL: it keeps each chunk for the
// retain period after the chunk was cut, then drops it. It keeps open chunks
// in memory, and closed ones in local files, which it serves again after a
// restart. It accepts every entry the ingesters may have accepted, since it
// doesn't share their limits' history.
type ReadReplica struct {
	services.Service

	cfg           ReadReplicaConfig
	ingesterCfg   Config
	periodConfigs []config.PeriodConfig
	limits        Limits
	tenantConfigs *runtime.TenantConfigs
	logger        log.Logger

	metrics              *ingesterMetrics
	replicaMetrics       *readReplicaMetrics
	limiter              *Limiter
	streamRateCalculator *StreamRateCalculator
	writeFailures        *writefailures.Manager
	tenantsRetention     *retention.TenantsRetention

	kafkaCfg    kafka.Config
	partitionID int32
	reader      *partition.ReaderService
	watcher     *services.FailureWatcher

	instancesMtx sync.RWMutex
	instances    map[string]*instance

	// nextOffset is the first offset whose record the replica may not have
	// applied: it applied every record before it.
	nextOffset atomic.Int64
	// checkpointOffset is where the restored checkpoint resumes from, if
	// there's one.
	checkpointOffset   int64
	restoredCheckpoint bool
	checkpointSeq      uint64
	checkpointDone     chan struct{}
	stopCheckpointing  context.CancelFunc

	// lifecycler registers the replica in the ingesters' instance ring, and
	// partitionRingKV in their partition ring, if it joins them.
	lifecycler                 *ring.BasicLifecycler
	partitionRingKV            kv.Client
	partitionStatePollInterval time.Duration
	stopOwning                 context.CancelFunc
	owningDone                 chan struct{}

	// diskUsage returns the usage of the filesystem of a directory.
	diskUsage func(dir string) (float64, error)
	// diskFull is set while the directory's filesystem is fuller than the
	// threshold, which pauses consumption.
	diskFull atomic.Bool
	// behindAfterDiskFull is set, for a replica in the rings, from when its
	// disk stops being full until it caught up with what it didn't consume
	// meanwhile. caughtUpTarget is the partition's end offset at the last
	// sweep, which it has to reach, or -1. Only sweeps use it.
	behindAfterDiskFull atomic.Bool
	caughtUpTarget      int64

	tailersQuit chan struct{}
	sweepDone   chan struct{}
	stopSweep   context.CancelFunc

	// spillQueues hold the streams whose closed chunks wait for a spill
	// worker, one queue per worker, while the workers run.
	spillQueues  []*util.PriorityQueue
	spillWorkers sync.WaitGroup
}

// NewReadReplica returns a read replica. ingesterCfg shapes its chunks, as for
// the ingesters, and kafkaCfg is the ingesters' Kafka config.
func NewReadReplica(
	cfg ReadReplicaConfig,
	ingesterCfg Config,
	kafkaCfg kafka.Config,
	periodConfigs []config.PeriodConfig,
	limits Limits,
	tenantConfigs *runtime.TenantConfigs,
	writeFailuresCfg writefailures.Cfg,
	metricsNamespace string,
	registerer prometheus.Registerer,
	logger log.Logger,
) (*ReadReplica, error) {
	partitionID, err := partitionring.ExtractPartitionID(cfg.InstanceID)
	if err != nil {
		return nil, fmt.Errorf("extracting the partition from the instance ID: %w", err)
	}
	// The replica's commits must never move the ingesters' offsets.
	kafkaCfg.ConsumerGroup = cfg.ConsumerGroup

	metrics := newIngesterMetrics(registerer, metricsNamespace)
	r := &ReadReplica{
		cfg:                  cfg,
		ingesterCfg:          ingesterCfg,
		periodConfigs:        periodConfigs,
		limits:               limits,
		tenantConfigs:        tenantConfigs,
		logger:               logger,
		metrics:              metrics,
		replicaMetrics:       newReadReplicaMetrics(registerer),
		limiter:              NewLimiter(limits, metrics, noRingLimiterStrategy{}, &NoLimitsStrategy{}),
		streamRateCalculator: NewStreamRateCalculator(),
		writeFailures:        writefailures.NewManager(logger, registerer, writeFailuresCfg, tenantConfigs, "read-replica"),
		tenantsRetention:     retention.NewTenantsRetention(limits),
		kafkaCfg:             kafkaCfg,
		partitionID:          partitionID,
		instances:            map[string]*instance{},
		diskUsage:            diskUsage,
		tailersQuit:          make(chan struct{}),

		partitionStatePollInterval: defaultPartitionStatePollInterval,
	}
	if cfg.Ring.Enabled {
		if r.lifecycler, err = r.newRingLifecycler(registerer); err != nil {
			return nil, err
		}
		if r.partitionRingKV, err = r.newPartitionRingKV(registerer); err != nil {
			return nil, err
		}
	}

	r.reader, err = partition.NewReaderService(
		kafkaCfg,
		partitionID,
		cfg.InstanceID,
		r.trackApplied(NewKafkaConsumerFactory(r, registerer, kafkaCfg.MaxConsumerWorkers)),
		logger,
		registerer,
		nil,
		partition.WithHeaderToContextExtractor(validation.IngestionPoliciesKafkaHeadersToContext),
	)
	if err != nil {
		return nil, fmt.Errorf("creating the partition reader: %w", err)
	}
	r.reader.SetStartOffsetFunc(r.startOffset)
	r.watcher = services.NewFailureWatcher()
	r.watcher.WatchService(r.reader)

	r.Service = services.NewBasicService(r.starting, r.running, r.stopping)
	return r, nil
}

func (r *ReadReplica) starting(ctx context.Context) error {
	if r.cfg.Ring.Enabled {
		r.removeStalePartitionOwner(ctx)
	}
	if err := r.restoreChunkFiles(); err != nil {
		return fmt.Errorf("restoring the chunk files: %w", err)
	}
	var err error
	r.checkpointOffset, r.restoredCheckpoint, err = r.restoreCheckpoint()
	if err != nil {
		return err
	}
	if r.restoredCheckpoint {
		// A checkpoint before the start offset is picked resumes from here.
		r.nextOffset.Store(r.checkpointOffset)
	}
	r.startSpillWorkers()
	// Evict what expired while the replica was down.
	r.sweep(time.Now())

	// Sweep and checkpoint while catching up too, so that the replay of a
	// whole retain period doesn't pile up in memory, and a restart while
	// catching up doesn't start over.
	sweepCtx, cancel := context.WithCancel(context.Background())
	r.stopSweep, r.sweepDone = cancel, make(chan struct{})
	go r.sweepLoop(sweepCtx)
	checkpointCtx, cancel := context.WithCancel(context.Background())
	r.stopCheckpointing, r.checkpointDone = cancel, make(chan struct{})
	go r.checkpointLoop(checkpointCtx)

	if err := services.StartAndAwaitRunning(ctx, r.reader); err != nil {
		r.stopLoops()
		return fmt.Errorf("starting the partition reader: %w", err)
	}
	return nil
}

func (r *ReadReplica) running(ctx context.Context) error {
	// The partition reader is running, so the replica caught up with its
	// partition.
	if r.cfg.Ring.Enabled {
		if err := r.joinRings(ctx); err != nil {
			return err
		}
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-r.watcher.Chan():
		return fmt.Errorf("the partition reader failed: %w", err)
	}
}

func (r *ReadReplica) stopping(_ error) error {
	// Leave the rings first, so that queriers stop querying the replica
	// while it still serves.
	ringErr := r.leaveRings()
	close(r.tailersQuit)
	err := services.StopAndAwaitTerminated(context.Background(), r.reader)
	r.stopLoops()
	// Nothing consumes anymore, so the restart resumes right after what the
	// replica applied.
	_ = r.checkpoint()
	r.streamRateCalculator.Stop()
	return errors.Join(ringErr, err)
}

func (r *ReadReplica) stopLoops() {
	if r.stopSweep != nil {
		r.stopSweep()
		<-r.sweepDone
	}
	// Only sweeps queue spills, so the workers stop after them.
	r.stopSpillWorkers()
	if r.stopCheckpointing != nil {
		r.stopCheckpointing()
		<-r.checkpointDone
	}
}

// startOffset is the partition reader's start offset func. The replica
// resumes from its checkpoint. Without one, or if it's older than the retain
// period and its margin, it consumes the records of the retain period, and
// the margin, again, or starts at the partition's end with StartFromEnd.
func (r *ReadReplica) startOffset(ctx context.Context, _ int64) (int64, bool, error) {
	since := time.Now().Add(-r.cfg.RetainPeriod - readReplicaStartMargin)
	timeOffset, err := r.offsetAfter(ctx, since)
	if err != nil {
		return 0, false, err
	}
	offset, source := pickStartOffset(r.checkpointOffset, r.restoredCheckpoint, timeOffset)
	if source == startOffsetFromTime && r.cfg.StartFromEnd {
		if offset, err = r.endOffset(ctx); err != nil {
			return 0, false, err
		}
		source = startOffsetFromEnd
	}
	level.Info(r.logger).Log("msg", "picked the offset to consume the partition from", "offset", offset, "source", source, "retain_period_start", since, "retain_period_offset", timeOffset, "has_checkpoint", r.restoredCheckpoint, "checkpoint_offset", r.checkpointOffset)
	r.replicaMetrics.startOffsetSource.WithLabelValues(source).Inc()
	r.nextOffset.Store(offset)
	return offset, true, nil
}

// offsetAfter returns the offset of the partition's first record at t or
// later, or its end offset if there's none. It retries until ctx is done.
func (r *ReadReplica) offsetAfter(ctx context.Context, t time.Time) (int64, error) {
	return r.listOffset(ctx, func(adm *kadm.Client) (kadm.ListedOffsets, error) {
		return adm.ListOffsetsAfterMilli(ctx, t.UnixMilli(), r.kafkaCfg.Topic)
	}, "offset", "first at or after", "time", t)
}

// endOffset returns the partition's end offset, the offset of its next
// record. It retries until ctx is done.
func (r *ReadReplica) endOffset(ctx context.Context) (int64, error) {
	return r.listOffset(ctx, func(adm *kadm.Client) (kadm.ListedOffsets, error) {
		return adm.ListEndOffsets(ctx, r.kafkaCfg.Topic)
	}, "offset", "end")
}

// listOffset returns the partition's offset that list returns, retrying until
// ctx is done. keyvals describe the offset in the logs of the retries.
func (r *ReadReplica) listOffset(ctx context.Context, list func(*kadm.Client) (kadm.ListedOffsets, error), keyvals ...any) (int64, error) {
	c, err := client.NewReaderClient("read-replica-start", r.kafkaCfg, r.logger, nil)
	if err != nil {
		return 0, fmt.Errorf("creating the Kafka client: %w", err)
	}
	defer c.Close()
	adm := kadm.NewClient(c)

	b := backoff.New(ctx, backoff.Config{MinBackoff: 100 * time.Millisecond, MaxBackoff: 5 * time.Second})
	for b.Ongoing() {
		resp, err := list(adm)
		offset, err := lookupOffset(resp, err, r.kafkaCfg.Topic, r.partitionID)
		if err == nil {
			return offset, nil
		}
		level.Warn(r.logger).Log(append([]any{"msg", "failed to list an offset of the partition, retrying", "err", err}, keyvals...)...)
		b.Wait()
	}
	return 0, b.ErrCause()
}

func lookupOffset(resp kadm.ListedOffsets, err error, topic string, partitionID int32) (int64, error) {
	if err != nil {
		return 0, err
	}
	listed, ok := resp.Lookup(topic, partitionID)
	if !ok {
		return 0, fmt.Errorf("the partition %d of the topic %s is unknown", partitionID, topic)
	}
	if listed.Err != nil {
		return 0, listed.Err
	}
	return listed.Offset, nil
}

// PushWithTimestamp stores a push read from Kafka. It implements the Kafka
// consumer's pusher.
func (r *ReadReplica) PushWithTimestamp(ctx context.Context, push TimestampedPush) (*logproto.PushResponse, error) {
	if r.diskFull.Load() {
		// The consumer retries until the disk has space again.
		return nil, fmt.Errorf("%w: the read replica's disk is full", ErrReadOnly)
	}
	tenantID, err := tenant.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	inst, err := r.getOrCreateInstance(tenantID)
	if err != nil {
		return nil, err
	}
	return &logproto.PushResponse{}, inst.PushWithTimestamp(ctx, push)
}

func (r *ReadReplica) getOrCreateInstance(tenantID string) (*instance, error) {
	if inst, ok := r.getInstance(tenantID); ok {
		return inst, nil
	}

	r.instancesMtx.Lock()
	defer r.instancesMtx.Unlock()
	if inst, ok := r.instances[tenantID]; ok {
		return inst, nil
	}
	inst, err := newInstance(&r.ingesterCfg, r.periodConfigs, tenantID, r.limiter, r.tenantConfigs, noopWAL{}, r.metrics, &OnceSwitch{}, nil, nil, nil, r.streamRateCalculator, r.writeFailures, nil, r.tenantsRetention)
	if err != nil {
		return nil, err
	}
	inst.acceptAll = true
	inst.trackPositions = true
	r.instances[tenantID] = inst
	return inst, nil
}

func (r *ReadReplica) getInstance(tenantID string) (*instance, bool) {
	r.instancesMtx.RLock()
	defer r.instancesMtx.RUnlock()
	inst, ok := r.instances[tenantID]
	return inst, ok
}

func (r *ReadReplica) getInstances() []*instance {
	r.instancesMtx.RLock()
	defer r.instancesMtx.RUnlock()
	instances := make([]*instance, 0, len(r.instances))
	for _, inst := range r.instances {
		instances = append(instances, inst)
	}
	return instances
}

// noRingLimiterStrategy leaves global stream limits as they are. A read
// replica accepts every stream anyway.
type noRingLimiterStrategy struct{}

func (noRingLimiterStrategy) convertGlobalToLocalLimit(globalLimit int, _ string) int {
	return globalLimit
}
