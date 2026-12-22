// Package compactor contains the dataobj compaction planner and worker service
// skeletons. The planner and worker are two roles in the broader dataobj
// compaction system.
//
// The compaction planner and compaction worker are both opt-in via Loki targets
// and share the same dataobj.compaction.enabled gate.
package compactor

import (
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/grafana/dskit/backoff"
	"github.com/grafana/dskit/flagext"

	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

// Config is the top-level configuration for dataobj compaction.
type Config struct {
	// Enabled gates both the dataobj-compaction-planner and the
	// dataobj-compaction-worker targets. When false, both modules are no-ops
	// even if their target is selected.
	Enabled bool `yaml:"enabled" category:"experimental"`

	// MaxRunningCompactionTasks caps how many compaction tasks of every kind
	// the coordinator runs concurrently per tenant. Zero means unlimited.
	// Negative values are rejected at config validation.
	MaxRunningCompactionTasks int `yaml:"max_running_compaction_tasks" category:"experimental"`

	// TaskMaxRetries is how many times the coordinator runs a failed
	// compaction task again. The coordinator does not retry after shutdown
	// begins or the tenant stops. Zero disables retries. Validate rejects
	// negative values.
	TaskMaxRetries int `yaml:"task_max_retries" category:"experimental"`

	// TaskRetryMinBackoff is the shortest wait before the first retry of a
	// compaction task. The wait grows exponentially with each retry, with
	// jitter, up to TaskRetryMaxBackoff.
	TaskRetryMinBackoff time.Duration `yaml:"task_retry_min_backoff" category:"experimental"`

	// TaskRetryMaxBackoff is the longest wait before a retry of a compaction
	// task.
	TaskRetryMaxBackoff time.Duration `yaml:"task_retry_max_backoff" category:"experimental"`

	// PollingInterval is the cadence of the coordinator's main loop. Each
	// tick lists the tenants with a ToC and starts or stops the worker of
	// each tenant. The workers plan every RescanInterval.
	PollingInterval time.Duration `yaml:"polling_interval" category:"experimental"`

	// Lookback is how far before the current metastore window the
	// coordinator compacts. The coordinator compacts the current window and
	// the older windows that Lookback reaches into, see lookbackWindows. It
	// must be at least one window (the default), so tenants stay discoverable
	// through the preceding window while the current window has no ToC yet.
	Lookback time.Duration `yaml:"lookback" category:"experimental"`

	// MaxRunsPerTask (K in the K-way merge) is the number of log and index
	// pairs in each planned merge. The planner merges only groups of K pairs
	// from one size level, and keeps the other pairs unmerged.
	//
	// MaxLogTaskSize can split a planned LogMerge into tasks by key range. A
	// split task holds only the runs with data in its range, so it can hold
	// fewer than K runs.
	MaxRunsPerTask int `yaml:"max_runs_per_task" category:"experimental"`

	// MaxIndexTaskSize is the maximum uncompressed postings size of one
	// IndexMerge task. The planner splits a larger merge into tasks by posting
	// key span, which run in parallel and together write one index run. 0
	// disables the split.
	MaxIndexTaskSize flagext.Bytes `yaml:"max_index_task_size" category:"experimental"`

	// MaxLogTaskSize is the maximum uncompressed input size of one LogMerge
	// task. The planner splits a larger merge into tasks by stream sort
	// prefix. 0 disables the split.
	MaxLogTaskSize flagext.Bytes `yaml:"max_log_task_size" category:"experimental"`

	// MaxLogKeySize is the maximum uncompressed input of one stream sort
	// prefix in a planned LogMerge. The planner skips a merge with a larger sort prefix
	// and keeps its runs unmerged. 0 disables the check.
	MaxLogKeySize flagext.Bytes `yaml:"max_log_key_size" category:"experimental"`

	// ToCConsolidateTimeout bounds the coordinator's inline ReplaceIndexPointers
	// call. NOT a task TTL — applied as context.WithTimeout around the metastore
	// RPC; on expiry the job fails and the next rescan plans again.
	ToCConsolidateTimeout time.Duration `yaml:"toc_consolidate_timeout" category:"experimental"`

	// DryRun, when true, skips the post-compaction ReplaceIndexPointers ToC
	// swap. Planning and task execution still run and the per-output audit
	// log is still emitted, but the ToC is never mutated. Intended for
	// testing compaction.
	DryRun bool `yaml:"dry_run" category:"experimental"`

	// RescanInterval is how often the planner scans the windows of a tenant
	// and plans new merges.
	RescanInterval time.Duration `yaml:"rescan_interval" category:"experimental"`

	// Scheduler holds the scheduler-side knobs: advertise_addr and
	// endpoint for the embedded scheduler.
	Scheduler SchedulerConfig `yaml:"scheduler" category:"experimental"`

	// DeletionSweep holds the settings of the hourly deletion sweep of each
	// tenant.
	DeletionSweep DeletionSweepConfig `yaml:"deletion_sweep" category:"experimental"`

	// Retention holds the settings of the hourly retention task of each
	// tenant.
	Retention RetentionConfig `yaml:"retention" category:"experimental"`

	// Worker holds the worker-side knobs for the dataobj-compaction-worker
	// target. Independent of Scheduler: a process can be a planner-only
	// (scheduler+coordinator) or worker-only deployment, selected via
	// -target.
	Worker WorkerConfig `yaml:"worker" category:"experimental"`

	// IndexobjBuilder controls index object construction parameters (page sizes,
	// target object/section sizes, etc.) used by the compactor worker when
	// merging postings and stats sections into a new index object.
	IndexobjBuilder logsobj.BuilderBaseConfig `yaml:"indexobj_builder" category:"experimental"`

	// LogsobjBuilder controls log object construction parameters (page sizes,
	// target object/section sizes, etc.) used by the compactor worker when
	// merging streams and logs sections into a new logs object.
	LogsobjBuilder logsobj.BuilderBaseConfig `yaml:"logsobj_builder" category:"experimental"`
}

// SchedulerConfig holds the parameters of the embedded compaction scheduler.
type SchedulerConfig struct {
	// AdvertiseAddr is the host:port the embedded scheduler advertises to
	// remote workers. Empty string keeps the scheduler in-process-only
	// (no HTTP listener registered).
	AdvertiseAddr string `yaml:"advertise_addr" category:"experimental"`

	// Endpoint is the absolute path on the Loki HTTP router where the
	// embedded scheduler listens for worker frame traffic. Defaults to
	// "/api/v2/compaction-frame".
	Endpoint string `yaml:"endpoint" category:"experimental"`
}

// DeletionSweepConfig holds the settings of the deletion sweep.
//
// When enabled, the planner sweeps each tenant once an hour, at a minute
// that it derives from the tenant ID. A sweep scans the tenant directories at
// most once every 23 hours. It stores the objects that no ToC can reach in
// the file list of the tenant. Only tenants with the
// dataobj_deletion_sweep_enabled limit are swept.
type DeletionSweepConfig struct {
	// Enabled starts the deletion sweep in the planner.
	Enabled bool `yaml:"enabled" category:"experimental"`

	// MaxConcurrentSweeps caps the sweeps that run at the same time, across
	// all tenants. Each sweep lists the tenant directories and reads the ToCs
	// and index objects of the tenant, so the cap limits the load on object
	// storage.
	MaxConcurrentSweeps int `yaml:"max_concurrent_sweeps" category:"experimental"`

	// DryRun makes sweeps log a summary and examples of the deletion
	// candidates, and delete nothing. If DryRun is false, sweeps delete the
	// candidates.
	DryRun bool `yaml:"dry_run" category:"experimental"`
}

// RetentionConfig holds the settings of the retention task.
//
// When enabled, the planner runs the task for each tenant once an hour, five
// minutes before the deletion sweep of the tenant. The task deletes the ToCs
// of the tenant whose windows end at or before now minus the retention_period
// limit of the tenant and 24 hours. It ignores the retention_enabled setting of the
// compactor and the retention_stream limit.
//
// Only tenants with the dataobj_retention_enabled and
// dataobj_compaction_enabled limits get the task. The task skips a tenant
// whose retention_period is below 24 hours.
type RetentionConfig struct {
	// Enabled starts the retention task in the planner.
	Enabled bool `yaml:"enabled" category:"experimental"`

	// MaxConcurrentTasks caps the retention tasks that run at the same time,
	// across all tenants. Each task lists the ToC windows and deletes ToCs, so
	// the cap limits the load on object storage. It must be at least 1 when
	// the task is enabled.
	MaxConcurrentTasks int `yaml:"max_concurrent_tasks" category:"experimental"`

	// DryRun makes the tasks log a summary of the expired ToCs, and delete
	// nothing. If DryRun is false, the tasks delete the expired ToCs.
	DryRun bool `yaml:"dry_run" category:"experimental"`
}

// WorkerConfig holds the worker-side parameters that get passed to
// engine.NewWorker when the dataobj-compaction-worker target boots.
// The compaction worker discovers the compaction scheduler via DNS-SRV lookup.
//
// The worker module is gated by Loki target -target=dataobj-compaction-worker
// AND the same dataobj.compaction.enabled flag the planner uses. There is
// no separate worker enable flag — the role separation comes from the
// Loki target.
type WorkerConfig struct {
	// WorkerThreads is the per-pod task concurrency. Zero means use
	// GOMAXPROCS.
	WorkerThreads int `yaml:"worker_threads" category:"experimental"`

	// SchedulerLookupAddress is the DNS-SRV address used to discover the
	// compaction scheduler(s). Required when the worker module actually
	// initializes (enforced in NewWorker, not in Config.Validate, so
	// planner-only deployments validate cleanly with the default empty
	// value).
	// Example: dnssrv+_compaction-frame._tcp.compactor-scheduler.svc.cluster.local
	SchedulerLookupAddress string `yaml:"scheduler_lookup_address" category:"experimental"`

	// SchedulerLookupInterval is how often the worker re-runs the DNS-SRV
	// lookup to discover scheduler changes. Defaults to 10s.
	SchedulerLookupInterval time.Duration `yaml:"scheduler_lookup_interval" category:"experimental"`

	// AdvertiseAddr is the host:port the embedded worker advertises to
	// schedulers and other workers. Required when the worker module
	// actually initializes (enforced in NewWorker).
	AdvertiseAddr string `yaml:"advertise_addr" category:"experimental"`

	// Endpoint is the absolute path on the worker's HTTP router where the
	// wire frame handler is registered. Defaults to
	// "/api/v2/compaction-frame".
	Endpoint string `yaml:"endpoint" category:"experimental"`
}

// lookbackWindows returns the number of metastore windows before the current
// one that the coordinator compacts: Lookback in whole windows, rounded up.
func (cfg *Config) lookbackWindows() int {
	// Round up without an addition, which overflows for a lookback near the
	// largest time.Duration.
	windows := cfg.Lookback / metastore.MetastoreWindowSize
	if cfg.Lookback%metastore.MetastoreWindowSize != 0 {
		windows++
	}
	return int(windows)
}

// taskRetryBackoff returns the backoff before each retry of a compaction task.
func (cfg *Config) taskRetryBackoff() backoff.Config {
	return backoff.Config{MinBackoff: cfg.TaskRetryMinBackoff, MaxBackoff: cfg.TaskRetryMaxBackoff}
}

// plannerVersion is the version of the planner, which merges log and index
// pairs. Each merge rewrites MaxRunsPerTask pairs of one size level into one
// pair. A LogMerge runs first. An IndexMerge of its outputs follows only if
// the LogMerge wrote more than one index.
const plannerVersion = 2

// Default values intentionally chosen conservative for the scaffold; the
// real values get tuned alongside the coordinator in a follow-up change.
const (
	defaultMaxRunningCompactionTasks = 16
	defaultTaskMaxRetries            = 3
	defaultTaskRetryMinBackoff       = 10 * time.Second
	defaultTaskRetryMaxBackoff       = time.Minute
	defaultEndpoint                  = "/api/v2/compaction-frame"

	defaultPollingInterval       = 5 * time.Minute
	defaultLookback              = 12 * time.Hour
	defaultMaxRunsPerTask        = 8
	defaultToCConsolidateTimeout = 30 * time.Second
	defaultRescanInterval        = 5 * time.Minute

	defaultMaxConcurrentSweeps = 4

	defaultMaxConcurrentRetentionTasks = 4
)

// RegisterFlags registers the compaction config flags under the given
// prefix.
func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	cfg.RegisterFlagsWithPrefix("dataobj.compaction.", f)
}

