package builder

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	dataobj_uploader "github.com/grafana/loki/v3/pkg/dataobj/uploader"
	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/scratch"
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

	t.Run("limits the group of builders to the limits of the logsobj config", func(t *testing.T) {
		var cfg Config
		cfg.RegisterFlags(flag.NewFlagSet("test", flag.PanicOnError))
		cfg.Topic = "test"
		cfg.PartitionID = 1
		cfg.LogsobjBuilder.EstimatedCompressionRatio = 4

		var kafkaCfg kafka.Config
		kafkaCfg.RegisterFlags(flag.NewFlagSet("kafka", flag.PanicOnError))
		kafkaCfg.Address = "localhost:9092"

		svc, err := New(kafkaCfg, cfg, dataobj_uploader.Config{}, objstore.NewInMemBucket(), scratch.NewMemory(), prometheus.NewRegistry(), log.NewNopLogger(), testOverrides{}, false)
		require.NoError(t, err)

		group := svc.processor.(*processor).builder.(*MultiObjectBuilder)
		want := bufferLimits(logsobjBuilderConfig(cfg))
		require.Equal(t, want.CompressedSize, group.limits.CompressedSize)
		require.Equal(t, want.Records, group.limits.Records)
		require.Equal(t, want.Streams, group.limits.Streams)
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

type fakeResumeOffsetReader struct{}

func (fakeResumeOffsetReader) ResumeOffset(context.Context, string, int32) (int64, error) {
	return 0, nil
}

func TestBufferLimits(t *testing.T) {
	t.Run("sets the limits from the target object size and the compression ratio", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			ratio int
			want  MultiObjectBuilderLimits
		}{
			{
				name:  "sets the record and stream limits from the target object size when the compression ratio is zero",
				ratio: 0,
				want:  MultiObjectBuilderLimits{CompressedSize: 1 << 20, Records: 10485, Streams: 5242},
			},
			{
				name:  "sets the record and stream limits from the target object size when the compression ratio is one",
				ratio: 1,
				want:  MultiObjectBuilderLimits{CompressedSize: 1 << 20, Records: 10485, Streams: 5242},
			},
			{
				name:  "sets the record and stream limits from the target object size when the compression ratio is negative",
				ratio: -3,
				want:  MultiObjectBuilderLimits{CompressedSize: 1 << 20, Records: 10485, Streams: 5242},
			},
			{
				name:  "scales the record and stream limits by the compression ratio",
				ratio: 8,
				want:  MultiObjectBuilderLimits{CompressedSize: 1 << 20, Records: 83886, Streams: 41943},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := logsobj.BuilderBaseConfig{TargetObjectSize: 1 << 20, EstimatedCompressionRatio: tc.ratio}

				require.Equal(t, tc.want, bufferLimits(cfg))
			})
		}
	})

	t.Run("reaches the compressed size limit before the record and stream limits for long lines", func(t *testing.T) {
		m, limits := fillUntilFull(t, 300, 50, sameStream)

		require.Greater(t, uint64(m.GetEstimatedCompressedSize()), limits.CompressedSize)
		require.LessOrEqual(t, uint64(m.BufferedRecords()), limits.Records)
		require.LessOrEqual(t, uint64(m.BufferedStreams()), limits.Streams)
	})

	t.Run("reaches the record limit before the compressed size and stream limits for tiny lines", func(t *testing.T) {
		m, limits := fillUntilFull(t, 20, 50, sameStream)

		require.Greater(t, uint64(m.BufferedRecords()), limits.Records)
		require.LessOrEqual(t, uint64(m.GetEstimatedCompressedSize()), limits.CompressedSize)
		require.LessOrEqual(t, uint64(m.BufferedStreams()), limits.Streams)
	})

	t.Run("reaches the stream limit before the compressed size and record limits for streams with one tiny line", func(t *testing.T) {
		m, limits := fillUntilFull(t, 20, 1, func(i int) string { return fmt.Sprintf(`{app="app-%d"}`, i) })

		require.Greater(t, uint64(m.BufferedStreams()), limits.Streams)
		require.LessOrEqual(t, uint64(m.GetEstimatedCompressedSize()), limits.CompressedSize)
		require.LessOrEqual(t, uint64(m.BufferedRecords()), limits.Records)
	})
}

func sameStream(int) string { return `{app="foo"}` }

// fillUntilFull appends batches of lines of lineSize bytes to a group with the
// limits of a small target object size, until the group is full. Batch i has
// batchLines lines and the labels that labelsOf returns for i.
func fillUntilFull(t *testing.T, lineSize, batchLines int, labelsOf func(batch int) string) (*MultiObjectBuilder, MultiObjectBuilderLimits) {
	t.Helper()
	cfg := testBuilderCfg
	cfg.TargetObjectSize = 256 << 10
	limits := bufferLimits(cfg)
	m := NewMultiObjectBuilder(newTestBuilderFactory(), limits, newTestWatermarks(), testOverrides{})

	line := string(make([]byte, lineSize))
	for i := 0; !m.IsFull(); i++ {
		require.Less(t, i, 100_000, "the group is not full after 100000 batches")
		entries := make([]push.Entry, batchLines)
		for j := range entries {
			entries[j] = windowEntry(testWindow1, time.Duration(i*len(entries)+j)*time.Millisecond, line)
		}
		require.NoError(t, appendToTestBuilder(m, "tenant", logproto.Stream{Labels: labelsOf(i), Entries: entries}, testWindow1))
	}
	return m, limits
}
