package limits

import (
	"context"
	"testing"
	"time"

	"github.com/coder/quartz"
	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/limits/proto"
)

func newTestService(t *testing.T, limits Limits, numPartitions int) (*Service, *quartz.Mock) {
	t.Helper()
	const activeWindow = time.Hour
	reg := prometheus.NewRegistry()
	partitionManager, err := newPartitionManager(reg)
	require.NoError(t, err)
	usage, err := newUsageStore(activeWindow, time.Minute, 10*time.Second, numPartitions, limits, reg)
	require.NoError(t, err)
	clock := quartz.NewMock(t)
	usage.clock = clock
	logger := log.NewNopLogger()
	return &Service{
		cfg: Config{
			NumPartitions:                  numPartitions,
			ActiveWindow:                   activeWindow,
			EvictionInterval:               DefaultEvictInterval,
			PoliciesCustomEvictionInterval: DefaultPoliciesCustomEvictionInterval,
		},
		limits:           limits,
		partitionManager: partitionManager,
		usage:            usage,
		producer:         newProducer(&mockKafka{}, "topic", numPartitions, "zone1", logger, reg),
		metrics:          newMetrics(reg),
		logger:           logger,
		clock:            clock,
	}, clock
}

func TestService_EvictOldStreams(t *testing.T) {
	limits := &mockLimits{}
	s, clock := newTestService(t, limits, 1)
	s.partitionManager.Assign([]int32{0})
	s.cfg.EvictionInterval = 10 * time.Millisecond
	s.cfg.PoliciesCustomEvictionInterval = time.Hour

	require.NoError(t, s.usage.Update("test", &proto.StreamMetadata{StreamHash: 0x1, TotalSize: 100}, clock.Now()))

	clock.Advance(2 * s.cfg.ActiveWindow)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go s.evictOldStreamsPeriodic(ctx)

	require.Eventually(t, func() bool {
		return testutil.ToFloat64(s.metrics.streamEvictionsTotal.WithLabelValues("test", evictionReasonExpired)) == 1
	}, time.Second, 10*time.Millisecond)
}
