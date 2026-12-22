package labelaccess

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"

	"github.com/grafana/loki/v3/pkg/distributor/writefailures"
	"github.com/grafana/loki/v3/pkg/ingester"
	ingester_client "github.com/grafana/loki/v3/pkg/ingester/client"
	"github.com/grafana/loki/v3/pkg/labelaccess/types"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/validation"

	"github.com/go-kit/log"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func CreateLabelMatchers(input *types.LabelPolicy) error {
	policyMatchers := make([]*labels.Matcher, len(input.Selector))
	for i, lm := range input.Selector {
		matcher, err := types.LabelMatcherToPromLabel(lm)
		policyMatchers[i] = matcher
		if err != nil {
			return err
		}
	}

	return nil
}

func BenchmarkTwoLabelMatchersNoRegex(b *testing.B) {
	b.ReportAllocs()

	m1, _ := labels.NewMatcher(labels.MatchNotEqual, "risk_profile", "CRITICAL")
	m2, _ := labels.NewMatcher(labels.MatchNotEqual, "risk_profile", "critical")
	policy := &types.LabelPolicy{
		Selector: make([]*types.LabelMatcher, 2),
	}
	policy.Selector[0], _ = types.LabelMatcherFromPromLabel(m1)
	policy.Selector[1], _ = types.LabelMatcherFromPromLabel(m2)

	for i := 0; i < b.N; i++ {
		err := CreateLabelMatchers(policy)
		if err != nil {
			b.Errorf("Unexpected error in benchmark: %v", err)
		}
	}
}

func BenchmarkOneLabelMatcherWithRegex(b *testing.B) {
	b.ReportAllocs()

	m1, _ := labels.NewMatcher(labels.MatchRegexp, "risk_profile", "CRITICAL|critical")
	policy := &types.LabelPolicy{
		Selector: make([]*types.LabelMatcher, 1),
	}
	policy.Selector[0], _ = types.LabelMatcherFromPromLabel(m1)

	for i := 0; i < b.N; i++ {
		err := CreateLabelMatchers(policy)
		if err != nil {
			b.Errorf("Unexpected error in benchmark: %v", err)
		}
	}
}

func defaultLimitsTestConfig() validation.Limits {
	limits := validation.Limits{}
	flagext.DefaultValues(&limits)
	return limits
}

// nolint
func defaultIngesterTestConfig(t testing.TB) ingester.Config {
	kvClient, err := kv.NewClient(kv.Config{Store: "inmemory"}, ring.GetCodec(), nil, log.NewNopLogger())
	require.NoError(t, err)

	cfg := ingester.Config{}
	flagext.DefaultValues(&cfg)
	cfg.FlushCheckPeriod = 99999 * time.Hour
	cfg.MaxChunkIdle = 99999 * time.Hour
	cfg.ConcurrentFlushes = 1
	cfg.LifecyclerConfig.RingConfig.KVStore.Mock = kvClient
	cfg.LifecyclerConfig.NumTokens = 1
	cfg.LifecyclerConfig.ListenPort = 0
	cfg.LifecyclerConfig.Addr = "localhost"
	cfg.LifecyclerConfig.ID = "localhost"
	cfg.LifecyclerConfig.FinalSleep = 0
	cfg.LifecyclerConfig.MinReadyDuration = 0
	cfg.BlockSize = 256 * 1024
	cfg.TargetChunkSize = 1500 * 1024
	cfg.WAL.Enabled = false
	return cfg
}

