package indexprogress

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/atomic"

	kclient "github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafkav2"
)

const progressReadTimeout = 10 * time.Second

// Reader reads the builders' committed offsets from Kafka and reports how far
// they have indexed. A nil *Reader means mode off: Close does nothing.
// IndexedThrough must not be called on a nil *Reader.
type Reader struct {
	client *kgo.Client
	topic  string
	group  string

	// Used by IndexedThrough.
	dryRun       bool
	logLagBuffer time.Duration
	fallback     time.Duration

	// kafkaCutoff is the last cutoff computed from Kafka (builders' progress
	// less the log lag buffer), kept for the gauge. Zero until the first
	// successful read or when progress can't be computed; a failed read keeps it.
	kafkaCutoff atomic.Time
}

type partitionProgress struct {
	logStart      int64
	highWatermark int64
	committed     int64
	lastRecordTs  time.Time
}

// New returns nil, nil in mode off.
func New(cfg Config, logger log.Logger, reg prometheus.Registerer) (*Reader, error) {
	if cfg.Mode == ModeOff {
		return nil, nil
	}

	kafkaCfg := cfg.Source.Kafka
	kafkaCfg.AutoCreateTopicEnabled = false
	clientName := cfg.ClientName
	if clientName == "" {
		clientName = defaultClientName
	}
	client, err := kclient.NewReaderClient(clientName, kafkaCfg, logger, reg)
	if err != nil {
		return nil, fmt.Errorf("create index progress kafka client: %w", err)
	}

	r := &Reader{
		client: client,
		topic:  kafkaCfg.Topic,
		group:  cfg.Source.ConsumerGroup,
		dryRun: cfg.Mode == ModeDryRun,

		logLagBuffer: cfg.LogLagBuffer,
		fallback:     cfg.Fallback,
	}
	promauto.With(reg).NewGaugeFunc(prometheus.GaugeOpts{
		Name:        "logline_index_progress_cutoff_timestamp_seconds",
		Help:        "The ingester cutoff computed from the builders' progress, as a unix timestamp. 0 until the first successful read, or when progress can't be computed; a failed read keeps the last value. Reported in dry_run too, where queries still use the default.",
		ConstLabels: prometheus.Labels{"component": clientName},
	}, func() float64 {
		cutoff := r.kafkaCutoff.Load()
		if cutoff.IsZero() {
			return 0
		}
		return float64(cutoff.UnixNano()) / 1e9
	})
	return r, nil
}

// Close releases the Kafka client. The Store calls it when polling stops; callers
// call it if setup fails before the Store starts.
func (r *Reader) Close() {
	if r != nil {
		r.client.Close()
	}
}

// readCutoff returns the cutoff from Kafka: the builders' progress less the log
// lag buffer, or the zero time when progress is unavailable.
func (r *Reader) readCutoff(ctx context.Context, fetchedAt time.Time) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, progressReadTimeout)
	defer cancel()

	offsets, err := readOffsets(ctx, r.client, r.topic, r.group)
	if err != nil {
		return time.Time{}, err
	}
	parts := make([]partitionProgress, 0, len(offsets))
	for _, o := range offsets {
		parts = append(parts, o.progress())
	}
	through, ok := indexedThrough(fetchedAt, parts)
	if !ok {
		return time.Time{}, nil
	}
	return through.Add(-r.logLagBuffer).UTC(), nil
}

type partitionOffsets struct {
	start, end int64
	committed  kafkav2.CommittedOffset
}

// readOffsets returns every partition's offsets, in partition order.
func readOffsets(ctx context.Context, client *kgo.Client, topic, group string) ([]partitionOffsets, error) {
	reader := kafkav2.NewOffsetReader(client, topic)
	end, err := reader.EndOffsets(ctx)
	if err != nil {
		return nil, err
	}
	start, err := reader.StartOffsets(ctx)
	if err != nil {
		return nil, err
	}
	partitions := slices.Sorted(maps.Keys(end))
	committed, err := reader.CommittedOffsets(ctx, group, partitions)
	if err != nil {
		return nil, err
	}

	offsets := make([]partitionOffsets, 0, len(partitions))
	for _, partition := range partitions {
		startOffset, ok := start[partition]
		if !ok {
			return nil, fmt.Errorf("no start offset for partition %d", partition)
		}
		offsets = append(offsets, partitionOffsets{
			start:     startOffset,
			end:       end[partition],
			committed: committed[partition],
		})
	}
	return offsets, nil
}

func (o partitionOffsets) progress() partitionProgress {
	p := partitionProgress{
		logStart:      o.start,
		highWatermark: o.end,
		committed:     o.committed.Offset,
	}
	if ts, ok := commitRecordTime(o.committed.Metadata); ok {
		p.lastRecordTs = ts
	}
	return p
}

// commitRecordTime parses the last committed record's timestamp, which the
// builder stores in the commit metadata.
func commitRecordTime(metadata string) (time.Time, bool) {
	nanos, err := strconv.ParseInt(metadata, 10, 64)
	if err != nil || nanos <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, nanos).UTC(), true
}

func indexedThrough(fetchedAt time.Time, parts []partitionProgress) (time.Time, bool) {
	if len(parts) == 0 {
		return time.Time{}, false
	}
	through := fetchedAt
	for _, part := range parts {
		switch {
		case part.logStart == part.highWatermark: // Empty log.
		case part.committed >= part.highWatermark: // Caught up. A missing commit is -1, so never here.
		case !part.lastRecordTs.IsZero():
			if part.lastRecordTs.Before(through) {
				through = part.lastRecordTs
			}
		default:
			return time.Time{}, false
		}
	}
	return through, true
}

// --- Reading ---

// IndexedThrough reads the builders' progress from Kafka and returns the cutoff:
// the progress less the log lag buffer, or now - Fallback in dry_run or when
// progress is unavailable. A failed read returns an error.
func (r *Reader) IndexedThrough(ctx context.Context) (time.Time, error) {
	kafkaCutoff, err := r.readCutoff(ctx, time.Now())
	if err != nil {
		return time.Time{}, err
	}
	r.kafkaCutoff.Store(kafkaCutoff)
	return r.cutoff(kafkaCutoff), nil
}

// cutoff is the Kafka cutoff, or now - Fallback in dry_run or when Kafka has none.
func (r *Reader) cutoff(kafkaCutoff time.Time) time.Time {
	if r.dryRun || kafkaCutoff.IsZero() {
		return time.Now().Add(-r.fallback).UTC()
	}
	return kafkaCutoff
}
