package ingester

import (
	"context"
	"fmt"
	"math/rand"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/dskit/backoff"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/tenant"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compactor/retention"
	"github.com/grafana/loki/v3/pkg/distributor/shardstreams"
	"github.com/grafana/loki/v3/pkg/ingester/wal"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logline"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/querier/astmapper"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	loki_runtime "github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/index/seriesvolume"
	"github.com/grafana/loki/v3/pkg/storage/types"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	"github.com/grafana/loki/v3/pkg/validation"
)

func defaultConfig() *Config {
	cfg := Config{
		BlockSize:      512,
		ChunkEncoding:  "gzip",
		IndexShards:    32,
		FlushOpTimeout: 15 * time.Second,
		FlushOpBackoff: backoff.Config{
			MinBackoff: 100 * time.Millisecond,
			MaxBackoff: 10 * time.Second,
			MaxRetries: 1,
		},
		OwnedStreamsCheckInterval: 1 * time.Second,
	}
	if err := cfg.Validate(); err != nil {
		panic(fmt.Errorf("error building default test config: %w", err))
	}
	return &cfg
}

func MustParseDayTime(s string) config.DayTime {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return config.DayTime{Time: model.TimeFromUnix(t.Unix())}
}

var defaultPeriodConfigs = []config.PeriodConfig{
	{
		From:      MustParseDayTime("1900-01-01"),
		IndexType: types.IndexTypeTSDB,
		Schema:    "v13",
	},
}

var NilMetrics = newIngesterMetrics(nil, constants.Loki)

