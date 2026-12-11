package labelaccess

import (
	"context"
	"testing"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/labelaccess/types"
	"github.com/grafana/loki/v3/pkg/util/constants"
)

func TestChunkFiltererShouldFilter(t *testing.T) {
	tests := []struct {
		name     string
		policies []*types.LabelPolicy
		metric   labels.Labels
		want     bool
	}{
		{
			"no selectors",
			[]*types.LabelPolicy{},
			labels.EmptyLabels(),
			false,
		},
		{
			"matching selector with 1 matcher",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "env",
							Value: "dev",
						},
					},
				},
			},
			labels.FromStrings("host", "host1", "env", "dev"),
			false,
		},
		{
			"matching selector with 1 negative matcher",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_NEQ,
							Name:  "env",
							Value: "dev",
						},
					},
				},
			},
			labels.FromStrings("host", "host1", "env", "dev"),
			true,
		},
		{
			"non matching selector with multiple matchers",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "env",
							Value: "dev",
						},
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "host",
							Value: "host2",
						},
					},
				},
			},
			labels.FromStrings("host", "host1", "env", "dev"),
			true,
		},
		{
			"one of multiple selectors matching",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_NEQ,
							Name:  "env",
							Value: "prod",
						},
					},
				},
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "env",
							Value: "dev",
						},
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "host",
							Value: "host1",
						},
					},
				},
			},
			labels.FromStrings("host", "host3", "env", "dev"),
			false,
		},
		{
			"non matching selector",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "env",
							Value: "dev",
						},
					},
				},
			},
			labels.FromStrings("host", "host1", "env", "prod"),
			true,
		},
		{
			"regex selector with no matching labels",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_RE,
							Name:  "environment",
							Value: "dev.*",
						},
					},
				},
			},
			labels.FromStrings("host", "host1", "env", "prod"),
			true,
		},
		{
			"negative regex selector without matching labels",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_NRE,
							Name:  "environment",
							Value: "dev.*",
						},
					},
				},
			},
			labels.FromStrings("host", "host1", "env", "prod"),
			false,
		},
		{
			"invalid label matcher type",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LabelMatcherType(1000),
							Name:  "env",
							Value: "prod",
						},
					},
				},
			},
			labels.FromStrings("host", "host1", "env", "prod"),
			true,
		},
		{
			"invalid regex",
			[]*types.LabelPolicy{
				{Selector: []*types.LabelMatcher{{Type: types.LABEL_MATCHER_TYPE_RE, Name: "host", Value: "("}}},
			},
			labels.FromStrings("host", "(", "env", "prod"),
			true,
		},
		{
			"invalid matcher after a matching one",
			[]*types.LabelPolicy{
				{Selector: []*types.LabelMatcher{{Type: types.LABEL_MATCHER_TYPE_EQ, Name: "env", Value: "prod"}, {Type: types.LABEL_MATCHER_TYPE_RE, Name: "host", Value: "("}}},
			},
			labels.FromStrings("host", "host1", "env", "prod"),
			true,
		},
		{
			"matching selector after an invalid one",
			[]*types.LabelPolicy{
				{Selector: []*types.LabelMatcher{{Type: types.LABEL_MATCHER_TYPE_RE, Name: "host", Value: "("}}},
				{Selector: []*types.LabelMatcher{{Type: types.LABEL_MATCHER_TYPE_EQ, Name: "env", Value: "prod"}}},
			},
			labels.FromStrings("host", "host1", "env", "prod"),
			false,
		},
		{
			"matcher of an invalid selector repeated in a valid one",
			[]*types.LabelPolicy{
				{Selector: []*types.LabelMatcher{{Type: types.LABEL_MATCHER_TYPE_RE, Name: "host", Value: "("}, {Type: types.LABEL_MATCHER_TYPE_EQ, Name: "env", Value: "prod"}}},
				{Selector: []*types.LabelMatcher{{Type: types.LABEL_MATCHER_TYPE_EQ, Name: "env", Value: "prod"}}},
			},
			labels.FromStrings("host", "host1", "env", "prod"),
			false,
		},
		{
			"selector with no matchers",
			[]*types.LabelPolicy{
				{Selector: []*types.LabelMatcher{}},
			},
			labels.FromStrings("host", "host1", "env", "prod"),
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &ChunkFilterer{
				policies: tt.policies,
			}
			if got := c.ShouldFilter(tt.metric); got != tt.want {
				t.Errorf("ChunkFilterer.ShouldFilter() = %v, want %v", got, tt.want)
			}
		})
	}
}

