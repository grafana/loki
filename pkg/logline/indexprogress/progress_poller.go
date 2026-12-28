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

type progressPoller struct {
	services.Service

	client   *kgo.Client
	topic    string
	group    string
	logger   log.Logger
	interval time.Duration

	latest atomic.Pointer[progressSnapshot]
}

type progressSnapshot struct {
	err       error
	fetchedAt time.Time
	parts     []partitionProgress
}

type partitionProgress struct {
	logStart      int64
	highWatermark int64
	committed     int64
	lastRecordTs  time.Time
}

const progressReadTimeout = 10 * time.Second

func newProgressPoller(cfg Config, logger log.Logger, reg prometheus.Registerer) (*progressPoller, error) {
	kafkaCfg := cfg.Source.Kafka
	kafkaCfg.AutoCreateTopicEnabled = false
	client, err := kclient.NewReaderClient("logline-index-progress", kafkaCfg, logger, reg)
	if err != nil {
		return nil, fmt.Errorf("create ingester cutoff kafka client: %w", err)
	}
	p := &progressPoller{client: client, topic: kafkaCfg.Topic, group: cfg.Source.ConsumerGroup, logger: logger, interval: cfg.PollInterval}
	p.Service = services.NewTimerService(cfg.PollInterval, p.starting, p.poll, p.stopping)
	return p, nil
}

func (p *progressPoller) starting(ctx context.Context) error {
	level.Info(p.logger).Log("msg", "starting builder progress poller", "topic", p.topic, "group", p.group, "interval", p.interval)
	return p.poll(ctx)
}

func (p *progressPoller) poll(ctx context.Context) error {
	snap := readProgress(ctx, p.client, p.topic, p.group, time.Now())
	prev := p.latest.Swap(&snap)
	switch {
	case snap.err != nil:
		level.Warn(p.logger).Log("msg", "reading builder progress failed", "topic", p.topic, "group", p.group, "err", snap.err)
	case prev == nil || prev.err != nil:
		level.Info(p.logger).Log("msg", "read builder progress", "topic", p.topic, "group", p.group, "partitions", len(snap.parts))
	}
	return nil
}

func (p *progressPoller) stopping(error) error {
	p.client.Close()
	return nil
}

// withProgressPoller bundles poller with svc into one service, because a
// Loki module returns a single service and nothing else would start, stop and
// close the poller's Kafka client.
//
// svc starts first and never waits for the poller. If the poller fails to
// start, the error is logged and svc keeps running on the static ingester
// cutoff. The bundle runs until svc ends, and stops the poller before svc.
func withProgressPoller(svc services.Service, poller *progressPoller) services.Service {
	return services.NewBasicService(
		func(ctx context.Context) error {
			if err := services.StartAndAwaitRunning(ctx, svc); err != nil {
				poller.client.Close()
				return err
			}
			if err := services.StartAndAwaitRunning(ctx, poller); err != nil {
				level.Error(poller.logger).Log("msg", "builder progress poller failed to start, using the static ingester cutoff", "err", err)
				poller.client.Close()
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
			if err := services.StopAndAwaitTerminated(context.Background(), poller); err != nil {
				level.Warn(poller.logger).Log("msg", "stopping builder progress poller failed", "err", err)
			}
			return services.StopAndAwaitTerminated(context.Background(), svc)
		},
	)
}

func (p *progressPoller) snapshot() progressSnapshot {
	if s := p.latest.Load(); s != nil {
		return *s
	}
	return progressSnapshot{}
}

func readProgress(ctx context.Context, client *kgo.Client, topic, group string, fetchedAt time.Time) progressSnapshot {
	ctx, cancel := context.WithTimeout(ctx, progressReadTimeout)
	defer cancel()

	snap := progressSnapshot{fetchedAt: fetchedAt}
	offsets, err := readOffsets(ctx, client, topic, group)
	if err != nil {
		snap.err = err
		return snap
	}
	for _, o := range offsets {
		snap.parts = append(snap.parts, o.progress())
	}
	return snap
}

type partitionOffsets struct {
	start, end int64
	committed  kafkav2.CommittedOffset
}

// readOffsets returns the offsets of every partition of the topic, in partition order.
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

// progress summarizes offsets and last-committed record timestamp for the partition.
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

// committedRecordTime parses the timestamp of the last committed record, which
// the builder stores in the commit's metadata at flush time.
func commitRecordTime(metadata string) (time.Time, bool) {
	nanos, err := strconv.ParseInt(metadata, 10, 64)
	if err != nil || nanos <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, nanos).UTC(), true
}
