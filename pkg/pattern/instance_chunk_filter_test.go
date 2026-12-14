package pattern

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/pattern/aggregation"
	"github.com/grafana/loki/v3/pkg/pattern/drain"
	"github.com/grafana/loki/v3/pkg/pattern/iter"
	"github.com/grafana/loki/v3/pkg/storage/chunk"

	"github.com/grafana/loki/pkg/push"
)

// envFilterer is a chunk.RequestChunkFilterer that filters the streams whose env label equals
// the value the request context carries under envFilterKey.
type envFilterer struct{}

type envFilterKey struct{}

func (envFilterer) ForRequest(ctx context.Context) chunk.Filterer {
	env, ok := ctx.Value(envFilterKey{}).(string)
	if !ok {
		return nil
	}
	return envFilter{env: env}
}

type envFilter struct{ env string }

func (f envFilter) ShouldFilter(lbs labels.Labels) bool { return lbs.Get("env") == f.env }
func (f envFilter) ShouldFilterReadingLines(lbs labels.Labels) bool {
	return f.ShouldFilter(lbs)
}
func (f envFilter) LineFilterForStream(labels.Labels) func([]byte) bool { return nil }
func (f envFilter) RequiredLabelNames() []string                        { return []string{"env"} }

func TestInstanceIteratorAppliesChunkFilterer(t *testing.T) {
	tests := []struct {
		name      string
		filterEnv *string // nil means the request carries no filter
		want      []string
	}{
		{name: "no filter", want: []string{"dev", "prod"}},
		{name: "filters dev", filterEnv: ptr("dev"), want: []string{"prod"}},
		{name: "filters prod", filterEnv: ptr("prod"), want: []string{"dev"}},
		{name: "filter matching nothing", filterEnv: ptr("staging"), want: []string{"dev", "prod"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ingesterID := "test"
			fakeRing := &fakeRing{}
			fakeRing.On("Get", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Return(ring.ReplicationSet{
					Instances: []ring.InstanceDesc{{Id: ingesterID, Addr: ingesterID}},
				}, nil)

			inst, err := newInstance(
				"test",
				log.NewNopLogger(),
				newIngesterMetrics(nil, "test"),
				drain.DefaultConfig(),
				&fakeLimits{},
				&fakeRingClient{ring: fakeRing},
				ingesterID,
				nil,
				nil,
				aggregation.NewMetrics(nil),
				0.99,
				envFilterer{},
			)
			require.NoError(t, err)

			now := time.Now()
			err = inst.Push(context.Background(), &push.PushRequest{
				Streams: []push.Stream{
					{
						Labels:  `{env="dev", service_name="svc"}`,
						Entries: []push.Entry{{Timestamp: now, Line: "dev: user logged in"}},
					},
					{
						Labels:  `{env="prod", service_name="svc"}`,
						Entries: []push.Entry{{Timestamp: now, Line: "prod: user logged in"}},
					},
				},
			})
			require.NoError(t, err)

			ctx := context.Background()
			if tc.filterEnv != nil {
				ctx = context.WithValue(ctx, envFilterKey{}, *tc.filterEnv)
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

func ptr[T any](v T) *T { return &v }
