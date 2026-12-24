package queryrange

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/server"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	logqlerr "github.com/grafana/loki/v3/pkg/logql/errors"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	serverutil "github.com/grafana/loki/v3/pkg/util/server"
)

func TestStatusCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"success", nil, "200"},
		{"httpgrpc error keeps its code", httpgrpc.Errorf(http.StatusTooManyRequests, "slow down"), "429"},
		{"cancelled sub-query", context.Canceled, fmt.Sprint(serverutil.StatusClientClosedRequest)},
		{"wrapped cancellation", fmt.Errorf("fetching chunks: %w", context.Canceled), fmt.Sprint(serverutil.StatusClientClosedRequest)},
		{"deadline exceeded", context.DeadlineExceeded, "504"},
		{"parse error", logqlerr.ErrParse, "400"},
		{"other error", errors.New("boom"), "500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, statusCode(tc.err))
		})
	}
}

func TestInstrument_CancelledSubQueryIsNot500(t *testing.T) {
	reg := prometheus.NewRegistry()
	metrics := server.NewServerMetrics(server.Config{Registerer: reg})
	handler := Instrument{Metrics: metrics}.Wrap(queryrangebase.HandlerFunc(
		func(context.Context, queryrangebase.Request) (queryrangebase.Response, error) {
			return nil, context.Canceled
		}))

	req := &LokiRequest{
		Query:   `{app="foo"}`,
		Limit:   26,
		StartTs: time.Unix(0, 0),
		EndTs:   time.Unix(3600, 0),
		Path:    "/loki/api/v1/query_range",
	}
	_, err := handler.Do(context.Background(), req)
	require.ErrorIs(t, err, context.Canceled)

	families, err := reg.Gather()
	require.NoError(t, err)
	statuses := map[string]uint64{}
	for _, mf := range families {
		if mf.GetName() != "request_duration_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "status_code" {
					statuses[l.GetValue()] += m.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	require.Equal(t, map[string]uint64{"499": 1}, statuses)
}