// TestGetHashForLabels_MatchesLoglineStreamFingerprint pins the ingester's
// stream fingerprint to logline.StreamFingerprint. The Logline index builder
// assigns document shards with StreamFingerprint, and queriers match them
// against the fingerprints computed here, so the two must stay equal.
func TestGetHashForLabels_MatchesLoglineStreamFingerprint(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	tenantsRetention := retention.NewTenantsRetention(limits)

	i, err := newInstance(defaultConfig(), defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
	require.NoError(t, err)

	for _, s := range []string{
		`{app="api"}`,
		`{namespace="loki", app="api", cluster="eu-west-1"}`,
		`{app="` + strings.Repeat("x", 2048) + `"}`,
	} {
		ls, err := syntax.ParseLabels(s)
		require.NoError(t, err)
		want, _ := logline.StreamFingerprint(ls, nil)
		require.Equal(t, model.Fingerprint(want), i.getHashForLabels(ls), s)
	}
}

func TestLabelsCollisions(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	tenantsRetention := retention.NewTenantsRetention(limits)

	i, err := newInstance(defaultConfig(), defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
	require.Nil(t, err)

	// avoid entries from the future.
	tt := time.Now().Add(-5 * time.Minute)

	// Notice how labels aren't sorted.
	err = i.Push(context.Background(), &logproto.PushRequest{Streams: []logproto.Stream{
		// both label sets have FastFingerprint=e002a3a451262627
		{Labels: "{app=\"l\",uniq0=\"0\",uniq1=\"1\"}", Entries: entries(5, tt.Add(time.Minute))},
		{Labels: "{uniq0=\"1\",app=\"m\",uniq1=\"1\"}", Entries: entries(5, tt)},

		// e002a3a451262247
		{Labels: "{app=\"l\",uniq0=\"1\",uniq1=\"0\"}", Entries: entries(5, tt.Add(time.Minute))},
		{Labels: "{uniq1=\"0\",app=\"m\",uniq0=\"0\"}", Entries: entries(5, tt)},

		// e002a2a4512624f4
		{Labels: "{app=\"l\",uniq0=\"0\",uniq1=\"0\"}", Entries: entries(5, tt.Add(time.Minute))},
		{Labels: "{uniq0=\"1\",uniq1=\"0\",app=\"m\"}", Entries: entries(5, tt)},
	}})
	require.NoError(t, err)
}

func TestConcurrentPushes(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	tenantsRetention := retention.NewTenantsRetention(limits)
	inst, err := newInstance(defaultConfig(), defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
	require.Nil(t, err)

	const (
		concurrent          = 10
		iterations          = 100
		entriesPerIteration = 100
	)

	uniqueLabels := map[string]bool{}
	startChannel := make(chan struct{})

	wg := sync.WaitGroup{}
	for i := 0; i < concurrent; i++ {
		l := makeRandomLabels()
		for uniqueLabels[l.String()] {
			l = makeRandomLabels()
		}
		uniqueLabels[l.String()] = true

		wg.Add(1)
		go func(labels string) {
			defer wg.Done()

			<-startChannel

			tt := time.Now().Add(-5 * time.Minute)

			for i := 0; i < iterations; i++ {
				err := inst.Push(context.Background(), &logproto.PushRequest{Streams: []logproto.Stream{
					{Labels: labels, Entries: entries(entriesPerIteration, tt)},
				}})

				require.NoError(t, err)

				tt = tt.Add(entriesPerIteration * time.Nanosecond)
			}
		}(l.String())
	}

	time.Sleep(100 * time.Millisecond) // ready
	close(startChannel)                // go!

	wg.Wait()
	// test passes if no goroutine reports error
}

func TestGetStreamRates(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	tenantsRetention := retention.NewTenantsRetention(limits)

	inst, err := newInstance(defaultConfig(), defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
	require.NoError(t, err)

	const (
		concurrent          = 10
		iterations          = 100
		entriesPerIteration = 100
	)

	uniqueLabels := map[string]bool{}
	startChannel := make(chan struct{})
	labelsByHash := map[uint64]labels.Labels{}

	wg := sync.WaitGroup{}
	for i := 0; i < concurrent; i++ {
		l := makeRandomLabels()
		for uniqueLabels[l.String()] {
			l = makeRandomLabels()
		}
		uniqueLabels[l.String()] = true
		labelsByHash[labels.StableHash(l)] = l

		wg.Add(1)
		go func(labels string) {
			defer wg.Done()

			<-startChannel

			tt := time.Now().Add(-5 * time.Minute)

			for i := 0; i < iterations; i++ {
				// each iteration generated the entries [hello 0, hello 100) for a total of 790 bytes per push
				_ = inst.Push(context.Background(), &logproto.PushRequest{Streams: []logproto.Stream{
					{Labels: labels, Entries: entries(entriesPerIteration, tt)},
				}})
				tt = tt.Add(entriesPerIteration * time.Nanosecond)
			}
		}(l.String())
	}

	close(startChannel)
	wg.Wait()

	var rates []logproto.StreamRate
	require.Eventually(t, func() bool {
		rates = inst.streamRateCalculator.Rates()

		if len(rates) != concurrent {
			return false
		}

		valid := true
		for i := 0; i < len(rates); i++ {
			streamRates := rates[i]
			origLabels, ok := labelsByHash[streamRates.StreamHash]

			valid = valid && ok &&
				streamRates.Rate == 79000 && // Each stream gets 100 pushes of 790 bytes
				labelHashNoShard(origLabels) == streamRates.StreamHashNoShard
		}

		return valid
	}, 3*time.Second, 100*time.Millisecond)

	// Decay back to 0
	require.Eventually(t, func() bool {
		rates = inst.streamRateCalculator.Rates()
		for _, r := range rates {
			if r.Rate != 0 {
				return false
			}
		}
		return true
	}, 3*time.Second, 100*time.Millisecond)
}

func labelHashNoShard(l labels.Labels) uint64 {
	buf := make([]byte, 256)
	hash, _ := l.HashWithoutLabels(buf, constants.StreamShardLabel)
	return hash
}

func TestSyncPeriod(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})

	const (
		syncPeriod = 1 * time.Minute
		randomStep = time.Second
		entries    = 1000
		minUtil    = 0.20
	)

	tenantsRetention := retention.NewTenantsRetention(limits)
	inst, err := newInstance(defaultConfig(), defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
	require.Nil(t, err)

	lbls := makeRandomLabels()

	tt := time.Now()

	var result []logproto.Entry
	for i := 0; i < entries; i++ {
		result = append(result, logproto.Entry{Timestamp: tt, Line: fmt.Sprintf("hello %d", i)})
		tt = tt.Add(time.Duration(1 + rand.Int63n(randomStep.Nanoseconds())))
	}
	pr := &logproto.PushRequest{Streams: []logproto.Stream{{Labels: lbls.String(), Entries: result}}}
	err = inst.Push(context.Background(), pr)
	require.NoError(t, err)

	// let's verify results
	s, err := inst.getOrCreateStream(context.Background(), pr.Streams[0], recordPool.GetRecord(), "loki")
	require.NoError(t, err)

	// make sure each chunk spans max 'sync period' time
	for _, c := range s.chunks {
		start, end := c.chunk.Bounds()
		span := end.Sub(start)

		const format = "15:04:05.000"
		t.Log(start.Format(format), "--", end.Format(format), span, c.chunk.Utilization())

		require.True(t, span < syncPeriod || c.chunk.Utilization() >= minUtil)
	}
}

func setupTestStreams(t *testing.T) (*instance, time.Time, int) {
	t.Helper()
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	indexShards := 2

	// just some random values
	cfg := defaultConfig()
	cfg.SyncPeriod = 1 * time.Minute
	cfg.SyncMinUtilization = 0.20
	cfg.IndexShards = indexShards

	tenantsRetention := retention.NewTenantsRetention(limits)
	instance, err := newInstance(cfg, defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
	require.Nil(t, err)

	currentTime := time.Now()

	testStreams := []logproto.Stream{
		{Labels: "{app=\"test\",job=\"varlogs\"}", Entries: entries(5, currentTime)},
		{Labels: "{app=\"test2\",job=\"varlogs\"}", Entries: entries(5, currentTime.Add(6*time.Nanosecond))},
		{Labels: "{app=\"test\",job=\"varlogs2\"}", Entries: entries(5, currentTime.Add(12*time.Nanosecond))},
	}

	retentionHours := util.RetentionHours(tenantsRetention.RetentionPeriodFor("test", labels.EmptyLabels()))
	for _, testStream := range testStreams {
		stream, err := instance.getOrCreateStream(context.Background(), testStream, recordPool.GetRecord(), "loki")
		require.NoError(t, err)
		chunkfmt, headfmt, err := instance.chunkFormatAt(minTs(&testStream))
		require.NoError(t, err)
		chunk := newStream(chunkfmt, headfmt, cfg, limiter.rateLimitStrategy, "fake", 0, labels.EmptyLabels(), NewStreamRateCalculator(), NilMetrics, nil, nil, retentionHours, stream.policy).NewChunk()
		for _, entry := range testStream.Entries {
			dup, err := chunk.Append(&entry)
			require.False(t, dup)
			require.NoError(t, err)
		}
		stream.chunks = append(stream.chunks, &chunkDesc{chunk: chunk})
	}

	return instance, currentTime, indexShards
}

func Test_LabelQuery(t *testing.T) {
	instance, currentTime, _ := setupTestStreams(t)
	start := &[]time.Time{currentTime.Add(11 * time.Nanosecond)}[0]
	end := &[]time.Time{currentTime.Add(12 * time.Nanosecond)}[0]
	m, err := labels.NewMatcher(labels.MatchEqual, "app", "test")
	require.NoError(t, err)

	tests := []struct {
		name             string
		req              *logproto.LabelRequest
		expectedResponse logproto.LabelResponse
		matchers         []*labels.Matcher
	}{
		{
			"label names - no matchers",
			&logproto.LabelRequest{
				Start: start,
				End:   end,
			},
			logproto.LabelResponse{
				Values: []string{"app", "job"},
			},
			nil,
		},
		{
			"label names - with matcher",
			&logproto.LabelRequest{
				Start: start,
				End:   end,
			},
			logproto.LabelResponse{
				Values: []string{"app", "job"},
			},
			[]*labels.Matcher{m},
		},
		{
			"label values - no matchers",
			&logproto.LabelRequest{
				Name:   "app",
				Values: true,
				Start:  start,
				End:    end,
			},
			logproto.LabelResponse{
				Values: []string{"test", "test2"},
			},
			nil,
		},
		{
			"label values - with matcher",
			&logproto.LabelRequest{
				Name:   "app",
				Values: true,
				Start:  start,
				End:    end,
			},
			logproto.LabelResponse{
				Values: []string{"test"},
			},
			[]*labels.Matcher{m},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := instance.Label(context.Background(), tc.req, tc.matchers...)
			require.NoError(t, err)

			require.Equal(t, tc.expectedResponse.Values, resp.Values)
		})
	}
}

func Test_SeriesQuery(t *testing.T) {
	instance, currentTime, indexShards := setupTestStreams(t)

	tests := []struct {
		name             string
		req              *logproto.SeriesRequest
		expectedResponse []logproto.SeriesIdentifier
	}{
		{
			"non overlapping request",
			&logproto.SeriesRequest{
				Start:  currentTime.Add(11 * time.Nanosecond),
				End:    currentTime.Add(12 * time.Nanosecond),
				Groups: []string{`{job="varlogs"}`},
			},
			[]logproto.SeriesIdentifier{},
		},
		{
			"overlapping request",
			&logproto.SeriesRequest{
				Start:  currentTime.Add(1 * time.Nanosecond),
				End:    currentTime.Add(7 * time.Nanosecond),
				Groups: []string{`{job="varlogs"}`},
			},
			[]logproto.SeriesIdentifier{
				{Labels: logproto.MustNewSeriesEntries("app", "test", "job", "varlogs")},
				{Labels: logproto.MustNewSeriesEntries("app", "test2", "job", "varlogs")},
			},
		},
		{
			"overlapping request with shard param",
			&logproto.SeriesRequest{
				Start:  currentTime.Add(1 * time.Nanosecond),
				End:    currentTime.Add(7 * time.Nanosecond),
				Groups: []string{`{job="varlogs"}`},
				Shards: []string{astmapper.ShardAnnotation{
					Shard: 1,
					Of:    indexShards,
				}.String()},
			},
			[]logproto.SeriesIdentifier{
				// Separated by shard number
				{Labels: logproto.MustNewSeriesEntries("app", "test", "job", "varlogs")},
			},
		},
		{
			"request end time overlaps stream start time",
			&logproto.SeriesRequest{
				Start:  currentTime.Add(1 * time.Nanosecond),
				End:    currentTime.Add(6 * time.Nanosecond),
				Groups: []string{`{job="varlogs"}`},
			},
			[]logproto.SeriesIdentifier{
				{Labels: logproto.MustNewSeriesEntries("app", "test", "job", "varlogs")},
			},
		},
		{
			"request start time overlaps stream end time",
			&logproto.SeriesRequest{
				Start:  currentTime.Add(10 * time.Nanosecond),
				End:    currentTime.Add(11 * time.Nanosecond),
				Groups: []string{`{job="varlogs"}`},
			},
			[]logproto.SeriesIdentifier{
				{Labels: logproto.MustNewSeriesEntries("app", "test2", "job", "varlogs")},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := instance.Series(context.Background(), tc.req)
			require.NoError(t, err)

			sort.Slice(resp.Series, func(i, j int) bool {
				return resp.Series[i].String() < resp.Series[j].String()
			})
			sort.Slice(tc.expectedResponse, func(i, j int) bool {
				return tc.expectedResponse[i].String() < tc.expectedResponse[j].String()
			})
			require.Equal(t, tc.expectedResponse, resp.Series)
		})
	}
}

func entries(n int, t time.Time) []logproto.Entry {
	result := make([]logproto.Entry, 0, n)
	for i := 0; i < n; i++ {
		result = append(result, logproto.Entry{Timestamp: t, Line: fmt.Sprintf("hello %d", i)})
		t = t.Add(time.Nanosecond)
	}
	return result
}

var labelNames = []string{"app", "instance", "namespace", "user", "cluster", constants.StreamShardLabel}

func makeRandomLabels() labels.Labels {
	ls := labels.NewBuilder(labels.EmptyLabels())
	for _, ln := range labelNames {
		ls.Set(ln, fmt.Sprintf("%d", rand.Int31()))
	}
	return ls.Labels()
}

func Benchmark_PushInstance(b *testing.B) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(b, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	tenantsRetention := retention.NewTenantsRetention(limits)

	i, _ := newInstance(&Config{IndexShards: 1}, defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
	ctx := context.Background()

	for n := 0; n < b.N; n++ {
		_ = i.Push(ctx, &logproto.PushRequest{
			Streams: []logproto.Stream{
				{
					Labels: `{cpu="10",endpoint="https",instance="10.253.57.87:9100",job="node-exporter",mode="idle",namespace="observability",pod="node-exporter-l454v",service="node-exporter"}`,
					Entries: []logproto.Entry{
						{Timestamp: time.Now(), Line: "1"},
						{Timestamp: time.Now(), Line: "2"},
						{Timestamp: time.Now(), Line: "3"},
					},
				},
				{
					Labels: `{cpu="35",endpoint="https",instance="10.253.57.87:9100",job="node-exporter",mode="idle",namespace="observability",pod="node-exporter-l454v",service="node-exporter"}`,
					Entries: []logproto.Entry{
						{Timestamp: time.Now(), Line: "1"},
						{Timestamp: time.Now(), Line: "2"},
						{Timestamp: time.Now(), Line: "3"},
					},
				},
				{
					Labels: `{cpu="89",endpoint="https",instance="10.253.57.87:9100",job="node-exporter",mode="idle",namespace="observability",pod="node-exporter-l454v",service="node-exporter"}`,
					Entries: []logproto.Entry{
						{Timestamp: time.Now(), Line: "1"},
						{Timestamp: time.Now(), Line: "2"},
						{Timestamp: time.Now(), Line: "3"},
					},
				},
			},
		})
	}
}

func Benchmark_instance_addNewTailer(b *testing.B) {
	l := defaultLimitsTestConfig()
	l.MaxLocalStreamsPerUser = 100000
	limits, err := validation.NewOverrides(l, nil)
	require.NoError(b, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	tenantsRetention := retention.NewTenantsRetention(limits)
	ctx := context.Background()

	inst, _ := newInstance(&Config{}, defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
	expr, err := syntax.ParseLogSelector(`{namespace="foo",pod="bar",instance=~"10.*"}`, true)
	require.NoError(b, err)
	t, err := newTailer("foo", expr, nil, 10)
	require.NoError(b, err)
	for i := 0; i < 10000; i++ {
		require.NoError(b, inst.Push(ctx, &logproto.PushRequest{
			Streams: []logproto.Stream{},
		}))
	}
	b.Run("addNewTailer", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			_ = inst.addNewTailer(context.Background(), t)
		}
	})
	lbs := makeRandomLabels()

	chunkfmt, headfmt, err := inst.chunkFormatAt(model.Now())
	require.NoError(b, err)
	retentionHours := util.RetentionHours(tenantsRetention.RetentionPeriodFor("test", lbs))
	policy := inst.resolvePolicyForStream(context.Background(), lbs)

	b.Run("addTailersToNewStream", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			inst.addTailersToNewStream(newStream(chunkfmt, headfmt, nil, limiter.rateLimitStrategy, "fake", 0, lbs, NewStreamRateCalculator(), NilMetrics, nil, nil, retentionHours, policy))
		}
	})
}

func Benchmark_OnceSwitch(b *testing.B) {
	threads := runtime.GOMAXPROCS(0)

	// limit threads
	if threads > 4 {
		threads = 4
	}

	for n := 0; n < b.N; n++ {
		x := &OnceSwitch{}
		var wg sync.WaitGroup
		for i := 0; i < threads; i++ {
			wg.Add(1)
			go func() {
				for i := 0; i < 1000; i++ {
					x.Trigger()
				}
				wg.Done()
			}()
		}
		wg.Wait()
	}
}

func Test_Iterator(t *testing.T) {
	instance := defaultInstance(t)

	it, err := instance.Query(context.TODO(),
		logql.SelectLogParams{
			QueryRequest: &logproto.QueryRequest{
				Selector:  `{job="3"} | logfmt`,
				Limit:     uint32(2),
				Start:     time.Unix(0, 0),
				End:       time.Unix(0, 100000000),
				Direction: logproto.BACKWARD,
				Plan:      testutil.MustPlan(`{job="3"} | logfmt`),
			},
		},
	)
	require.NoError(t, err)

	// assert the order is preserved.
	var res *logproto.QueryResponse
	require.NoError(t,
		sendBatches(context.TODO(), it,
			fakeQueryServer(
				func(qr *logproto.QueryResponse) error {
					res = qr
					return nil
				},
			),
			int32(2)),
	)
	require.Equal(t, 2, len(res.Streams))
	// each entry translated into a unique stream
	require.Equal(t, 1, len(res.Streams[0].Entries))
	require.Equal(t, 1, len(res.Streams[1].Entries))
	// sort by entries we expect 9 and 8 this is because readbatch uses a map to build the response.
	// map have no order guarantee
	sort.Slice(res.Streams, func(i, j int) bool {
		return res.Streams[i].Entries[0].Timestamp.UnixNano() > res.Streams[j].Entries[0].Timestamp.UnixNano()
	})
	require.Equal(t, int64(9*1e6), res.Streams[0].Entries[0].Timestamp.UnixNano())
	require.Equal(t, int64(8*1e6), res.Streams[1].Entries[0].Timestamp.UnixNano())
}

type testFilter struct{}

func (t *testFilter) ForRequest(_ context.Context) chunk.Filterer {
	return t
}

func (t *testFilter) ShouldFilter(lbs labels.Labels) bool {
	return lbs.Get("log_stream") == "dispatcher"
}

func (t *testFilter) ShouldFilterReadingLines(lbs labels.Labels) bool {
	return t.ShouldFilter(lbs)
}

func (t *testFilter) LineFilterForStream(labels.Labels) func([]byte) bool { return nil }

func (t *testFilter) RequiredLabelNames() []string {
	return []string{"log_stream"}
}

func (t *testFilter) PushableLabelMatchers() []*labels.Matcher {
	// Pushing down matchers is not supported.
	return nil
}

func Test_ChunkFilter(t *testing.T) {
	instance := defaultInstance(t)
	instance.chunkFilter = &testFilter{}

	it, err := instance.Query(context.TODO(),
		logql.SelectLogParams{
			QueryRequest: &logproto.QueryRequest{
				Selector:  `{job="3"}`,
				Limit:     uint32(2),
				Start:     time.Unix(0, 0),
				End:       time.Unix(0, 100000000),
				Direction: logproto.BACKWARD,
				Plan:      testutil.MustPlan(`{job="3"}`),
			},
		},
	)
	require.NoError(t, err)
	defer it.Close()

	for it.Next() {
		require.NoError(t, it.Err())
		lbs, err := syntax.ParseLabels(it.Labels())
		require.NoError(t, err)
		require.NotEqual(t, "dispatcher", lbs.Get("log_stream"))
	}
}

// readingLinesFilter filters aggregated metric streams in ShouldFilter but not in
// ShouldFilterReadingLines, like labelaccess.ChunkFilterer does under a negative policy.
type readingLinesFilter struct{}

func (f readingLinesFilter) ForRequest(_ context.Context) chunk.Filterer { return f }

func (f readingLinesFilter) ShouldFilter(lbs labels.Labels) bool {
	return lbs.Get(constants.AggregatedMetricLabel) != ""
}

func (f readingLinesFilter) ShouldFilterReadingLines(labels.Labels) bool { return false }

func (f readingLinesFilter) LineFilterForStream(labels.Labels) func([]byte) bool { return nil }

func (f readingLinesFilter) RequiredLabelNames() []string {
	return []string{constants.AggregatedMetricLabel}
}

func (f readingLinesFilter) PushableLabelMatchers() []*labels.Matcher { return nil }

// Test_ChunkFilter_ReadingLines tests that only the paths that read log lines use
// ShouldFilterReadingLines, and that every other path uses ShouldFilter.
func Test_ChunkFilter_ReadingLines(t *testing.T) {
	const selector = `{service_name="svc"}`
	instance := instanceWithStreams(t, []logproto.Stream{{
		Labels:  `{__aggregated_metric__="svc", service_name="svc"}`,
		Entries: []logproto.Entry{{Timestamp: time.Unix(0, 1e6), Line: `count=1`}},
	}})
	instance.chunkFilter = readingLinesFilter{}
	ctx := user.InjectOrgID(context.Background(), "test-user")
	start, end := time.Unix(0, 0), time.Unix(1, 0)

	t.Run("query reads the stream", func(t *testing.T) {
		it, err := instance.Query(ctx, logql.SelectLogParams{QueryRequest: &logproto.QueryRequest{
			Selector:  selector,
			Limit:     10,
			Start:     start,
			End:       end,
			Direction: logproto.FORWARD,
			Plan:      testutil.MustPlan(selector),
		}})
		require.NoError(t, err)
		defer it.Close()
		require.True(t, it.Next(), "expected the aggregated metric stream")
	})

	t.Run("sample query reads the stream", func(t *testing.T) {
		query := `count_over_time(` + selector + `[1m])`
		it, err := instance.QuerySample(ctx, logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
			Selector: query,
			Start:    start,
			End:      end,
			Plan:     testutil.MustPlan(query),
		}})
		require.NoError(t, err)
		defer it.Close()
		require.True(t, it.Next(), "expected the aggregated metric stream")
	})

	matchers, err := syntax.ParseMatchers(selector, true)
	require.NoError(t, err)

	t.Run("series filters the stream", func(t *testing.T) {
		resp, err := instance.Series(ctx, &logproto.SeriesRequest{Start: start, End: end, Groups: []string{selector}})
		require.NoError(t, err)
		require.Empty(t, resp.Series)
	})

	t.Run("label values filter the stream", func(t *testing.T) {
		resp, err := instance.Label(ctx, &logproto.LabelRequest{Name: "service_name", Values: true, Start: &start, End: &end}, matchers...)
		require.NoError(t, err)
		require.Empty(t, resp.Values)
	})

	t.Run("stats filter the stream", func(t *testing.T) {
		resp, err := instance.GetStats(ctx, &logproto.IndexStatsRequest{From: 0, Through: 1000, Matchers: selector})
		require.NoError(t, err)
		require.Zero(t, resp.Streams)
	})

	t.Run("volume filters the stream", func(t *testing.T) {
		resp, err := instance.GetVolume(ctx, &logproto.VolumeRequest{From: 0, Through: 1000, Matchers: selector, Limit: 5, AggregateBy: seriesvolume.Series})
		require.NoError(t, err)
		require.Empty(t, resp.Volumes)
	})
}

