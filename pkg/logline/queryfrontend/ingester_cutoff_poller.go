package queryfrontend

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/kafka"
)

// progressPoller keeps the builder group's latest progressSnapshot.
type progressPoller struct {
	services.Service

	client *kgo.Client
	topic  string
	group  string
	logger log.Logger
	// interval is only for logging. The timer service owns the schedule.
	interval time.Duration

	latest atomic.Pointer[progressSnapshot]
	// metrics: poll duration, poll errors, snapshot age
}

func newProgressPoller(cfg IngesterCutoffConfig, kafkaCfg kafka.Config, group string, logger log.Logger, reg prometheus.Registerer) (*progressPoller, error) {
	client, err := newIngesterCutoffKafkaClient(kafkaCfg, logger, reg)
	if err != nil {
		return nil, fmt.Errorf("create ingester cutoff kafka client: %w", err)
	}
	p := &progressPoller{client: client, topic: kafkaCfg.Topic, group: group, logger: logger, interval: cfg.PollInterval}
	p.Service = services.NewTimerService(cfg.PollInterval, p.starting, p.poll, p.stopping)
	return p, nil
}

// starting does one poll so queries have a snapshot as soon as the frontend is up.
func (p *progressPoller) starting(ctx context.Context) error {
	level.Info(p.logger).Log("msg", "starting builder progress poller", "topic", p.topic, "group", p.group, "interval", p.interval)
	return p.poll(ctx)
}

// poll never returns an error: a failed read is recorded in the snapshot, and
// returning one would stop the service.
func (p *progressPoller) poll(ctx context.Context) error {
	snap := readProgress(ctx, p.client, p.topic, p.group, time.Now())
	prev := p.latest.Swap(&snap)
	switch {
	case snap.err != nil:
		level.Warn(p.logger).Log("msg", "reading builder progress failed", "topic", p.topic, "group", p.group, "err", snap.err)
	case prev == nil || prev.err != nil:
		// The first good read, or the first one after a failed read.
		level.Info(p.logger).Log("msg", "read builder progress", "topic", p.topic, "group", p.group, "partitions", len(snap.parts))
	}
	return nil
}

func (p *progressPoller) stopping(error) error {
	p.client.Close()
	return nil
}

// withProgressPoller runs the poller beside the store service, as one service.
// The store service is the one that matters: if it fails, so does the result.
// The poller is not watched: if it fails to start it is logged and skipped,
// because queries fall back to query_ingesters_within without it.
func withProgressPoller(storeSvc services.Service, poller *progressPoller) services.Service {
	return services.NewBasicService(
		func(ctx context.Context) error {
			// A service that fails to start never runs its stopping function, so
			// release what was already taken here.
			if err := services.StartAndAwaitRunning(ctx, storeSvc); err != nil {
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
			if err := storeSvc.AwaitTerminated(ctx); err != nil && ctx.Err() == nil {
				return err
			}
			return nil
		},
		func(error) error {
			// Stop the poller first so it never outlives the service it rides on.
			if err := services.StopAndAwaitTerminated(context.Background(), poller); err != nil {
				level.Warn(poller.logger).Log("msg", "stopping builder progress poller failed", "err", err)
			}
			return services.StopAndAwaitTerminated(context.Background(), storeSvc)
		},
	)
}

// snapshot returns the latest read. Before the first poll it is the zero value,
// which lastIndexedCutoff treats as "no data" and answers with the fallback.
func (p *progressPoller) snapshot() progressSnapshot {
	if s := p.latest.Load(); s != nil {
		return *s
	}
	return progressSnapshot{}
}