func BenchmarkShouldFilter(b *testing.B) {
	lps := make(LabelPolicySet)
	lps["tenant"] = []*types.LabelPolicy{
		{
			Selector: []*types.LabelMatcher{
				{
					Type:  types.LABEL_MATCHER_TYPE_NRE,
					Name:  "environment",
					Value: "dev.*",
				},
			},
		},
	}

	ctx := context.Background()
	ctx = InjectLabelMatchersContext(ctx, lps)
	ctx = user.InjectOrgID(ctx, "tenant")

	rcf := RequestChunkFilterer{}
	cf := rcf.ForRequest(ctx)

	lbls := labels.FromStrings("host", "host1", "env", "prod")

	for n := 0; n < b.N; n++ {
		_ = cf.ShouldFilter(lbls)
	}
}

// TestChunkFilterer_PatternIngesterStreams tests that the default mode filters aggregated
// metric and pattern streams whenever a policy applies, and that the line mode filters only
// pattern streams. Their labels don't carry the labels of the streams they were derived from,
// so a negative policy would otherwise let them through.
func TestChunkFilterer_PatternIngesterStreams(t *testing.T) {
	negative := []*types.LabelPolicy{{Selector: []*types.LabelMatcher{
		{Type: types.LABEL_MATCHER_TYPE_NEQ, Name: "env", Value: "dev"},
	}}}
	positive := []*types.LabelPolicy{{Selector: []*types.LabelMatcher{
		{Type: types.LABEL_MATCHER_TYPE_EQ, Name: "env", Value: "prod"},
	}}}

	plain := labels.FromStrings("env", "prod", "service_name", "svc")
	aggMetric := labels.FromStrings(constants.AggregatedMetricLabel, "svc", "service_name", "svc")
	aggMetricMatchingPositive := labels.FromStrings(constants.AggregatedMetricLabel, "svc", "env", "prod")
	pattern := labels.FromStrings(constants.PatternLabel, "svc", "service_name", "svc")
	patternMatchingPositive := labels.FromStrings(constants.PatternLabel, "svc", "env", "prod")

	for _, tc := range []struct {
		name             string
		policies         []*types.LabelPolicy
		metric           labels.Labels
		wantDefault      bool
		wantReadingLines bool
	}{
		{"no policy, plain", nil, plain, false, false},
		{"no policy, aggregated metric", nil, aggMetric, false, false},
		{"no policy, pattern", nil, pattern, false, false},

		{"negative policy, plain", negative, plain, false, false},
		{"negative policy, aggregated metric", negative, aggMetric, true, false},
		{"negative policy, pattern", negative, pattern, true, true},

		{"positive policy, plain", positive, plain, false, false},
		{"positive policy, aggregated metric", positive, aggMetric, true, true},
		{"positive policy, aggregated metric matching", positive, aggMetricMatchingPositive, true, false},
		{"positive policy, pattern", positive, pattern, true, true},
		{"positive policy, pattern matching", positive, patternMatchingPositive, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &ChunkFilterer{policies: tc.policies}
			require.Equal(t, tc.wantDefault, c.ShouldFilter(tc.metric), "ShouldFilter")
			require.Equal(t, tc.wantReadingLines, c.ShouldFilterReadingLines(tc.metric), "ShouldFilterReadingLines")
		})
	}
}