// lineCheckingFilter lets every stream through and, like labelaccess.ChunkFilterer under a
// negative policy, checks the lines of aggregated metric streams: it drops those that carry
// namespace=out.
type lineCheckingFilter struct{}

func (f lineCheckingFilter) ForRequest(_ context.Context) chunk.Filterer { return f }

func (f lineCheckingFilter) ShouldFilter(labels.Labels) bool { return false }

func (f lineCheckingFilter) ShouldFilterReadingLines(labels.Labels) bool { return false }

func (f lineCheckingFilter) RequiredLabelNames() []string { return nil }

func (f lineCheckingFilter) PushableLabelMatchers() []*labels.Matcher { return nil }

func (f lineCheckingFilter) LineFilterForStream(lbs labels.Labels) func([]byte) bool {
	if lbs.Get(constants.AggregatedMetricLabel) == "" {
		return nil
	}
	return func(line []byte) bool { return strings.Contains(string(line), "namespace=out") }
}

// Test_ChunkFilter_LineFilter tests that queries apply the chunk filter's per-line checks,
// even when the request disables the pipeline wrappers.
func Test_ChunkFilter_LineFilter(t *testing.T) {
	const selector = `{service_name="svc"}`
	instance := instanceWithStreams(t, []logproto.Stream{{
		Labels: `{__aggregated_metric__="svc", service_name="svc"}`,
		Entries: []logproto.Entry{
			{Timestamp: time.Unix(0, 1e6), Line: `ts=1 bytes=1B count=1 namespace=in`},
			{Timestamp: time.Unix(0, 2e6), Line: `ts=2 bytes=1B count=1 namespace=out`},
			{Timestamp: time.Unix(0, 3e6), Line: `ts=3 bytes=1B count=1 namespace=in`},
		},
	}})
	instance.chunkFilter = lineCheckingFilter{}
	instance.pipelineWrapper = &testPipelineWrapper{pipeline: newMockPipeline()}
	instance.extractorWrapper = &testExtractorWrapper{extractor: newMockExtractor()}
	start, end := time.Unix(0, 0), time.Unix(1, 0)

	for _, disableWrappers := range []bool{false, true} {
		ctx := user.InjectOrgID(context.Background(), "test-user")
		if disableWrappers {
			ctx = httpreq.InjectHeader(ctx, httpreq.LokiDisablePipelineWrappersHeader, "true")
		}

		t.Run(fmt.Sprintf("query, wrappers disabled=%v", disableWrappers), func(t *testing.T) {
			it, err := instance.Query(ctx, logql.SelectLogParams{QueryRequest: &logproto.QueryRequest{
				Selector:  selector,
				Limit:     10,
				Start:     start,
				End:       end,
				Direction: logproto.FORWARD,
				Plan:      testutil.MustPlan(selector),
			}})
			require.NoError(t, err)
			defer it.Close()

			var lines []string
			for it.Next() {
				lines = append(lines, it.At().Line)
			}
			require.NoError(t, it.Err())
			require.Equal(t, []string{`ts=1 bytes=1B count=1 namespace=in`, `ts=3 bytes=1B count=1 namespace=in`}, lines)
		})

		t.Run(fmt.Sprintf("sample query, wrappers disabled=%v", disableWrappers), func(t *testing.T) {
			query := `count_over_time(` + selector + `[1m])`
			it, err := instance.QuerySample(ctx, logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
				Selector: query,
				Start:    start,
				End:      end,
				Plan:     testutil.MustPlan(query),
			}})
			require.NoError(t, err)
			defer it.Close()

			var timestamps []int64
			for it.Next() {
				timestamps = append(timestamps, it.At().Timestamp)
			}
			require.NoError(t, it.Err())
			require.Equal(t, []int64{1e6, 3e6}, timestamps)
		})
	}
}

func Test_PipelineWrapper(t *testing.T) {
	instance := defaultInstance(t)

	wrapper := &testPipelineWrapper{
		pipeline: newMockPipeline(),
	}
	instance.pipelineWrapper = wrapper

	ctx := user.InjectOrgID(context.Background(), "test-user")

	_, err := tenant.TenantID(ctx)
	require.NoError(t, err)

	it, err := instance.Query(ctx,
		logql.SelectLogParams{
			QueryRequest: &logproto.QueryRequest{
				Selector:  `{job="3"}`,
				Limit:     uint32(2),
				Start:     time.Unix(0, 0),
				End:       time.Unix(0, 100000000),
				Direction: logproto.BACKWARD,
				Shards:    []string{astmapper.ShardAnnotation{Shard: 0, Of: 2}.String()},
				Plan:      testutil.MustPlan(`{job="3"}`),
			},
		},
	)
	require.NoError(t, err)
	defer it.Close()

	for it.Next() {
		// Consume the iterator
		require.NoError(t, it.Err())
	}

	require.Equal(t, "test-user", wrapper.tenant)
	require.Equal(t, `{job="3"}`, wrapper.query)
	require.Equal(t, 10, wrapper.pipeline.sp.called) // we've passed every log line through the wrapper
}