// RegisterFlagsWithPrefix registers the compaction config flags using
// prefix as the flag-name prefix.
func (cfg *Config) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(&cfg.Enabled, prefix+"enabled", false,
		"Experimental: Enable dataobj compaction modules (planner and worker targets when selected via -target).")
	f.IntVar(&cfg.MaxRunningCompactionTasks, prefix+"max-running-compaction-tasks",
		defaultMaxRunningCompactionTasks,
		"Experimental: Per-tenant cap on concurrent compaction tasks of every kind. 0 means unlimited.")
	f.IntVar(&cfg.TaskMaxRetries, prefix+"task-max-retries", defaultTaskMaxRetries,
		"Experimental: Number of times the coordinator runs a failed compaction task again. 0 disables retries.")
	f.DurationVar(&cfg.TaskRetryMinBackoff, prefix+"task-retry-min-backoff", defaultTaskRetryMinBackoff,
		"Experimental: Shortest wait before the first retry of a failed compaction task. The wait grows exponentially with each retry, with jitter, up to task-retry-max-backoff.")
	f.DurationVar(&cfg.TaskRetryMaxBackoff, prefix+"task-retry-max-backoff", defaultTaskRetryMaxBackoff,
		"Experimental: Longest wait before a retry of a failed compaction task.")
	f.DurationVar(&cfg.PollingInterval, prefix+"polling-interval", defaultPollingInterval,
		"Experimental: How often the coordinator lists the tenants with a ToC and starts or stops the worker of each tenant.")
	f.DurationVar(&cfg.Lookback, prefix+"lookback", defaultLookback,
		"Experimental: How far before the current 12h metastore window to compact. The coordinator compacts the current window and every older window that the lookback reaches into, so the lookback rounds up to whole windows. Must be at least 12h, which compacts the current and immediately prior window.")
	f.IntVar(&cfg.MaxRunsPerTask, prefix+"max-runs-per-task", defaultMaxRunsPerTask,
		"Experimental: Log and index pairs per planned merge (K), before max-log-task-size and max-index-task-size split it into tasks. The planner merges only groups of K pairs from one size level, so a larger K leaves more overlapping runs per window. Must be at least 2.")
	f.Var(&cfg.MaxIndexTaskSize, prefix+"max-index-task-size",
		"Experimental: Maximum uncompressed postings size of one IndexMerge task. The planner splits a larger merge into tasks by posting key. The tasks run in parallel and together write one index run. The planner estimates sizes from a sample of the posting keys and cuts only at sampled keys, so a task can exceed the maximum. The estimate shares the size of each postings section evenly over its rows, so a task over large bloom filters can exceed the maximum by more. Each task also merges the stats rows of some of the source indexes, which the maximum does not count. A worker that does not support the split fails its tasks, so upgrade every worker before you set it. 0 disables the split.")
	f.Var(&cfg.MaxLogTaskSize, prefix+"max-log-task-size",
		"Experimental: Maximum uncompressed input size of one LogMerge task. The planner splits a larger merge into tasks by stream sort prefix and never splits one sort prefix. A task exceeds the maximum in two cases: a sort prefix above it gets a task of its own, and the last task of a merge can take in a leftover of up to 10% of it. 0 disables the split.")
	_ = cfg.MaxLogKeySize.Set("100GB")
	f.Var(&cfg.MaxLogKeySize, prefix+"max-log-key-size",
		"Experimental: Maximum uncompressed input of one stream sort prefix in a planned merge. A merge writes all records of one sort prefix into one object, so this limits the size of the objects and the memory of a task. The planner skips a merge with a larger sort prefix and keeps its runs unmerged. 0 disables the check.")
	f.DurationVar(&cfg.ToCConsolidateTimeout, prefix+"toc-consolidate-timeout", defaultToCConsolidateTimeout,
		"Experimental: Coordinator-side timeout around the inline ToC ReplaceIndexPointers call. Not a task TTL.")
	f.BoolVar(&cfg.DryRun, prefix+"dry-run", false,
		"Experimental: Skip the post-compaction ToC ReplaceIndexPointers swap. Planning, task execution, and per-output audit logging still run, but the ToC is never mutated.")
	f.DurationVar(&cfg.RescanInterval, prefix+"rescan-interval", defaultRescanInterval,
		"Experimental: How often the planner scans the windows of a tenant and plans new merges. Merges planned by earlier scans keep running between scans.")
	f.StringVar(&cfg.Scheduler.AdvertiseAddr, prefix+"scheduler.advertise-addr", "",
		"Experimental: host:port the embedded compaction scheduler advertises to compaction workers. Empty string keeps the scheduler in-process-only.")
	f.StringVar(&cfg.Scheduler.Endpoint, prefix+"scheduler.endpoint", defaultEndpoint,
		"Experimental: HTTP path the embedded compaction scheduler listens on for worker frame traffic.")
	cfg.Worker.RegisterFlagsWithPrefix(prefix+"worker.", f)
	f.BoolVar(&cfg.DeletionSweep.Enabled, prefix+"deletion-sweep.enabled", false,
		"Experimental: Check each tenant once an hour. Scan the tenant directories of a tenant at most once every 23 hours for objects that no table of contents (ToC) file can reach, and store them in the deletion file list of the tenant. The sweep ignores objects outside the tenant directories. Only tenants with the dataobj_deletion_sweep_enabled limit (-dataobj-compaction.deletion-sweep.enable) set to true are swept. Requires dataobj compaction to be enabled.")
	f.IntVar(&cfg.DeletionSweep.MaxConcurrentSweeps, prefix+"deletion-sweep.max-concurrent-sweeps", defaultMaxConcurrentSweeps,
		"Experimental: Maximum number of deletion sweeps that run at the same time, across all tenants. Each sweep lists the tenant directories and reads the table of contents (ToC) files and index objects of the tenant.")
	f.BoolVar(&cfg.DeletionSweep.DryRun, prefix+"deletion-sweep.dry-run", true,
		"Experimental: Log a summary and examples of the deletion candidates, instead of deleting them. If false, delete the candidates. A candidate is an object that no table of contents (ToC) file could reach in two sweeps, at least 23 hours apart.")
	f.BoolVar(&cfg.Retention.Enabled, prefix+"retention.enabled", false,
		"Experimental: Run a retention task for each tenant once an hour, five minutes before the deletion sweep of the tenant. The task deletes the table of contents (ToC) files of the windows that end at or before now minus the retention_period limit of the tenant and 24h. It ignores -compactor.retention-enabled and the retention_stream limit. Only tenants with the dataobj_retention_enabled limit (-dataobj-compaction.retention.enable) and the dataobj_compaction_enabled limit set to true get the task. The task skips a tenant whose retention_period is below 24h. The deletion sweep, if enabled, later deletes the objects that no ToC reaches. Requires dataobj compaction to be enabled.")
	f.IntVar(&cfg.Retention.MaxConcurrentTasks, prefix+"retention.max-concurrent-tasks", defaultMaxConcurrentRetentionTasks,
		"Experimental: Maximum number of retention tasks that run at the same time, across all tenants. Each task lists the table of contents (ToC) windows and deletes the expired ToC files of the tenant. Must be at least 1 when the retention task is enabled.")
	f.BoolVar(&cfg.Retention.DryRun, prefix+"retention.dry-run", true,
		"Experimental: Log a summary of the expired table of contents (ToC) files, instead of deleting them. If false, delete them.")

	// These configs do not have defaults in the flagset so default values must be Set before registering
	// the flags to be documented correctly.
	_ = cfg.IndexobjBuilder.TargetPageSize.Set("128KB")
	_ = cfg.IndexobjBuilder.TargetObjectSize.Set("512MB")
	_ = cfg.IndexobjBuilder.TargetSectionSize.Set("512MB")
	cfg.IndexobjBuilder.RegisterFlagsWithPrefix(prefix+"indexobj-builder.", f)

	// These flags do not have defaults in the flagset so default values must be Set before registering
	// the flags to be documented correctly.
	_ = cfg.LogsobjBuilder.TargetPageSize.Set("1MB")
	_ = cfg.LogsobjBuilder.TargetObjectSize.Set("512MB")
	_ = cfg.LogsobjBuilder.TargetSectionSize.Set("512MB")
	cfg.LogsobjBuilder.RegisterFlagsWithPrefix(prefix+"logsobj-builder.", f)
}