func TestChunkFilterer_RequiredLabelNames(t *testing.T) {
	tests := []struct {
		name     string
		policies []*types.LabelPolicy
		metric   labels.Labels
		want     []string
	}{
		{
			"no selectors",
			[]*types.LabelPolicy{},
			labels.EmptyLabels(),
			nil,
		},
		{
			"policy with one selector",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "env",
							Value: "dev",
						},
					},
				},
			},
			labels.FromStrings("host", "host1", "env", "dev"),
			[]string{"env", constants.AggregatedMetricLabel, constants.PatternLabel},
		},
		{
			"policy with multiple selectors",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "env",
							Value: "dev",
						},
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "host",
							Value: "host2",
						},
					},
				},
			},
			labels.FromStrings("host", "host1", "env", "dev"),
			[]string{"env", "host", constants.AggregatedMetricLabel, constants.PatternLabel},
		},
		{
			"multiple policies",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_NEQ,
							Name:  "env",
							Value: "prod",
						},
					},
				},
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "env",
							Value: "dev",
						},
						{
							Type:  types.LABEL_MATCHER_TYPE_EQ,
							Name:  "host",
							Value: "host1",
						},
					},
				},
			},
			labels.FromStrings("host", "host3", "env", "dev"),
			[]string{"env", "host", constants.AggregatedMetricLabel, constants.PatternLabel},
		},
		{
			"invalid label matcher type",
			[]*types.LabelPolicy{
				{
					Selector: []*types.LabelMatcher{
						{
							Type:  types.LabelMatcherType(1000),
							Name:  "env",
							Value: "prod",
						},
					},
				},
			},
			labels.FromStrings("host", "host1", "env", "prod"),
			[]string{"env", constants.AggregatedMetricLabel, constants.PatternLabel},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &ChunkFilterer{
				policies: tt.policies,
			}
			got := c.RequiredLabelNames()
			require.ElementsMatch(t, got, tt.want)
		})
	}
}

func TestChunkFilterer_PushableLabelMatchers(t *testing.T) {
	policy := func(matchers ...*types.LabelMatcher) *types.LabelPolicy {
		return &types.LabelPolicy{Selector: matchers}
	}
	envDev := &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_EQ, Name: "env", Value: "dev"}
	secretNotTrue := &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_NEQ, Name: "secret", Value: "true"}
	appRegexp := &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_RE, Name: "app", Value: "a|d"}
	teamAny := &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_RE, Name: "team", Value: ".*"}
	invalid := &types.LabelMatcher{Type: types.LabelMatcherType(1000), Name: "env", Value: "dev"}

	testCases := []struct {
		name     string
		policies []*types.LabelPolicy
		want     []string
	}{
		{
			name:     "returns no matcher when the request has no policy",
			policies: nil,
		},
		{
			name:     "returns the matchers of the only policy",
			policies: []*types.LabelPolicy{policy(envDev, secretNotTrue, appRegexp)},
			want:     []string{`env="dev"`, `secret!="true"`, `app=~"a|d"`},
		},
		{
			name:     "returns no matcher when the request has several policies",
			policies: []*types.LabelPolicy{policy(envDev), policy(secretNotTrue)},
		},
		{
			name:     "returns a matcher that matches every value",
			policies: []*types.LabelPolicy{policy(teamAny, envDev)},
			want:     []string{`team=~".*"`, `env="dev"`},
		},
		{
			name:     "returns no matcher when a matcher of the policy cannot be converted",
			policies: []*types.LabelPolicy{policy(envDev, invalid)},
		},
		{
			name:     "returns no matcher when the only policy has no matcher",
			policies: []*types.LabelPolicy{policy()},
		},
	}

	streams := []labels.Labels{
		labels.FromStrings("app", "a", "env", "dev"),
		labels.FromStrings("app", "b", "env", "dev", "secret", "true"),
		labels.FromStrings("app", "d", "env", "prod"),
		labels.FromStrings("app", "d", "team", "payments"),
		labels.FromStrings("env", "dev", "team", "payments"),
		labels.EmptyLabels(),
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			filterer := &ChunkFilterer{policies: testCase.policies}
			filterer.loadMatchers()

			matchers := filterer.PushableLabelMatchers()
			var got []string
			for _, matcher := range matchers {
				got = append(got, matcher.String())
			}
			require.Equal(t, testCase.want, got)

			for _, stream := range streams {
				if filterer.ShouldFilter(stream) {
					continue
				}
				for _, matcher := range matchers {
					require.True(t, matcher.Matches(stream.Get(matcher.Name)), "the filter admits %s, but it does not match %s", stream, matcher)
				}
			}
		})
	}
}