func Test_PipelineWrapper_disabled(t *testing.T) {
	instance := defaultInstance(t)

	wrapper := &testPipelineWrapper{
		pipeline: newMockPipeline(),
	}
	instance.pipelineWrapper = wrapper

	ctx := user.InjectOrgID(context.Background(), "test-user")
	ctx = httpreq.InjectHeader(ctx, httpreq.LokiDisablePipelineWrappersHeader, "true")
	_, err := tenant.TenantID(ctx)
	require.NoError(t, err)

	it, err := instance.Query(ctx,
		logql.SelectLogParams{
			QueryRequest: &logproto.QueryRequest{
				Selector:  `{job="3"}`,
				Limit:     uint32(2),
				Start:     time.Unix(0, 0),
				End:       time.Unix(0, 100000000),
				Direction: logproto.BACKWARD,
				Shards:    []string{astmapper.ShardAnnotation{Shard: 0, Of: 2}.String()},
				Plan:      testutil.MustPlan(`{job="3"}`),
			},
		},
	)
	require.NoError(t, err)
	defer it.Close()

	for it.Next() {
		// Consume the iterator
		require.NoError(t, it.Err())
	}

	require.Equal(t, "", wrapper.tenant)
	require.Equal(t, ``, wrapper.query)
	require.Equal(t, 0, wrapper.pipeline.sp.called) // we've passed every log line through the wrapper
}

type testPipelineWrapper struct {
	query    string
	tenant   string
	pipeline *mockPipeline
}

func (t *testPipelineWrapper) Wrap(_ context.Context, pipeline log.Pipeline, query, tenant string) log.Pipeline {
	t.tenant = tenant
	t.query = query
	t.pipeline.wrappedExtractor = pipeline
	return t.pipeline
}

func newMockPipeline() *mockPipeline {
	return &mockPipeline{
		sp: &mockStreamPipeline{},
	}
}

type mockPipeline struct {
	wrappedExtractor log.Pipeline
	sp               *mockStreamPipeline
}

func (p *mockPipeline) ForStream(l labels.Labels) log.StreamPipeline {
	sp := p.wrappedExtractor.ForStream(l)
	p.sp.wrappedSP = sp
	return p.sp
}

func (p *mockPipeline) Reset() {}

// A stub always returns the same data
type mockStreamPipeline struct {
	wrappedSP log.StreamPipeline
	called    int
}

func (p *mockStreamPipeline) ReferencedStructuredMetadata() bool {
	return false
}

func (p *mockStreamPipeline) LineFilter() func(line []byte) bool { return p.wrappedSP.LineFilter() }

func (p *mockStreamPipeline) BaseLabels() log.LabelsResult {
	return p.wrappedSP.BaseLabels()
}

func (p *mockStreamPipeline) Process(ts int64, line log.UnsafeBytes, lbs log.UnsafeLabels) (log.UnsafeBytes, log.LabelsResult, bool) {
	p.called++
	return p.wrappedSP.Process(ts, line, lbs)
}

func (p *mockStreamPipeline) ProcessString(ts int64, line string, lbs log.UnsafeLabels) (string, log.LabelsResult, bool) {
	p.called++
	return p.wrappedSP.ProcessString(ts, line, lbs)
}

func Test_ExtractorWrapper(t *testing.T) {
	instance := defaultInstance(t)

	wrapper := &testExtractorWrapper{
		extractor: newMockExtractor(),
	}
	instance.extractorWrapper = wrapper

	t.Run("single extractor samples", func(t *testing.T) {
		ctx := user.InjectOrgID(context.Background(), "test-user")
		it, err := instance.QuerySample(ctx,
			logql.SelectSampleParams{
				SampleQueryRequest: &logproto.SampleQueryRequest{
					Selector: `sum(count_over_time({job="3"}[1m]))`,
					Start:    time.Unix(0, 0),
					End:      time.Unix(0, 100000000),
					Shards:   []string{astmapper.ShardAnnotation{Shard: 0, Of: 2}.String()},
					Plan:     testutil.MustPlan(`sum(count_over_time({job="3"}[1m]))`),
				},
			},
		)
		require.NoError(t, err)
		defer it.Close()

		for it.Next() {
			// Consume the iterator
			require.NoError(t, it.Err())
		}

		require.Equal(t, `sum(count_over_time({job="3"}[1m]))`, wrapper.query)
		require.Equal(
			t,
			10,
			wrapper.extractor.sp.called,
		) // we've passed every log line through the wrapper
	})
}

func Test_ExtractorWrapper_disabled(t *testing.T) {
	instance := defaultInstance(t)

	wrapper := &testExtractorWrapper{
		extractor: newMockExtractor(),
	}
	instance.extractorWrapper = wrapper

	t.Run("single extractor samples", func(t *testing.T) {
		ctx := user.InjectOrgID(context.Background(), "test-user")
		ctx = httpreq.InjectHeader(ctx, httpreq.LokiDisablePipelineWrappersHeader, "true")
		it, err := instance.QuerySample(ctx,
			logql.SelectSampleParams{
				SampleQueryRequest: &logproto.SampleQueryRequest{
					Selector: `sum(count_over_time({job="3"}[1m]))`,
					Start:    time.Unix(0, 0),
					End:      time.Unix(0, 100000000),
					Shards:   []string{astmapper.ShardAnnotation{Shard: 0, Of: 2}.String()},
					Plan:     testutil.MustPlan(`sum(count_over_time({job="3"}[1m]))`),
				},
			},
		)
		require.NoError(t, err)
		defer it.Close()

		for it.Next() {
			// Consume the iterator
			require.NoError(t, it.Err())
		}

		require.Equal(t, ``, wrapper.query)
		require.Equal(t, 0, wrapper.extractor.sp.called) // we've passed every log line through the wrapper
	})
}

type testExtractorWrapper struct {
	query     string
	tenant    string
	extractor *mockExtractor
}

func (t *testExtractorWrapper) Wrap(_ context.Context, extractor log.SampleExtractor, query, tenant string) log.SampleExtractor {
	t.tenant = tenant
	t.query = query
	t.extractor.wrappedExtractor = extractor
	return t.extractor
}

func newMockExtractor() *mockExtractor {
	return &mockExtractor{
		sp: &mockStreamExtractor{},
	}
}

type mockExtractor struct {
	wrappedExtractor log.SampleExtractor
	sp               *mockStreamExtractor
}

func (p *mockExtractor) ForStream(l labels.Labels) log.StreamSampleExtractor {
	sp := p.wrappedExtractor.ForStream(l)
	p.sp.wrappedSP = sp
	return p.sp
}

func (p *mockExtractor) Reset() {}

// A stub always returns the same data
type mockStreamExtractor struct {
	wrappedSP log.StreamSampleExtractor
	called    int
}

func (p *mockStreamExtractor) ReferencedStructuredMetadata() bool {
	return false
}

func (p *mockStreamExtractor) LineFilter() func(line []byte) bool { return p.wrappedSP.LineFilter() }

func (p *mockStreamExtractor) BaseLabels() log.LabelsResult {
	return p.wrappedSP.BaseLabels()
}

func (p *mockStreamExtractor) Process(ts int64, line log.UnsafeBytes, lbs log.UnsafeLabels) (log.ExtractedSample, bool) {
	p.called++
	return p.wrappedSP.Process(ts, line, lbs)
}

func (p *mockStreamExtractor) ProcessString(ts int64, line string, lbs log.UnsafeLabels) (log.ExtractedSample, bool) {
	p.called++
	return p.wrappedSP.ProcessString(ts, line, lbs)
}

func Test_QueryWithDelete(t *testing.T) {
	instance := defaultInstance(t)

	it, err := instance.Query(context.TODO(),
		logql.SelectLogParams{
			QueryRequest: &logproto.QueryRequest{
				Selector:  `{job="3"}`,
				Limit:     uint32(2),
				Start:     time.Unix(0, 0),
				End:       time.Unix(0, 100000000),
				Direction: logproto.BACKWARD,
				Deletes: []*logproto.Delete{
					{
						Selector: `{log_stream="worker"}`,
						Start:    0,
						End:      10 * 1e6,
					},
					{
						Selector: `{log_stream="dispatcher"}`,
						Start:    0,
						End:      5 * 1e6,
					},
					{
						Selector: `{log_stream="dispatcher"} |= "9"`,
						Start:    0,
						End:      10 * 1e6,
					},
				},
				Plan: testutil.MustPlan(`{job="3"}`),
			},
		},
	)
	require.NoError(t, err)
	defer it.Close()

	var logs []string
	for it.Next() {
		logs = append(logs, it.At().Line)
	}

	require.Equal(t, logs, []string{`msg="dispatcher_7"`})
}

func Test_QuerySampleWithDelete(t *testing.T) {
	instance := defaultInstance(t)

	it, err := instance.QuerySample(context.TODO(),
		logql.SelectSampleParams{
			SampleQueryRequest: &logproto.SampleQueryRequest{
				Selector: `count_over_time({job="3"}[5m])`,
				Start:    time.Unix(0, 0),
				End:      time.Unix(0, 110000000),
				Deletes: []*logproto.Delete{
					{
						Selector: `{log_stream="worker"}`,
						Start:    0,
						End:      10 * 1e6,
					},
					{
						Selector: `{log_stream="dispatcher"}`,
						Start:    0,
						End:      5 * 1e6,
					},
					{
						Selector: `{log_stream="dispatcher"} |= "9"`,
						Start:    0,
						End:      10 * 1e6,
					},
				},
				Plan: testutil.MustPlan(`count_over_time({job="3"}[5m])`),
			},
		},
	)
	require.NoError(t, err)
	defer it.Close()

	var samples []float64
	for it.Next() {
		samples = append(samples, it.At().Value)
	}

	require.Equal(t, samples, []float64{1.})
}

