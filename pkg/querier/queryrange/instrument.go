package queryrange

import (
	"context"
	"strconv"
	"time"

	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/instrument"
	"github.com/grafana/dskit/middleware"

	"github.com/grafana/dskit/server"

	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	serverutil "github.com/grafana/loki/v3/pkg/util/server"
)

const (
	method = "GET"
)

type Instrument struct {
	*server.Metrics
}

var _ queryrangebase.Middleware = Instrument{}

// Wrap implements the queryrangebase.Middleware
func (i Instrument) Wrap(next queryrangebase.Handler) queryrangebase.Handler {
	return queryrangebase.HandlerFunc(func(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
		route := DefaultCodec.Path(r)
		route = middleware.MakeLabelValue(route)
		inflight := i.InflightRequests.WithLabelValues(method, route)
		inflight.Inc()
		defer inflight.Dec()

		begin := time.Now()
		result, err := next.Do(ctx, r)
		i.observe(ctx, route, err, time.Since(begin))

		return result, err
	})
}

func (i Instrument) observe(ctx context.Context, route string, err error, duration time.Duration) {
	instrument.ObserveWithExemplar(ctx, i.RequestDuration.WithLabelValues(method, route, statusCode(err), "false"), duration.Seconds())
}

// statusCode returns the status code label for a request that ended with err.
// An httpgrpc error keeps its own code. Any other error is classified like the
// HTTP response Loki sends for it, so a sub-query cancelled by the query
// frontend is recorded as 499 rather than 500.
func statusCode(err error) string {
	if err == nil {
		return "200"
	}
	if errResp, ok := httpgrpc.HTTPResponseFromError(err); ok {
		return strconv.Itoa(int(errResp.Code))
	}
	code, _ := serverutil.ClientHTTPStatusAndError(err)
	return strconv.Itoa(code)
}

type Tracer struct{}

var _ queryrangebase.Middleware = Tracer{}

// Wrap implements the queryrangebase.Middleware
func (t Tracer) Wrap(next queryrangebase.Handler) queryrangebase.Handler {
	return queryrangebase.HandlerFunc(func(ctx context.Context, r queryrangebase.Request) (queryrangebase.Response, error) {
		route := DefaultCodec.Path(r)
		route = middleware.MakeLabelValue(route)
		ctx, span := tracer.Start(ctx, route)
		defer span.End()

		return next.Do(ctx, r)
	})
}
