package ingester

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	gokitlog "github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/util"

	"github.com/grafana/dskit/httpgrpc"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/distributor/writefailures"
	"github.com/grafana/loki/v3/pkg/ingester/wal"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/loghttp/push"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	"github.com/grafana/loki/v3/pkg/validation"
)

var (
	countExtractor = func() log.StreamSampleExtractor {
		ex, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
		if err != nil {
			panic(err)
		}
		return ex.ForStream(labels.Labels{})
	}
)

func TestMaxReturnedStreamsErrors(t *testing.T) {
	numLogs := 100

	tt := []struct {
		name       string
		limit      int
		expectErrs int
	}{
		{"10", 10, 10},
		{"unlimited", 0, numLogs},
	}

	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.MaxReturnedErrors = tc.limit

			chunkfmt, headfmt := defaultChunkFormat(t)
			s := newStream(
				chunkfmt,
				headfmt,
				cfg,
				limiter.rateLimitStrategy,
				"fake",
				model.Fingerprint(0),
				labels.FromStrings("foo", "bar"),
				NewStreamRateCalculator(),
				NilMetrics,
				nil,
				nil,
				retentionHours,
				noPolicy,
			)

			_, err := lockThenPush(context.Background(), s, []logproto.Entry{
				{Timestamp: time.Unix(int64(numLogs), 0), Line: "log"},
			}, recordPool.GetRecord(), false, nil, "loki", time.Time{})
			require.NoError(t, err)

			newLines := make([]logproto.Entry, numLogs)
			for i := 0; i < numLogs; i++ {
				newLines[i] = logproto.Entry{Timestamp: time.Unix(int64(i), 0), Line: "log"}
			}

			var expected bytes.Buffer
			for i := 0; i < tc.expectErrs; i++ {
				fmt.Fprintf(&expected,
					"entry with timestamp %s ignored, reason: 'entry too far behind, entry timestamp is: %s, oldest acceptable timestamp is: %s',\n",
					time.Unix(int64(i), 0).String(),
					newLines[i].Timestamp.Format(time.RFC3339),
					time.Unix(int64(numLogs), 0).Format(time.RFC3339),
				)
			}

			fmt.Fprintf(&expected, "user 'fake', total ignored: %d out of %d for stream: {foo=\"bar\"}", numLogs, numLogs)
			expectErr := httpgrpc.Errorf(http.StatusBadRequest, "%s", expected.String())

			_, err = lockThenPush(context.Background(), s, newLines, recordPool.GetRecord(), false, nil, "loki", time.Time{})
			require.Error(t, err)
			require.Equal(t, expectErr.Error(), err.Error())
		})
	}
}

func TestPushDeduplication(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	chunkfmt, headfmt := defaultChunkFormat(t)

	s := newStream(
		chunkfmt,
		headfmt,
		defaultConfig(),
		limiter.rateLimitStrategy,
		"fake",
		model.Fingerprint(0),
		labels.FromStrings("foo", "bar"),
		NewStreamRateCalculator(),
		NilMetrics,
		nil,
		nil,
		retentionHours,
		noPolicy,
	)

	written, err := lockThenPush(context.Background(), s, []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "test"},
		{Timestamp: time.Unix(1, 0), Line: "test"},
		{Timestamp: time.Unix(1, 0), Line: "newer, better test"},
	}, recordPool.GetRecord(), false, nil, "loki", time.Time{})
	require.NoError(t, err)
	require.Len(t, s.chunks, 1)
	require.Equal(t, s.chunks[0].chunk.Size(), 2,
		"expected exact duplicate to be dropped and newer content with same timestamp to be appended")
	require.Equal(t, len("test"+"newer, better test"), written)
}