// TestRequestChunkFilterer_ForRequest tests that ForRequest returns a proper nil interface
// when no LBAC policies are present, and a non-nil filterer when policies exist.
// The nil interface check is critical because a typed nil (*ChunkFilterer)(nil)
// wrapped in an interface would cause `filterer != nil` checks to pass,
// leading to nil pointer dereferences.
func TestRequestChunkFilterer_ForRequest(t *testing.T) {
	prodOnly := LabelPolicySet{
		"test-tenant": {
			{Selector: []*types.LabelMatcher{
				{Type: types.LABEL_MATCHER_TYPE_EQ, Name: "env", Value: "prod"},
			}},
		},
	}
	devOnly := LabelPolicySet{
		"test-tenant": {
			{Selector: []*types.LabelMatcher{
				{Type: types.LABEL_MATCHER_TYPE_EQ, Name: "env", Value: "dev"},
			}},
		},
	}

	for _, tc := range []struct {
		name      string
		policies  LabelPolicySet
		expectNil bool
		allowed   string // value of env that must not be filtered
		denied    string // value of env that must be filtered
	}{
		{
			name:      "no LBAC policies returns nil interface",
			policies:  nil,
			expectNil: true,
		},
		{
			name:      "empty LBAC policies returns nil interface",
			policies:  LabelPolicySet{},
			expectNil: true,
		},
		{
			name:     "with LBAC policies returns non-nil filterer",
			policies: prodOnly,
			allowed:  "prod",
			denied:   "dev",
		},
		{
			name:     "same tenant with different policies",
			policies: devOnly,
			allowed:  "dev",
			denied:   "prod",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &RequestChunkFilterer{}

			ctx := t.Context()
			if tc.policies != nil {
				ctx = InjectLabelMatchersContext(ctx, tc.policies)
			}
			ctx = user.InjectOrgID(ctx, "test-tenant")

			// The second call is served from the cache.
			for range 2 {
				filterer := r.ForRequest(ctx)

				if tc.expectNil {
					// The interface itself must be nil, not just the underlying value.
					// If we returned a typed nil, `filterer != nil` would be true
					// but filterer.ShouldFilter() would panic.
					require.True(t, filterer == nil, "ForRequest should return nil interface")
				} else {
					require.True(t, filterer != nil, "ForRequest should return non-nil filterer")
					require.False(t, filterer.ShouldFilter(labels.FromStrings("env", tc.allowed)))
					require.True(t, filterer.ShouldFilter(labels.FromStrings("env", tc.denied)))
				}
			}
		})
	}
}

