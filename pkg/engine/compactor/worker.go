package compactor

import (
	"errors"
	"fmt"

	"github.com/go-kit/log"
	"github.com/gorilla/mux"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/deletion"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/engine"
	"github.com/grafana/loki/v3/pkg/engine/internal/executor"
	"github.com/grafana/loki/v3/pkg/scratch"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// WorkerParams collects the constructor arguments for NewWorker.
type WorkerParams struct {
	Config WorkerConfig

	// IndexBucket is the index storage. It is prefixed with
	// metastore.IndexStoragePrefix and holds the ToCs and the index objects.
	IndexBucket objstore.Bucket
	// DataBucket is the root of the data object storage. It holds the log
	// objects.
	DataBucket   objstore.Bucket
	ScratchStore scratch.Store

	// Logger must not carry a component key, because NewWorker sets it.
	Logger     log.Logger
	Registerer prometheus.Registerer

	// IndexobjCfg controls index object construction parameters for compaction.
	IndexobjCfg logsobj.BuilderBaseConfig
	// TenantOverrides provides the per-tenant settings of compacted index objects.
	TenantOverrides executor.TenantOverrides
	// LogsobjCfg controls log object construction parameters for compaction.
	LogsobjCfg logsobj.BuilderBaseConfig

	// NewRangeIOConfig returns the range I/O config of one task. The worker
	// calls it once for each task. It is required.
	NewRangeIOConfig func() (rangeio.Config, error)
}

// Worker is the dataobj-compaction-worker target service. It wraps an
// engine.Worker pointed at the compaction scheduler's DNS-SRV record.
type Worker struct {
	inner *engine.Worker
}

// NewWorker constructs a compaction Worker. Returns an error if the
// worker config is unusable or if the engine worker constructor rejects
// the parameters.
//
// Worker-specific config preconditions are enforced here rather than in
// Config.Validate() so that planner-only deployments (which keep the
// worker fields at their defaults) validate cleanly.
func NewWorker(params WorkerParams) (*Worker, error) {
	if params.IndexBucket == nil {
		return nil, errors.New("dataobj compaction worker: index bucket is required")
	}
	if params.DataBucket == nil {
		return nil, errors.New("dataobj compaction worker: data bucket is required")
	}
	if params.TenantOverrides == nil {
		return nil, errors.New("dataobj compaction worker: tenant overrides are required")
	}
	if params.ScratchStore == nil {
		return nil, errors.New("dataobj compaction worker: scratch store is required")
	}
	if params.NewRangeIOConfig == nil {
		return nil, errors.New("dataobj compaction worker: range I/O config function is required")
	}
	if params.Config.SchedulerLookupAddress == "" {
		return nil, errors.New("dataobj compaction worker: scheduler_lookup_address is required")
	}
	if params.Config.AdvertiseAddr == "" {
		// engine.NewWorker rejects a nil AdvertiseAddr.
		return nil, errors.New("dataobj compaction worker: advertise_addr is required")
	}
	if params.Config.Endpoint == "" {
		return nil, errors.New("dataobj compaction worker: endpoint is required")
	}

	logger := params.Logger
	if logger == nil {
		logger = log.NewNopLogger()
	}
	registerer := params.Registerer
	if registerer == nil {
		registerer = prometheus.NewRegistry()
	}

	// Reuse the package-local resolveAdvertiseAddr from compactor.go so
	// planner and worker both surface identical addr-parse errors.
	advertiseAddr, err := resolveAdvertiseAddr(params.Config.AdvertiseAddr)
	if err != nil {
		return nil, fmt.Errorf("dataobj compaction worker: resolve worker advertise address: %w", err)
	}

	wm := newWorkerMetrics(registerer)

	inner, err := engine.NewWorker(engine.WorkerParams{
		Logger:       log.With(logger, "component", "compaction-worker"),
		IndexBucket:  params.IndexBucket,
		DataBucket:   params.DataBucket,
		ScratchStore: params.ScratchStore,
		Config: engine.WorkerConfig{
			WorkerThreads:           params.Config.WorkerThreads,
			SchedulerLookupAddress:  params.Config.SchedulerLookupAddress,
			SchedulerLookupInterval: params.Config.SchedulerLookupInterval,
		},
		AdvertiseAddr:        advertiseAddr,
		Endpoint:             params.Config.Endpoint,
		IndexobjCfg:          params.IndexobjCfg,
		TenantOverrides:      params.TenantOverrides,
		LogsobjCfg:           params.LogsobjCfg,
		IndexMergeObserver:   wm,
		NewLogMergeObserver:  wm.logMergeObserver,
		DeletionSweepMetrics: deletion.NewSweepMetrics(registerer),
		NewRangeIOConfig:     params.NewRangeIOConfig,
	}, registerer)
	if err != nil {
		return nil, fmt.Errorf("dataobj compaction worker: construct engine worker: %w", err)
	}

	return &Worker{inner: inner}, nil
}

// Service returns the service used to manage the lifecycle of the Worker.
func (w *Worker) Service() services.Service { return w.inner.Service() }

// RegisterWorkerServer registers the worker's HTTP frame handler on the
// provided router.
func (w *Worker) RegisterWorkerServer(router *mux.Router) { w.inner.RegisterWorkerServer(router) }

// RegisterMetrics registers metrics about w to report to reg.
func (w *Worker) RegisterMetrics(reg prometheus.Registerer) error {
	return w.inner.RegisterMetrics(reg)
}

// UnregisterMetrics unregisters metrics about w from reg.
func (w *Worker) UnregisterMetrics(reg prometheus.Registerer) {
	w.inner.UnregisterMetrics(reg)
}
