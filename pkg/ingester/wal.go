package ingester

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"

	"go.uber.org/atomic"

	"github.com/go-kit/log/level"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/tsdb/wlog"
	"github.com/prometheus/prometheus/util/compression"

	"github.com/grafana/loki/v3/pkg/ingester/wal"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

var (
	// shared pool for WALRecords and []logproto.Entries
	recordPool = wal.NewRecordPool()
)

const walSegmentSize = wlog.DefaultSegmentSize * 4
const defaultCeiling = 4 << 30 // 4GB

type WALConfig struct {
	Enabled             bool             `yaml:"enabled"`
	Dir                 string           `yaml:"dir"`
	CheckpointDuration  time.Duration    `yaml:"checkpoint_duration"`
	FlushOnShutdown     bool             `yaml:"flush_on_shutdown"`
	ReplayMemoryCeiling flagext.ByteSize `yaml:"replay_memory_ceiling"`
	DiskFullThreshold   float64          `yaml:"disk_full_threshold"`

	RecordV4Enabled bool `yaml:"record_v4_enabled"`

	SyncBeforeKafkaCommit bool `yaml:"sync_before_kafka_commit" category:"experimental"`
}

func (cfg *WALConfig) Validate() error {
	if cfg.Enabled && cfg.CheckpointDuration < 1 {
		return fmt.Errorf("invalid checkpoint duration: %v", cfg.CheckpointDuration)
	}
	if cfg.DiskFullThreshold < 0 || cfg.DiskFullThreshold > 1 {
		return fmt.Errorf("invalid disk full threshold: %v (must be between 0 and 1)", cfg.DiskFullThreshold)
	}
	return nil
}

// RegisterFlags adds the flags required to config this to the given FlagSet
func (cfg *WALConfig) RegisterFlags(f *flag.FlagSet) {
	f.StringVar(&cfg.Dir, "ingester.wal-dir", "wal", "Directory where the WAL data is stored and/or recovered from.")
	f.BoolVar(&cfg.Enabled, "ingester.wal-enabled", true, "Enable writing of ingested data into WAL.")
	f.DurationVar(&cfg.CheckpointDuration, "ingester.checkpoint-duration", 5*time.Minute, "Interval at which checkpoints should be created.")
	f.BoolVar(&cfg.FlushOnShutdown, "ingester.flush-on-shutdown", false, "When WAL is enabled, should chunks be flushed to long-term storage on shutdown.")
	f.Float64Var(&cfg.DiskFullThreshold, "ingester.wal-disk-full-threshold", 0.90, "Threshold for disk usage (0.0 to 1.0) at which the WAL will throttle incoming writes. Set to 0 to disable throttling.")
	f.BoolVar(&cfg.RecordV4Enabled, "ingester.wal-record-v4-enabled", false, "Write WAL records as V4, which store the Kafka record timestamp. Older versions can't replay them. When disabled, records are written as V3 and V4 timestamps are ignored on replay.")
	f.BoolVar(&cfg.SyncBeforeKafkaCommit, "ingester.wal-sync-before-kafka-commit", false, "Experimental. Sync the WAL to disk before committing a consumed offset to Kafka, so a committed offset is never ahead of what the WAL holds on disk. Without it, records that were only in the page cache are lost if the node goes down, and aren't read from Kafka again. Only applies to Kafka ingestion. Adds one sync per commit interval.")

	// Need to set default here
	cfg.ReplayMemoryCeiling = flagext.ByteSize(defaultCeiling)
	f.Var(&cfg.ReplayMemoryCeiling, "ingester.wal-replay-memory-ceiling", "Maximum memory size the WAL may use during replay. After hitting this, it will flush data to storage before continuing. A unit suffix (KB, MB, GB) may be applied.")
}

// WAL interface allows us to have a no-op WAL when the WAL is disabled.
type WAL interface {
	Start()
	// Log marshalls the records and writes it into the WAL.
	Log(*wal.Record) error
	// Stop stops all the WAL operations.
	Stop() error
	// IsDiskThrottled returns true if the disk is too full and writes should be throttled.
	IsDiskThrottled() bool
	// Sync makes every record logged before the call durable on disk.
	Sync() error
}

