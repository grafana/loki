package scheduler

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/engine/internal/scheduler/schedulerstat"
	"github.com/grafana/loki/v3/pkg/engine/internal/workflow"
	"github.com/grafana/loki/v3/pkg/xcap"
)

func TestTask_AssignmentRetries(t *testing.T) {
	tests := []struct {
		name     string
		requeues int
	}{
		{name: "no retries", requeues: 0},
		{name: "single retry", requeues: 1},
		{name: "multiple retries", requeues: 3},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			captureCtx, capture := xcap.NewCapture(t.Context(), nil)
			_, region := xcap.StartRegion(captureCtx, "scheduler")

			task := &task{
				createTime: time.Now(),
				capture:    capture,
				region:     region,
			}

			for range tc.requeues {
				task.MarkRequeued()
			}

			task.RecordTerminalObservations(time.Now())

			require.Equal(t, int64(tc.requeues), xcap.Value[int64](capture, schedulerstat.TaskAssignmentRetries),
				"assignment retry count should equal the number of requeues")
		})
	}
}

func TestTaskFastResultAfterAssignmentAck(t *testing.T) {
	var testTask task
	metrics := newMetrics()

	assignmentStarted := make(chan struct{})
	allowAck := make(chan struct{})
	assignmentDone := make(chan error, 1)
	go func() {
		assignmentDone <- testTask.TryAssign(func() error {
			close(assignmentStarted)
			<-allowAck
			return nil
		})
	}()
	<-assignmentStarted

	type setResult struct {
		changed bool
		err     error
	}
	resultDone := make(chan setResult, 1)
	go func() {
		changed, err := testTask.SetResult(metrics, workflow.TaskResult{Outcome: workflow.TaskOutcomeCompleted})
		resultDone <- setResult{changed: changed, err: err}
	}()

	// The task mutex keeps the result behind the assignment ACK. Once ACKed,
	// TryAssign records acceptance before the result can be observed.
	close(allowAck)
	require.NoError(t, <-assignmentDone)
	set := <-resultDone
	require.NoError(t, set.err)
	require.True(t, set.changed)
	require.False(t, testTask.AssignTime().IsZero())

	result, ok := testTask.Result()
	require.True(t, ok)
	require.Equal(t, workflow.TaskOutcomeCompleted, result.Outcome)
}

func TestTaskFirstResultIsAuthoritative(t *testing.T) {
	var testTask task
	metrics := newMetrics()

	changed, err := testTask.SetResult(metrics, workflow.TaskResult{Outcome: workflow.TaskOutcomeCompleted})
	require.NoError(t, err)
	require.True(t, changed)

	changed, err = testTask.SetResult(metrics, workflow.TaskResult{Outcome: workflow.TaskOutcomeFailed})
	require.NoError(t, err)
	require.False(t, changed)

	result, ok := testTask.Result()
	require.True(t, ok)
	require.Equal(t, workflow.TaskOutcomeCompleted, result.Outcome)
}

func TestMetrics_IncTaskResult(t *testing.T) {
	t.Run("counts each valid outcome under its outcome label", func(t *testing.T) {
		m := newMetrics()

		m.incTaskResult(workflow.TaskOutcomeCompleted)
		m.incTaskResult(workflow.TaskOutcomeCompleted)
		m.incTaskResult(workflow.TaskOutcomeCancelled)
		m.incTaskResult(workflow.TaskOutcomeFailed)

		require.Equal(t, float64(2), testutil.ToFloat64(m.taskResultsTotal.WithLabelValues("Completed")))
		require.Equal(t, float64(1), testutil.ToFloat64(m.taskResultsTotal.WithLabelValues("Cancelled")))
		require.Equal(t, float64(1), testutil.ToFloat64(m.taskResultsTotal.WithLabelValues("Failed")))
	})

	t.Run("ignores an invalid outcome", func(t *testing.T) {
		m := newMetrics()

		m.incTaskResult(workflow.TaskOutcomeInvalid)

		require.Equal(t, 3, testutil.CollectAndCount(m.taskResultsTotal))
		require.Equal(t, float64(0), testutil.ToFloat64(m.taskResultsTotal.WithLabelValues("Completed")))
	})

	t.Run("counts a result while a scrape blocks new lookups on the results vec", func(t *testing.T) {
		m := newMetrics()

		collected := make(chan prometheus.Metric)
		go func() {
			m.taskResultsTotal.Collect(collected)
			close(collected)
		}()
		t.Cleanup(func() {
			for range collected {
			}
		})
		select {
		case <-collected:
		case <-time.After(5 * time.Second):
			t.Fatal("results vec did not start to collect")
		}
		go m.taskResultsTotal.WithLabelValues("pending_writer")
		requireVecLookupsBlock(t, m.taskResultsTotal)

		counted := make(chan struct{})
		go func() {
			m.incTaskResult(workflow.TaskOutcomeCompleted)
			close(counted)
		}()
		select {
		case <-counted:
		case <-time.After(5 * time.Second):
			t.Fatal("counting a task result waited on the results vec")
		}
	})
}

// requireVecLookupsBlock fails the test unless new lookups on vec block. A
// probe lookup returns until a queued writer blocks new lookups.
func requireVecLookupsBlock(t *testing.T, vec *prometheus.CounterVec) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		probed := make(chan struct{})
		go func() {
			vec.WithLabelValues("probe")
			close(probed)
		}()

		select {
		case <-probed:
		case <-time.After(50 * time.Millisecond):
			return
		}
	}
	t.Fatal("new lookups on vec did not block")
}