func TestPushDeduplicationExtraMetrics(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	chunkfmt, headfmt := defaultChunkFormat(t)

	buf := bytes.NewBuffer(nil)
	logger := gokitlog.NewLogfmtLogger(buf)

	provider := &providerMock{
		tenantConfig: func(tenantID string) *runtime.Config {
			if tenantID == "fake" {
				return &runtime.Config{
					LogDuplicateMetrics:    true,
					LogDuplicateStreamInfo: true,
				}
			}

			return &runtime.Config{}
		},
	}

	runtimeCfg, err := runtime.NewTenantConfigs(provider)

	registry := prometheus.NewRegistry()
	manager := writefailures.NewManager(logger, registry, writefailures.Cfg{LogRate: flagext.ByteSize(1000), AddInsightsLabel: true}, runtimeCfg, "ingester")

	require.NoError(t, err)
	metrics := newIngesterMetrics(registry, "loki")

	s := newStream(
		chunkfmt,
		headfmt,
		defaultConfig(),
		limiter.rateLimitStrategy,
		"fake",
		model.Fingerprint(0),
		labels.FromStrings("foo", "bar"),
		NewStreamRateCalculator(),
		metrics,
		manager,
		runtimeCfg,
		retentionHours,
		noPolicy,
	)

	_, err = lockThenPush(context.Background(), s, []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "test"},
	}, recordPool.GetRecord(), false, nil, "loki", time.Time{})
	require.NoError(t, err)
	_, err = lockThenPush(context.Background(), s, []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "not a test"},
	}, recordPool.GetRecord(), false, nil, "loki", time.Time{})
	require.NoError(t, err)
	_, err = lockThenPush(context.Background(), s, []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "test"},
	}, recordPool.GetRecord(), false, nil, "loki", time.Time{})
	require.NoError(t, err)
	require.Len(t, s.chunks, 1)
	require.Equal(t, 2, s.chunks[0].chunk.Size(), "expected exact duplicate to be dropped and newer content with same timestamp to be appended")
	require.Equal(t, float64(4), testutil.ToFloat64(metrics.duplicateLogBytesTotal.WithLabelValues("fake")))

	content := buf.String()
	require.NotEmpty(t, content)
	require.Contains(t, content, "insight")
	require.Contains(t, content, "duplicate")
}

func TestPushRejectOldCounter(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	chunkfmt, headfmt := defaultChunkFormat(t)

	s := newStream(
		chunkfmt,
		headfmt,
		defaultConfig(),
		limiter.rateLimitStrategy,
		"fake",
		model.Fingerprint(0),
		labels.FromStrings("foo", "bar"),
		NewStreamRateCalculator(),
		NilMetrics,
		nil,
		nil,
		retentionHours,
		noPolicy,
	)

	// counter should be 2 now since the first line will be deduped
	_, err = lockThenPush(context.Background(), s, []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "test"},
		{Timestamp: time.Unix(1, 0), Line: "test"},
		{Timestamp: time.Unix(1, 0), Line: "newer, better test"},
	}, recordPool.GetRecord(), false, nil, "loki", time.Time{})
	require.NoError(t, err)
	require.Len(t, s.chunks, 1)
	require.Equal(t, s.chunks[0].chunk.Size(), 2,
		"expected exact duplicate to be dropped and newer content with same timestamp to be appended")

	// fail to push with a counter <= the streams internal counter
	_, err = s.PushWalReplay(context.Background(), []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "test"},
	}, 2, nil, time.Time{})
	require.Equal(t, ErrEntriesExist, err)

	// succeed with a greater counter
	_, err = s.PushWalReplay(context.Background(), []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "test"},
	}, 3, nil, time.Time{})
	require.Nil(t, err)

}

