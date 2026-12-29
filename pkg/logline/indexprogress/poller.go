package indexprogress

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/atomic"

	kclient "github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafkav2"
)

const progressReadTimeout = 10 * time.Second

// Poller polls the builders' committed offsets from Kafka and reports how far
// they have indexed. A nil *Poller means mode off: RunWith and Close do nothing.
// IndexedThrough must not be called on a nil *Poller.
type Poller struct {
	services.Service

	client   *kgo.Client
	topic    string
	group    string
	logger   log.Logger
	interval time.Duration

	// Used by IndexedThrough.
	dryRun       bool
	maxAge       time.Duration
	logLagBuffer time.Duration
	fallback     time.Duration

	latest atomic.Pointer[progressSnapshot]
}

type progressSnapshot struct {
	fetchedAt      time.Time
	indexedThrough time.Time
	cutoff         time.Time
}

type partitionProgress struct {
	logStart      int64
	highWatermark int64
	committed     int64
	lastRecordTs  time.Time
}

// New returns nil, nil in mode off.
func New(cfg Config, logger log.Logger, reg prometheus.Registerer) (*Poller, error) {
	if cfg.Mode == ModeOff {
		return nil, nil
	}

	kafkaCfg := cfg.Source.Kafka
	kafkaCfg.AutoCreateTopicEnabled = false
	client, err := kclient.NewReaderClient("logline-index-progress", kafkaCfg, logger, reg)
	if err != nil {
		return nil, fmt.Errorf("create index progress kafka client: %w", err)
	}

	p := &Poller{
		client:   client,
		topic:    kafkaCfg.Topic,
		group:    cfg.Source.ConsumerGroup,
		logger:   logger,
		interval: cfg.PollInterval,
		dryRun:   cfg.Mode == ModeDryRun,
		maxAge:   3 * cfg.PollInterval,

		logLagBuffer: cfg.LogLagBuffer,
		fallback:     cfg.Fallback,
	}
	p.Service = services.NewTimerService(cfg.PollInterval, p.starting, p.poll, p.stopping)
	return p, nil
}

// --- Lifecycle ---

// RunWith bundles p with svc into one service, since a Loki module returns a
// single service. p starts first so the store's initial poll can sample Kafka.
// If p fails to start, svc keeps running on the static cutoff. Stops p, then svc.
func (p *Poller) RunWith(svc services.Service) services.Service {
	if p == nil {
		return svc
	}
	return services.NewBasicService(
		func(ctx context.Context) error {
			if err := services.StartAndAwaitRunning(ctx, p); err != nil {
				level.Error(p.logger).Log("msg", "index progress poller failed to start, using the static ingester cutoff", "err", err)
				p.client.Close()
			}
			if err := services.StartAndAwaitRunning(ctx, svc); err != nil {
				_ = services.StopAndAwaitTerminated(context.Background(), p)
				return err
			}
			return nil
		},
		func(ctx context.Context) error {
			if err := svc.AwaitTerminated(ctx); err != nil && ctx.Err() == nil {
				return err
			}
			return nil
		},
		func(error) error {
			if err := services.StopAndAwaitTerminated(context.Background(), p); err != nil {
				level.Warn(p.logger).Log("msg", "stopping index progress poller failed", "err", err)
			}
			return services.StopAndAwaitTerminated(context.Background(), svc)
		},
	)
}

func (p *Poller) starting(ctx context.Context) error {
	level.Info(p.logger).Log("msg", "starting index progress poller", "topic", p.topic, "group", p.group, "interval", p.interval)
	return p.poll(ctx)
}

func (p *Poller) stopping(error) error {
	p.client.Close()
	return nil
}

// Close releases the Kafka client when setup fails before the service starts.
func (p *Poller) Close() {
	if p != nil {
		p.client.Close()
	}
}

// --- Polling ---

func (p *Poller) poll(ctx context.Context) error {
	snap, err := readProgress(ctx, p.client, p.topic, p.group, time.Now())
	if err != nil {
		// Keep the last good snapshot: IndexedThrough falls back only once it
		// is older than maxAge.
		level.Warn(p.logger).Log("msg", "reading builder progress failed", "topic", p.topic, "group", p.group, "err", err)
		return nil
	}
	if !snap.indexedThrough.IsZero() {
		snap.cutoff = snap.indexedThrough.Add(-p.logLagBuffer).UTC()
	}
	if p.latest.Swap(&snap) == nil {
		level.Info(p.logger).Log("msg", "read builder progress", "topic", p.topic, "group", p.group, "indexed_through", snap.indexedThrough)
	}
	return nil
}

func (p *Poller) snapshot() progressSnapshot {
	if s := p.latest.Load(); s != nil {
		return *s
	}
	return progressSnapshot{}
}

func readProgress(ctx context.Context, client *kgo.Client, topic, group string, fetchedAt time.Time) (progressSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, progressReadTimeout)
	defer cancel()

	snap := progressSnapshot{fetchedAt: fetchedAt}
	offsets, err := readOffsets(ctx, client, topic, group)
	if err != nil {
		return progressSnapshot{}, err
	}
	parts := make([]partitionProgress, 0, len(offsets))
	for _, o := range offsets {
		parts = append(parts, o.progress())
	}
	if through, ok := indexedThrough(fetchedAt, parts); ok {
		snap.indexedThrough = through
	}
	return snap, nil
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

// IndexedThrough returns the time the builders have indexed through, less the
// log lag buffer: lines can reach Kafka after their log timestamp, so the log
// time the index is trusted for trails the record time it has indexed. It
// returns now - Fallback in dry_run, or when progress is unavailable: no
// snapshot, a stale one, or a partition with records but no committed timestamp.
// A failed read keeps the last good snapshot until it is stale.
func (p *Poller) IndexedThrough() time.Time {
	snap := p.snapshot()
	if p.dryRun || snap.cutoff.IsZero() || p.isStaleFetch(snap) {
		return time.Now().Add(-p.fallback).UTC()
	}
	return snap.cutoff
}

// isStaleFetch is true when the last Kafka progress read is too old to trust,
// so queries must fall back to the static cutoff.
func (p *Poller) isStaleFetch(snap progressSnapshot) bool {
	return time.Since(snap.fetchedAt) > p.maxAge
}
