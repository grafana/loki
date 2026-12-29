package pattern

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/pattern/aggregation"
	"github.com/grafana/loki/v3/pkg/pattern/iter"
	"github.com/grafana/loki/v3/pkg/util/constants"

	"github.com/grafana/loki/v3/pkg/pattern/drain"

	"github.com/grafana/loki/pkg/push"
)

func TestInstancePushQuery(t *testing.T) {
	lbs := labels.FromStrings("test", "test", "service_name", "test_service")
	now := drain.TruncateTimestamp(model.Now(), drain.TimeResolution)

	ingesterID := "foo"
	replicationSet := ring.ReplicationSet{
		Instances: []ring.InstanceDesc{
			{Id: ingesterID, Addr: "ingester0"},
			{Id: "bar", Addr: "ingester1"},
			{Id: "baz", Addr: "ingester2"},
		},
	}

	fakeRing := &fakeRing{}
	fakeRing.On("Get", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(replicationSet, nil)

	ringClient := &fakeRingClient{
		ring: fakeRing,
	}

	mockWriter := &mockEntryWriter{}
	mockWriter.On("WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

	inst, err := newInstance(
		"foo",
		log.NewNopLogger(),
		newIngesterMetrics(nil, "test"),
		drain.DefaultConfig(),
		&fakeLimits{},
		&ringOwner{ringClient: ringClient, ingesterID: ingesterID},
		mockWriter,
		mockWriter,
		aggregation.NewMetrics(nil),
		10*time.Second,
		0.99,
		nil,
	)
	require.NoError(t, err)

	err = inst.Push(context.Background(), &push.PushRequest{
		Streams: []push.Stream{
			{
				Labels: lbs.String(),
				Entries: []push.Entry{
					{
						Timestamp: now.Time(),
						Line:      "ts=1 msg=hello",
						StructuredMetadata: push.LabelsAdapter{
							push.LabelAdapter{
								Name:  constants.LevelLabel,
								Value: constants.LogLevelInfo,
							},
						},
					},
				},
			},
		},
	}, time.Now(), fakePartition)
	require.NoError(t, err)
	for i := 0; i <= 30; i++ {
		foo := "bar"
		if i%2 != 0 {
			foo = "baz"
		}
		err = inst.Push(context.Background(), &push.PushRequest{
			Streams: []push.Stream{
				{
					Labels: lbs.String(),
					Entries: []push.Entry{
						{
							Timestamp: now.Add(time.Duration(i) * time.Second).Time(),
							Line:      fmt.Sprintf("foo=%s num=%d", foo, rand.Int()),
						},
					},
				},
			},
		}, time.Now(), fakePartition)
		require.NoError(t, err)
	}

	err = inst.Push(context.Background(), &push.PushRequest{
		Streams: []push.Stream{
			{
				Labels: lbs.String(),
				Entries: []push.Entry{
					{
						Timestamp: now.Add(1 * time.Minute).Time(),
						Line:      "ts=2 msg=hello",
						StructuredMetadata: push.LabelsAdapter{
							push.LabelAdapter{
								Name:  constants.LevelLabel,
								Value: constants.LogLevelInfo,
							},
						},
					},
				},
			},
		},
	}, time.Now(), fakePartition)
	require.NoError(t, err)

	it, err := inst.Iterator(context.Background(), &logproto.QueryPatternsRequest{
		Query: "{test=\"test\"}",
		Start: time.Unix(0, 0),
		End:   time.Unix(0, math.MaxInt64),
	})
	require.NoError(t, err)
	res, err := iter.ReadAll(it)
	require.NoError(t, err)
	require.Equal(t, 3, len(res.Series))

	patterns := make([]string, 0, 3)
	for _, it := range res.Series {
		patterns = append(patterns, it.Pattern)
	}

	require.ElementsMatch(t, []string{
		"foo=bar num=<_>",
		"foo=baz num=<_>",
		"ts=<_> msg=hello",
	}, patterns)
}

func TestIngesterPushInternal(t *testing.T) {
	fakeRing := &fakeRing{}
	fakeRing.On("Get", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(ring.ReplicationSet{Instances: []ring.InstanceDesc{{Id: "localhost", Addr: "ingester0"}}}, nil)

	ing, err := New(defaultIngesterTestConfig(t), &fakeLimits{metricAggregationEnabled: true}, &fakeRingClient{ring: fakeRing}, "test", nil, log.NewNopLogger())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), ing))
	defer services.StopAndAwaitTerminated(context.Background(), ing) //nolint:errcheck

	level := func(lvl string) []push.LabelAdapter {
		return []push.LabelAdapter{{Name: constants.LevelLabel, Value: lvl}}
	}
	entry := func(sec int64) push.Entry {
		return push.Entry{Timestamp: time.Unix(sec, 0), Line: "ts=1 msg=hello"}
	}

	// The levels are only on shared attributes, so they reach the pattern
	// ingester only if PushInternal expands them onto the entries.
	ctx := user.InjectOrgID(context.Background(), "foo")
	_, err = ing.PushInternal(ctx, &logproto.InternalPushRequest{
		Streams: []logproto.InternalStreamAdapter{{
			Labels: `{service_name="checkout"}`,
			ResourceLogs: []logproto.ResourceLogs{
				{Attrs: level(constants.LogLevelError), ScopeLogs: []logproto.ScopeLogs{{Entries: []push.Entry{entry(1), entry(2)}}}},
				{ScopeLogs: []logproto.ScopeLogs{{Attrs: level(constants.LogLevelInfo), Entries: []push.Entry{entry(3)}}}},
			},
		}},
	})
	require.NoError(t, err)

	inst, ok := ing.getInstanceByID("foo")
	require.True(t, ok)
	counts := map[string]uint64{}
	// Ingester.Push aggregates pushes that do not come from Kafka under fakePartition.
	for lvl, m := range inst.aggMetrics[fakePartition].metrics[`{service_name="checkout"}`] {
		counts[lvl] = m.count
	}
	require.Equal(t, map[string]uint64{constants.LogLevelError: 2, constants.LogLevelInfo: 1}, counts)
}

