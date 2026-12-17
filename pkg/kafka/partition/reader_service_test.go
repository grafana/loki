package partition

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

// TestReaderService_FetchLoopStopsWithoutAReceiver checks that the fetch loop
// returns once its context ends, even if no consumer receives the batch it
// fetched, as the ingester's consumer stops receiving when the context ends.
func TestReaderService_FetchLoopStopsWithoutAReceiver(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	reader := &endlessReader{polled: make(chan struct{})}
	s := newReaderService(ReaderConfig{}, reader, &fixedOffsetManager{end: 100}, 0, nil, log.NewNopLogger(), prometheus.NewRegistry(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	_ = s.startFetchLoop(ctx) // Nothing receives.
	<-reader.polled
	cancel()
}

// TestReaderService_CatchUpStopsWithoutAReceiver checks that the catch-up at
// startup returns once its context ends, even if the consumer stopped
// receiving.
func TestReaderService_CatchUpStopsWithoutAReceiver(t *testing.T) {
	reader := &endlessReader{polled: make(chan struct{})}
	factory := func(Committer, log.Logger) (Consumer, error) { return stoppedConsumer{}, nil }
	s := newReaderService(ReaderConfig{MaxConsumerLagAtStartup: time.Second}, reader, &fixedOffsetManager{end: 100}, 0, factory, log.NewNopLogger(), prometheus.NewRegistry(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.processConsumerLagAtStartup(ctx, log.NewNopLogger()) }()
	<-reader.polled
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("the catch-up is blocked on a batch that nothing receives")
	}
}

// A service stopped right after it started, which never runs, still stops its
// committer, which makes its last commit, before it closes the Kafka clients.
func TestReaderService_StoppingStopsTheCommitterBeforeTheClients(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	m := &committingOffsetManager{}
	s := newReaderService(ReaderConfig{ConsumerGroupOffsetCommitFreq: time.Hour}, &endlessReader{polled: make(chan struct{})}, m, 0, nil, log.NewNopLogger(), prometheus.NewRegistry(), nil)
	s.closers = []func(){m.close}
	s.committer.EnqueueOffset(4)
	require.NoError(t, s.stopping(nil))
	require.Equal(t, []int64{4}, m.committed, "the last commit, through an open client")
	require.True(t, m.closed)
}

// A committingOffsetManager records its commits, which fail once it is
// closed.
type committingOffsetManager struct {
	fixedOffsetManager
	mtx       sync.Mutex
	committed []int64
	closed    bool
}

func (m *committingOffsetManager) Commit(_ context.Context, _ int32, offset int64) error {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if m.closed {
		return context.Canceled
	}
	m.committed = append(m.committed, offset)
	return nil
}

func (m *committingOffsetManager) close() {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	m.closed = true
}

// An endlessReader returns one record at every poll. polled is closed after
// the first poll.
type endlessReader struct {
	mtx    sync.Mutex
	offset int64
	polled chan struct{}
	once   sync.Once
}

func (r *endlessReader) Topic() string                 { return "test" }
func (r *endlessReader) Partition() int32              { return 0 }
func (r *endlessReader) SetOffsetForConsumption(int64) {}
func (r *endlessReader) SetPhase(string)               {}
func (r *endlessReader) SetPartitionState(string)      {}
func (r *endlessReader) Poll(context.Context, int) ([]Record, error) {
	r.once.Do(func() { close(r.polled) })
	r.mtx.Lock()
	defer r.mtx.Unlock()
	r.offset++
	return []Record{{Offset: r.offset}}, nil
}

// A fixedOffsetManager serves a partition from offset 0 to end, with no
// committed offset.
type fixedOffsetManager struct {
	end int64
}

func (m *fixedOffsetManager) Topic() string         { return "test" }
func (m *fixedOffsetManager) ConsumerGroup() string { return "test-group" }
func (m *fixedOffsetManager) LastCommittedOffset(context.Context, int32) (int64, error) {
	return int64(KafkaEndOffset), nil
}

func (m *fixedOffsetManager) PartitionOffset(_ context.Context, _ int32, position SpecialOffset) (int64, error) {
	if position == KafkaEndOffset {
		return m.end, nil
	}
	return 0, nil
}

func (m *fixedOffsetManager) NextOffset(context.Context, int32, time.Time) (int64, error) {
	return 0, nil
}

func (m *fixedOffsetManager) Commit(context.Context, int32, int64) error { return nil }

// A stoppedConsumer never receives, and returns once its context ends, as a
// consumer that stopped receiving.
type stoppedConsumer struct{}

func (stoppedConsumer) Start(ctx context.Context, _ <-chan []Record) func() {
	return func() { <-ctx.Done() }
}