func TestStreamIterator(t *testing.T) {
	const chunks = 3
	const entries = 100

	for _, chk := range []struct {
		name string
		new  func() *chunkenc.MemChunk
	}{
		{"gzipChunk", func() *chunkenc.MemChunk {
			chunkfmt, headfmt := defaultChunkFormat(t)

			return chunkenc.NewMemChunk(chunkfmt, compression.GZIP, headfmt, 256*1024, 0)
		}},
	} {
		t.Run(chk.name, func(t *testing.T) {
			var s stream
			for i := int64(0); i < chunks; i++ {
				chunk := chk.new()
				for j := int64(0); j < entries; j++ {
					k := i*entries + j
					dup, err := chunk.Append(&logproto.Entry{
						Timestamp: time.Unix(k, 0),
						Line:      fmt.Sprintf("line %d", k),
					})
					require.False(t, dup)
					require.NoError(t, err)
				}
				s.chunks = append(s.chunks, &chunkDesc{chunk: chunk})
			}

			for i := 0; i < 100; i++ {
				from := rand.Intn(chunks*entries - 1)
				length := rand.Intn(chunks*entries-from) + 1
				iter, err := s.Iterator(context.TODO(), nil, time.Unix(int64(from), 0), time.Unix(int64(from+length), 0), logproto.FORWARD, log.NewNoopPipeline().ForStream(s.labels))
				require.NotNil(t, iter)
				require.NoError(t, err)
				testIteratorForward(t, iter, int64(from), int64(from+length))
				_ = iter.Close()
			}

			for i := 0; i < 100; i++ {
				from := rand.Intn(entries - 1)
				length := rand.Intn(chunks*entries-from) + 1
				iter, err := s.Iterator(context.TODO(), nil, time.Unix(int64(from), 0), time.Unix(int64(from+length), 0), logproto.BACKWARD, log.NewNoopPipeline().ForStream(s.labels))
				require.NotNil(t, iter)
				require.NoError(t, err)
				testIteratorBackward(t, iter, int64(from), int64(from+length))
				_ = iter.Close()
			}
		})
	}
}

func TestEntryErrorCorrectlyReported(t *testing.T) {
	cfg := defaultIngesterTestConfig(t)
	cfg.MaxChunkAge = time.Minute
	l := validation.Limits{
		PerStreamRateLimit:      15,
		PerStreamRateLimitBurst: 15,
	}
	limits, err := validation.NewOverrides(l, nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	chunkfmt, headfmt := defaultChunkFormat(t)

	s := newStream(
		chunkfmt,
		headfmt,
		&cfg,
		limiter.rateLimitStrategy,
		"fake",
		model.Fingerprint(0),
		labels.FromStrings("foo", "bar"),
		NewStreamRateCalculator(),
		NilMetrics,
		nil,
		nil,
		retentionHours,
		noPolicy,
	)
	s.highestTs = time.Now()

	entries := []logproto.Entry{
		{Line: "observability", Timestamp: time.Now().AddDate(-1 /* year */, 0 /* month */, 0 /* day */)},
		{Line: "short", Timestamp: time.Now()},
	}
	tracker := &mockUsageTracker{}

	_, failed := s.validateEntries(context.Background(), entries, false, true, tracker, "loki")
	require.NotEmpty(t, failed)
	require.False(t, hasRateLimitErr(failed))
	require.Equal(t, 13.0, tracker.discardedBytes)
}

func TestUnorderedPush(t *testing.T) {
	cfg := defaultIngesterTestConfig(t)
	cfg.MaxChunkAge = 10 * time.Second
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	chunkfmt, headfmt := defaultChunkFormat(t)

	s := newStream(
		chunkfmt,
		headfmt,
		&cfg,
		limiter.rateLimitStrategy,
		"fake",
		model.Fingerprint(0),
		labels.FromStrings("foo", "bar"),
		NewStreamRateCalculator(),
		NilMetrics,
		nil,
		nil,
		retentionHours,
		noPolicy,
	)

	for _, x := range []struct {
		cutBefore bool
		entries   []logproto.Entry
		err       bool
		written   int
	}{
		{
			entries: []logproto.Entry{
				{Timestamp: time.Unix(2, 0), Line: "x"},
				{Timestamp: time.Unix(1, 0), Line: "x"},
				{Timestamp: time.Unix(2, 0), Line: "x"}, // duplicate ts/line is ignored
				{Timestamp: time.Unix(2, 0), Line: "x"}, // duplicate ts/line is ignored
				{Timestamp: time.Unix(10, 0), Line: "x"},
			},
			written: 4, // 1 ignored
		},
		// highest ts is now 10, validity bound is (10-10/2) = 5
		{
			entries: []logproto.Entry{
				{Timestamp: time.Unix(4, 0), Line: "x"}, // ordering err, too far
				{Timestamp: time.Unix(8, 0), Line: "x"},
				{Timestamp: time.Unix(9, 0), Line: "x"},
			},
			err:     true,
			written: 2, // 1 ignored
		},
		// force a chunk cut and then push data overlapping with previous chunk.
		// This ultimately ensures the iterators implementation respects unordered chunks.
		{
			cutBefore: true,
			entries: []logproto.Entry{
				{Timestamp: time.Unix(11, 0), Line: "x"},
				{Timestamp: time.Unix(7, 0), Line: "x"},
			},
			written: 2,
		},
	} {
		if x.cutBefore {
			_ = s.cutChunk(context.Background())
		}
		written, err := lockThenPush(context.Background(), s, x.entries, recordPool.GetRecord(), false, nil, "loki", time.Time{})
		if x.err {
			require.NotNil(t, err)
		} else {
			require.Nil(t, err)
		}
		require.Equal(t, x.written, written)
	}

	require.Equal(t, 2, len(s.chunks))

	exp := []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "x"},
		{Timestamp: time.Unix(2, 0), Line: "x"},
		{Timestamp: time.Unix(7, 0), Line: "x"},
		{Timestamp: time.Unix(8, 0), Line: "x"},
		{Timestamp: time.Unix(9, 0), Line: "x"},
		{Timestamp: time.Unix(10, 0), Line: "x"},
		{Timestamp: time.Unix(11, 0), Line: "x"},
	}

	itr, err := s.Iterator(context.Background(), nil, time.Unix(int64(0), 0), time.Unix(12, 0), logproto.FORWARD, log.NewNoopPipeline().ForStream(s.labels))
	require.Nil(t, err)
	iterEq(t, exp, itr)

	sItr, err := s.SampleIterator(context.Background(), nil, time.Unix(int64(0), 0), time.Unix(12, 0), countExtractor())
	require.Nil(t, err)
	for _, x := range exp {
		require.Equal(t, true, sItr.Next())
		require.Equal(t, x.Timestamp, time.Unix(0, sItr.At().Timestamp))
		require.Equal(t, float64(1), sItr.At().Value)
	}
	require.Equal(t, false, sItr.Next())
}