func TestInstancePushAggregateMetrics(t *testing.T) {
	lbs := labels.New(
		labels.Label{Name: "test", Value: "test"},
		labels.Label{Name: "service_name", Value: "test_service"},
	)
	lbs2 := labels.New(
		labels.Label{Name: "foo", Value: "bar"},
		labels.Label{Name: "service_name", Value: "foo_service"},
	)
	lbs3 := labels.New(
		labels.Label{Name: "foo", Value: "baz"},
		labels.Label{Name: "service_name", Value: "baz_service"},
	)

	setup := func(t *testing.T, now time.Time) (*instance, *mockEntryWriter) {
		ingesterID := "foo"
		replicationSet := ring.ReplicationSet{
			Instances: []ring.InstanceDesc{
				{Id: ingesterID, Addr: "ingester0"},
				{Id: "bar", Addr: "ingester1"},
				{Id: "baz", Addr: "ingester2"},
			},
		}

		fakeRing := &fakeRing{}
		fakeRing.On("Get", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(replicationSet, nil)

		ringClient := &fakeRingClient{
			ring: fakeRing,
		}

		mockWriter := &mockEntryWriter{}
		mockWriter.On("WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

		inst, err := newInstance(
			"foo",
			log.NewNopLogger(),
			newIngesterMetrics(nil, "test"),
			drain.DefaultConfig(),
			&fakeLimits{metricAggregationEnabled: true},
			&ringOwner{ringClient: ringClient, ingesterID: ingesterID},
			mockWriter,
			mockWriter,
			aggregation.NewMetrics(nil),
			10*time.Second,
			0.99,
			nil,
		)
		require.NoError(t, err)

		err = inst.Push(t.Context(), &push.PushRequest{
			Streams: []push.Stream{
				{
					Labels: lbs.String(),
					Entries: []push.Entry{
						{
							Timestamp: now.Add(-1 * time.Minute),
							Line:      "ts=1 msg=hello",
							StructuredMetadata: push.LabelsAdapter{
								push.LabelAdapter{
									Name:  constants.LevelLabel,
									Value: "info",
								},
							},
						},
					},
				},
				{
					Labels: lbs2.String(),
					Entries: []push.Entry{
						{
							Timestamp: now.Add(-1 * time.Minute),
							Line:      fmt.Sprintf("ts=%d msg=hello", rand.Intn(9)),
							StructuredMetadata: push.LabelsAdapter{
								push.LabelAdapter{
									Name:  constants.LevelLabel,
									Value: "error",
								},
							},
						},
					},
				},
				{
					Labels: lbs3.String(),
					Entries: []push.Entry{
						{
							Timestamp: now.Add(-1 * time.Minute),
							Line:      "error error error",
							StructuredMetadata: push.LabelsAdapter{
								push.LabelAdapter{
									Name:  constants.LevelLabel,
									Value: "error",
								},
							},
						},
					},
				},
			},
		}, now, fakePartition)
		for i := 0; i < 30; i++ {
			err = inst.Push(t.Context(), &push.PushRequest{
				Streams: []push.Stream{
					{
						Labels: lbs.String(),
						Entries: []push.Entry{
							{
								Timestamp: now.Add(-1 * time.Duration(i) * time.Second),
								Line:      "foo=bar baz=qux",
								StructuredMetadata: push.LabelsAdapter{
									push.LabelAdapter{
										Name:  constants.LevelLabel,
										Value: "info",
									},
								},
							},
						},
					},
					{
						Labels: lbs2.String(),
						Entries: []push.Entry{
							{
								Timestamp: now.Add(-1 * time.Duration(i) * time.Second),
								Line:      "foo=bar baz=qux",
								StructuredMetadata: push.LabelsAdapter{
									push.LabelAdapter{
										Name:  constants.LevelLabel,
										Value: "error",
									},
								},
							},
						},
					},
				},
			}, now, fakePartition)
			require.NoError(t, err)
		}
		require.NoError(t, err)

		return inst, mockWriter
	}

	t.Run("accumulates bytes and count for each stream and level on every push", func(t *testing.T) {
		now := time.Now()
		inst, _ := setup(t, now)

		require.Len(t, inst.aggMetrics[fakePartition].metrics, 3)

		require.Equal(t, uint64(14+(15*30)), inst.aggMetrics[fakePartition].metrics[lbs.String()]["info"].bytes)
		require.Equal(t, uint64(14+(15*30)), inst.aggMetrics[fakePartition].metrics[lbs2.String()]["error"].bytes)
		require.Equal(t, uint64(17), inst.aggMetrics[fakePartition].metrics[lbs3.String()]["error"].bytes)

		require.Equal(
			t,
			uint64(31),
			inst.aggMetrics[fakePartition].metrics[lbs.String()]["info"].count,
		)
		require.Equal(
			t,
			uint64(31),
			inst.aggMetrics[fakePartition].metrics[lbs2.String()]["error"].count,
		)
		require.Equal(
			t,
			uint64(1),
			inst.aggMetrics[fakePartition].metrics[lbs3.String()]["error"].count,
		)
	})

	t.Run("downsamples aggregated metrics", func(t *testing.T) {
		now := model.Now()
		inst, mockWriter := setup(t, now.Time())
		// Entries are written at the start of the bucket, once the bucket has been
		// idle for a sample period.
		bucket := inst.aggMetrics[fakePartition]
		start := model.TimeFromUnixNano(bucket.start.UnixNano())
		inst.Downsample(bucket.lastObserved.Add(10 * time.Second))

		mockWriter.AssertCalled(
			t,
			"WriteEntry",
			start.Time(),
			aggregation.AggregatedMetricEntry(
				start,
				uint64(14+(15*30)),
				uint64(31),
				lbs,
			),
			labels.New(
				labels.Label{Name: constants.AggregatedMetricLabel, Value: "test_service"},
			),
			[]logproto.LabelAdapter{
				{Name: constants.LevelLabel, Value: constants.LogLevelInfo},
			},
		)

		mockWriter.AssertCalled(
			t,
			"WriteEntry",
			start.Time(),
			aggregation.AggregatedMetricEntry(
				start,
				uint64(14+(15*30)),
				uint64(31),
				lbs2,
			),
			labels.New(
				labels.Label{Name: constants.AggregatedMetricLabel, Value: "foo_service"},
			),
			[]logproto.LabelAdapter{
				{Name: constants.LevelLabel, Value: constants.LogLevelError},
			},
		)

		mockWriter.AssertCalled(
			t,
			"WriteEntry",
			start.Time(),
			aggregation.AggregatedMetricEntry(
				start,
				uint64(17),
				uint64(1),
				lbs3,
			),
			labels.New(
				labels.Label{Name: constants.AggregatedMetricLabel, Value: "baz_service"},
			),
			[]logproto.LabelAdapter{
				{Name: constants.LevelLabel, Value: constants.LogLevelError},
			},
		)

		require.Empty(t, inst.aggMetrics)
	})
}

func TestInstancePushSkipsInternalStreams(t *testing.T) {
	tests := []struct {
		name            string
		labels          string
		expectedErr     bool
		expectedStreams int
	}{
		{
			name:            "regular stream is observed and mined",
			labels:          `{service_name="svc"}`,
			expectedStreams: 1,
		},
		{
			name:   "aggregated metric stream is skipped",
			labels: fmt.Sprintf(`{%s="svc"}`, constants.AggregatedMetricLabel),
		},
		{
			name:   "pattern stream is skipped",
			labels: fmt.Sprintf(`{%s="svc"}`, constants.PatternLabel),
		},
		{
			name:        "invalid labels are rejected",
			labels:      `{not valid`,
			expectedErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ingesterID := "ingester-0"
			fakeRing := &fakeRing{}
			fakeRing.On("Get", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(ring.ReplicationSet{
					Instances: []ring.InstanceDesc{{Id: ingesterID, Addr: ingesterID}},
				}, nil)

			inst, err := newInstance(
				"tenant-0",
				log.NewNopLogger(),
				newIngesterMetrics(nil, "test"),
				drain.DefaultConfig(),
				&fakeLimits{},
				&ringOwner{ringClient: &fakeRingClient{ring: fakeRing}, ingesterID: ingesterID},
				nil,
				nil,
				aggregation.NewMetrics(nil),
				10*time.Second,
				0.99,
				nil,
			)
			require.NoError(t, err)

			req := push.PushRequest{
				Streams: []push.Stream{{
					Labels:  tc.labels,
					Entries: []push.Entry{{Timestamp: time.Now(), Line: "ts=1 msg=foo"}},
				}},
			}
			err = inst.Push(t.Context(), &req, time.Now(), fakePartition)
			if tc.expectedErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.expectedStreams, inst.streams.Len())
		})
	}
}

type mockEntryWriter struct {
	mock.Mock
}

func (m *mockEntryWriter) WriteEntry(ts time.Time, entry string, lbls labels.Labels, structuredMetadata []logproto.LabelAdapter) {
	_ = m.Called(ts, entry, lbls, structuredMetadata)
}

func (m *mockEntryWriter) Stop() {
	_ = m.Called()
}

type fakeLimits struct {
	metricAggregationEnabled  bool
	patternPersistenceEnabled bool
	persistenceGranularity    time.Duration
	patternRateThreshold      float64
}

var _ drain.Limits = &fakeLimits{}
var _ Limits = &fakeLimits{}

func (f *fakeLimits) PatternIngesterTokenizableJSONFields(_ string) []string {
	return []string{"log", "message", "msg", "msg_", "_msg", "content"}
}

func (f *fakeLimits) MetricAggregationEnabled(_ string) bool {
	return f.metricAggregationEnabled
}

func (f *fakeLimits) LogPushRequestStreams(_ string) bool {
	return false
}

func (f *fakeLimits) PatternPersistenceEnabled(_ string) bool {
	return f.patternPersistenceEnabled
}

func (f *fakeLimits) PersistenceGranularity(_ string) time.Duration {
	return f.persistenceGranularity
}

func (f *fakeLimits) PatternRateThreshold(_ string) float64 {
	return f.patternRateThreshold
}

func TestIngesterShutdownFlush(t *testing.T) {
	lbs := labels.FromStrings("test", "test", "service_name", "test_service")
	now := model.Now()

	ingesterID := "foo"
	replicationSet := ring.ReplicationSet{
		Instances: []ring.InstanceDesc{
			{Id: ingesterID, Addr: "ingester0"},
			{Id: "bar", Addr: "ingester1"},
			{Id: "baz", Addr: "ingester2"},
		},
	}

	fakeRing := &fakeRing{}
	fakeRing.On("Get", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(replicationSet, nil)

	ringClient := &fakeRingClient{
		ring: fakeRing,
	}

	mockWriter := &mockEntryWriter{}
	mockWriter.On("WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	mockWriter.On("Stop")

	inst, err := newInstance(
		"foo",
		log.NewNopLogger(),
		newIngesterMetrics(nil, "test"),
		drain.DefaultConfig(),
		&fakeLimits{patternPersistenceEnabled: true},
		&ringOwner{ringClient: ringClient, ingesterID: ingesterID},
		mockWriter,
		mockWriter,
		aggregation.NewMetrics(nil),
		10*time.Second,
		0.99,
		nil,
	)
	require.NoError(t, err)

	// Push some log entries to create patterns (use older timestamps)
	oldTime := now.Add(-2 * time.Hour)
	err = inst.Push(context.Background(), &push.PushRequest{
		Streams: []push.Stream{
			{
				Labels: lbs.String(),
				Entries: []push.Entry{
					{
						Timestamp: oldTime.Time(),
						Line:      "info: user logged in",
					},
					{
						Timestamp: oldTime.Add(time.Second).Time(),
						Line:      "info: user logged out",
					},
				},
			},
		},
	}, time.Now(), fakePartition)
	require.NoError(t, err)

	// Verify patterns exist before shutdown
	it, err := inst.Iterator(context.Background(), &logproto.QueryPatternsRequest{
		Query: "{test=\"test\"}",
		Start: time.Unix(0, 0),
		End:   time.Unix(0, math.MaxInt64),
	})
	require.NoError(t, err)
	res, err := iter.ReadAll(it)
	require.NoError(t, err)
	require.Greater(t, len(res.Series), 0, "should have patterns before shutdown")

	// To isolate that the WriteEntry was called during flush
	mockWriter.AssertNotCalled(t, "WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

	// Flush patterns (simulating shutdown)
	inst.flushPatterns()

	// Verify WriteEntry was called during flush
	mockWriter.AssertCalled(t, "WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestIngesterShutdownFlushMaintainsChunkBoundaries(t *testing.T) {
	lbs := labels.FromStrings("test", "test", "service_name", "test_service")

	ingesterID := "foo"
	replicationSet := ring.ReplicationSet{
		Instances: []ring.InstanceDesc{
			{Id: ingesterID, Addr: "ingester0"},
		},
	}

	fakeRing := &fakeRing{}
	fakeRing.On("Get", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(replicationSet, nil)

	ringClient := &fakeRingClient{
		ring: fakeRing,
	}

	mockWriter := &mockEntryWriter{}
	// Track WriteEntry calls to verify chunk boundaries
	var writeEntryCalls []mock.Call
	mockWriter.On("WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		writeEntryCalls = append(writeEntryCalls, mock.Call{Arguments: args})
	})
	mockWriter.On("Stop")

	inst, err := newInstance(
		"foo",
		log.NewNopLogger(),
		newIngesterMetrics(nil, "test"),
		drain.DefaultConfig(),
		&fakeLimits{patternPersistenceEnabled: true},
		&ringOwner{ringClient: ringClient, ingesterID: ingesterID},
		mockWriter,
		mockWriter,
		aggregation.NewMetrics(nil),
		10*time.Second,
		0.99,
		nil,
	)
	require.NoError(t, err)

	// Push log entries across different time windows to create multiple chunks
	baseTime := time.Now()
	err = inst.Push(context.Background(), &push.PushRequest{
		Streams: []push.Stream{
			{
				Labels: lbs.String(),
				Entries: []push.Entry{
					{
						Timestamp: baseTime,
						Line:      "info: user action completed",
					},
					{
						Timestamp: baseTime.Add(2 * time.Hour), // Force new chunk (> 1 hour)
						Line:      "info: user action completed",
					},
				},
			},
		},
	}, time.Now(), fakePartition)
	require.NoError(t, err)

	// To isolate that the WriteEntry was called during flush
	mockWriter.AssertNotCalled(t, "WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

	// Flush patterns (simulating shutdown)
	inst.flushPatterns()

	// Verify WriteEntry was called multiple times (once per chunk)
	// With 2 entries across 2 hour windows, we should get 2 pattern writes
	require.Greater(t, len(writeEntryCalls), 0, "should have written patterns during shutdown")

	// Verify each call has the expected pattern (URL-encoded in the entry)
	for _, call := range writeEntryCalls {
		entry := call.Arguments[1].(string)
		require.Contains(t, entry, "detected_pattern=", "should contain detected_pattern field")
		require.Contains(t, entry, "info", "should contain pattern info")
	}
}

func TestConfigChunkDuration(t *testing.T) {
	t.Run("should have default value of 1 hour", func(t *testing.T) {
		cfg := Config{}
		flagext.DefaultValues(&cfg)

		require.Equal(t, time.Hour, cfg.MaxChunkAge, "ChunkDuration should default to 1 hour")
	})

	t.Run("should register max-chunk-age flag", func(t *testing.T) {
		cfg := Config{}
		fs := flag.NewFlagSet("test", flag.ContinueOnError)

		cfg.RegisterFlags(fs)

		// Verify the flag was registered
		maxChunkAgeFlag := fs.Lookup("pattern-ingester.max-chunk-age")
		require.NotNil(t, maxChunkAgeFlag, "pattern-ingester.max-chunk-age flag should be registered")
		require.Equal(t, "1h0m0s", maxChunkAgeFlag.DefValue, "flag should have default value of 1h0m0s")
	})
}

func TestConfigPatternSampleInterval(t *testing.T) {
	t.Run("should have default value of 10 seconds", func(t *testing.T) {
		cfg := Config{}
		flagext.DefaultValues(&cfg)

		require.Equal(t, 10*time.Second, cfg.PatternSampleInterval, "PatternSampleInterval should default to 10 seconds")
	})

	t.Run("should register sample-interval flag", func(t *testing.T) {
		cfg := Config{}
		fs := flag.NewFlagSet("test", flag.ContinueOnError)

		cfg.RegisterFlags(fs)

		// Verify the flag was registered
		sampleIntervalFlag := fs.Lookup("pattern-ingester.sample-interval")
		require.NotNil(t, sampleIntervalFlag, "pattern-ingester.sample-interval flag should be registered")
		require.Equal(t, "10s", sampleIntervalFlag.DefValue, "flag should have default value of 10s")
	})
}

func TestConfigurationPropagation(t *testing.T) {
	t.Run("should propagate ChunkDuration and PatternSampleInterval to drain config", func(t *testing.T) {
		cfg := Config{}
		flagext.DefaultValues(&cfg)

		// Set custom values
		cfg.MaxChunkAge = 30 * time.Minute
		cfg.PatternSampleInterval = 5 * time.Second

		// Create ingester
		ingester, err := New(
			cfg,
			&fakeLimits{},
			&fakeRingClient{},
			"test",
			prometheus.NewRegistry(),
			log.NewNopLogger(),
		)
		require.NoError(t, err)

		// Verify that the drain config has the correct values
		require.Equal(t, 30*time.Minute, ingester.drainCfg.MaxChunkAge, "ChunkDuration should be propagated to drain config")
		require.Equal(t, 5*time.Second, ingester.drainCfg.SampleInterval, "PatternSampleInterval should be propagated to drain config")
	})
}

func TestPerTenantPersistenceGranularity(t *testing.T) {
	t.Run("should use per-tenant persistence granularity override", func(t *testing.T) {
		cfg := Config{}
		flagext.DefaultValues(&cfg)

		// Create limits with per-tenant override
		limits := &fakeLimits{
			persistenceGranularity: 15 * time.Minute, // Override for this tenant
		}

		// Create ingester
		ingester, err := New(
			cfg,
			limits,
			&fakeRingClient{},
			"test",
			prometheus.NewRegistry(),
			log.NewNopLogger(),
		)
		require.NoError(t, err)

		// Test per-tenant override is used when creating instances
		tenantID := "test-tenant"
		granularity := ingester.getEffectivePersistenceGranularity(tenantID)
		require.Equal(t, 15*time.Minute, granularity, "should use per-tenant override")
	})

	t.Run("should fall back to chunk duration when no per-tenant override", func(t *testing.T) {
		cfg := Config{}
		flagext.DefaultValues(&cfg)

		// Set custom chunk duration
		cfg.MaxChunkAge = 45 * time.Minute

		// Create limits without per-tenant override
		limits := &fakeLimits{
			persistenceGranularity: 0, // No override
		}

		// Create ingester
		ingester, err := New(
			cfg,
			limits,
			&fakeRingClient{},
			"test",
			prometheus.NewRegistry(),
			log.NewNopLogger(),
		)
		require.NoError(t, err)

		// Test chunk duration is used when no override
		tenantID := "test-tenant"
		granularity := ingester.getEffectivePersistenceGranularity(tenantID)
		require.Equal(t, 45*time.Minute, granularity, "should use chunk duration when no override")
	})

	t.Run("should fall back to chunk duration if per-tenant override is greater than chunk duration", func(t *testing.T) {
		cfg := Config{}
		flagext.DefaultValues(&cfg)

		// Set custom chunk duration
		cfg.MaxChunkAge = 45 * time.Minute

		// Create limits without per-tenant override
		limits := &fakeLimits{
			persistenceGranularity: time.Hour,
		}

		// Create ingester
		ingester, err := New(
			cfg,
			limits,
			&fakeRingClient{},
			"test",
			prometheus.NewRegistry(),
			log.NewNopLogger(),
		)
		require.NoError(t, err)

		// Test chunk duration is used when no override
		tenantID := "test-tenant"
		granularity := ingester.getEffectivePersistenceGranularity(tenantID)
		require.Equal(t, 45*time.Minute, granularity, "should use chunk duration when override is greater than chunk duration")
	})
}

func TestVolumeFilteringEndToEnd(t *testing.T) {
	t.Run("should filter patterns by volume threshold through full pipeline", func(t *testing.T) {
		cfg := Config{}
		flagext.DefaultValues(&cfg)
		cfg.VolumeThreshold = 0.7 // Only keep top 70% of patterns by volume
		// cfg.LifecyclerConfig.RingConfig.ReplicationFactor = 1

		limits := &fakeLimits{
			patternPersistenceEnabled: true,
			patternRateThreshold:      0, // Disable rate threshold for this test
		}

		ingesterID := "test-ingester"
		replicationSet := ring.ReplicationSet{
			Instances: []ring.InstanceDesc{
				{Id: ingesterID, Addr: "ingester0"},
			},
		}

		fakeRing := &fakeRing{}
		fakeRing.On("Get", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(replicationSet, nil)

		ringClient := &fakeRingClient{ring: fakeRing}

		// Track what patterns are written
		writtenPatterns := make(map[string]int)
		mockWriter := &mockEntryWriter{}
		mockWriter.On("WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				entry := args.Get(1).(string)
				// Extract pattern from the entry
				if strings.Contains(entry, "detected_pattern=") {
					parts := strings.Split(entry, "detected_pattern=")
					if len(parts) > 1 {
						patternPart := strings.Split(parts[1], " ")[0]
						writtenPatterns[patternPart]++
					}
				}
			})
		mockWriter.On("Stop")

		cfg.LifecyclerConfig.ID = ingesterID
		ingester, err := New(
			cfg,
			limits,
			ringClient,
			"test",
			prometheus.NewRegistry(),
			log.NewNopLogger(),
		)
		require.NoError(t, err)

		// Create instance
		inst, err := ingester.GetOrCreateInstance("test-tenant")
		require.NoError(t, err)
		inst.patternWriter = mockWriter

		lbs := labels.FromStrings("test", "test", "service_name", "test_service")
		now := time.Now()

		// Push many logs to create patterns with different volumes
		// Pattern 1: High volume (60% of total)
		for i := range 60 {
			err = inst.Push(context.Background(), &push.PushRequest{
				Streams: []push.Stream{
					{
						Labels: lbs.String(),
						Entries: []push.Entry{
							{
								Timestamp: now.Add(-2*time.Hour + time.Duration(i)*time.Second),
								Line:      fmt.Sprintf("high volume pattern log %d", i),
							},
						},
					},
				},
			}, time.Now(), fakePartition)
			require.NoError(t, err)
		}

		// Pattern 2: Medium volume (30% of total)
		for i := range 30 {
			err = inst.Push(context.Background(), &push.PushRequest{
				Streams: []push.Stream{
					{
						Labels: lbs.String(),
						Entries: []push.Entry{
							{
								Timestamp: now.Add(-2*time.Hour + time.Duration(60+i)*time.Second),
								Line:      fmt.Sprintf("medium volume pattern entry %d", i),
							},
						},
					},
				},
			}, time.Now(), fakePartition)
			require.NoError(t, err)
		}

		// Pattern 3: Low volume (10% of total)
		for i := range 10 {
			err = inst.Push(context.Background(), &push.PushRequest{
				Streams: []push.Stream{
					{
						Labels: lbs.String(),
						Entries: []push.Entry{
							{
								Timestamp: now.Add(-2*time.Hour + time.Duration(90+i)*time.Second),
								Line:      fmt.Sprintf("low volume pattern item %d", i),
							},
						},
					},
				},
			}, time.Now(), fakePartition)
			require.NoError(t, err)
		}

		// Flush patterns
		inst.flushPatterns()

		// With 70% threshold, high (60%) and medium (30%) patterns should be written
		// Low volume pattern (10%) should be filtered out
		require.Equal(t, len(writtenPatterns), 2, "2 patterns, high and medium volume, should have been written")

		// Verify WriteEntry was called
		mockWriter.AssertCalled(t, "WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})
}

func TestConfigurationValidation(t *testing.T) {
	t.Run("should validate retain-for >= chunk-duration", func(t *testing.T) {
		cfg := Config{}
		flagext.DefaultValues(&cfg)

		// Set replication factor to 1 to pass basic validation
		cfg.LifecyclerConfig.RingConfig.ReplicationFactor = 1

		// Set invalid values: retain-for < chunk-duration
		cfg.RetainFor = 1 * time.Hour
		cfg.MaxChunkAge = 2 * time.Hour

		err := cfg.Validate()
		require.Error(t, err, "should fail validation when retain-for < chunk-duration")
		require.Contains(t, err.Error(), "retain-for", "error message should mention retain-for")
		require.Contains(t, err.Error(), "chunk-duration", "error message should mention chunk-duration")
	})

	t.Run("should validate chunk-duration >= sample-interval", func(t *testing.T) {
		cfg := Config{}
		flagext.DefaultValues(&cfg)

		// Set replication factor to 1 to pass basic validation
		cfg.LifecyclerConfig.RingConfig.ReplicationFactor = 1

		// Set invalid values: chunk-duration < sample-interval
		cfg.MaxChunkAge = 5 * time.Second
		cfg.PatternSampleInterval = 10 * time.Second

		err := cfg.Validate()
		require.Error(t, err, "should fail validation when chunk-duration < sample-interval")
		require.Contains(t, err.Error(), "chunk-duration", "error message should mention chunk-duration")
		require.Contains(t, err.Error(), "sample-interval", "error message should mention sample-interval")
	})

	t.Run("should pass validation with valid configuration", func(t *testing.T) {
		cfg := Config{}
		flagext.DefaultValues(&cfg)

		// Set replication factor to 1 to pass basic validation
		cfg.LifecyclerConfig.RingConfig.ReplicationFactor = 1

		// Set valid values
		cfg.RetainFor = 3 * time.Hour
		cfg.MaxChunkAge = 1 * time.Hour
		cfg.PatternSampleInterval = 10 * time.Second

		err := cfg.Validate()
		require.NoError(t, err, "should pass validation with valid configuration")
	})
}

type fakeOwner struct {
	owned bool
	err   error
}

func (f fakeOwner) Owns(_, _ string) (bool, error) { return f.owned, f.err }

func TestInstancePushOwnership(t *testing.T) {
	tests := []struct {
		name            string
		owner           streamOwner
		expectedErr     bool
		expectedStreams int
	}{
		{
			name:            "owned stream is mined for patterns",
			owner:           fakeOwner{owned: true},
			expectedStreams: 1,
		},
		{
			name:  "unowned stream is not mined for patterns",
			owner: fakeOwner{owned: false},
		},
		{
			name:        "ownership error is returned",
			owner:       fakeOwner{err: errors.New("ring unavailable")},
			expectedErr: true,
		},
		{
			name:            "noop owner mines every stream",
			owner:           allStreamsOwner{},
			expectedStreams: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inst, err := newInstance(
				"tenant-0",
				log.NewNopLogger(),
				newIngesterMetrics(nil, "test"),
				drain.DefaultConfig(),
				&fakeLimits{},
				tc.owner,
				nil,
				nil,
				aggregation.NewMetrics(nil),
				10*time.Second,
				0.99,
				nil,
			)
			require.NoError(t, err)

			err = inst.Push(t.Context(), &push.PushRequest{
				Streams: []push.Stream{{
					Labels:  `{service_name="svc"}`,
					Entries: []push.Entry{{Timestamp: time.Now(), Line: "ts=1 msg=foo"}},
				}},
			}, time.Now(), fakePartition)
			if tc.expectedErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.expectedStreams, inst.streams.Len())
		})
	}
}

func TestInstanceObserveWindows(t *testing.T) {
	const period = 10 * time.Second
	var (
		window0 = time.Unix(1_700_000_000, 0).Truncate(period)
		window1 = window0.Add(period)
		lbs     = labels.New(labels.Label{Name: "service_name", Value: "svc"})
	)
	lines := func(n int) []logproto.Entry {
		entries := make([]logproto.Entry, n)
		for i := range entries {
			entries[i] = logproto.Entry{Timestamp: window0, Line: "0123456789"}
		}
		return entries
	}
	setup := func(t *testing.T) (*instance, *mockEntryWriter) {
		w := &mockEntryWriter{}
		w.On("WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		inst, err := newInstance(
			"foo",
			log.NewNopLogger(),
			newIngesterMetrics(nil, "test"),
			drain.DefaultConfig(),
			&fakeLimits{},
			allStreamsOwner{},
			w,
			w,
			aggregation.NewMetrics(nil),
			period,
			0.99,
			nil,
		)
		require.NoError(t, err)
		return inst, w
	}
	ctx := t.Context()

	t.Run("same window is added to the open bucket", func(t *testing.T) {
		inst, w := setup(t)
		inst.Observe(ctx, lbs.String(), lines(2), window0.Add(time.Second), fakePartition)
		inst.Observe(ctx, lbs.String(), lines(3), window0.Add(9*time.Second), fakePartition)

		w.AssertNotCalled(t, "WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		require.Equal(t, uint64(5), inst.aggMetrics[fakePartition].metrics[lbs.String()][constants.LogLevelUnknown].count)
	})

	t.Run("newer window writes the open bucket first", func(t *testing.T) {
		inst, w := setup(t)
		inst.Observe(ctx, lbs.String(), lines(2), window0.Add(time.Second), fakePartition)
		inst.Observe(ctx, lbs.String(), lines(3), window1.Add(time.Second), fakePartition)

		// The first window is written with its own start as the timestamp.
		w.AssertNumberOfCalls(t, "WriteEntry", 1)
		w.AssertCalled(t, "WriteEntry",
			window0,
			aggregation.AggregatedMetricEntry(model.TimeFromUnixNano(window0.UnixNano()), 20, 2, lbs),
			labels.New(labels.Label{Name: constants.AggregatedMetricLabel, Value: "svc"}),
			[]logproto.LabelAdapter{{Name: constants.LevelLabel, Value: constants.LogLevelUnknown}},
		)

		// The open bucket holds only the entries of the newer window.
		b := inst.aggMetrics[fakePartition]
		require.Equal(t, window1, b.start)
		require.Equal(t, uint64(3), b.metrics[lbs.String()][constants.LogLevelUnknown].count)
	})

	t.Run("older window is added to the open bucket", func(t *testing.T) {
		inst, w := setup(t)
		inst.Observe(ctx, lbs.String(), lines(2), window1.Add(time.Second), fakePartition)
		inst.Observe(ctx, lbs.String(), lines(3), window0.Add(time.Second), fakePartition)

		w.AssertNotCalled(t, "WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		b := inst.aggMetrics[fakePartition]
		require.Equal(t, window1, b.start)
		require.Equal(t, uint64(5), b.metrics[lbs.String()][constants.LogLevelUnknown].count)
	})

	t.Run("partitions are aggregated into separate buckets", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			const (
				lagging = fakePartition     // consuming records from window0
				current = fakePartition + 1 // consuming records from window1
			)
			inst, w := setup(t)
			inst.Observe(ctx, lbs.String(), lines(2), window0.Add(time.Second), lagging)
			inst.Observe(ctx, lbs.String(), lines(3), window1.Add(time.Second), current)

			// A record in a newer window for one partition does not complete the
			// bucket of the other partition.
			w.AssertNotCalled(t, "WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			require.Len(t, inst.aggMetrics, 2)
			require.Equal(t, window0, inst.aggMetrics[lagging].start)
			require.Equal(t, uint64(2), inst.aggMetrics[lagging].metrics[lbs.String()][constants.LogLevelUnknown].count)
			require.Equal(t, window1, inst.aggMetrics[current].start)
			require.Equal(t, uint64(3), inst.aggMetrics[current].metrics[lbs.String()][constants.LogLevelUnknown].count)

			// The lagging partition catches up to window1. Only its own bucket is
			// written, with its own start, and the other partition is untouched.
			inst.Observe(ctx, lbs.String(), lines(1), window1.Add(2*time.Second), lagging)
			w.AssertNumberOfCalls(t, "WriteEntry", 1)
			w.AssertCalled(t, "WriteEntry",
				window0,
				aggregation.AggregatedMetricEntry(model.TimeFromUnixNano(window0.UnixNano()), 20, 2, lbs),
				labels.New(labels.Label{Name: constants.AggregatedMetricLabel, Value: "svc"}),
				[]logproto.LabelAdapter{{Name: constants.LevelLabel, Value: constants.LogLevelUnknown}},
			)
			require.Equal(t, window1, inst.aggMetrics[lagging].start)
			require.Equal(t, uint64(1), inst.aggMetrics[lagging].metrics[lbs.String()][constants.LogLevelUnknown].count)
			require.Equal(t, uint64(3), inst.aggMetrics[current].metrics[lbs.String()][constants.LogLevelUnknown].count)

			// Downsample writes the bucket of each partition that has been idle for
			// a sample period.
			time.Sleep(period)
			inst.Downsample(time.Now())
			w.AssertNumberOfCalls(t, "WriteEntry", 3)
			require.Empty(t, inst.aggMetrics)
		})
	})

	t.Run("downsample does not write a bucket that is still being observed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			inst, w := setup(t)
			// The records are from window0, but the wall clock has moved on, as when a
			// backlog is replayed.
			inst.Observe(ctx, lbs.String(), lines(2), window0.Add(time.Second), fakePartition)
			time.Sleep(20 * time.Second)
			inst.Observe(ctx, lbs.String(), lines(3), window0.Add(2*time.Second), fakePartition)

			// The window ended long ago in record time, but the bucket was observed 9s
			// ago, which is less than a sample period.
			time.Sleep(9 * time.Second)
			inst.Downsample(time.Now())
			w.AssertNotCalled(t, "WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			require.Len(t, inst.aggMetrics, 1)
			require.Equal(t, uint64(5), inst.aggMetrics[fakePartition].metrics[lbs.String()][constants.LogLevelUnknown].count)

			// Once it has been idle for a sample period it is written once, as a
			// single entry with the totals of both calls.
			time.Sleep(time.Second)
			inst.Downsample(time.Now())
			w.AssertNumberOfCalls(t, "WriteEntry", 1)
			w.AssertCalled(t, "WriteEntry",
				window0,
				aggregation.AggregatedMetricEntry(model.TimeFromUnixNano(window0.UnixNano()), 50, 5, lbs),
				labels.New(labels.Label{Name: constants.AggregatedMetricLabel, Value: "svc"}),
				[]logproto.LabelAdapter{{Name: constants.LevelLabel, Value: constants.LogLevelUnknown}},
			)
			require.Empty(t, inst.aggMetrics)
		})
	})
}

func TestInstancePushAggregationDisabled(t *testing.T) {
	const period = 10 * time.Second
	window0 := time.Unix(1_700_000_000, 0).Truncate(period)
	window1 := window0.Add(period)
	lbs := labels.New(labels.Label{Name: "service_name", Value: "svc"})

	w := &mockEntryWriter{}
	w.On("WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	inst, err := newInstance(
		"foo",
		log.NewNopLogger(),
		newIngesterMetrics(nil, "test"),
		drain.DefaultConfig(),
		&fakeLimits{metricAggregationEnabled: false},
		allStreamsOwner{},
		w,
		w,
		aggregation.NewMetrics(nil),
		period,
		0.99,
		nil,
	)
	require.NoError(t, err)

	pushAt := func(now time.Time) {
		err := inst.Push(t.Context(), &push.PushRequest{
			Streams: []push.Stream{{
				Labels:  lbs.String(),
				Entries: []push.Entry{{Timestamp: now, Line: "ts=1 msg=hello"}},
			}},
		}, now, fakePartition)
		require.NoError(t, err)
	}

	// Pushes in two windows must not be tracked, so the second push does not
	// write the first window as it would if aggregation was enabled.
	pushAt(window0.Add(time.Second))
	pushAt(window1.Add(time.Second))
	require.Empty(t, inst.aggMetrics)
	w.AssertNotCalled(t, "WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

	// Downsample has nothing to write either.
	inst.Downsample(window1.Add(time.Hour))
	w.AssertNotCalled(t, "WriteEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}