type noopWAL struct{}

func (noopWAL) Start()                {}
func (noopWAL) Log(*wal.Record) error { return nil }
func (noopWAL) Stop() error           { return nil }
func (noopWAL) IsDiskThrottled() bool { return false }
func (noopWAL) Sync() error           { return nil }

type walWrapper struct {
	cfg        WALConfig
	wal        *wlog.WL
	metrics    *ingesterMetrics
	seriesIter SeriesIter

	wait          sync.WaitGroup
	quit          chan struct{}
	diskThrottled atomic.Bool

	syncMtx sync.Mutex
	// lastSyncedSegment is the newest segment the last Sync covered, -1 before the first one.
	lastSyncedSegment int
	// syncErr is the first Sync failure. It is never cleared, see Sync.
	syncErr error
}

// newWAL creates a WAL object. If the WAL is disabled, then the returned WAL is a no-op WAL.
func newWAL(cfg WALConfig, registerer prometheus.Registerer, metrics *ingesterMetrics, seriesIter SeriesIter) (WAL, error) {
	if !cfg.Enabled {
		return noopWAL{}, nil
	}

	tsdbWAL, err := wlog.NewSize(util_log.SlogFromGoKit(util_log.Logger), registerer, cfg.Dir, walSegmentSize, compression.None)
	if err != nil {
		return nil, err
	}

	w := &walWrapper{
		cfg:        cfg,
		quit:       make(chan struct{}),
		wal:        tsdbWAL,
		metrics:    metrics,
		seriesIter: seriesIter,

		lastSyncedSegment: -1,
	}

	return w, nil
}

func (w *walWrapper) Start() {
	w.wait.Add(1)
	go w.run()
}

func (w *walWrapper) Log(record *wal.Record) error {
	if record == nil || (len(record.Series) == 0 && len(record.RefEntries) == 0) {
		return nil
	}
	select {
	case <-w.quit:
		return errors.New("wal is stopped")
	default:
		buf := recordPool.GetBytes()
		defer func() {
			recordPool.PutBytes(buf)
		}()

		// Always write series then entries.
		if len(record.Series) > 0 {
			*buf = record.EncodeSeries(*buf)
			if err := w.wal.Log(*buf); err != nil {
				return err
			}
			w.metrics.walRecordsLogged.Inc()
			w.metrics.walLoggedBytesTotal.Add(float64(len(*buf)))
			*buf = (*buf)[:0]
		}
		if len(record.RefEntries) > 0 {
			// Only V4 stores the record timestamp, but older versions can't read it.
			version := wal.WALRecordEntriesV3
			if w.cfg.RecordV4Enabled {
				version = wal.WALRecordEntriesV4
			}
			*buf = record.EncodeEntries(version, *buf)
			if err := w.wal.Log(*buf); err != nil {
				return err
			}
			w.metrics.walRecordsLogged.Inc()
			w.metrics.walLoggedBytesTotal.Add(float64(len(*buf)))
		}
		return nil
	}
}

// Sync makes every record logged before the call durable on disk.
//
// wlog only syncs a segment when it is full, and does that in the background, so the tail of the
// WAL normally sits in the page cache. Log does hand every record to the OS before it returns,
// which leaves syncing the files as the only thing to do here.
//
// The segments are synced through their own file descriptors instead of wlog.WL.Sync, which
// reads the current segment without holding the WAL's lock, and doesn't cover the previous
// segment when the WAL has just moved to a new one.
//
// A failed sync is never retried. After a failure the kernel can mark the pages it couldn't
// write as clean, so a second fsync succeeds without the data being on disk. Sync keeps
// returning the first error until the ingester restarts and replays from the last offset that
// was committed.
func (w *walWrapper) Sync() error {
	w.syncMtx.Lock()
	defer w.syncMtx.Unlock()

	if w.syncErr != nil {
		w.metrics.walSyncFailures.Inc()
		return w.syncErr
	}

	start := time.Now()
	err := w.syncSegments()
	w.metrics.walSyncDuration.Observe(time.Since(start).Seconds())
	if err != nil {
		w.syncErr = errors.Wrap(err, "syncing WAL, no more syncs will be attempted")
		w.metrics.walSyncFailures.Inc()
		level.Error(util_log.Logger).Log("msg", "failed to sync WAL to disk, it needs a restart to sync again", "err", err, "component", "wal")
		return w.syncErr
	}
	return nil
}

