package indexprogress

import (
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
)

type Reader struct {
	poller            *progressPoller
	storePollInterval time.Duration
	maxAge            time.Duration
}

const storePollSlack = time.Minute

func New(
	cfg Config,
	storePollInterval time.Duration,
	logger log.Logger, reg prometheus.Registerer,
) (*Reader, error) {
	r := &Reader{
		storePollInterval: storePollInterval,
		maxAge:            3 * cfg.PollInterval, // scales with the poll interval
	}
	if cfg.Mode == ModeOff {
		return r, nil
	}

	p, err := newProgressPoller(cfg, logger, reg)
	if err != nil {
		return nil, err
	}
	r.poller = p
	return r, nil
}

// RunWith runs the reader's poller beside svc as one service. The poller starts
// after svc and stops before it. With no poller (mode off) it returns svc
// unchanged.
func RunWith(svc services.Service, r *Reader) services.Service {
	if r == nil || r.poller == nil {
		return svc
	}
	return withProgressPoller(svc, r.poller)
}

// Close releases the Kafka client of a reader whose service never started, for
// example when setup fails after New. It is not needed once the service from
// RunWith has run.
func (r *Reader) Close() {
	if r != nil && r.poller != nil {
		r.poller.client.Close()
	}
}

func (r *Reader) IndexedThrough(fallback time.Time) time.Time {
	if r.poller == nil {
		return fallback
	}

	snap := r.poller.snapshot()
	if snap.err != nil || len(snap.parts) == 0 || time.Since(snap.fetchedAt) > r.maxAge {
		return fallback
	}

	cutoff := snap.fetchedAt

	for _, p := range snap.parts {
		switch {
		case p.logStart == p.highWatermark: // Empty log.
		case p.committed >= p.highWatermark: // Caught up. A missing commit is -1, so never here.
		case !p.lastRecordTs.IsZero():
			if p.lastRecordTs.Before(cutoff) {
				cutoff = p.lastRecordTs
			}
		default:
			return fallback
		}
	}
	buffer := r.storePollInterval + storePollSlack
	return cutoff.Add(-buffer).UTC()
}
