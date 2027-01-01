package jobqueue

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compactor/client/grpc"
)

func TestFindJobsToRetryKeepsInFlightJobBeforeTimeout(t *testing.T) {
	for _, maxRetries := range []int{1, 0} {
		q := newQueue(time.Hour, prometheus.NewRegistry())
		require.NoError(t, q.RegisterBuilder(grpc.JOB_TYPE_DELETION, &mockBuilder{}, time.Hour, maxRetries, prometheus.NewRegistry()))

		job := &grpc.Job{Id: "job-1", Type: grpc.JOB_TYPE_DELETION}

		// The final (or only) attempt is in flight: attemptsLeft has reached
		// zero, but the job has not timed out yet.
		q.processingJobs[job.Id] = &processingJob{
			job:          job,
			dequeued:     time.Now(),
			attemptsLeft: 0,
		}

		jobsToRetry := q.findJobsToRetry(time.Now())
		assert.Empty(t, jobsToRetry, "maxRetries=%d", maxRetries)
		assert.Contains(t, q.processingJobs, job.Id, "maxRetries=%d: in-flight job was dropped before its timeout", maxRetries)

		// Once the timeout is exceeded and no attempts remain, the job is dropped.
		jobsToRetry = q.findJobsToRetry(time.Now().Add(2 * time.Hour))
		assert.Empty(t, jobsToRetry, "maxRetries=%d", maxRetries)
		assert.NotContains(t, q.processingJobs, job.Id, "maxRetries=%d: timed-out job with no attempts left was not dropped", maxRetries)

		close(q.stop)
		q.wg.Wait()
	}
}
