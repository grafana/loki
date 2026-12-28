package httpgrpc_test

import (
	"net/http"
	"testing"

	"github.com/grafana/dskit/httpgrpc"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	lokigrpc "github.com/grafana/loki/v3/pkg/util/httpgrpc"
)

func TestHeadersCarrierExtractsTraceFromHTTPHeaders(t *testing.T) {
	parent := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{2},
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(t.Context(), parent)

	propagator := propagation.TraceContext{}
	header := make(http.Header)
	propagator.Inject(ctx, propagation.HeaderCarrier(header))
	req := &httpgrpc.HTTPRequest{Headers: httpgrpc.FromHeader(header)}

	extracted := propagator.Extract(t.Context(), (*lokigrpc.HeadersCarrier)(req))
	require.Equal(t, parent.WithRemote(true), trace.SpanContextFromContext(extracted))
}