func TestPushTracksHighestRecordTimestampPerChunk(t *testing.T) {
	cfg := defaultIngesterTestConfig(t)
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	chunkfmt, headfmt := defaultChunkFormat(t)

	newTestStream := func() *stream {
		return newStream(
			chunkfmt,
			headfmt,
			&cfg,
			limiter.rateLimitStrategy,
			"fake",
			model.Fingerprint(0),
			labels.FromStrings("foo", "bar"),
			NewStreamRateCalculator(),
			NilMetrics,
			nil,
			nil,
			retentionHours,
			noPolicy,
		)
	}

	early := time.Date(2026, 10, 23, 10, 0, 0, 0, time.UTC)
	late := early.Add(time.Minute)

	// A zero timestamp pushes without a record timestamp.
	type step struct {
		recordTime time.Time
		// line is the line to push, at the same timestamp as the others with a line. Pushing the
		// same line twice pushes a duplicate entry. If empty, a different entry is pushed.
		line string
		// cutBefore cuts the chunk before the push, so the push goes to a new chunk.
		cutBefore bool
	}

	for _, tc := range []struct {
		name  string
		steps []step
		// want is the ingestedAt of each chunk of the stream.
		want []time.Time
	}{
		{
			name:  "highest record timestamp is kept",
			steps: []step{{recordTime: early}, {recordTime: late}},
			want:  []time.Time{late},
		},
		{
			name:  "highest record timestamp is kept whatever the push order",
			steps: []step{{recordTime: late}, {recordTime: early}},
			want:  []time.Time{late},
		},
		{
			name:  "each chunk only gets the timestamps of the records that fed it",
			steps: []step{{recordTime: late}, {recordTime: early, cutBefore: true}},
			want:  []time.Time{late, early},
		},
		{
			name:  "a duplicate of the last line doesn't count",
			steps: []step{{recordTime: early, line: "dup"}, {recordTime: late, line: "dup"}},
			want:  []time.Time{early},
		},
		{
			name: "a duplicate entry that is not the last line from a later record counts",
			steps: []step{
				{recordTime: early, line: "dup"},
				{recordTime: early.Add(30 * time.Second), line: "other"},
				{recordTime: late, line: "dup"},
			},
			want: []time.Time{late},
		},
		{
			name:  "no record timestamp leaves it unset",
			steps: []step{{}, {}},
			want:  []time.Time{{}},
		},
		{
			name:  "pushes without a record timestamp don't change it",
			steps: []step{{recordTime: early}, {}},
			want:  []time.Time{early},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStream()
			for i, st := range tc.steps {
				if st.cutBefore {
					_ = s.cutChunk(context.Background())
				}
				entry := logproto.Entry{Timestamp: time.Unix(int64(i+1), 0), Line: fmt.Sprintf("line %d", i)}
				if st.line != "" {
					entry = logproto.Entry{Timestamp: time.Unix(1, 0), Line: st.line}
				}
				_, err := lockThenPush(context.Background(), s, []logproto.Entry{entry}, recordPool.GetRecord(), false, nil, "loki", st.recordTime)
				require.NoError(t, err)
			}

			require.Len(t, s.chunks, len(tc.want))
			for i, want := range tc.want {
				require.True(t, want.Equal(s.chunks[i].ingestedAt), "chunk %d: got %s, want %s", i, s.chunks[i].ingestedAt, want)
			}
		})
	}
}