func TestLabel(t *testing.T) {
	ingesterConfig := defaultIngesterTestConfig(t)
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)

	store := &mockStore{
		chunks: map[string][]chunk.Chunk{},
	}

	i, err := ingester.New(ingesterConfig, ingester_client.Config{}, store, limits, runtime.DefaultTenantConfigs(), nil, writefailures.Cfg{}, constants.Loki, log.NewNopLogger(), nil, nil, nil)
	require.NoError(t, err)
	defer services.StopAndAwaitTerminated(context.Background(), i) //nolint:errcheck

	tw := IngesterWrapper{}
	wrapped := tw.Wrap(i)

	instancePolicyMap := LabelPolicySet{}
	// A policy with multiple label matchers: must match env="dev" or level="info"
	m1 := labels.MustNewMatcher(labels.MatchEqual, "env", "dev")
	m2 := labels.MustNewMatcher(labels.MatchNotEqual, "level", "info")
	policy := &types.LabelPolicy{
		Selector: make([]*types.LabelMatcher, 2),
	}
	policy.Selector[0], err = types.LabelMatcherFromPromLabel(m1)
	require.Nil(t, err)
	policy.Selector[1], err = types.LabelMatcherFromPromLabel(m2)
	require.Nil(t, err)
	instancePolicyMap["tenant1"] = []*types.LabelPolicy{policy}

	ctx := context.Background()
	ctx = InjectLabelMatchersContext(ctx, instancePolicyMap)
	ctx = user.InjectOrgID(ctx, "tenant1")

	req := logproto.PushRequest{
		Streams: []logproto.Stream{
			{
				Labels: `{env="dev",foo="bar",bar="baz1"}`,
			},
			{
				Labels: `{env="dev",foo="bar",bar="baz2"}`,
			},
			{
				Labels: `{env="prod",foo="bar",bar="baz3"}`,
			},
		},
	}
	for i := 0; i < 10; i++ {
		req.Streams[0].Entries = append(req.Streams[0].Entries, logproto.Entry{
			Timestamp: time.Unix(0, 0),
			Line:      fmt.Sprintf("line %d", i),
		})
		req.Streams[1].Entries = append(req.Streams[1].Entries, logproto.Entry{
			Timestamp: time.Unix(0, 0),
			Line:      fmt.Sprintf("line %d", i),
		})
		req.Streams[2].Entries = append(req.Streams[2].Entries, logproto.Entry{
			Timestamp: time.Unix(0, 0),
			Line:      fmt.Sprintf("line %d", i),
		})
	}

	_, err = i.Push(ctx, &req)
	require.NoError(t, err)

	// Call Label() without a query : labels matching LBAC header are returned
	start := time.Unix(0, 0)
	res, err := wrapped.Label(ctx, &logproto.LabelRequest{
		Start:  &start,
		Name:   "bar",
		Values: true,
		Query:  ``,
	})

	require.NoError(t, err)
	require.Equal(t, []string{"baz1", "baz2"}, res.Values)

	// Call Label() with a query : labels matching LBAC header and query are returned
	res, err = wrapped.Label(ctx, &logproto.LabelRequest{
		Start:  &start,
		Name:   "bar",
		Values: true,
		Query:  `{bar="baz2"}`,
	})

	require.NoError(t, err)
	require.Equal(t, []string{"baz2"}, res.Values)

	// Call Label() without an LBAC header and a query: all label values are returned
	ctx = context.Background()
	ctx = user.InjectOrgID(ctx, "tenant1")
	res, err = wrapped.Label(ctx, &logproto.LabelRequest{
		Start:  &start,
		Name:   "bar",
		Values: true,
		Query:  ``,
	})

	require.NoError(t, err)
	require.Equal(t, []string{"baz1", "baz2", "baz3"}, res.Values)
}