// RegisterFlagsWithPrefix registers the worker config flags using prefix
// as the flag-name prefix. Typically called via Config.RegisterFlagsWithPrefix
// with prefix = "<parent>worker.".
func (cfg *WorkerConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.IntVar(&cfg.WorkerThreads, prefix+"worker-threads", 0,
		"Experimental: Number of task-execution threads. 0 uses GOMAXPROCS.")
	f.StringVar(&cfg.SchedulerLookupAddress, prefix+"scheduler-lookup-address", "",
		"Experimental: DNS-SRV address used to discover compaction schedulers. Required when -target=dataobj-compaction-worker. Example: dnssrv+_compaction-frame._tcp.compactor-scheduler.svc.cluster.local")
	f.DurationVar(&cfg.SchedulerLookupInterval, prefix+"scheduler-lookup-interval", 10*time.Second,
		"Experimental: Interval at which to re-run the DNS-SRV lookup.")
	f.StringVar(&cfg.AdvertiseAddr, prefix+"advertise-addr", "",
		"Experimental: host:port the embedded compaction worker advertises to schedulers. Required when -target=dataobj-compaction-worker.")
	f.StringVar(&cfg.Endpoint, prefix+"endpoint", defaultEndpoint,
		"Experimental: HTTP path the embedded compaction worker registers its frame handler on.")
}