func TestChunkFilterer_LineFilterForStream(t *testing.T) {
	policy := func(matchers ...*types.LabelMatcher) *types.LabelPolicy {
		return &types.LabelPolicy{Selector: matchers}
	}
	neq := func(name, value string) *types.LabelMatcher {
		return &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_NEQ, Name: name, Value: value}
	}
	eq := func(name, value string) *types.LabelMatcher {
		return &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_EQ, Name: name, Value: value}
	}
	notOut := []*types.LabelPolicy{policy(neq("namespace", "out"))}

	aggStream := labels.FromStrings(constants.AggregatedMetricLabel, "svc")

	tests := []struct {
		name     string
		policies []*types.LabelPolicy
		line     string
		wantDrop bool
	}{
		// Old format: every value quoted, nothing escaped.
		{"old format, allowed", notOut, `ts=1 bytes=1.2kB count=3 namespace="in" service_name="svc"`, false},
		{"old format, denied", notOut, `ts=1 bytes=1.2kB count=3 namespace="out" service_name="svc"`, true},
		// New format: logfmt encoded.
		{"new format, allowed", notOut, `ts=1 bytes=1.2kB count=3 namespace=in service_name=svc`, false},
		{"new format, denied", notOut, `ts=1 bytes=1.2kB count=3 namespace=out service_name=svc`, true},
		{"new format, escaped value hides no field", notOut, `ts=1 bytes=1B count=3 pod="a\" namespace=\"out" namespace=in`, false},
		{"new format, escaped value and denied namespace", notOut, `ts=1 bytes=1B count=3 pod="a\" namespace=\"in" namespace=out`, true},

		// Only the first ts, bytes and count are fixed fields.
		{"later count is a label, denied", []*types.LabelPolicy{policy(neq("count", "secret"))}, `ts=1 bytes=1B count=3 count="secret"`, true},
		{"first count is not a label", []*types.LabelPolicy{policy(neq("count", "secret"))}, `ts=1 bytes=1B count=secret`, false},
		{"later ts is a label, denied", []*types.LabelPolicy{policy(neq("ts", "secret"))}, `ts=1 bytes=1B count=3 ts=secret`, true},

		// A missing or empty label reads as "", as in ShouldFilter.
		{"empty value, negative policy", notOut, `ts=1 bytes=1B count=3 namespace=""`, false},
		{"bare key, negative policy", notOut, `ts=1 bytes=1B count=3 namespace`, false},
		{"missing label, negative policy", notOut, `ts=1 bytes=1B count=3 service_name=svc`, false},
		{"missing label, positive policy", []*types.LabelPolicy{policy(eq("namespace", "in"))}, `ts=1 bytes=1B count=3 service_name=svc`, true},
		{"empty value, positive policy", []*types.LabelPolicy{policy(eq("namespace", "in"))}, `ts=1 bytes=1B count=3 namespace=""`, true},

		// OR of policies, AND within one.
		{"second policy matches", []*types.LabelPolicy{policy(eq("namespace", "a")), policy(eq("namespace", "b"), eq("cluster", "c"))}, `ts=1 bytes=1B count=3 namespace=b cluster=c`, false},
		{"second policy matches only in part", []*types.LabelPolicy{policy(eq("namespace", "a")), policy(eq("namespace", "b"), eq("cluster", "c"))}, `ts=1 bytes=1B count=3 namespace=b cluster=d`, true},

		// Old-format lines with a quote or backslash in a value may not be valid logfmt, and
		// then a value can hide or forge the fields after it. They are dropped whatever the
		// fields that do parse say.
		{"old format, stray quote, denied namespace", notOut, `ts=1 bytes=1B count=3 pod="a"b" namespace="out"`, true},
		{"old format, stray quote, allowed namespace", notOut, `ts=1 bytes=1B count=3 pod="a"b" namespace="in"`, true},
		{"old format, trailing backslash, denied namespace after it", notOut, `ts=1 bytes=1B count=3 pod="a\" x="y" namespace="out"`, true},
		{"old format, trailing backslash hides namespace", notOut, `ts=1 bytes=1B count=3 pod="a\" namespace="out"`, true},
		{"garbage line", notOut, `this is "not logfmt at all`, true},
		{"garbage line with denied field", notOut, `"" == namespace=out`, true},
		// A quote or backslash that still leaves valid logfmt is checked as normal.
		{"old format, valid escape, allowed", notOut, `ts=1 bytes=1B count=3 pod="a\"b" namespace="in"`, false},
		{"empty line", notOut, ``, false},
		{"trailing whitespace", notOut, "ts=1 bytes=1B count=3 namespace=in  ", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &ChunkFilterer{policies: tc.policies}
			drop := c.LineFilterForStream(aggStream)
			require.NotNil(t, drop)
			require.Equal(t, tc.wantDrop, drop([]byte(tc.line)))
		})
	}

	t.Run("reused across lines", func(t *testing.T) {
		c := &ChunkFilterer{policies: notOut}
		drop := c.LineFilterForStream(aggStream)
		require.True(t, drop([]byte(`ts=1 bytes=1B count=3 namespace=out`)))
		require.False(t, drop([]byte(`ts=1 bytes=1B count=3 namespace=in`)))
		require.True(t, drop([]byte(`ts=1 bytes=1B count=3 namespace=out`)))
		require.False(t, drop([]byte(`ts=1 bytes=1B count=3 service_name=svc`)))
	})

	t.Run("no check for other streams", func(t *testing.T) {
		c := &ChunkFilterer{policies: notOut}
		require.Nil(t, c.LineFilterForStream(labels.FromStrings("namespace", "in")))
		require.Nil(t, c.LineFilterForStream(labels.FromStrings(constants.PatternLabel, "svc")))
	})

	t.Run("no check without policies", func(t *testing.T) {
		c := &ChunkFilterer{}
		require.Nil(t, c.LineFilterForStream(aggStream))
	})
}
