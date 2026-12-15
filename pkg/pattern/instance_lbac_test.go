package pattern_test

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/labelaccess"
	"github.com/grafana/loki/v3/pkg/labelaccess/types"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/pattern"
	"github.com/grafana/loki/v3/pkg/pattern/iter"

	"github.com/grafana/loki/pkg/push"
)

func TestInstanceIteratorLabelAccess(t *testing.T) {
	const tenant = "test"

	policy := func(matchers ...*types.LabelMatcher) *types.LabelPolicy {
		return &types.LabelPolicy{Selector: matchers}
	}
	eq := func(name, value string) *types.LabelMatcher {
		return &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_EQ, Name: name, Value: value}
	}
	neq := func(name, value string) *types.LabelMatcher {
		return &types.LabelMatcher{Type: types.LABEL_MATCHER_TYPE_NEQ, Name: name, Value: value}
	}

	tests := []struct {
		name     string
		policies []*types.LabelPolicy // nil means no policy in ctx
		want     []string
	}{
		{
			name: "no policy",
			want: []string{"dev", "prod"},
		},
		{
			name:     "positive policy",
			policies: []*types.LabelPolicy{policy(eq("env", "dev"))},
			want:     []string{"dev"},
		},
		{
			name:     "exclusion policy",
			policies: []*types.LabelPolicy{policy(neq("env", "prod"))},
			want:     []string{"dev"},
		},
		{
			name:     "matchers within a policy are ANDed",
			policies: []*types.LabelPolicy{policy(eq("env", "dev"), eq("team", "b"))},
			want:     []string{},
		},
		{
			name:     "multiple policies are ORed",
			policies: []*types.LabelPolicy{policy(eq("env", "dev")), policy(eq("env", "prod"))},
			want:     []string{"dev", "prod"},
		},
		{
			name:     "policy matching nothing",
			policies: []*types.LabelPolicy{policy(eq("env", "staging"))},
			want:     []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inst, err := pattern.NewTestInstance(&labelaccess.RequestChunkFilterer{})
			require.NoError(t, err)

			now := time.Now()
			err = inst.Push(context.Background(), &push.PushRequest{
				Streams: []push.Stream{
					{
						Labels:  `{env="dev", service_name="svc", team="a"}`,
						Entries: []push.Entry{{Timestamp: now, Line: "dev: user logged in"}},
					},
					{
						Labels:  `{env="prod", service_name="svc", team="a"}`,
						Entries: []push.Entry{{Timestamp: now, Line: "prod: user logged in"}},
					},
				},
			}, now, 0)
			require.NoError(t, err)

			ctx := user.InjectOrgID(context.Background(), tenant)
			if tc.policies != nil {
				ctx = labelaccess.InjectLabelMatchersContext(ctx, labelaccess.LabelPolicySet{tenant: tc.policies})
			}

			it, err := inst.Iterator(ctx, &logproto.QueryPatternsRequest{
				Query: `{service_name="svc"}`,
				Start: time.Unix(0, 0),
				End:   time.Unix(0, math.MaxInt64),
			})
			require.NoError(t, err)
			res, err := iter.ReadAll(it)
			require.NoError(t, err)

			got := []string{}
			for _, s := range res.Series {
				got = append(got, strings.TrimSuffix(s.Pattern, ": user logged in"))
			}
			require.ElementsMatch(t, tc.want, got)
		})
	}
}
