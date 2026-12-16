package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/go-kit/log"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/engine/internal/executor"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/engine/internal/scheduler/wire"
	"github.com/grafana/loki/v3/pkg/engine/internal/util/dag"
	"github.com/grafana/loki/v3/pkg/engine/internal/workflow"
	"github.com/grafana/loki/v3/pkg/util/arrowtest"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// mockRecordSink records each Send call and total rows for testing.
// RecordedFieldNames is the list of field names (in order) for each received record.
type mockRecordSink struct {
	mu                 sync.Mutex
	SendCount          int
	TotalRows          int64
	RecordedFieldNames [][]string
}

func (m *mockRecordSink) Send(_ context.Context, rec arrow.RecordBatch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.SendCount++
	m.TotalRows += rec.NumRows()
	if rec != nil && rec.Schema() != nil {
		n := rec.Schema().NumFields()
		names := make([]string, n)
		for i := 0; i < n; i++ {
			names[i] = rec.Schema().Field(i).Name
		}
		m.RecordedFieldNames = append(m.RecordedFieldNames, names)
	}
	return nil
}

// recordInput pairs a schema with rows to build one record for pipeline tests.
type recordInput struct {
	Schema *arrow.Schema
	Rows   arrowtest.Rows
}

func TestThread_drainPipeline(t *testing.T) {
	schemaAB := arrow.NewSchema([]arrow.Field{
		{Name: "a", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		{Name: "b", Type: arrow.BinaryTypes.String, Nullable: true},
	}, nil)

	inputs := []recordInput{
		{schemaAB, arrowtest.Rows{map[string]any{"a": int64(1), "b": "x"}}},
		{schemaAB, arrowtest.Rows{map[string]any{"a": int64(2), "b": "x"}}},
		{schemaAB, arrowtest.Rows{map[string]any{"a": int64(3), "b": "x"}}},
	}

	ctx := t.Context()
	records := make([]arrow.RecordBatch, len(inputs))
	for i, in := range inputs {
		records[i] = in.Rows.Record(memory.DefaultAllocator, in.Schema)
	}
	pipeline := executor.NewBufferedPipeline(records...)
	defer pipeline.Close()

	sink := &mockRecordSink{}
	th := &thread{Logger: log.NewNopLogger(), Metrics: newMetrics()}
	totalRows, err := th.drainPipeline(ctx, taskTypeLeaf, nil, pipeline, []recordSink{sink}, log.NewNopLogger())
	require.NoError(t, err)
	require.Equal(t, 3, totalRows)

	sink.mu.Lock()
	defer sink.mu.Unlock()
	require.Equal(t, 3, sink.SendCount, "one send per record")
	require.Equal(t, int64(3), sink.TotalRows)
}

type failingPipeline struct {
	openErr error
	readErr error
}

func (p failingPipeline) Open(context.Context) error                      { return p.openErr }
func (p failingPipeline) Read(context.Context) (arrow.RecordBatch, error) { return nil, p.readErr }
func (p failingPipeline) Close()                                          {}

// panicPipeline panics on Read to exercise drainPipeline's recovery.
type panicPipeline struct{}

func (panicPipeline) Open(context.Context) error                      { return nil }
func (panicPipeline) Read(context.Context) (arrow.RecordBatch, error) { panic("boom from pipeline") }
func (panicPipeline) Close()                                          {}

func TestThread_drainPipeline_RecoversFromPanic(t *testing.T) {
	th := &thread{Logger: log.NewNopLogger(), Metrics: newMetrics()}

	// A panic while draining must be converted into an error rather than
	// propagating and crashing the worker process.
	totalRows, err := th.drainPipeline(t.Context(), taskTypeLeaf, nil, panicPipeline{}, nil, log.NewNopLogger())
	require.Error(t, err)
	require.ErrorContains(t, err, "panic while draining pipeline")
	require.ErrorContains(t, err, "boom from pipeline")
	require.Equal(t, 0, totalRows)
}

func TestThread_drainPipeline_RecordsPhasesOnFailure(t *testing.T) {
	tests := []struct {
		name     string
		pipeline executor.Pipeline
	}{
		{"open fails", failingPipeline{openErr: errors.New("open boom")}},
		{"read fails", failingPipeline{readErr: errors.New("read boom")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			th := &thread{Logger: log.NewNopLogger(), Metrics: newMetrics()}
			_, err := th.drainPipeline(t.Context(), taskTypeLeaf, nil, tt.pipeline, nil, log.NewNopLogger())
			require.Error(t, err)

			require.Equal(t, 1, testutil.CollectAndCount(th.Metrics.taskOpenSeconds))
			require.Equal(t, 1, testutil.CollectAndCount(th.Metrics.taskReadSeconds))
			require.Equal(t, 1, testutil.CollectAndCount(th.Metrics.taskSendSeconds))
		})
	}
}

func TestThread_runJob(t *testing.T) {
	newJob := func(peers *testPeerPair, graph dag.Graph[physical.Node]) *threadJob {
		return &threadJob{
			Context:   t.Context(),
			Scheduler: peers.workerPeer,
			Task: &workflow.Task{
				ULID:     ulid.Make(),
				Fragment: physical.FromGraph(graph),
			},
			Sinks: make(map[ulid.ULID]*streamSink),
			Close: func() {},
		}
	}

	t.Run("reports a failed result for a task without a root node", func(t *testing.T) {
		peers := newTestPeerPair(t)

		th := &thread{Logger: log.NewNopLogger(), Metrics: newMetrics()}
		th.runJob(t.Context(), newJob(peers, dag.Graph[physical.Node]{}))

		outcome := peers.waitForTaskResult(t, 2*time.Second)
		require.Equal(t, workflow.TaskOutcomeFailed, outcome)
		require.Empty(t, peers.taskResults, "worker should emit exactly one task result")
	})

	t.Run("logs every task line with the task name and the component of the thread once", func(t *testing.T) {
		peers := newTestPeerPair(t)
		var graph dag.Graph[physical.Node]
		graph.Add(&physical.DeletionSweep{NodeID: ulid.Make()})

		var logs bytes.Buffer
		logger := log.With(log.NewLogfmtLogger(log.NewSyncWriter(&logs)), "component", "compaction-worker")
		th := &thread{Logger: logger, Metrics: newMetrics()}
		th.runJob(t.Context(), newJob(peers, graph))
		peers.waitForTaskResult(t, 2*time.Second)

		lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
		require.NotEmpty(t, lines)
		for _, line := range lines {
			require.Equal(t, 1, strings.Count(line, "component="), line)
			require.Contains(t, line, "component=compaction-worker", line)
			require.Equal(t, 1, strings.Count(line, " task="), line)
			require.Contains(t, line, " task=deletion-sweep", line)
		}
	})

	t.Run("reads data objects with a new buffer pool for each task", func(t *testing.T) {
		peers := newTestPeerPair(t)
		var graph dag.Graph[physical.Node]
		graph.Add(&physical.DeletionSweep{NodeID: ulid.Make(), Tenant: "tenant"})

		var pools []*rangeio.BufferPool
		bucket := &ctxRecordingBucket{Bucket: objstore.NewInMemBucket()}
		th := &thread{
			Logger:     log.NewNopLogger(),
			Metrics:    newMetrics(),
			DataBucket: bucket,
			NewRangeIOConfig: func() (rangeio.Config, error) {
				cfg, err := rangeio.DefaultConfigWithBufferPool(rangeio.DefaultBufferPoolSize)
				pools = append(pools, cfg.BufferPool)
				return cfg, err
			},
		}

		th.runJob(t.Context(), newJob(peers, graph))
		peers.waitForTaskResult(t, 2*time.Second)
		firstTaskCtx := bucket.lastContext()
		th.runJob(t.Context(), newJob(peers, graph))
		peers.waitForTaskResult(t, 2*time.Second)
		secondTaskCtx := bucket.lastContext()

		require.Len(t, pools, 2)
		readSmallRange(firstTaskCtx, t)
		require.Positive(t, pools[0].IdleBytes())
		require.Zero(t, pools[1].IdleBytes())
		readSmallRange(secondTaskCtx, t)
		require.Positive(t, pools[1].IdleBytes())
	})

	t.Run("reports a failed result with the cause, closes the sinks and runs no task when the range I/O config cannot be built", func(t *testing.T) {
		peers := newTestPeerPair(t)
		var graph dag.Graph[physical.Node]
		graph.Add(&physical.DeletionSweep{NodeID: ulid.Make(), Tenant: "tenant"})

		sink := &streamSink{}
		sink.lazyInit()
		job := newJob(peers, graph)
		job.Sinks[ulid.Make()] = sink

		bucket := &ctxRecordingBucket{Bucket: objstore.NewInMemBucket()}
		th := &thread{
			Logger:     log.NewNopLogger(),
			Metrics:    newMetrics(),
			DataBucket: bucket,
			NewRangeIOConfig: func() (rangeio.Config, error) {
				return rangeio.Config{}, errors.New("no pool")
			},
		}

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		th.runJob(ctx, job)

		result := peers.waitForResult(t, 2*time.Second)
		require.Equal(t, workflow.TaskOutcomeFailed, result.Outcome)
		require.EqualError(t, result.Error, "building the range I/O config of the task: no pool")
		require.ErrorIs(t, sink.ctx.Err(), context.Canceled)
		require.Nil(t, bucket.lastContext())
	})
}

func TestStreamSinkCloseIsIdempotent(t *testing.T) {
	var sink streamSink
	sink.Close()
	sink.Close()

	select {
	case <-sink.ctx.Done():
	default:
		t.Fatal("closing sink should cancel its local connection context")
	}
}

type testPeerPair struct {
	workerPeer  *wire.Peer
	taskResults chan workflow.TaskResult
}

func newTestPeerPair(t *testing.T) *testPeerPair {
	t.Helper()

	listener := &wire.Local{Address: wire.LocalScheduler}

	var (
		acceptedConn = make(chan wire.Conn, 1)
		acceptErr    = make(chan error, 1)
	)
	go func() {
		conn, err := listener.Accept(t.Context())
		if err != nil {
			acceptErr <- err
			return
		}
		acceptedConn <- conn
	}()

	workerConn, err := listener.DialFrom(t.Context(), wire.LocalWorker)
	require.NoError(t, err)

	var schedulerConn wire.Conn
	select {
	case err := <-acceptErr:
		require.NoError(t, err)
	case schedulerConn = <-acceptedConn:
	}

	pair := &testPeerPair{taskResults: make(chan workflow.TaskResult, 10)}

	schedulerPeer := &wire.Peer{
		Logger:  log.NewNopLogger(),
		Metrics: wire.NewMetrics(),
		Conn:    schedulerConn,
		Handler: func(_ context.Context, _ *wire.Peer, message wire.Message) error {
			if msg, ok := message.(wire.TaskResultMessage); ok {
				pair.taskResults <- msg.Result
			}
			return nil
		},
	}
	pair.workerPeer = &wire.Peer{
		Logger:  log.NewNopLogger(),
		Metrics: wire.NewMetrics(),
		Conn:    workerConn,
		Handler: func(_ context.Context, _ *wire.Peer, _ wire.Message) error { return nil },
	}

	serveCtx, cancelServe := context.WithCancel(context.Background())
	t.Cleanup(cancelServe)
	t.Cleanup(func() { _ = listener.Close(context.Background()) })

	go func() { _ = schedulerPeer.Serve(serveCtx) }()
	go func() { _ = pair.workerPeer.Serve(serveCtx) }()

	return pair
}

func (p *testPeerPair) waitForTaskResult(t *testing.T, timeout time.Duration) workflow.TaskOutcome {
	t.Helper()

	return p.waitForResult(t, timeout).Outcome
}

func (p *testPeerPair) waitForResult(t *testing.T, timeout time.Duration) workflow.TaskResult {
	t.Helper()

	select {
	case result := <-p.taskResults:
		return result
	case <-time.After(timeout):
		t.Fatal("timed out waiting for task result")
		return workflow.TaskResult{}
	}
}

func TestWorkerNewJobClosesSourcesListedInAssignment(t *testing.T) {
	metrics := newMetrics()
	worker := &Worker{
		sources: make(map[ulid.ULID]*streamSource),
		sinks:   make(map[ulid.ULID]*streamSink),
		jobs:    make(map[ulid.ULID]*threadJob),
		metrics: metrics,
	}
	worker.resourcesMut.Init("resourcesMut", metrics.lock)
	worker.resourcesSites = newResourcesLockSites(&worker.resourcesMut)

	stream := &workflow.Stream{ULID: ulid.Make()}
	job, err := worker.newJob(t.Context(), nil, log.NewNopLogger(), wire.TaskAssignMessage{
		Task: &workflow.Task{
			ULID:    ulid.Make(),
			Sources: map[physical.Node][]*workflow.Stream{nil: {stream}},
		},
		ClosedSourceIDs: []ulid.ULID{stream.ULID},
	})
	require.NoError(t, err)
	t.Cleanup(job.Close)

	var input nodeSource
	err = job.Sources[stream.ULID].Bind(&input)
	require.ErrorIs(t, err, wire.ErrConnClosed)
}

// ctxRecordingBucket keeps the context of the last call that reads the bucket.
type ctxRecordingBucket struct {
	objstore.Bucket

	mu  sync.Mutex
	ctx context.Context
}

func (b *ctxRecordingBucket) lastContext() context.Context {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ctx
}

func (b *ctxRecordingBucket) record(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ctx = ctx
}

func (b *ctxRecordingBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	b.record(ctx)
	return b.Bucket.Get(ctx, name)
}

func (b *ctxRecordingBucket) Iter(ctx context.Context, dir string, f func(string) error, options ...objstore.IterOption) error {
	b.record(ctx)
	return b.Bucket.Iter(ctx, dir, f, options...)
}

func (b *ctxRecordingBucket) Exists(ctx context.Context, name string) (bool, error) {
	b.record(ctx)
	return b.Bucket.Exists(ctx, name)
}

func (b *ctxRecordingBucket) Attributes(ctx context.Context, name string) (objstore.ObjectAttributes, error) {
	b.record(ctx)
	return b.Bucket.Attributes(ctx, name)
}

// readSmallRange reads 100 bytes with the range I/O config of ctx.
func readSmallRange(ctx context.Context, t *testing.T) {
	t.Helper()

	err := rangeio.ReadRanges(ctx, zeroRangeReader{}, []rangeio.Range{{Data: make([]byte, 100)}})

	require.NoError(t, err)
}

type zeroRangeReader struct{}

func (zeroRangeReader) ReadRange(_ context.Context, r rangeio.Range) (int, error) {
	return len(r.Data), nil
}
