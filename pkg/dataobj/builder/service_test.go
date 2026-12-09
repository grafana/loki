package builder

import (
	"context"
	"errors"
	"flag"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	dataobj_uploader "github.com/grafana/loki/v3/pkg/dataobj/uploader"
	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafkav2"
)

func TestNew(t *testing.T) {
	t.Run("returns an error when the flush concurrency is 0", func(t *testing.T) {
		var cfg Config
		cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		cfg.Topic = "test"
		cfg.FlushConcurrency = 0

		_, err := New(kafka.Config{}, cfg, dataobj_uploader.Config{}, nil, nil, prometheus.NewRegistry(), log.NewNopLogger(), nil, false)
		require.ErrorContains(t, err, "flush concurrency must be at least 1")
	})
}

func TestRetentionOverrides(t *testing.T) {
	overrides := testOverrides{retention: time.Hour}

	t.Run("keeps the retention period when compactor retention is enabled", func(t *testing.T) {
		require.Equal(t, time.Hour, retentionOverrides(overrides, true).RetentionPeriod("tenant"))
	})

	t.Run("returns no retention period when compactor retention is disabled", func(t *testing.T) {
		require.Zero(t, retentionOverrides(overrides, false).RetentionPeriod("tenant"))
	})
}

func TestLogsobjBuilderConfig(t *testing.T) {
	t.Run("copies the sort parallelism into the logsobj config, which has no flag for it", func(t *testing.T) {
		var cfg Config
		cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		cfg.SortParallelism = 4

		require.Equal(t, 4, logsobjBuilderConfig(cfg).SortParallelism)
	})

	t.Run("always drops duplicates", func(t *testing.T) {
		var cfg Config
		cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))

		require.True(t, logsobjBuilderConfig(cfg).DropDuplicates)
		require.False(t, cfg.LogsobjBuilder.DropDuplicates, "the helper must not change the config that it receives")
	})
}

func TestService(t *testing.T) {
	t.Run("fails with the processor error when the processor fails", func(t *testing.T) {
		consumer, processor := newFakeSubservice("consumer"), newFakeSubservice("processor")
		s := newService(consumer, fakeResumeOffsetReader{}, processor, nil, 0, "test-consumer-group", log.NewNopLogger())
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))

		errProcessor := errors.New("processor failed")
		processor.fail(errProcessor)

		require.Error(t, s.AwaitTerminated(ctx))
		require.Equal(t, services.Failed, s.State())
		require.ErrorIs(t, s.FailureCase(), errProcessor)
		require.Equal(t, services.Terminated, consumer.State())
	})

	t.Run("fails with the consumer error when the consumer fails", func(t *testing.T) {
		consumer, processor := newFakeSubservice("consumer"), newFakeSubservice("processor")
		s := newService(consumer, fakeResumeOffsetReader{}, processor, nil, 0, "test-consumer-group", log.NewNopLogger())
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))

		errConsumer := errors.New("consumer failed")
		consumer.fail(errConsumer)

		require.Error(t, s.AwaitTerminated(ctx))
		require.Equal(t, services.Failed, s.State())
		require.ErrorIs(t, s.FailureCase(), errConsumer)
		require.Equal(t, services.Terminated, processor.State())
	})

	t.Run("terminates without error when stopped", func(t *testing.T) {
		consumer, processor := newFakeSubservice("consumer"), newFakeSubservice("processor")
		s := newService(consumer, fakeResumeOffsetReader{}, processor, nil, 0, "test-consumer-group", log.NewNopLogger())
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))

		require.NoError(t, services.StopAndAwaitTerminated(ctx, s))
		require.Equal(t, services.Terminated, s.State())
		require.NoError(t, s.FailureCase())
		require.Equal(t, services.Terminated, consumer.State())
		require.Equal(t, services.Terminated, processor.State())
	})

	t.Run("runs the reporter until stopped", func(t *testing.T) {
		consumer, processor, reporter := newFakeSubservice("consumer"), newFakeSubservice("processor"), newFakeSubservice("reporter")
		s := newService(consumer, fakeResumeOffsetReader{}, processor, reporter, 0, "test-consumer-group", log.NewNopLogger())
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))
		require.Equal(t, services.Running, reporter.State())

		require.NoError(t, services.StopAndAwaitTerminated(ctx, s))
		require.Equal(t, services.Terminated, reporter.State())
	})

	t.Run("fails with the reporter error when the reporter fails", func(t *testing.T) {
		consumer, processor, reporter := newFakeSubservice("consumer"), newFakeSubservice("processor"), newFakeSubservice("reporter")
		s := newService(consumer, fakeResumeOffsetReader{}, processor, reporter, 0, "test-consumer-group", log.NewNopLogger())
		ctx := testContext(t)
		require.NoError(t, services.StartAndAwaitRunning(ctx, s))

		errReporter := errors.New("reporter failed")
		reporter.fail(errReporter)

		require.Error(t, s.AwaitTerminated(ctx))
		require.ErrorIs(t, s.FailureCase(), errReporter)
		require.Equal(t, services.Terminated, consumer.State())
		require.Equal(t, services.Terminated, processor.State())
	})
}