// Validate checks the config. It checks only the deletion sweep and retention
// gates while compaction is disabled, because the other settings have no
// effect then.
func (cfg *Config) Validate() error {
	if !cfg.Enabled {
		// The sweep and the retention task run in the compaction planner, so
		// they would never run.
		if cfg.DeletionSweep.Enabled {
			return errDeletionSweepRequiresCompaction
		}
		if cfg.Retention.Enabled {
			return errRetentionRequiresCompaction
		}
		return nil
	}

	if cfg.MaxRunningCompactionTasks < 0 {
		return errInvalidMaxRunningCompactionTasks
	}
	if cfg.TaskMaxRetries < 0 {
		return errInvalidTaskMaxRetries
	}
	if cfg.Scheduler.Endpoint == "" {
		return errEmptySchedulerEndpoint
	}
	if cfg.PollingInterval <= 0 {
		return errInvalidPollingInterval
	}
	if cfg.Lookback < metastore.MetastoreWindowSize {
		return errInvalidLookback
	}
	if cfg.ToCConsolidateTimeout <= 0 {
		return errInvalidToCConsolidateTimeout
	}
	if cfg.MaxRunsPerTask < 2 {
		return errInvalidMaxRunsPerTask
	}
	if cfg.TaskRetryMinBackoff <= 0 {
		return errInvalidTaskRetryMinBackoff
	}
	if cfg.TaskRetryMaxBackoff < cfg.TaskRetryMinBackoff {
		return errInvalidTaskRetryMaxBackoff
	}
	if cfg.RescanInterval <= 0 {
		return errInvalidRescanInterval
	}
	if cfg.DeletionSweep.Enabled && cfg.DeletionSweep.MaxConcurrentSweeps < 1 {
		return errInvalidMaxConcurrentSweeps
	}
	if cfg.Retention.Enabled && cfg.Retention.MaxConcurrentTasks < 1 {
		return errInvalidMaxConcurrentRetentionTasks
	}

	if err := cfg.IndexobjBuilder.Validate(); err != nil {
		return fmt.Errorf("invalid indexobj builder config: %w", err)
	}
	if err := cfg.LogsobjBuilder.Validate(); err != nil {
		return fmt.Errorf("invalid logsobj builder config: %w", err)
	}
	return nil
}

