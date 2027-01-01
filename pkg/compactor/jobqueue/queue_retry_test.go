package jobqueue

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	compactor_grpc "github.com/grafana/loki/v3/pkg/compactor/client/grpc"
)

func TestFindJobsToRetryKeepsInFlightJobBeforeTimeout(t *testing.T) {
	for _, maxRetries := range []int{1, 0} {
		q := NewQueue(prometheus.NewRegistry())
		require.NoError(t, q.RegisterJobBuilder(compactor_grpc.JOB_TYPE_DELETION, &mockBuilder{}, time.Hour, maxRetries, 1))

		job := &compactor_grpc.Job{Id: "job-1", Type: compactor_grpc.JOB_TYPE_DELETION}
		require.NoError(t, q.enqueueJob(job))

		dequeued, err := q.Dequeue(t.Context(), "worker-1")
		require.NoError(t, err)
		require.Equal(t, job.Id, dequeued.Id)

		// The final (or only) attempt is still in flight and has not timed out,
		// so the retry scan must not drop it.
		jobsToRetry := q.findJobsToRetry(time.Now())
		assert.Empty(t, jobsToRetry, "maxRetries=%d", maxRetries)

		q.processingJobsMtx.RLock()
		_, stillTracked := q.processingJobs[job.Id]
		q.processingJobsMtx.RUnlock()
		assert.True(t, stillTracked, "maxRetries=%d: in-flight job was dropped before its timeout", maxRetries)

		// Once the timeout is exceeded and no attempts remain, the job is dropped.
		jobsToRetry = q.findJobsToRetry(time.Now().Add(2 * time.Hour))
		assert.Empty(t, jobsToRetry, "maxRetries=%d", maxRetries)

		q.processingJobsMtx.RLock()
		_, stillTracked = q.processingJobs[job.Id]
		q.processingJobsMtx.RUnlock()
		assert.False(t, stillTracked, "maxRetries=%d: timed-out job with no attempts left was not dropped", maxRetries)
	}
}