func TestInstance_QuerySample_ShouldHonorSampleOrder(t *testing.T) {
	// defaultInstance holds two streams, worker and dispatcher, whose entries interleave in time.
	// So timestamp-first and stream-first produce genuinely different orders.
	instance := defaultInstance(t)
	start, end := time.Unix(0, 0), time.Unix(0, 10*1e6)

	workerHash, dispatcherHash := defaultInstanceWorkerHash, defaultInstanceDispatcherHash

	const query = `count_over_time({job="3"}[5m])`
	byTimestamp := querySampleAt(t, instance, query, logproto.SAMPLE_ORDER_BY_TIMESTAMP, start, end)
	byStream := querySampleAt(t, instance, query, logproto.SAMPLE_ORDER_BY_STREAM, start, end)

	t.Run("both orders return the same samples", func(t *testing.T) {
		// Compare labels and timestamps only. The two orders are free to report a different
		// stream hash for the same sample, which is the whole point of the stream-first tag.
		points := func(samples []receivedSample) [][2]any {
			out := make([][2]any, 0, len(samples))
			for _, s := range samples {
				out = append(out, [2]any{s.labels, s.tsNanos})
			}
			return out
		}

		require.Len(t, byTimestamp, 10)
		require.ElementsMatch(t, points(byTimestamp), points(byStream))
	})

	t.Run("timestamp-first order returns samples in global timestamp order", func(t *testing.T) {
		for i := 1; i < len(byTimestamp); i++ {
			require.LessOrEqual(t, byTimestamp[i-1].tsNanos, byTimestamp[i].tsNanos)
		}
	})

	t.Run("stream-first order groups each stream contiguously by its stable label hash", func(t *testing.T) {
		// The hashes must be labels.StableHash of the raw stream labels: the same identity the
		// TSDB index gives the store's chunks, so ingester and store align on the merge.
		require.Equal(t, map[uint64]struct{}{workerHash: {}, dispatcherHash: {}}, assertStreamFirstOrder(t, byStream))
	})

	t.Run("a grouping query keeps distinct streams on distinct hashes", func(t *testing.T) {
		// `sum by (job)` pushes the grouping into the extractor, reducing both streams to
		// {job="3"}. They become label-identical, so only the stable hash keeps them apart.
		got := querySampleAt(t, instance, `sum by (job) (count_over_time({job="3"}[5m]))`, logproto.SAMPLE_ORDER_BY_STREAM, start, end)
		require.Len(t, got, 10, "no sample dropped")

		labelSets := map[string]struct{}{}
		for _, s := range got {
			labelSets[s.labels] = struct{}{}
		}
		require.Len(t, labelSets, 1, "the grouping must collapse both streams onto identical labels")
		require.Equal(t, map[uint64]struct{}{workerHash: {}, dispatcherHash: {}}, assertStreamFirstOrder(t, got))
	})

	t.Run("an unknown order is rejected", func(t *testing.T) {
		_, err := instance.QuerySample(t.Context(), logql.SelectSampleParams{
			SampleQueryRequest: &logproto.SampleQueryRequest{
				Selector: query,
				Start:    start,
				End:      end,
				Plan:     testutil.MustPlan(query),
				Order:    logproto.SampleOrder(99),
			},
		})
		require.ErrorContains(t, err, "unknown sample order")
	})
}

func TestCombineByStreamFirst(t *testing.T) {
	// A series whose own StreamHash disagrees with the hash the stream was collected under. The
	// output must report the collected hash, whatever the wrapped iterator says.
	newTestSampleStream := func(hash uint64, reportedHash uint64, samples ...logproto.Sample) sampleStream {
		return sampleStream{
			it:         iter.NewSeriesIterator(logproto.Series{Labels: `{}`, StreamHash: reportedHash, Samples: samples}),
			streamHash: hash,
		}
	}
	sample := func(ts int64) logproto.Sample {
		return logproto.Sample{Timestamp: ts, Hash: uint64(ts), Value: 1}
	}
	collect := func(t *testing.T, it iter.SampleIterator) []receivedSample {
		t.Helper()

		var got []receivedSample
		for it.Next() {
			got = append(got, receivedSample{labels: it.Labels(), streamHash: it.StreamHash(), tsNanos: it.At().Timestamp})
		}
		require.NoError(t, it.Err())
		require.NoError(t, it.Close())

		return got
	}

	t.Run("should order the runs by ascending stream hash, whatever order the streams arrive in", func(t *testing.T) {
		got := collect(t, combineByStreamFirst([]sampleStream{
			newTestSampleStream(30, 30, sample(1)),
			newTestSampleStream(10, 10, sample(2)),
			newTestSampleStream(20, 20, sample(3)),
		}))

		require.Equal(t, []receivedSample{
			{labels: `{}`, streamHash: 10, tsNanos: 2},
			{labels: `{}`, streamHash: 20, tsNanos: 3},
			{labels: `{}`, streamHash: 30, tsNanos: 1},
		}, got)
	})

	t.Run("should report the collected hash, not the wrapped iterator's own", func(t *testing.T) {
		got := collect(t, combineByStreamFirst([]sampleStream{
			newTestSampleStream(42, 999, sample(1), sample(2)),
		}))

		require.Equal(t, []receivedSample{
			{labels: `{}`, streamHash: 42, tsNanos: 1},
			{labels: `{}`, streamHash: 42, tsNanos: 2},
		}, got)
	})

	t.Run("should interleave streams that share a hash by timestamp", func(t *testing.T) {
		got := collect(t, combineByStreamFirst([]sampleStream{
			newTestSampleStream(10, 10, sample(1), sample(3)),
			newTestSampleStream(10, 10, sample(2), sample(4)),
			newTestSampleStream(20, 20, sample(5)),
		}))

		require.Equal(t, []receivedSample{
			{labels: `{}`, streamHash: 10, tsNanos: 1},
			{labels: `{}`, streamHash: 10, tsNanos: 2},
			{labels: `{}`, streamHash: 10, tsNanos: 3},
			{labels: `{}`, streamHash: 10, tsNanos: 4},
			{labels: `{}`, streamHash: 20, tsNanos: 5},
		}, got)
	})

	t.Run("should keep every sample of two streams that share a hash and a timestamp", func(t *testing.T) {
		got := collect(t, combineByStreamFirst([]sampleStream{
			newTestSampleStream(10, 10, sample(1)),
			newTestSampleStream(10, 10, sample(1)),
		}))

		require.Len(t, got, 2, "a sort must not deduplicate, unlike a merge")
	})

	t.Run("should return an empty iterator when no stream matches", func(t *testing.T) {
		it := combineByStreamFirst(nil)

		// The accessors must be safe before the first Next, which is what the empty case buys:
		// a concatenation over no iterators dereferences a nil current iterator instead.
		require.Zero(t, it.At())
		require.Empty(t, it.Labels())
		require.Zero(t, it.StreamHash())
		require.Empty(t, collect(t, it))
	})
}

func TestInstance_QuerySample_WithStreamFirstOrder(t *testing.T) {
	t.Run("should keep a stream in one contiguous run when its output labels change from sample to sample", func(t *testing.T) {
		entries := make([]logproto.Entry, 0, 6)
		for i := 0; i < 6; i++ {
			entries = append(entries, logproto.Entry{
				Timestamp:          time.Unix(0, int64(i)*1e6),
				Line:               fmt.Sprintf("line-%d", i),
				StructuredMetadata: []logproto.LabelAdapter{{Name: "level", Value: []string{"info", "warn"}[i%2]}},
			})
		}
		instance := instanceWithStreams(t, []logproto.Stream{{Labels: `{job="varying"}`, Entries: entries}})

		const query = `sum by (level) (count_over_time({job="varying"}[5m]))`
		got := querySampleAt(t, instance, query, logproto.SAMPLE_ORDER_BY_STREAM, time.Unix(0, 0), time.Unix(0, 10*1e6))
		require.Len(t, got, 6)

		labelSets := map[string]struct{}{}
		for _, s := range got {
			labelSets[s.labels] = struct{}{}
		}
		require.Len(t, labelSets, 2, "the output labels must really vary within the stream")

		hash := labels.StableHash(labels.FromStrings("job", "varying"))
		require.Equal(t, map[uint64]struct{}{hash: {}}, assertStreamFirstOrder(t, got))
	})

	t.Run("should exclude __name__ from the stream hash, because every chunk store path drops it before hashing", func(t *testing.T) {
		streamLabels := labels.FromStrings("__name__", "boom", "job", "named")
		instance := instanceWithStreams(t, []logproto.Stream{{
			Labels:  streamLabels.String(),
			Entries: []logproto.Entry{{Timestamp: time.Unix(0, 1*1e6), Line: "line"}},
		}})

		withoutNameLabel, _ := streamLabels.HashWithoutLabels(nil)
		require.NotEqual(t, labels.StableHash(streamLabels), withoutNameLabel,
			"the fixture must make the two hashes differ, or it proves nothing")

		const query = `count_over_time({job="named"}[5m])`
		got := querySampleAt(t, instance, query, logproto.SAMPLE_ORDER_BY_STREAM, time.Unix(0, 0), time.Unix(0, 10*1e6))

		require.Len(t, got, 1)
		require.Equal(t, withoutNameLabel, got[0].streamHash)
	})

	t.Run("given two streams whose labels collide on the stream hash", func(t *testing.T) {
		const podA, podB = "39ae2fcfd732c147", "f35246e8ca75a99b"
		collide := func(pod string) labels.Labels {
			return labels.FromStrings("cluster", "prod", "namespace", "team", "pod", pod)
		}

		collideHash := labels.StableHash(collide(podA))
		require.Equalf(t, collideHash, labels.StableHash(collide(podB)),
			"the collision fixture no longer collides on StableHash, regenerate it")

		// These labels carry no __name__, so HashWithoutLabels equals StableHash. collideHash is
		// therefore the stream hash both streams report. Their raw fingerprints collide too, so
		// the mapper must remap one to keep the two streams distinct.
		rawA, _ := collide(podA).HashWithoutLabels(nil)
		require.Equal(t, collideHash, rawA, "without __name__, HashWithoutLabels must equal StableHash")

		instance := instanceWithStreams(t, []logproto.Stream{
			{Labels: collide(podA).String(), Entries: []logproto.Entry{
				{Timestamp: time.Unix(0, 1*1e6), Line: "a-1"},
				{Timestamp: time.Unix(0, 3*1e6), Line: "a-3"},
			}},
			{Labels: collide(podB).String(), Entries: []logproto.Entry{
				{Timestamp: time.Unix(0, 2*1e6), Line: "b-2"},
				{Timestamp: time.Unix(0, 4*1e6), Line: "b-4"},
			}},
		})

		t.Run("should keep them as two distinct in-memory streams", func(t *testing.T) {
			fps := map[string]uint64{}
			require.NoError(t, instance.streams.ForEach(func(s *stream) (bool, error) {
				require.Equalf(t, collideHash, s.labelHash, "collision stream %s must expose the shared StableHash", s.labels)
				fps[s.labels.String()] = uint64(s.fp)
				return true, nil
			}))
			require.Len(t, fps, 2, "the two colliding streams must stay distinct")

			fpA, fpB := fps[collide(podA).String()], fps[collide(podB).String()]
			require.NotEqual(t, fpA, fpB)
			// Exactly one keeps the raw colliding fp; the other is remapped into the reserved fp
			// space. That proves the mapper resolved a real collision, rather than the two streams
			// happening to differ.
			require.True(t, (fpA <= maxMappedFP) != (fpB <= maxMappedFP),
				"exactly one colliding stream must be remapped into the reserved fp space")
		})

		t.Run("should return them interleaved into one timestamp-ordered run", func(t *testing.T) {
			const query = `count_over_time({cluster="prod"}[5m])`
			got := querySampleAt(t, instance, query, logproto.SAMPLE_ORDER_BY_STREAM, time.Unix(0, 0), time.Unix(0, 10*1e6))

			require.Equal(t, []receivedSample{
				{labels: collide(podA).String(), streamHash: collideHash, tsNanos: 1 * 1e6},
				{labels: collide(podB).String(), streamHash: collideHash, tsNanos: 2 * 1e6},
				{labels: collide(podA).String(), streamHash: collideHash, tsNanos: 3 * 1e6},
				{labels: collide(podB).String(), streamHash: collideHash, tsNanos: 4 * 1e6},
			}, got)
			require.Equal(t, map[uint64]struct{}{collideHash: {}}, assertStreamFirstOrder(t, got))
		})
	})
}

