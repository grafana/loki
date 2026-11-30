package chunkbuilder

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/kafkav2"
)

func TestKafkaOffsets_Lag(t *testing.T) {
	ctx := testContext(t)
	kafkaCfg := testKafkaConfig(t, 2)
	producer := newTestProducer(t, kafkaCfg)
	for range 5 {
		produce(t, producer, flatRecord(t, 1, "tenant", `{app="a"}`, base, "line"))
	}

	readerCfg := kafkaCfg
	readerCfg.Topic = testTopic
	readerCfg.ConsumerGroup = "test-group"
	c, err := client.NewReaderClient("test", readerCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	o := &kafkaOffsets{
		client:    c,
		manager:   partition.NewKafkaOffsetManagerFromClient(c, readerCfg, "test", log.NewNopLogger()),
		topic:     testTopic,
		partition: 1,
	}
	defer o.close()

	lag := func(next int64) int64 {
		t.Helper()
		l, err := o.lag(ctx, next)
		require.NoError(t, err)
		return l
	}
	require.Equal(t, int64(5), lag(-1), "before the first record, from the start of the partition")
	require.Equal(t, int64(2), lag(3))
	require.Equal(t, int64(0), lag(5), "the partition is fully consumed")

	// With a committed offset, the reader resumes after it.
	require.NoError(t, kafkav2.NewCommitter(kadm.NewClient(producer)).Commit(ctx, testTopic, 1, "test-group", 1))
	require.Equal(t, int64(3), lag(-1))
}

func TestKafkaOffsets_CommitsAndReadsTheBounds(t *testing.T) {
	ctx := testContext(t)
	kafkaCfg := testKafkaConfig(t, 2)
	kafkaCfg.Topic = testTopic
	kafkaCfg.ConsumerGroup = "test-group"
	producer := newTestProducer(t, kafkaCfg)
	for i := range 3 {
		produce(t, producer, flatRecord(t, 1, "tenant", `{app="a"}`, base, fmt.Sprintf("line %d", i)))
	}
	c, err := client.NewReaderClient("test", kafkaCfg, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	o := &kafkaOffsets{
		client:    c,
		manager:   partition.NewKafkaOffsetManagerFromClient(c, kafkaCfg, componentName, log.NewNopLogger()),
		topic:     testTopic,
		partition: 1,
	}
	defer o.close()

	committed, err := o.committed(ctx)
	require.NoError(t, err)
	require.Negative(t, committed, "nothing is committed")
	start, end, err := o.bounds(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), start)
	require.Equal(t, int64(3), end, "the offset of the next record produced")

	require.NoError(t, o.commit(ctx, 1))
	committed, err = o.committed(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), committed)
}

func TestService_ReportsTheOffsetLag(t *testing.T) {
	ctx := testContext(t)
	kafkaCfg := testKafkaConfig(t, 1)
	producer := newTestProducer(t, kafkaCfg)
	recs := make([]*kgo.Record, 0, 3)
	for range 3 {
		recs = append(recs, flatRecord(t, 0, "tenant", `{app="a"}`, base, "line"))
	}
	produce(t, producer, recs...)

	s, err := newTestKafkaService(kafkaCfg, testConfig(t, 0), prometheus.NewRegistry())
	require.NoError(t, err)
	s.lagPollInterval = 10 * time.Millisecond

	m := s.builder.metrics
	// The gauge reads 0 before any poll, so start from a value no poll sets.
	m.offsetLag.Set(-1)
	require.NoError(t, services.StartAndAwaitRunning(ctx, s))
	t.Cleanup(func() {
		require.NoError(t, services.StopAndAwaitTerminated(context.Background(), s))
	})

	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.records) == 3 && testutil.ToFloat64(m.offsetLag) == 0
	}, 10*time.Second, 10*time.Millisecond, "the lag drops to 0 once the partition is consumed")
	require.Zero(t, testutil.ToFloat64(m.offsetLagFails))

	// A stalled chunk-builder falls behind the records produced since.
	s.pos.next.Store(0)
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.offsetLag) == 3
	}, 10*time.Second, 10*time.Millisecond)
}

func TestLagLoop_CountsFailedPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMetrics(prometheus.NewRegistry())
		offsets := &erroringOffsets{err: errors.New("brokers unreachable")}
		m.offsetLag.Set(7)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			lagLoop(ctx, offsets, atomic.NewInt64(-1), m.offsetLag, m.offsetLagFails, time.Second, log.NewNopLogger())
		}()
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		cancel()
		<-done

		require.Equal(t, float64(3), testutil.ToFloat64(m.offsetLagFails), "a poll right away, then one every second")
		require.Equal(t, float64(7), testutil.ToFloat64(m.offsetLag), "a failed poll leaves the lag as it was")
	})
}

// erroringOffsets fails every lag poll with err.
type erroringOffsets struct {
	err error
}

func (o *erroringOffsets) check(context.Context) error                  { return nil }
func (o *erroringOffsets) lag(context.Context, int64) (int64, error)    { return 0, o.err }
func (o *erroringOffsets) committed(context.Context) (int64, error)     { return 0, o.err }
func (o *erroringOffsets) bounds(context.Context) (int64, int64, error) { return 0, 0, o.err }
func (o *erroringOffsets) commit(context.Context, int64) error          { return o.err }
func (o *erroringOffsets) close()                                       {}