func (w *walWrapper) syncSegments() error {
	dir := w.wal.Dir()

	// Records logged before this point are in a segment that already exists, so the listing
	// doesn't need the WAL's lock.
	first, last, err := wlog.Segments(dir)
	if err != nil {
		return err
	}
	if last < 0 {
		return nil
	}

	// The segment the last Sync ended on has grown since, so it is synced again. The first
	// Sync covers every segment, as nothing says which ones the previous process synced.
	for i := max(first, w.lastSyncedSegment); i <= last; i++ {
		if err := syncPath(wlog.SegmentName(dir, i), os.O_RDWR); err != nil {
			// A checkpoint deleted the segment after it was listed.
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
	}

	// A new segment also needs its directory entry on disk. Windows can't sync a directory.
	if last > w.lastSyncedSegment && runtime.GOOS != "windows" {
		if err := syncPath(dir, os.O_RDONLY); err != nil {
			return err
		}
	}

	w.lastSyncedSegment = last
	return nil
}

func syncPath(path string, flag int) error {
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func (w *walWrapper) Stop() error {
	close(w.quit)
	w.wait.Wait()
	err := w.wal.Close()
	level.Info(util_log.Logger).Log("msg", "stopped", "component", "wal")
	return err
}

func (w *walWrapper) IsDiskThrottled() bool {
	return w.diskThrottled.Load()
}

func (w *walWrapper) checkpointWriter() *WALCheckpointWriter {
	return &WALCheckpointWriter{
		metrics:    w.metrics,
		segmentWAL: w.wal,
	}
}

func (w *walWrapper) run() {
	level.Info(util_log.Logger).Log("msg", "started", "component", "wal")
	defer w.wait.Done()

	// Start disk monitoring if throttling is enabled
	if w.cfg.DiskFullThreshold > 0 {
		w.wait.Add(1)
		go w.monitorDisk()
	}

	checkpointer := NewCheckpointer(
		w.cfg.CheckpointDuration,
		w.seriesIter,
		w.checkpointWriter(),
		w.metrics,
		w.quit,
	)
	checkpointer.Run()

}

// monitorDisk periodically checks disk usage and sets the throttle flag
func (w *walWrapper) monitorDisk() {
	defer w.wait.Done()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			usage, err := w.checkDiskUsage()
			if err != nil {
				level.Warn(util_log.Logger).Log("msg", "failed to check disk usage", "err", err, "component", "wal")
				continue
			}

			wasThrottled := w.diskThrottled.Load()
			isThrottled := usage >= w.cfg.DiskFullThreshold

			if isThrottled != wasThrottled {
				w.diskThrottled.Store(isThrottled)
				if isThrottled {
					level.Warn(util_log.Logger).Log(
						"msg", "disk usage exceeded threshold, throttling writes",
						"usage_percent", fmt.Sprintf("%.2f%%", usage*100),
						"threshold_percent", fmt.Sprintf("%.2f%%", w.cfg.DiskFullThreshold*100),
						"component", "wal",
					)
					w.metrics.walDiskFullFailures.Inc()
				} else {
					level.Info(util_log.Logger).Log(
						"msg", "disk usage below threshold, resuming writes",
						"usage_percent", fmt.Sprintf("%.2f%%", usage*100),
						"threshold_percent", fmt.Sprintf("%.2f%%", w.cfg.DiskFullThreshold*100),
						"component", "wal",
					)
				}
			}

			// Update metrics with current disk usage
			w.metrics.walDiskUsagePercent.Set(usage)

		case <-w.quit:
			return
		}
	}
}