// Test_QuerySampleWithoutExtractor covers sample expressions that produce samples
// without reading logs. Their Extractor() is nil, so querying them must yield an
// empty iterator rather than dereferencing it. The query plan arrives over gRPC
// and decodes into any syntax.SampleExpr, so the ingester cannot rely on its
// callers to keep these out.
func Test_QuerySampleWithoutExtractor(t *testing.T) {
	for _, query := range []string{`vector(0)`, `1 + 1`} {
		t.Run(query, func(t *testing.T) {
			for _, deletes := range [][]*logproto.Delete{
				nil,
				// A delete makes SetupExtractor wrap the extractor, which would hide a
				// nil behind a non-nil wrapper.
				{{Selector: `{log_stream="worker"}`, Start: 0, End: 10 * 1e6}},
			} {
				instance := defaultInstance(t)

				it, err := instance.QuerySample(context.TODO(),
					logql.SelectSampleParams{
						SampleQueryRequest: &logproto.SampleQueryRequest{
							Selector: query,
							Start:    time.Unix(0, 0),
							End:      time.Unix(0, 110000000),
							Deletes:  deletes,
							Plan:     testutil.MustPlan(query),
						},
					},
				)
				require.NoError(t, err)
				require.NotNil(t, it)
				defer it.Close()

				require.False(t, it.Next())
				require.NoError(t, it.Err())
			}
		})
	}
}

type fakeLimits struct {
	limits map[string]*validation.Limits
}

func (f fakeLimits) TenantLimits(userID string) *validation.Limits {
	limits, ok := f.limits[userID]
	if !ok {
		return nil
	}

	return limits
}

func (f fakeLimits) AllByUserID() map[string]*validation.Limits {
	return f.limits
}

func TestStreamShardingUsage(t *testing.T) {
	setupCustomTenantLimit := func(perStreamLimit string) *validation.Limits {
		shardStreamsCfg := shardstreams.Config{Enabled: true, LoggingEnabled: true}
		shardStreamsCfg.DesiredRate.Set("6MB") //nolint:errcheck

		customTenantLimits := &validation.Limits{}
		flagext.DefaultValues(customTenantLimits)

		customTenantLimits.PerStreamRateLimit.Set(perStreamLimit)      //nolint:errcheck
		customTenantLimits.PerStreamRateLimitBurst.Set(perStreamLimit) //nolint:errcheck
		customTenantLimits.ShardStreams = shardStreamsCfg

		return customTenantLimits
	}

	customTenant1 := "my-org1"
	customTenant2 := "my-org2"

	limitsDefinition := &fakeLimits{
		limits: make(map[string]*validation.Limits),
	}
	// testing with 1 because although 1 is enough to accept at least the
	// first line entry, because per-stream sharding is enabled,
	// all entries are rejected if one of them isn't to be accepted.
	limitsDefinition.limits[customTenant1] = setupCustomTenantLimit("1")
	limitsDefinition.limits[customTenant2] = setupCustomTenantLimit("4")

	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), limitsDefinition)
	require.NoError(t, err)

	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})

	defaultShardStreamsCfg := limiter.limits.ShardStreams("fake")
	tenantShardStreamsCfg := limiter.limits.ShardStreams(customTenant1)

	tenantsRetention := retention.NewTenantsRetention(limits)

	t.Run("test default configuration", func(t *testing.T) {
		require.Equal(t, true, defaultShardStreamsCfg.Enabled)
		require.Equal(t, "1536KB", defaultShardStreamsCfg.DesiredRate.String())
		require.Equal(t, false, defaultShardStreamsCfg.LoggingEnabled)
	})

	t.Run("test configuration being applied", func(t *testing.T) {
		require.Equal(t, true, tenantShardStreamsCfg.Enabled)
		require.Equal(t, "6MB", tenantShardStreamsCfg.DesiredRate.String())
		require.Equal(t, true, tenantShardStreamsCfg.LoggingEnabled)
	})

	t.Run("invalid push returns error", func(t *testing.T) {
		tracker := &mockUsageTracker{}

		i, _ := newInstance(&Config{IndexShards: 1, OwnedStreamsCheckInterval: 1 * time.Second}, defaultPeriodConfigs, customTenant1, limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, tracker, tenantsRetention)
		ctx := context.Background()

		err = i.Push(ctx, &logproto.PushRequest{
			Streams: []logproto.Stream{
				{
					Labels: `{cpu="10",endpoint="https",instance="10.253.57.87:9100",job="node-exporter",mode="idle",namespace="observability",pod="node-exporter-l454v",service="node-exporter"}`,
					Entries: []logproto.Entry{
						{Timestamp: time.Now(), Line: "1"},
						{Timestamp: time.Now(), Line: "2"},
						{Timestamp: time.Now(), Line: "3"},
					},
				},
			},
		})
		require.Error(t, err)
		require.Equal(t, 3.0, tracker.discardedBytes)
	})

	t.Run("valid push returns no error", func(t *testing.T) {
		tenantsRetention := retention.NewTenantsRetention(limits)
		i, _ := newInstance(&Config{IndexShards: 1, OwnedStreamsCheckInterval: 1 * time.Second}, defaultPeriodConfigs, customTenant2, limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
		ctx := context.Background()

		err = i.Push(ctx, &logproto.PushRequest{
			Streams: []logproto.Stream{
				{
					Labels: `{myotherlabel="myothervalue"}`,
					Entries: []logproto.Entry{
						{Timestamp: time.Now(), Line: "1"},
						{Timestamp: time.Now(), Line: "2"},
						{Timestamp: time.Now(), Line: "3"},
					},
				},
			},
		})
		require.NoError(t, err)
	})
}

func TestInstance_Volume(t *testing.T) {
	prepareInstance := func(t *testing.T) *instance {
		instance := defaultInstance(t)
		err := instance.Push(context.TODO(), &logproto.PushRequest{
			Streams: []logproto.Stream{
				{
					Labels: `{fizz="buzz", host="other"}`,
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(0, 1e6), Line: `msg="other"`},
					},
				},
				{
					Labels: `{foo="bar", host="other", log_stream="worker"}`,
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(0, 1e6), Line: `msg="other worker"`},
					},
				},
			},
		})
		require.NoError(t, err)
		return instance
	}

	t.Run("aggregate by series", func(t *testing.T) {
		t.Run("no matchers", func(t *testing.T) {
			instance := prepareInstance(t)

			volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
				From:        0,
				Through:     1.1 * 1e3, //milliseconds
				Matchers:    "{}",
				Limit:       5,
				AggregateBy: seriesvolume.Series,
			})
			require.NoError(t, err)

			require.Equal(t, []logproto.Volume{
				{Name: `{host="agent", job="3", log_stream="dispatcher"}`, Volume: 90},
				{Name: `{host="agent", job="3", log_stream="worker"}`, Volume: 70},
				{Name: `{foo="bar", host="other", log_stream="worker"}`, Volume: 18},
				{Name: `{fizz="buzz", host="other"}`, Volume: 11},
			}, volumes.Volumes)
		})

		t.Run("with matchers", func(t *testing.T) {
			instance := prepareInstance(t)
			volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
				From:        0,
				Through:     1.1 * 1e3, //milliseconds
				Matchers:    `{log_stream="dispatcher"}`,
				Limit:       5,
				AggregateBy: seriesvolume.Series,
			})
			require.NoError(t, err)

			require.Equal(t, []logproto.Volume{
				{Name: `{log_stream="dispatcher"}`, Volume: 90},
			}, volumes.Volumes)
		})

		t.Run("excludes streams outside of time bounds", func(t *testing.T) {
			instance := prepareInstance(t)
			volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
				From:        5,
				Through:     1.1 * 1e3, //milliseconds
				Matchers:    "{}",
				Limit:       5,
				AggregateBy: seriesvolume.Series,
			})
			require.NoError(t, err)

			require.Equal(t, []logproto.Volume{
				{Name: `{host="agent", job="3", log_stream="dispatcher"}`, Volume: 45},
				{Name: `{host="agent", job="3", log_stream="worker"}`, Volume: 26},
			}, volumes.Volumes)
		})

		t.Run("enforces the limit", func(t *testing.T) {
			instance := prepareInstance(t)
			volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
				From:        0,
				Through:     11000,
				Matchers:    "{}",
				Limit:       1,
				AggregateBy: seriesvolume.Series,
			})
			require.NoError(t, err)

			require.Equal(t, []logproto.Volume{
				{Name: `{host="agent", job="3", log_stream="dispatcher"}`, Volume: 90},
			}, volumes.Volumes)
		})

		t.Run("with targetLabels", func(t *testing.T) {
			t.Run("all targetLabels are added to matchers", func(t *testing.T) {
				instance := prepareInstance(t)
				volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
					From:         0,
					Through:      1.1 * 1e3, //milliseconds
					Matchers:     `{}`,
					Limit:        5,
					TargetLabels: []string{"log_stream"},
					AggregateBy:  seriesvolume.Series,
				})
				require.NoError(t, err)

				require.Equal(t, []logproto.Volume{
					{Name: `{log_stream="dispatcher"}`, Volume: 90},
					{Name: `{log_stream="worker"}`, Volume: 88},
				}, volumes.Volumes)
			})

			t.Run("with a specific equals matcher", func(t *testing.T) {
				instance := prepareInstance(t)
				volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
					From:         0,
					Through:      1.1 * 1e3, //milliseconds
					Matchers:     `{log_stream="dispatcher"}`,
					Limit:        5,
					TargetLabels: []string{"host"},
					AggregateBy:  seriesvolume.Series,
				})
				require.NoError(t, err)

				require.Equal(t, []logproto.Volume{
					{Name: `{host="agent"}`, Volume: 90},
				}, volumes.Volumes)
			})

			t.Run("with a specific regexp matcher", func(t *testing.T) {
				instance := prepareInstance(t)
				volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
					From:         0,
					Through:      1.1 * 1e3, //milliseconds
					Matchers:     `{log_stream=~".+"}`,
					Limit:        5,
					TargetLabels: []string{"host", "job"},
					AggregateBy:  seriesvolume.Series,
				})
				require.NoError(t, err)

				require.Equal(t, []logproto.Volume{
					{Name: `{host="agent", job="3"}`, Volume: 160},
				}, volumes.Volumes)
			})
		})
	})

	t.Run("aggregate by labels", func(t *testing.T) {
		t.Run("no matchers", func(t *testing.T) {
			instance := prepareInstance(t)
			volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
				From:        0,
				Through:     1.1 * 1e3, //milliseconds
				Matchers:    "{}",
				Limit:       5,
				AggregateBy: seriesvolume.Labels,
			})
			require.NoError(t, err)

			require.Equal(t, []logproto.Volume{
				{Name: `host`, Volume: 189},
				{Name: `log_stream`, Volume: 178},
				{Name: `job`, Volume: 160},
				{Name: `foo`, Volume: 18},
				{Name: `fizz`, Volume: 11},
			}, volumes.Volumes)
		})

		t.Run("with matchers it returns intersecting labels", func(t *testing.T) {
			instance := prepareInstance(t)
			volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
				From:        0,
				Through:     1.1 * 1e3, //milliseconds
				Matchers:    `{log_stream="worker"}`,
				Limit:       5,
				AggregateBy: seriesvolume.Labels,
			})
			require.NoError(t, err)

			require.Equal(t, []logproto.Volume{
				{Name: `host`, Volume: 88},
				{Name: `log_stream`, Volume: 88},
				{Name: `job`, Volume: 70},
				{Name: `foo`, Volume: 18},
			}, volumes.Volumes)

			require.NotContains(t, volumes.Volumes, logproto.Volume{Name: `fizz`, Volume: 11})
		})

		t.Run("excludes streams outside of time bounds", func(t *testing.T) {
			instance := prepareInstance(t)
			volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
				From:        5,
				Through:     1.1 * 1e3, //milliseconds
				Matchers:    "{}",
				Limit:       5,
				AggregateBy: seriesvolume.Labels,
			})
			require.NoError(t, err)

			require.Equal(t, []logproto.Volume{
				{Name: `host`, Volume: 71},
				{Name: `job`, Volume: 71},
				{Name: `log_stream`, Volume: 71},
			}, volumes.Volumes)
		})

		t.Run("enforces the limit", func(t *testing.T) {
			instance := prepareInstance(t)
			volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
				From:        0,
				Through:     11000,
				Matchers:    "{}",
				Limit:       1,
				AggregateBy: seriesvolume.Labels,
			})
			require.NoError(t, err)

			require.Equal(t, []logproto.Volume{
				{Name: `host`, Volume: 189},
			}, volumes.Volumes)
		})

		t.Run("with targetLabels", func(t *testing.T) {
			t.Run("all targetLabels are added to matchers", func(t *testing.T) {
				instance := prepareInstance(t)
				volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
					From:         0,
					Through:      1.1 * 1e3, //milliseconds
					Matchers:     `{}`,
					Limit:        5,
					TargetLabels: []string{"host"},
					AggregateBy:  seriesvolume.Labels,
				})
				require.NoError(t, err)

				require.Equal(t, []logproto.Volume{
					{Name: `host`, Volume: 189},
				}, volumes.Volumes)
			})

			t.Run("with a specific equals matcher", func(t *testing.T) {
				instance := prepareInstance(t)
				volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
					From:         0,
					Through:      1.1 * 1e3, //milliseconds
					Matchers:     `{log_stream="dispatcher"}`,
					Limit:        5,
					TargetLabels: []string{"host"},
					AggregateBy:  seriesvolume.Labels,
				})
				require.NoError(t, err)

				require.Equal(t, []logproto.Volume{
					{Name: `host`, Volume: 90},
				}, volumes.Volumes)
			})

			t.Run("with a specific regexp matcher", func(t *testing.T) {
				instance := prepareInstance(t)
				volumes, err := instance.GetVolume(context.Background(), &logproto.VolumeRequest{
					From:         0,
					Through:      1.1 * 1e3, //milliseconds
					Matchers:     `{log_stream=~".+"}`,
					Limit:        5,
					TargetLabels: []string{"host", "job"},
					AggregateBy:  seriesvolume.Labels,
				})
				require.NoError(t, err)

				require.Equal(t, []logproto.Volume{
					{Name: `host`, Volume: 160},
					{Name: `job`, Volume: 160},
				}, volumes.Volumes)
			})
		})
	})
}

