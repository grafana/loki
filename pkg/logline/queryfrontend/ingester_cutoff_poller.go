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

	latest atomic.Pointer[progressSnapshot]
	// metrics: poll duration, poll errors, snapshot age
}

func newProgressPoller(cfg IngesterCutoffConfig, kafkaCfg kafka.Config, group string, logger log.Logger, reg prometheus.Registerer) (*progressPoller, error) {
	client, err := newIngesterCutoffKafkaClient(kafkaCfg, logger, reg)
	if err != nil {
		return nil, fmt.Errorf("create ingester cutoff kafka client: %w", err)
	}
	p := &progressPoller{client: client, topic: kafkaCfg.Topic, group: group, logger: logger}
	p.Service = services.NewTimerService(cfg.PollInterval, p.starting, p.poll, p.stopping)
	return p, nil
}

// starting does one poll so queries have a snapshot as soon as the frontend is up.
func (p *progressPoller) starting(ctx context.Context) error {
	return p.poll(ctx)
}

// poll never returns an error: a failed read is recorded in the snapshot, and
// returning one would stop the service.
func (p *progressPoller) poll(ctx context.Context) error {
	snap := readProgress(ctx, p.client, p.topic, p.group, time.Now())
	p.latest.Store(&snap)
	if snap.err != nil {
		level.Warn(p.logger).Log("msg", "reading builder progress failed", "err", snap.err)
	}
	return nil
}

func (p *progressPoller) stopping(error) error {
	p.client.Close()
	return nil
}

// snapshot returns the latest read. Before the first poll it is the zero value,
// which lastIndexedCutoff treats as "no data" and answers with the fallback.
func (p *progressPoller) snapshot() progressSnapshot {
	if s := p.latest.Load(); s != nil {
		return *s
	}
	return progressSnapshot{}
}