func TestService_InitResumeOffset(t *testing.T) {
	// resume returns the offset that the consumer got, when the offset reader
	// returns resumeOffset and the service applies minResumeOffset.
	resume := func(t *testing.T, resumeOffset, minResumeOffset int64) int64 {
		t.Helper()
		consumer := &recordingConsumer{fakeSubservice: newFakeSubservice("consumer")}
		s := newService(consumer, &fixedResumeOffsetReader{offset: resumeOffset}, newFakeSubservice("processor"), nil, 0, "test-consumer-group", log.NewNopLogger())
		s.minResumeOffset = minResumeOffset
		require.NoError(t, s.initResumeOffset(testContext(t)))
		return consumer.initialOffset
	}

	t.Run("starts a normal builder at the offset after its last commit", func(t *testing.T) {
		require.Equal(t, int64(500), resume(t, 500, -1))
	})

	t.Run("starts a normal builder at the start of the partition when the group has no commit", func(t *testing.T) {
		require.Equal(t, kafkav2.OffsetStart, resume(t, kafkav2.OffsetStart, -1))
	})

	t.Run("reads the resume offset of the consumer group and the partition of the service", func(t *testing.T) {
		reader := &fixedResumeOffsetReader{offset: 500}
		consumer := &recordingConsumer{fakeSubservice: newFakeSubservice("consumer")}
		s := newService(consumer, reader, newFakeSubservice("processor"), nil, 3, "test-consumer-group", log.NewNopLogger())

		require.NoError(t, s.initResumeOffset(testContext(t)))

		require.Equal(t, "test-consumer-group", reader.group)
		require.Equal(t, int32(3), reader.partition)
	})

	t.Run("fails and sets no offset when the context is canceled", func(t *testing.T) {
		consumer := &recordingConsumer{fakeSubservice: newFakeSubservice("consumer"), initialOffset: -7}
		s := newService(consumer, &fixedResumeOffsetReader{offset: 500}, newFakeSubservice("processor"), nil, 0, "test-consumer-group", log.NewNopLogger())
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.ErrorIs(t, s.initResumeOffset(ctx), context.Canceled)
		require.Equal(t, int64(-7), consumer.initialOffset)
	})

	t.Run("starts a backfill run at its start offset when the group has no commit", func(t *testing.T) {
		require.Equal(t, int64(100), resume(t, kafkav2.OffsetStart, 100))
	})

	t.Run("resumes a backfill run after its last commit", func(t *testing.T) {
		require.Equal(t, int64(150), resume(t, 150, 100))
	})

	t.Run("never starts a backfill run below its start offset", func(t *testing.T) {
		require.Equal(t, int64(100), resume(t, 50, 100))
	})
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// fakeSubservice runs until it is stopped or until fail is called.
type fakeSubservice struct {
	*services.BasicService
	failures chan error
}

func newFakeSubservice(name string) *fakeSubservice {
	f := &fakeSubservice{failures: make(chan error, 1)}
	f.BasicService = services.NewBasicService(nil, f.running, nil).WithName(name)
	return f
}

func (f *fakeSubservice) fail(err error) {
	f.failures <- err
}

func (f *fakeSubservice) running(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case err := <-f.failures:
		return err
	}
}

func (f *fakeSubservice) SetInitialOffset(int64) error {
	return nil
}

// recordingConsumer keeps the initial offset that it got.
type recordingConsumer struct {
	*fakeSubservice
	initialOffset int64
}

func (c *recordingConsumer) SetInitialOffset(offset int64) error {
	c.initialOffset = offset
	return nil
}

// fixedResumeOffsetReader returns offset and keeps the consumer group and the
// partition of its last call.
type fixedResumeOffsetReader struct {
	offset    int64
	group     string
	partition int32
}

func (r *fixedResumeOffsetReader) ResumeOffset(_ context.Context, group string, partition int32) (int64, error) {
	r.group, r.partition = group, partition
	return r.offset, nil
}

type fakeResumeOffsetReader struct{}

func (fakeResumeOffsetReader) ResumeOffset(context.Context, string, int32) (int64, error) {
	return 0, nil
}