func TestGetStats(t *testing.T) {
	instance := defaultInstance(t)
	resp, err := instance.GetStats(context.Background(), &logproto.IndexStatsRequest{
		From:     0,
		Through:  11000,
		Matchers: `{host="agent"}`,
	})
	require.NoError(t, err)

	require.Equal(t, &logproto.IndexStatsResponse{
		Streams: 2,
		Chunks:  2,
		Bytes:   160,
		Entries: 10,
	}, resp)
}

// instanceWithStreams returns an instance holding exactly the given streams.
func instanceWithStreams(t *testing.T, streams []logproto.Stream) *instance {
	t.Helper()

	instance := newEmptyInstance(t)
	require.NoError(t, instance.Push(context.Background(), &logproto.PushRequest{Streams: streams}))

	return instance
}

func defaultInstance(t *testing.T) *instance {
	instance := newEmptyInstance(t)
	insertDefaultInstanceData(t, instance)

	return instance
}

func newEmptyInstance(t *testing.T) *instance {
	ingesterConfig := defaultIngesterTestConfig(t)
	defaultLimits := defaultLimitsTestConfig()
	overrides, err := validation.NewOverrides(defaultLimits, nil)
	require.NoError(t, err)
	tenantsRetention := retention.NewTenantsRetention(overrides)
	instance, err := newInstance(
		&ingesterConfig,
		defaultPeriodConfigs,
		"fake",
		NewLimiter(overrides, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: overrides}),
		loki_runtime.DefaultTenantConfigs(),
		noopWAL{},
		NilMetrics,
		nil,
		nil,
		nil,
		nil,
		NewStreamRateCalculator(),
		nil,
		nil,
		tenantsRetention,
	)
	require.Nil(t, err)

	return instance
}

// defaultInstanceWorkerHash and defaultInstanceDispatcherHash are the stable label hashes of the
// two streams insertDefaultInstanceData pushes, so a test can name an expected hash without recomputing it.
var (
	defaultInstanceWorkerHash     = labels.StableHash(labels.FromStrings("host", "agent", "log_stream", "worker", "job", "3"))
	defaultInstanceDispatcherHash = labels.StableHash(labels.FromStrings("host", "agent", "log_stream", "dispatcher", "job", "3"))
)

// inserts 160 bytes into the instance. 90 for the dispatcher label and 70 for the worker label
func insertDefaultInstanceData(t *testing.T, instance *instance) {
	for i := 0; i < 10; i++ {
		// nolint
		stream := "dispatcher"
		if i%2 == 0 {
			stream = "worker"
		}

		require.NoError(t,
			instance.Push(context.TODO(), &logproto.PushRequest{
				Streams: []logproto.Stream{
					{
						Labels: fmt.Sprintf(`{host="agent", log_stream="%s",job="3"}`, stream),
						Entries: []logproto.Entry{
							{Timestamp: time.Unix(0, int64(i)*1e6), Line: fmt.Sprintf(`msg="%s_%d"`, stream, i)},
						},
					},
				},
			}),
		)
	}
}

func TestInstance_LabelsWithValues(t *testing.T) {
	instance, currentTime, _ := setupTestStreams(t)
	start := []time.Time{currentTime.Add(11 * time.Nanosecond)}[0]
	m, err := labels.NewMatcher(labels.MatchEqual, "app", "test")
	require.NoError(t, err)

	t.Run("label names with no matchers returns all detected labels", func(t *testing.T) {
		var matchers []*labels.Matcher
		res, err := instance.LabelsWithValues(context.Background(), start, matchers...)
		completeResponse := map[string]UniqueValues{
			"app": map[string]struct{}{
				"test":  {},
				"test2": {},
			},
			"job": map[string]struct{}{
				"varlogs":  {},
				"varlogs2": {},
			},
		}
		require.NoError(t, err)
		require.Equal(t, completeResponse, res)
	})

	t.Run("label names with matcher returns response with matching detected labels", func(t *testing.T) {
		matchers := []*labels.Matcher{m}
		res, err := instance.LabelsWithValues(context.Background(), start, matchers...)
		responseWithMatchingLabel := map[string]UniqueValues{
			"app": map[string]struct{}{
				"test": {},
			},
			"job": map[string]struct{}{
				"varlogs":  {},
				"varlogs2": {},
			},
		}
		require.NoError(t, err)
		require.Equal(t, responseWithMatchingLabel, res)
	})

	t.Run("label names matchers and no start time returns a empty response", func(t *testing.T) {
		matchers := []*labels.Matcher{m}
		var st time.Time
		res, err := instance.LabelsWithValues(context.Background(), st, matchers...)

		require.NoError(t, err)
		require.Equal(t, map[string]UniqueValues{}, res)
	})
}

func TestMemoryStreamsMetric_PerPolicy(t *testing.T) {
	cfg := defaultLimitsTestConfig()
	cfg.PolicyStreamMapping = validation.PolicyStreamMapping{
		"finance": {{Selector: `{app="billing"}`, Priority: 1}},
		"debug":   {{Selector: `{app="debug"}`, Priority: 1}},
	}
	require.NoError(t, cfg.PolicyStreamMapping.Validate())

	limits, err := validation.NewOverrides(cfg, nil)
	require.NoError(t, err)

	metrics := newIngesterMetrics(prometheus.NewPedanticRegistry(), constants.Loki)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	tenantID := "loki"
	inst, err := newInstance(defaultConfig(), defaultPeriodConfigs, tenantID, limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, metrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, retention.NewTenantsRetention(limits))
	require.NoError(t, err)

	now := time.Now().Add(-5 * time.Minute)
	require.NoError(t, inst.Push(context.Background(), &logproto.PushRequest{Streams: []logproto.Stream{
		{Labels: `{app="billing", n="0"}`, Entries: entries(1, now)},
		{Labels: `{app="billing", n="1"}`, Entries: entries(1, now)},
		{Labels: `{app="debug"}`, Entries: entries(1, now)},
		{Labels: `{app="other"}`, Entries: entries(1, now)},
	}}))

	gauge := func(policy string) float64 {
		return promtestutil.ToFloat64(metrics.instance.memoryStreams.WithLabelValues(tenantID, policy))
	}
	require.Equal(t, 2.0, gauge("finance"))
	require.Equal(t, 1.0, gauge("debug"))
	require.Equal(t, 1.0, gauge(noPolicy))

	require.NoError(t, inst.streams.ForEach(func(s *stream) (bool, error) {
		if s.policy == "finance" {
			inst.removeStream(s)
		}
		return true, nil
	}))

	require.Equal(t, 0.0, gauge("finance"))
	require.Equal(t, 1.0, gauge("debug"))
	require.Equal(t, 1.0, gauge(noPolicy))
}