func TestGetDetectedLabels(t *testing.T) {
	ingesterConfig := defaultIngesterTestConfig(t)
	// Filter streams in the ingester as in production, so the test covers what
	// the chunk filterer does and doesn't catch.
	ingesterConfig.ChunkFilterer = &RequestChunkFilterer{}
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)

	store := &mockStore{chunks: map[string][]chunk.Chunk{}}
	i, err := ingester.New(ingesterConfig, ingester_client.Config{}, store, limits, runtime.DefaultTenantConfigs(), nil, writefailures.Cfg{}, constants.Loki, log.NewNopLogger(), nil, nil, nil)
	require.NoError(t, err)
	defer services.StopAndAwaitTerminated(context.Background(), i) //nolint:errcheck

	wrapped := (&IngesterWrapper{}).Wrap(i)

	req := logproto.PushRequest{
		Streams: []logproto.Stream{
			{Labels: `{env="dev", app="a", pod="p1"}`},
			{Labels: `{env="dev", app="b", pod="p2"}`},
			{Labels: `{env="prod", app="c", pod="p3", zone="z1"}`},
		},
	}
	for s := range req.Streams {
		for n := 0; n < 10; n++ {
			req.Streams[s].Entries = append(req.Streams[s].Entries, logproto.Entry{
				Timestamp: time.Unix(0, 0),
				Line:      fmt.Sprintf("line %d", n),
			})
		}
	}
	_, err = i.Push(user.InjectOrgID(context.Background(), "tenant1"), &req)
	require.NoError(t, err)

	policy := func(ms ...*labels.Matcher) *types.LabelPolicy {
		p := &types.LabelPolicy{}
		for _, m := range ms {
			lm, err := types.LabelMatcherFromPromLabel(m)
			require.NoError(t, err)
			p.Selector = append(p.Selector, lm)
		}
		return p
	}
	eq := func(name, value string) *labels.Matcher {
		return labels.MustNewMatcher(labels.MatchEqual, name, value)
	}

	all := map[string][]string{
		"env":  {"dev", "prod"},
		"app":  {"a", "b", "c"},
		"pod":  {"p1", "p2", "p3"},
		"zone": {"z1"},
	}

	for _, tc := range []struct {
		name     string
		policies LabelPolicySet // nil means no LBAC header
		query    string
		expected map[string][]string
	}{
		{
			name:     "positive policy",
			policies: LabelPolicySet{"tenant1": {policy(eq("env", "dev"))}},
			expected: map[string][]string{
				"env": {"dev"},
				"app": {"a", "b"},
				"pod": {"p1", "p2"},
			},
		},
		{
			name: "two policies match any",
			policies: LabelPolicySet{"tenant1": {
				policy(eq("env", "dev"), eq("app", "a")),
				policy(eq("env", "prod")),
			}},
			expected: map[string][]string{
				"env":  {"dev", "prod"},
				"app":  {"a", "c"},
				"pod":  {"p1", "p3"},
				"zone": {"z1"},
			},
		},
		{
			name:     "negative policy",
			policies: LabelPolicySet{"tenant1": {policy(labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev"))}},
			expected: map[string][]string{
				"env":  {"prod"},
				"app":  {"c"},
				"pod":  {"p3"},
				"zone": {"z1"},
			},
		},
		{
			name:     "policy matching nothing",
			policies: LabelPolicySet{"tenant1": {policy(eq("env", "nonexistent"))}},
			expected: map[string][]string{},
		},
		{
			name:     "policy and query",
			policies: LabelPolicySet{"tenant1": {policy(eq("env", "dev"))}},
			query:    `{app="b"}`,
			expected: map[string][]string{
				"env": {"dev"},
				"app": {"b"},
				"pod": {"p2"},
			},
		},
		{
			name:     "policy and query outside the policy",
			policies: LabelPolicySet{"tenant1": {policy(eq("env", "dev"))}},
			query:    `{app="c"}`,
			expected: map[string][]string{},
		},
		{
			name:     "no policy header",
			expected: all,
		},
		{
			name:     "policy for another org only",
			policies: LabelPolicySet{"tenant2": {policy(eq("env", "dev"))}},
			expected: all,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.policies != nil {
				ctx = InjectLabelMatchersContext(ctx, tc.policies)
			}
			ctx = user.InjectOrgID(ctx, "tenant1")

			res, err := wrapped.GetDetectedLabels(ctx, &logproto.DetectedLabelsRequest{
				Start: time.Unix(0, 0),
				End:   time.Unix(3600, 0),
				Query: tc.query,
			})
			require.NoError(t, err)

			actual := make(map[string][]string, len(res.Labels))
			for name, values := range res.Labels {
				v := slices.Clone(values.Values)
				slices.Sort(v)
				actual[name] = v
			}
			require.Equal(t, tc.expected, actual)
		})
	}
}

func TestInternalStreamsExcluded(t *testing.T) {
	ingesterConfig := defaultIngesterTestConfig(t)
	ingesterConfig.ChunkFilterer = &RequestChunkFilterer{}
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)

	store := &mockStore{chunks: map[string][]chunk.Chunk{}}
	i, err := ingester.New(ingesterConfig, ingester_client.Config{}, store, limits, runtime.DefaultTenantConfigs(), nil, writefailures.Cfg{}, constants.Loki, log.NewNopLogger(), nil, nil, nil)
	require.NoError(t, err)
	defer services.StopAndAwaitTerminated(context.Background(), i) //nolint:errcheck

	wrapped := (&IngesterWrapper{}).Wrap(i)

	req := logproto.PushRequest{
		Streams: []logproto.Stream{
			{Labels: `{env="dev", app="a"}`},
			{Labels: `{env="prod", app="c"}`},
			{Labels: `{__aggregated_metric__="svc"}`},
			{Labels: `{__pattern__="svc"}`},
		},
	}
	for s := range req.Streams {
		for n := 0; n < 10; n++ {
			req.Streams[s].Entries = append(req.Streams[s].Entries, logproto.Entry{
				Timestamp: time.Unix(0, 0),
				Line:      fmt.Sprintf("line %d", n),
			})
		}
	}
	_, err = i.Push(user.InjectOrgID(context.Background(), "tenant1"), &req)
	require.NoError(t, err)

	notProd, err := types.LabelMatcherFromPromLabel(labels.MustNewMatcher(labels.MatchNotEqual, "env", "prod"))
	require.NoError(t, err)
	negativePolicy := LabelPolicySet{"tenant1": {{Selector: []*types.LabelMatcher{notProd}}}}

	start := time.Unix(0, 0)

	for _, tc := range []struct {
		name     string
		policies LabelPolicySet // nil means no LBAC header
		// expected is whether the internal stream labels and values are returned
		expected bool
	}{
		{name: "negative policy", policies: negativePolicy, expected: false},
		{name: "no policy header", expected: true},
		{name: "policy for another org only", policies: LabelPolicySet{"tenant2": negativePolicy["tenant1"]}, expected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.policies != nil {
				ctx = InjectLabelMatchersContext(ctx, tc.policies)
			}
			ctx = user.InjectOrgID(ctx, "tenant1")

			t.Run("label names", func(t *testing.T) {
				res, err := wrapped.Label(ctx, &logproto.LabelRequest{Start: &start})
				require.NoError(t, err)
				require.Contains(t, res.Values, "env")
				require.Contains(t, res.Values, "app")
				require.Equal(t, tc.expected, slices.Contains(res.Values, constants.AggregatedMetricLabel), "names %v", res.Values)
				require.Equal(t, tc.expected, slices.Contains(res.Values, constants.PatternLabel), "names %v", res.Values)
			})

			for _, name := range []string{constants.AggregatedMetricLabel, constants.PatternLabel} {
				t.Run("label values "+name, func(t *testing.T) {
					res, err := wrapped.Label(ctx, &logproto.LabelRequest{Start: &start, Name: name, Values: true})
					require.NoError(t, err)
					if tc.expected {
						require.Equal(t, []string{"svc"}, res.Values)
					} else {
						require.Empty(t, res.Values)
					}
				})
			}

			t.Run("detected labels", func(t *testing.T) {
				res, err := wrapped.GetDetectedLabels(ctx, &logproto.DetectedLabelsRequest{
					Start: time.Unix(0, 0),
					End:   time.Unix(3600, 0),
				})
				require.NoError(t, err)
				require.Contains(t, res.Labels, "env")
				require.Contains(t, res.Labels, "app")
				_, hasAggregated := res.Labels[constants.AggregatedMetricLabel]
				_, hasPattern := res.Labels[constants.PatternLabel]
				require.Equal(t, tc.expected, hasAggregated, "labels %v", res.Labels)
				require.Equal(t, tc.expected, hasPattern, "labels %v", res.Labels)
			})
		})
	}
}