// Sentinel validation errors. Kept at package scope so tests can match
// them with errors.Is.
var (
	errInvalidMaxRunningCompactionTasks = errors.New("dataobj.compaction.max_running_compaction_tasks must be >= 0")
	errInvalidTaskMaxRetries            = errors.New("dataobj.compaction.task_max_retries must be >= 0")
	errInvalidTaskRetryMinBackoff       = errors.New("dataobj.compaction.task_retry_min_backoff must be > 0 when compaction is enabled")
	errInvalidTaskRetryMaxBackoff       = errors.New("dataobj.compaction.task_retry_max_backoff must be >= dataobj.compaction.task_retry_min_backoff when compaction is enabled")
	errEmptySchedulerEndpoint           = errors.New("dataobj.compaction.scheduler.endpoint must not be empty when compaction is enabled")
	errInvalidPollingInterval           = errors.New("dataobj.compaction.polling_interval must be > 0 when compaction is enabled")
	errInvalidLookback                  = fmt.Errorf("dataobj.compaction.lookback must be at least one metastore window (%s)", metastore.MetastoreWindowSize)
	errInvalidToCConsolidateTimeout     = errors.New("dataobj.compaction.toc_consolidate_timeout must be > 0 when compaction is enabled")
	errInvalidMaxRunsPerTask            = errors.New("dataobj.compaction.max_runs_per_task must be at least 2 when compaction is enabled")
	errInvalidRescanInterval            = errors.New("dataobj.compaction.rescan_interval must be > 0 when compaction is enabled")
	errInvalidMaxConcurrentSweeps       = errors.New("dataobj.compaction.deletion_sweep.max_concurrent_sweeps must be >= 1 when the deletion sweep is enabled")
	errDeletionSweepRequiresCompaction  = errors.New("dataobj.compaction.deletion_sweep.enabled requires dataobj.compaction.enabled")

	errInvalidMaxConcurrentRetentionTasks = errors.New("dataobj.compaction.retention.max_concurrent_tasks must be >= 1 when the retention task is enabled")
	errRetentionRequiresCompaction        = errors.New("dataobj.compaction.retention.enabled requires dataobj.compaction.enabled")
)
