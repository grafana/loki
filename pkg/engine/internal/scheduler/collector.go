package scheduler

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/engine/internal/util/ewma"
)

// collector implements [prometheus.Collector], collecting metrics for a
// [Scheduler].
type collector struct {
	sched *Scheduler

	// load describes a const metric that Collect builds. It is not a GaugeFunc
	// because the registry writes a GaugeFunc in the goroutine that drains
	// collected metrics. Computing the load takes resourcesMut, and obslock then
	// records into a histogram vec. Another collector can hold the read lock of
	// that vec while it waits for the drain. A pending vec writer then blocks the
	// drain, and the scrape deadlocks.
	load        *prometheus.Desc
	loadAverage *ewma.EWMA

	tasksInflight   *prometheus.Desc
	streamsInflight *prometheus.Desc

	connections  *prometheus.Desc
	readyWorkers *prometheus.Desc
	taskQueue    *prometheus.Desc
}

var _ prometheus.Collector = (*collector)(nil)

// newCollector returns a new collector for the given scheduler. Collect
// reports the load average metric only after [collector.Process] starts.
func newCollector(sched *Scheduler) *collector {
	var loadSource ewma.SourceFunc = func() float64 { return computeLoad(sched) }

	return &collector{
		sched: sched,

		load: prometheus.NewDesc(
			"loki_engine_scheduler_load",
			"Current number of queued or assigned tasks without a terminal result",
			nil,
			nil,
		),
		loadAverage: ewma.MustNew(ewma.Options{
			Name: "loki_engine_scheduler_load_average",
			Help: "Average load on the scheduler over time",

			UpdateFrequency: 5 * time.Second,
			Windows:         []time.Duration{1 * time.Minute, 5 * time.Minute, 15 * time.Minute},
		}, loadSource),

		tasksInflight: prometheus.NewDesc(
			"loki_engine_scheduler_tasks_inflight",
			"Number of queued or assigned tasks without a terminal result",
			nil,
			nil,
		),
		streamsInflight: prometheus.NewDesc(
			"loki_engine_scheduler_streams_inflight",
			"Number of streams that have not closed",
			nil,
			nil,
		),

		connections: prometheus.NewDesc(
			"loki_engine_scheduler_connections_active",
			"Current number active connections to the scheduler",
			nil,
			nil,
		),

		readyWorkers: prometheus.NewDesc(
			"loki_engine_scheduler_ready_workers",
			"Current number of workers ready to accept tasks",
			nil,
			nil,
		),
		taskQueue: prometheus.NewDesc(
			"loki_engine_scheduler_task_queue_length",
			"Current number of tasks waiting in the assignment queue",
			nil,
			nil,
		),
	}
}

// computeLoad returns the number of queued or assigned tasks without a terminal result.
func computeLoad(sched *Scheduler) float64 {
	guard := sched.resourcesMut.RLock("collector_compute_load")
	defer guard.RUnlock()

	var load uint64

	for _, t := range sched.tasks {
		if t.Queued() && !t.HasResult() {
			load++
		}
	}

	return float64(load)
}

// Process performs stat computations for EWMA metrics of the collector. Process
// runs until the provided context is canceled.
func (mc *collector) Process(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error { return mc.loadAverage.Monitor(ctx) })

	return g.Wait()
}

// Collect sends the scheduler metrics to ch.
//
// Collect must not hold a scheduler lock while it sends to ch. A send can
// block until the registry drains ch. Scheduler goroutines that need the lock
// then stall.
//
// The metrics that Collect sends must not take scheduler locks in Write. The
// registry calls Write in the goroutine that drains ch, so a lock there can
// deadlock the scrape.
func (mc *collector) Collect(ch chan<- prometheus.Metric) {
	mc.loadAverage.Collect(ch)

	mc.collectResourceStats(ch)
	mc.collectConnStats(ch)
	mc.collectAssignStats(ch)
}

func (mc *collector) collectResourceStats(ch chan<- prometheus.Metric) {
	var tasksInflight, streamsInflight int

	guard := mc.sched.resourcesMut.RLock("collector_resource_stats")
	for _, t := range mc.sched.tasks {
		if t.Queued() && !t.HasResult() {
			tasksInflight++
		}
	}
	for _, s := range mc.sched.streams {
		if !s.closed {
			streamsInflight++
		}
	}
	guard.RUnlock()

	ch <- prometheus.MustNewConstMetric(mc.load, prometheus.GaugeValue, float64(tasksInflight))
	ch <- prometheus.MustNewConstMetric(mc.tasksInflight, prometheus.GaugeValue, float64(tasksInflight))
	ch <- prometheus.MustNewConstMetric(mc.streamsInflight, prometheus.GaugeValue, float64(streamsInflight))
}

func (mc *collector) collectConnStats(ch chan<- prometheus.Metric) {
	var totalConnections int

	mc.sched.connections.Range(func(key, _ any) bool {
		wc := key.(*workerConn)

		// We only want to count connections which have been flagged as control
		// plane connections (meaning they will be assigned work, and are a part
		// of the set of compute).
		if wc.Type() != connectionTypeControlPlane {
			return true
		}

		totalConnections++
		return true
	})

	ch <- prometheus.MustNewConstMetric(mc.connections, prometheus.GaugeValue, float64(totalConnections))
}

func (mc *collector) collectAssignStats(ch chan<- prometheus.Metric) {
	guard := mc.sched.assignMut.RLock("collector_assign_stats")
	readyWorkers := len(mc.sched.connectedWorkers)
	taskQueue := mc.sched.taskQueue.Len()
	guard.RUnlock()

	ch <- prometheus.MustNewConstMetric(mc.readyWorkers, prometheus.GaugeValue, float64(readyWorkers))
	ch <- prometheus.MustNewConstMetric(mc.taskQueue, prometheus.GaugeValue, float64(taskQueue))
}

func (mc *collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- mc.load
	mc.loadAverage.Describe(ch)
	ch <- mc.tasksInflight
	ch <- mc.streamsInflight
	ch <- mc.connections
	ch <- mc.readyWorkers
	ch <- mc.taskQueue
}