func TestValidRecordTimestamp(t *testing.T) {
	for _, tc := range []struct {
		name string
		ts   time.Time
		want bool
	}{
		{"zero", time.Time{}, false},
		{"epoch", time.UnixMilli(0), false},
		{"Kafka NoTimestamp", time.UnixMilli(-1), false},
		{"a record timestamp", time.UnixMilli(1_700_000_000_000), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, validRecordTimestamp(tc.ts))
		})
	}
}

func TestPushRateLimit(t *testing.T) {
	l := validation.Limits{
		PerStreamRateLimit:      10,
		PerStreamRateLimitBurst: 10,
	}
	limits, err := validation.NewOverrides(l, nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	chunkfmt, headfmt := defaultChunkFormat(t)

	s := newStream(
		chunkfmt,
		headfmt,
		defaultConfig(),
		limiter.rateLimitStrategy,
		"fake",
		model.Fingerprint(0),
		labels.FromStrings("foo", "bar"),
		NewStreamRateCalculator(),
		NilMetrics,
		nil,
		nil,
		retentionHours,
		noPolicy,
	)

	entries := []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "aaaaaaaaaa"},
		{Timestamp: time.Unix(1, 0), Line: "aaaaaaaaab"},
	}
	// Counter should be 2 now since the first line will be deduped.
	tracker := &mockUsageTracker{}
	_, err = lockThenPush(context.Background(), s, entries, recordPool.GetRecord(), true, tracker, "loki", time.Time{})
	require.Error(t, err)
	require.Contains(t, err.Error(), (&validation.ErrStreamRateLimit{RateLimit: l.PerStreamRateLimit, Labels: s.labelsString, Bytes: flagext.ByteSize(len(entries[1].Line))}).Error())
	require.Equal(t, 20.0, tracker.discardedBytes)
}

func TestPushRateLimitPolicyOverride(t *testing.T) {
	const policy = "finance"
	// Tenant limit is generous (would allow the push), but the per-policy override is strict
	// and must REPLACE it for streams resolved to the policy.
	l := validation.Limits{
		PerStreamRateLimit:      100,
		PerStreamRateLimitBurst: 100,
		PolicyOverrideLimits: map[string]validation.PolicyOverridableLimits{
			policy: {
				PerStreamRateLimit:      ptr(flagext.ByteSize(10)),
				PerStreamRateLimitBurst: ptr(flagext.ByteSize(10)),
			},
		},
	}
	limits, err := validation.NewOverrides(l, nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	chunkfmt, headfmt := defaultChunkFormat(t)

	s := newStream(
		chunkfmt,
		headfmt,
		defaultConfig(),
		limiter.rateLimitStrategy,
		"fake",
		model.Fingerprint(0),
		labels.FromStrings("foo", "bar"),
		NewStreamRateCalculator(),
		NilMetrics,
		nil,
		nil,
		retentionHours,
		policy,
	)

	entries := []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "aaaaaaaaaa"},
		{Timestamp: time.Unix(1, 0), Line: "aaaaaaaaab"},
	}
	tracker := &mockUsageTracker{}
	_, err = lockThenPush(context.Background(), s, entries, recordPool.GetRecord(), true, tracker, "loki", time.Time{})
	require.Error(t, err)
	// The error must reference the policy override limit (10), not the tenant limit (100).
	require.Contains(t, err.Error(), (&validation.ErrStreamRateLimit{RateLimit: *l.PolicyOverrideLimits[policy].PerStreamRateLimit, Labels: s.labelsString, Bytes: flagext.ByteSize(len(entries[1].Line))}).Error())
	require.Equal(t, 20.0, tracker.discardedBytes)
}

