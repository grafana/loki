package engine

import (
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/gorilla/mux"
	"github.com/grafana/dskit/services"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/deletion"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/engine/internal/executor"
	"github.com/grafana/loki/v3/pkg/engine/internal/scheduler/wire"
	"github.com/grafana/loki/v3/pkg/engine/internal/worker"
	"github.com/grafana/loki/v3/pkg/scratch"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// WorkerConfig represents the configuration for the [Worker].
type WorkerConfig struct {
	WorkerThreads int

	SchedulerLookupAddress  string
	SchedulerLookupInterval time.Duration
}

// WorkerParams holds parameters for constructing a new [Worker].
type WorkerParams struct {
	Logger log.Logger // Logger for optional log messages.

	// IndexBucket is the index storage. It is prefixed with
	// metastore.IndexStoragePrefix and holds the ToCs and the index objects.
	IndexBucket objstore.Bucket

	// DataBucket is the root of the data object storage. It holds the log
	// objects.
	DataBucket objstore.Bucket

	Config WorkerConfig // Configuration for the worker.

	// Address to advertise to other workers and schedulers. Required.
	AdvertiseAddr net.Addr

	// Absolute path of the endpoint where the frame handler is registered.
	// Used for connecting to scheduler and other workers.
	Endpoint string

	// ScratchStore holds the temporary data of compaction tasks. Optional; nil
	// keeps the data in memory.
	ScratchStore scratch.Store

	// IndexobjCfg is the builder config for compacted index objects.
	IndexobjCfg logsobj.BuilderBaseConfig

	// TenantOverrides provides the per-tenant settings of compacted index
	// objects.
	TenantOverrides executor.TenantOverrides

	// LogsobjCfg is the builder config for compacted log objects.
	LogsobjCfg logsobj.BuilderBaseConfig

	// IndexMergeObserver is used  by compaction to populate output-size
	// histograms. Optional; nil disables observation.
	IndexMergeObserver executor.IndexMergeObserver

	// NewLogMergeObserver returns the LogMerge observer for each worker
	// thread. Optional; nil disables observation.
	NewLogMergeObserver executor.NewLogMergeObserverFunc

	// DeletionSweepMetrics is shared by the deletion sweeps of all worker
	// threads. Optional. A DeletionSweep task that deletes fails if it is nil.
	DeletionSweepMetrics *deletion.SweepMetrics

	// NewRangeIOConfig returns the range I/O config of one task. The worker calls it
	// once for each task, and the task reads data objects with the result. When
	// NewRangeIOConfig creates a [rangeio.BufferPool] on each call, every task has
	// a pool of its own. It is required. A function that returns
	// [rangeio.DefaultConfig] gives every task a read with no buffer pool.
	NewRangeIOConfig func() (rangeio.Config, error)
}

// Worker requests tasks from a scheduler and executes them. Task results are
// sent to other [Worker] instances or back to the scheduler.
type Worker struct {
	// Our public API is a lightweight wrapper around the internal API.

	inner          *worker.Worker
	endpoint       string
	handler        http.Handler
	builderMetrics *logsobj.BuilderMetrics
}

// NewWorker creates a new Worker instance. Use [Worker.Service] to manage the
// lifecycle of the Worker.
func NewWorker(params WorkerParams, reg prometheus.Registerer) (*Worker, error) {
	if params.Config.SchedulerLookupAddress != "" && params.Config.SchedulerLookupInterval == 0 {
		return nil, errors.New("scheduler lookup interval must be non-zero when a scheduler lookup address is provided")
	}

	if params.Config.SchedulerLookupInterval < time.Second {
		level.Warn(params.Logger).Log("msg", "scheduler lookup interval is configured to be less than 1 second, overriding to 1 second")
		params.Config.SchedulerLookupInterval = time.Second
	}

	if params.Endpoint == "" {
		params.Endpoint = "/api/v2/frame"
	}

	if params.AdvertiseAddr == nil {
		return nil, errors.New("an advertise address must be provided")
	}

	if params.TenantOverrides == nil {
		return nil, errors.New("tenant overrides must be provided")
	}

	if params.NewRangeIOConfig == nil {
		return nil, errors.New("a range I/O config function must be provided")
	}

	listener := wire.NewHTTP2Listener(
		params.AdvertiseAddr,
		wire.WithHTTP2ListenerLogger(params.Logger),
	)
	dialer := wire.NewHTTP2Dialer(params.Endpoint)

	builderMetrics := logsobj.NewBuilderMetrics()
	if err := builderMetrics.Register(reg); err != nil {
		return nil, fmt.Errorf("registering logs object builder metrics: %w", err)
	}

	inner, err := worker.New(worker.Config{
		Logger:      params.Logger,
		IndexBucket: params.IndexBucket,
		DataBucket:  params.DataBucket,

		Dialer:   dialer,
		Listener: listener,

		SchedulerLookupAddress:  params.Config.SchedulerLookupAddress,
		SchedulerLookupInterval: params.Config.SchedulerLookupInterval,

		NumThreads: params.Config.WorkerThreads,

		ScratchStore:    params.ScratchStore,
		IndexobjCfg:     params.IndexobjCfg,
		TenantOverrides: params.TenantOverrides,
		LogsobjCfg:      params.LogsobjCfg,
		BuilderMetrics:  builderMetrics,

		IndexMergeObserver:   params.IndexMergeObserver,
		NewLogMergeObserver:  params.NewLogMergeObserver,
		DeletionSweepMetrics: params.DeletionSweepMetrics,
		NewRangeIOConfig:     params.NewRangeIOConfig,
	})
	if err != nil {
		return nil, err
	}

	return &Worker{
		inner:          inner,
		endpoint:       params.Endpoint,
		handler:        listener,
		builderMetrics: builderMetrics,
	}, nil
}

// RegisterWorkerServer registers the [wire.Listener] of the inner worker as
// http.Handler on the provided router.
func (w *Worker) RegisterWorkerServer(router *mux.Router) {
	router.Path(w.endpoint).Methods("POST").Handler(w.handler)
}

// Service returns the service used to manage the lifecycle of the Worker.
func (w *Worker) Service() services.Service {
	return w.inner.Service()
}

// RegisterMetrics registers metrics about w to report to reg.
func (w *Worker) RegisterMetrics(reg prometheus.Registerer) error {
	return w.inner.RegisterMetrics(reg)
}

// UnregisterMetrics unregisters metrics about w from reg.
func (w *Worker) UnregisterMetrics(reg prometheus.Registerer) {
	w.inner.UnregisterMetrics(reg)
	w.builderMetrics.Unregister(reg)
}
