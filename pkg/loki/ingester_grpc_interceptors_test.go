package loki

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/grafana/loki/v3/pkg/util/httpreq"
)

func BenchmarkIngesterGRPCServerInterceptors(b *testing.B) {
	var l Loki
	_, err := l.initIngesterGRPCInterceptors()
	require.NoError(b, err)

	info := &grpc.UnaryServerInfo{FullMethod: "/logproto.Pusher/Push"}
	handler := grpc.UnaryHandler(func(context.Context, any) (any, error) { return nil, nil })
	for i := len(l.Cfg.Server.GRPCMiddleware) - 1; i >= 0; i-- {
		interceptor, next := l.Cfg.Server.GRPCMiddleware[i], handler
		handler = func(ctx context.Context, req any) (any, error) {
			return interceptor(ctx, req, info, next)
		}
	}

	// Synthetic metadata, shaped like a distributor-to-ingester Push.
	base := metadata.MD{
		":authority":           {"ingester-0.ingester:9095"},
		"content-type":         {"application/grpc"},
		"user-agent":           {"grpc-go/1.85.0"},
		"grpc-accept-encoding": {"gzip"},
		"grpc-timeout":         {"4999898u"},
		"te":                   {"trailers"},
		"x-scope-orgid":        {"tenant-a"},
		"traceparent":          {"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"},
	}
	withHeaders := base.Copy()
	withHeaders.Set(string(httpreq.QueryTagsHTTPHeader), "source=bench")
	withHeaders.Set(httpreq.LokiDisablePipelineWrappersHeader, "true")
	withHeaders.Set("x-loki-ingestion-policy", "policy-a")

	for _, bc := range []struct {
		name string
		md   metadata.MD
	}{
		{name: "no loki headers", md: base},
		{name: "all loki headers", md: withHeaders},
	} {
		b.Run(bc.name, func(b *testing.B) {
			ctx := metadata.NewIncomingContext(context.Background(), bc.md)
			b.ReportAllocs()
			for b.Loop() {
				_, _ = handler(ctx, nil)
			}
		})
	}
}