func TestMemoryStreamShardsMetric(t *testing.T) {
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)

	reg := prometheus.NewPedanticRegistry()
	metrics := newIngesterMetrics(reg, constants.Loki)

	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
	tenantsRetention := retention.NewTenantsRetention(limits)

	tenantID := "loki"
	inst, err := newInstance(defaultConfig(), defaultPeriodConfigs, tenantID, limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, metrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
	require.NoError(t, err)

	require.Equal(t, 0.0, promtestutil.ToFloat64(inst.memoryStreams.For(noPolicy)), "metric needs to be instatiated with zero value")
	require.Equal(t, 0.0, promtestutil.ToFloat64(inst.memoryStreamShards), "metric needs to be instantiated with zero value")

	now := time.Now().Add(-5 * time.Minute)
	require.NoError(t, inst.Push(context.Background(), &logproto.PushRequest{Streams: []logproto.Stream{
		{Labels: `{app="foo"}`, Entries: entries(1, now)},
		{Labels: `{__stream_shard__="0", app="bar"}`, Entries: entries(1, now)},
		{Labels: `{__stream_shard__="1", app="bar"}`, Entries: entries(1, now)},
	}}))

	require.Equal(t, 3.0, promtestutil.ToFloat64(metrics.instance.memoryStreams.WithLabelValues(tenantID, noPolicy)))
	require.Equal(t, 2.0, promtestutil.ToFloat64(metrics.instance.memoryStreamShards.WithLabelValues(tenantID)))

	require.Equal(t, 3.0, promtestutil.ToFloat64(inst.memoryStreams.For(noPolicy)))
	require.Equal(t, 2.0, promtestutil.ToFloat64(inst.memoryStreamShards))

	require.NoError(t, inst.streams.ForEach(func(s *stream) (bool, error) {
		if s.labels.Has(constants.StreamShardLabel) {
			inst.removeStream(s)
		}
		return true, nil
	}))

	require.Equal(t, 1.0, promtestutil.ToFloat64(metrics.instance.memoryStreams.WithLabelValues(tenantID, noPolicy)))
	require.Equal(t, 0.0, promtestutil.ToFloat64(metrics.instance.memoryStreamShards.WithLabelValues(tenantID)))

	require.Equal(t, 1.0, promtestutil.ToFloat64(inst.memoryStreams.For(noPolicy)))
	require.Equal(t, 0.0, promtestutil.ToFloat64(inst.memoryStreamShards))
}

type fakeQueryServer func(*logproto.QueryResponse) error

func (f fakeQueryServer) Send(res *logproto.QueryResponse) error {
	return f(res)
}
func (f fakeQueryServer) Context() context.Context { return context.TODO() }

type mockUsageTracker struct {
	discardedBytes float64
}

// DiscardedBytesAdd implements push.UsageTracker.
func (m *mockUsageTracker) DiscardedBytesAdd(_ context.Context, _ string, _ string, _ labels.Labels, value float64, _ string) {
	m.discardedBytes += value
}

// ReceivedBytesAdd implements push.UsageTracker.
func (*mockUsageTracker) ReceivedBytesAdd(_ context.Context, _ string, _ time.Duration, _ labels.Labels, _ float64, _ string) {
}

// querySampleAt runs query over instance and flattens the result into the identity plus timestamp
// of every sample, in the exact order the iterator produced them.
func querySampleAt(t *testing.T, instance *instance, query string, order logproto.SampleOrder, start, end time.Time) []receivedSample {
	t.Helper()

	it, err := instance.QuerySample(t.Context(), logql.SelectSampleParams{
		SampleQueryRequest: &logproto.SampleQueryRequest{
			Selector: query,
			Start:    start,
			End:      end,
			Plan:     testutil.MustPlan(query),
			Order:    order,
		},
	})
	require.NoError(t, err)

	var got []receivedSample
	for it.Next() {
		got = append(got, receivedSample{labels: it.Labels(), streamHash: it.StreamHash(), tsNanos: it.At().Timestamp})
	}
	require.NoError(t, it.Err())
	require.NoError(t, it.Close())

	return got
}

// receivedSample is one sample flattened to its stream identity and timestamp.
type receivedSample struct {
	labels     string
	streamHash uint64
	tsNanos    int64
}

// assertStreamFirstOrder checks got is in stream-first order: one contiguous run per stream hash, in
// ascending hash order, with non-decreasing timestamps inside a run. It returns the hashes seen.
//
// A hash that ascends on every change cannot recur, so ascent alone proves each run is contiguous.
func assertStreamFirstOrder(t *testing.T, got []receivedSample) map[uint64]struct{} {
	t.Helper()
	require.NotEmpty(t, got, "an empty result satisfies any order, so it proves nothing")

	seen := map[uint64]struct{}{}
	for i, s := range got {
		if i > 0 {
			prev := got[i-1]
			if s.streamHash == prev.streamHash {
				require.LessOrEqualf(t, prev.tsNanos, s.tsNanos, "timestamps must not decrease within a stream, at index %d", i)
			} else {
				require.Greaterf(t, s.streamHash, prev.streamHash, "stream hash must ascend, at index %d", i)
			}
		}
		seen[s.streamHash] = struct{}{}
	}

	return seen
}

func TestInstance_PolicyStreamLimitBuckets(t *testing.T) {
	for _, useOwnedStreamCount := range []bool{false, true} {
		t.Run(fmt.Sprintf("use_owned_stream_count=%t", useOwnedStreamCount), func(t *testing.T) {
			cfg := defaultLimitsTestConfig()
			cfg.MaxLocalStreamsPerUser = 3
			cfg.MaxGlobalStreamsPerUser = 0
			cfg.UseOwnedStreamCount = useOwnedStreamCount
			cfg.PolicyStreamMapping = validation.PolicyStreamMapping{
				"finance": {{Selector: `{app="billing"}`, Priority: 1}},
				"debug":   {{Selector: `{app="debug"}`, Priority: 1}},
			}
			require.NoError(t, cfg.PolicyStreamMapping.Validate())
			// Only "finance" overrides the stream limit, so only it gets its own bucket.
			cfg.PolicyOverrideLimits = map[string]validation.PolicyOverridableLimits{
				"finance": {MaxLocalStreamsPerUser: ptr(5)},
			}

			limits, err := validation.NewOverrides(cfg, nil)
			require.NoError(t, err)
			limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
			inst, err := newInstance(defaultConfig(), defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, retention.NewTenantsRetention(limits))
			require.NoError(t, err)

			push := func(app string, n int) error {
				return inst.Push(context.Background(), &logproto.PushRequest{Streams: []logproto.Stream{{
					Labels:  fmt.Sprintf(`{app=%q, n="%d"}`, app, n),
					Entries: []logproto.Entry{{Timestamp: time.Now(), Line: "line"}},
				}}})
			}
			const limitErr = "maximum active stream limit exceeded"

			// Streams of a policy with its own bucket don't consume the default budget.
			for n := range 3 {
				require.NoError(t, push("billing", n))
			}
			for n := range 3 {
				require.NoError(t, push("default", n))
			}
			require.ErrorContains(t, push("default", 3), limitErr)

			// The policy bucket is enforced against its own limit and ignores default streams.
			for n := 3; n < 5; n++ {
				require.NoError(t, push("billing", n))
			}
			require.ErrorContains(t, push("billing", 5), limitErr)

			// A policy that doesn't override the stream limit shares the default bucket.
			require.ErrorContains(t, push("debug", 0), limitErr)

			// Removing a default stream frees a slot in the default bucket.
			s, ok := inst.streams.Load(`{app="default", n="0"}`)
			require.True(t, ok)
			inst.removeStream(s)
			require.NoError(t, push("debug", 0))
			require.ErrorContains(t, push("default", 0), limitErr)

			require.Equal(t, 5, inst.memoryPolicyStreams.get("finance"))
			require.Equal(t, 1, inst.memoryPolicyStreams.get("debug"))
			require.Equal(t, 8, inst.streams.Len())
			if useOwnedStreamCount {
				// With owned stream counting, the owned counts are the ones enforcing the limits.
				require.Equal(t, 5, inst.ownedStreamsSvc.getPolicyStreamCount("finance"))
				require.Equal(t, 1, inst.ownedStreamsSvc.getPolicyStreamCount("debug"))
				require.Equal(t, 8, inst.ownedStreamsSvc.getOwnedStreamCount())
			}
		})
	}
}

// recordingWAL keeps a copy of what is logged to it.
type recordingWAL struct {
	noopWAL
	ingestedAt []time.Time
}

func (w *recordingWAL) Log(rec *wal.Record) error {
	w.ingestedAt = append(w.ingestedAt, rec.IngestedAt)
	return nil
}

// The timestamp of the record a push comes from is stamped on the chunk and logged to the WAL, so
// it is restored on replay. A push without one stamps nothing. The Kafka consumer validates the
// timestamp before passing it, see TestConsumerPassesRecordTimestamp.
func TestPushRecordTimestamp(t *testing.T) {
	recordTime := time.UnixMilli(1_700_000_000_000)

	for _, tc := range []struct {
		name       string
		recordTime time.Time
	}{
		{"record timestamp", recordTime},
		{"no record timestamp", time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
			require.NoError(t, err)
			limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
			tenantsRetention := retention.NewTenantsRetention(limits)

			w := &recordingWAL{}
			i, err := newInstance(defaultConfig(), defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), w, NilMetrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, tenantsRetention)
			require.NoError(t, err)

			req := &logproto.PushRequest{
				Streams: []logproto.Stream{{Labels: `{app="a"}`, Entries: entries(1, time.Now().Add(-5*time.Minute))}},
			}
			require.NoError(t, i.PushWithTimestamp(context.Background(), TimestampedPush{PushRequest: req, IngestedAt: tc.recordTime}))

			require.Len(t, w.ingestedAt, 1)
			require.True(t, tc.recordTime.Equal(w.ingestedAt[0]), "WAL: got %s, want %s", w.ingestedAt[0], tc.recordTime)
			require.NoError(t, i.forAllStreams(context.Background(), func(s *stream) error {
				require.True(t, tc.recordTime.Equal(s.chunks[0].ingestedAt), "chunk: got %s, want %s", s.chunks[0].ingestedAt, tc.recordTime)
				return nil
			}))
		})
	}
}