func TestPushRateLimitAllOrNothing(t *testing.T) {
	l := validation.Limits{
		PerStreamRateLimit:      10,
		PerStreamRateLimitBurst: 10,
	}
	limits, err := validation.NewOverrides(l, nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	cfg := defaultConfig()
	chunkfmt, headfmt := defaultChunkFormat(t)

	s := newStream(
		chunkfmt,
		headfmt,
		cfg,
		limiter.rateLimitStrategy,
		"fake",
		model.Fingerprint(0),
		labels.FromStrings("foo", "bar"),
		NewStreamRateCalculator(),
		NilMetrics,
		nil,
		nil,
		retentionHours,
		noPolicy,
	)

	entries := []logproto.Entry{
		{Timestamp: time.Unix(1, 0), Line: "aaaaaaaaaa"},
		{Timestamp: time.Unix(1, 0), Line: "aaaaaaaaab"},
	}

	// Both entries have errors because rate limiting is done all at once
	tracker := &mockUsageTracker{}
	_, err = lockThenPush(context.Background(), s, entries, recordPool.GetRecord(), true, tracker, "loki", time.Time{})
	require.Error(t, err)
	require.Contains(t, err.Error(), (&validation.ErrStreamRateLimit{RateLimit: l.PerStreamRateLimit, Labels: s.labelsString, Bytes: flagext.ByteSize(len(entries[0].Line))}).Error())
	require.Contains(t, err.Error(), (&validation.ErrStreamRateLimit{RateLimit: l.PerStreamRateLimit, Labels: s.labelsString, Bytes: flagext.ByteSize(len(entries[1].Line))}).Error())
	require.Equal(t, 20.0, tracker.discardedBytes)
}

func TestReplayAppendIgnoresValidityWindow(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	cfg := defaultConfig()
	cfg.MaxChunkAge = time.Minute
	chunkfmt, headfmt := defaultChunkFormat(t)

	s := newStream(
		chunkfmt,
		headfmt,
		cfg,
		limiter.rateLimitStrategy,
		"fake",
		model.Fingerprint(0),
		labels.FromStrings("foo", "bar"),
		NewStreamRateCalculator(),
		NilMetrics,
		nil,
		nil,
		retentionHours,
		noPolicy,
	)

	base := time.Now()

	entries := []logproto.Entry{
		{Timestamp: base, Line: "1"},
	}

	// Push a first entry through the replay path
	_, err = s.PushWalReplay(context.Background(), entries, 1, nil, time.Time{})
	require.Nil(t, err)

	// Create a sample outside the validity window
	entries = []logproto.Entry{
		{Timestamp: base.Add(-time.Hour), Line: "2"},
	}

	// A live push outside the validity window must error
	_, err = lockThenPush(context.Background(), s, entries, recordPool.GetRecord(), false, nil, "loki", time.Time{})
	require.NotNil(t, err)

	// The same write through the replay path should succeed and be stored.
	_, err = s.PushWalReplay(context.Background(), entries, 2, nil, time.Time{})
	require.Nil(t, err)
	require.Equal(t, 2, s.chunks[0].chunk.Size())

}

// WAL V1 records carry no counter and decode to 0; they must not be dropped as duplicates.
func TestPushWalReplayZeroCounter(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	chunkfmt, headfmt := defaultChunkFormat(t)

	cfg := defaultConfig()
	cfg.MaxChunkAge = time.Minute
	s := newStream(
		chunkfmt,
		headfmt,
		cfg,
		limiter.rateLimitStrategy,
		"fake",
		model.Fingerprint(0),
		labels.FromStrings("foo", "bar"),
		NewStreamRateCalculator(),
		NilMetrics,
		nil,
		nil,
		retentionHours,
		noPolicy,
	)

	base := time.Now()
	_, err = s.PushWalReplay(context.Background(), []logproto.Entry{
		{Timestamp: base, Line: "a"},
	}, 0, nil, time.Time{})
	require.NoError(t, err)
	require.Equal(t, 1, s.chunks[0].chunk.Size())

	// A second counterless push still isn't a duplicate, even though entryCt > 0.
	_, err = s.PushWalReplay(context.Background(), []logproto.Entry{
		{Timestamp: base.Add(time.Second), Line: "b"},
	}, 0, nil, time.Time{})
	require.NoError(t, err)
	require.Equal(t, 2, s.chunks[0].chunk.Size())

	// Counterless records are validated like live pushes, so entries outside
	// the validity window are rejected.
	_, err = s.PushWalReplay(context.Background(), []logproto.Entry{
		{Timestamp: base.Add(-time.Hour), Line: "old"},
	}, 0, nil, time.Time{})
	require.Error(t, err)
	require.Equal(t, 2, s.chunks[0].chunk.Size())

	// A positive counter that is not ahead of the stream is still a duplicate.
	_, err = s.PushWalReplay(context.Background(), []logproto.Entry{
		{Timestamp: base.Add(2 * time.Second), Line: "c"},
	}, 1, nil, time.Time{})
	require.Equal(t, ErrEntriesExist, err)
	require.Equal(t, 2, s.chunks[0].chunk.Size())
}

func iterEq(t *testing.T, exp []logproto.Entry, got iter.EntryIterator) {
	var i int
	for got.Next() {
		require.Equal(t, exp[i].Timestamp, got.At().Timestamp, "failed on the (%d) ts", i)
		require.Equal(t, exp[i].Line, got.At().Line)
		i++
	}
	require.Equal(t, i, len(exp), "incorrect number of entries expected")
}

func Benchmark_PushStream(b *testing.B) {
	ls := labels.FromStrings(
		"namespace", "loki-dev",
		"cluster", "dev-us-central1",
		"job", "loki-dev/ingester",
		"container", "ingester",
	)

	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(b, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	chunkfmt, headfmt := defaultChunkFormat(b)
	retentionHours := util.RetentionHours(limiter.limits.RetentionPeriod("fake"))
	s := newStream(chunkfmt, headfmt, &Config{MaxChunkAge: 24 * time.Hour}, limiter.rateLimitStrategy, "fake", model.Fingerprint(0), ls, NewStreamRateCalculator(), NilMetrics, nil, nil, retentionHours, noPolicy)
	expr, err := syntax.ParseLogSelector(`{namespace="loki-dev"}`, true)
	require.NoError(b, err)
	t, err := newTailer("foo", expr, &fakeTailServer{}, 10)
	require.NoError(b, err)

	go t.loop()
	defer t.close()

	s.tailers[1] = t
	ctx := context.Background()
	e := entries(100, time.Now())
	b.ResetTimer()
	b.ReportAllocs()

	for n := 0; n < b.N; n++ {
		rec := recordPool.GetRecord()
		_, err := lockThenPush(ctx, s, e, rec, false, nil, "loki", time.Time{})
		require.NoError(b, err)
		recordPool.PutRecord(rec)
	}
}

func defaultChunkFormat(t testing.TB) (byte, chunkenc.HeadBlockFmt) {
	t.Helper()

	cfg := defaultPeriodConfigs[0]

	chunkfmt, headfmt, err := cfg.ChunkFormat()

	require.NoError(t, err)

	return chunkfmt, headfmt
}

type providerMock struct {
	tenantConfig func(string) *runtime.Config
}

func (m *providerMock) TenantConfig(userID string) *runtime.Config {
	return m.tenantConfig(userID)
}

// lockThenPush takes chunkMtx and then calls s.Push, as instance.Push does.
func lockThenPush(ctx context.Context, s *stream, entries []logproto.Entry, record *wal.Record, rateLimitWholeStream bool, usageTracker push.UsageTracker, format string, recordTime time.Time) (int, error) {
	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	return s.Push(ctx, entries, record, rateLimitWholeStream, usageTracker, format, recordTime)
}

func TestCutChunkForSynchronizationForcePeriod(t *testing.T) {
	const (
		syncPeriod  = time.Minute
		forcePeriod = 90 * time.Second
	)

	// With a zero fingerprint the synchronization points are the multiples of each period.
	// base is a point of both periods, base+60s of the sync period only, and base+90s of the
	// force period only.
	base := time.Unix(0, 0).Add(1000 * 3 * time.Minute)
	syncPoint := base.Add(syncPeriod)
	forcePoint := base.Add(forcePeriod)
	s := &stream{}

	for _, tc := range []struct {
		name        string
		empty       bool
		latest      time.Time
		entry       time.Time
		syncPeriod  time.Duration
		minUtil     float64
		forcePeriod time.Duration
		cut         bool
	}{
		{
			name:        "keeps a chunk under the minimum utilization at a sync point",
			latest:      syncPoint.Add(-time.Second),
			entry:       syncPoint.Add(time.Second),
			syncPeriod:  syncPeriod,
			minUtil:     0.5,
			forcePeriod: forcePeriod,
		},
		{
			name:        "cuts a chunk under the minimum utilization at a force point",
			latest:      forcePoint.Add(-time.Second),
			entry:       forcePoint.Add(time.Second),
			syncPeriod:  syncPeriod,
			minUtil:     0.5,
			forcePeriod: forcePeriod,
			cut:         true,
		},
		{
			name:       "does not cut at a force point when the force period is disabled",
			latest:     forcePoint.Add(-time.Second),
			entry:      forcePoint.Add(time.Second),
			syncPeriod: syncPeriod,
			minUtil:    0.5,
		},
		{
			name:        "cuts at a force point when the sync period is disabled",
			latest:      forcePoint.Add(-time.Second),
			entry:       forcePoint.Add(time.Second),
			minUtil:     0.5,
			forcePeriod: forcePeriod,
			cut:         true,
		},
		{
			name:        "still cuts at a sync point without a minimum utilization",
			latest:      syncPoint.Add(-time.Second),
			entry:       syncPoint.Add(time.Second),
			syncPeriod:  syncPeriod,
			forcePeriod: forcePeriod,
			cut:         true,
		},
		{
			name:        "does not cut between points",
			latest:      syncPoint.Add(5 * time.Second),
			entry:       syncPoint.Add(10 * time.Second),
			syncPeriod:  syncPeriod,
			forcePeriod: forcePeriod,
		},
		{
			name:        "does not cut for an entry older than the latest one",
			latest:      forcePoint.Add(time.Second),
			entry:       forcePoint.Add(-time.Second),
			syncPeriod:  syncPeriod,
			forcePeriod: forcePeriod,
		},
		{
			name:        "does not cut on the first push",
			entry:       forcePoint.Add(time.Second),
			syncPeriod:  syncPeriod,
			forcePeriod: forcePeriod,
		},
		{
			name:        "does not cut an empty chunk at a force point",
			empty:       true,
			latest:      forcePoint.Add(-time.Second),
			entry:       forcePoint.Add(time.Second),
			minUtil:     0.5,
			forcePeriod: forcePeriod,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := chunkenc.NewMemChunk(chunkenc.ChunkFormatV4, compression.GZIP, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, 256*1024, 1500*1024)
			if !tc.empty {
				_, err := c.Append(&logproto.Entry{Timestamp: base.Add(time.Second), Line: "line"})
				require.NoError(t, err)
			}
			desc := &chunkDesc{chunk: c}

			cut := s.cutChunkForSynchronization(tc.entry, tc.latest, desc, tc.syncPeriod, tc.minUtil, tc.forcePeriod)
			require.Equal(t, tc.cut, cut)
			require.Equal(t, tc.cut, desc.synced)
		})
	}
}
