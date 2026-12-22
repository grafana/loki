package compactor

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// PlannerParams collects the constructor arguments for [New].
//
// Config.Enabled is the user-facing YAML/CLI gate consulted by the Loki
// module-init wiring: when false, the planner module returns a nil service
// and [New] is never called. [New] therefore treats every Planner it
// constructs as enabled — IndexBucket and MetastoreWriter are unconditionally
// required.
type PlannerParams struct {
	Config Config
	// IndexBucket is the index storage. It is prefixed with
	// metastore.IndexStoragePrefix and holds the ToCs and the index objects.
	IndexBucket objstore.Bucket // required
	// DataBucket is the root of the data object storage. It is required if
	// the deletion sweep or the retention task is enabled.
	DataBucket      objstore.BucketReader
	MetastoreWriter *metastore.TableOfContentsWriter // required
	Limits          Limits                           // required
	// Logger must not carry a component key, because each part of the
	// planner sets its own.
	Logger     log.Logger
	Registerer prometheus.Registerer

	// NewRangeIOConfig returns the range I/O config of one planning pass of a
	// window, and of one read of a job. The planner calls it for each of
	// them, and each call builds its own [rangeio.BufferPool], so a pool
	// lives only as long as its pass or read. It is required.
	NewRangeIOConfig func() (rangeio.Config, error)
}

// Planner is the dataobj-compaction-planner target service. It hosts an
// embedded scheduler that compaction workers connect to and drives the
// stateless per-cycle coordinator.
type Planner struct {
	*services.BasicService

	cfg         Config
	logger      log.Logger
	scheduler   *Scheduler
	coordinator *coordinator
}

// New constructs a compaction Planner. Returns an error if the scheduler
// cannot be constructed or if any required dependency is missing.
//
// The disabled-compactor case (Config.Enabled = false) is handled at the
// module-init layer by returning nil from initDataObjCompactionPlanner; New
// is only reached on the enabled path.
func New(params PlannerParams) (*Planner, error) {
	logger := params.Logger
	if logger == nil {
		logger = log.NewNopLogger()
	}

	if params.IndexBucket == nil {
		return nil, errors.New("dataobj compaction planner: index bucket is required")
	}
	if params.MetastoreWriter == nil {
		return nil, errors.New("dataobj compaction planner: metastore writer is required")
	}
	if params.Limits == nil {
		return nil, errors.New("dataobj compaction planner: limits is required")
	}
	if params.NewRangeIOConfig == nil {
		return nil, errors.New("dataobj compaction planner: range I/O config function is required")
	}
	if params.Config.DeletionSweep.Enabled && params.DataBucket == nil {
		return nil, errors.New("dataobj compaction planner: data bucket is required when the deletion sweep is enabled")
	}
	if params.Config.Retention.Enabled && params.DataBucket == nil {
		return nil, errors.New("dataobj compaction planner: data bucket is required when the retention task is enabled")
	}

	sched, err := newScheduler(
		params.Config.Scheduler,
		log.With(logger, "component", "compaction-scheduler"),
	)
	if err != nil {
		return nil, fmt.Errorf("dataobj compaction planner: construct scheduler: %w", err)
	}

	coord, err := newCoordinator(
		params.Config,
		logger,
		params.IndexBucket,
		params.DataBucket,
		sched.inner,
		params.MetastoreWriter,
		params.Registerer,
		params.Limits,
		params.NewRangeIOConfig,
	)
	if err != nil {
		return nil, fmt.Errorf("dataobj compaction planner: construct coordinator: %w", err)
	}

	p := &Planner{
		cfg:         params.Config,
		logger:      log.With(logger, "component", "compaction-planner"),
		scheduler:   sched,
		coordinator: coord,
	}
	p.BasicService = services.NewBasicService(p.starting, p.running, p.stopping)
	return p, nil
}

// Scheduler returns the embedded compactor Scheduler. Used by the Loki
// module-init wiring to register the scheduler's HTTP handler on the
// Loki router (when running in remote-transport mode) and to register
// scheduler metrics.
func (c *Planner) Scheduler() *Scheduler {
	return c.scheduler
}

// starting is the BasicService starting callback. It brings the embedded
// scheduler service up.
func (c *Planner) starting(ctx context.Context) error {
	level.Info(c.logger).Log(
		"msg", "starting dataobj compaction planner",
		"scheduler_endpoint", c.cfg.Scheduler.Endpoint,
	)

	if err := services.StartAndAwaitRunning(ctx, c.scheduler.Service()); err != nil {
		return fmt.Errorf("dataobj compaction planner: start scheduler service: %w", err)
	}
	return nil
}

// running is the BasicService running callback. It drives the stateless
// coordinator polling loop until the context is cancelled. After a cancel it
// blocks until dispatched compaction work reaches its ToC swap.
func (c *Planner) running(ctx context.Context) error {
	level.Info(c.logger).Log("msg", "dataobj compaction planner running")
	err := c.coordinator.Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil // clean shutdown
	}
	return err
}

// stopping is the BasicService stopping callback. It tears down the
// embedded scheduler service. The error parameter is the reason the
// service is shutting down; it is logged but does not gate cleanup.
func (c *Planner) stopping(runErr error) error {
	if runErr != nil {
		level.Warn(c.logger).Log("msg", "dataobj compaction planner stopping after run error", "err", runErr)
	}
	// The dskit stopping callback has no context, so this stop has no
	// deadline. It runs after running returns, so the scheduler stays up
	// while dispatched compaction work drains.
	if err := services.StopAndAwaitTerminated(context.Background(), c.scheduler.Service()); err != nil {
		level.Warn(c.logger).Log("msg", "stop dataobj compaction scheduler", "err", err)
		return fmt.Errorf("dataobj compaction planner: stop scheduler: %w", err)
	}
	return nil
}
