package server

import (
	"context"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/grafana/loki/v3/pkg/util/grpcmeta"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
)

// Lowercase so metadata lookups take the exact-match path.
var lowerQueryTagsHeaderName = strings.ToLower(string(httpreq.QueryTagsHTTPHeader))

func getQueryTags(ctx context.Context) string {
	v, _ := ctx.Value(httpreq.QueryTagsHTTPHeader).(string)
	return v
}

func injectIntoGRPCRequest(ctx context.Context) context.Context {
	queryTags := getQueryTags(ctx)
	if queryTags == "" {
		return ctx
	}

	return grpcmeta.SetOutgoing(ctx, lowerQueryTagsHeaderName, queryTags)
}

func extractFromGRPCRequest(ctx context.Context) context.Context {
	headerValues := metadata.ValueFromIncomingContext(ctx, lowerQueryTagsHeaderName)
	if len(headerValues) == 0 {
		return ctx
	}

	return context.WithValue(ctx, httpreq.QueryTagsHTTPHeader, headerValues[0])
}

// UnaryClientQueryTagsInterceptor propagates the query tags from the context to gRPC metadata, which eventually ends up as a HTTP2 header.
// For unary gRPC requests.
func UnaryClientQueryTagsInterceptor(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	return invoker(injectIntoGRPCRequest(ctx), method, req, reply, cc, opts...)
}

// StreamClientQueryTagsInterceptor propagates the query tags from the context to gRPC metadata, which eventually ends up as a HTTP2 header.
// For streaming gRPC requests.
func StreamClientQueryTagsInterceptor(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return streamer(injectIntoGRPCRequest(ctx), desc, cc, method, opts...)
}

// UnaryServerQueryTagsInterceptor propagates the query tags from the gRPC metadata back to our context for unary gRPC requests.
func UnaryServerQueryTagsInterceptor(ctx context.Context, req interface{}, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	return handler(extractFromGRPCRequest(ctx), req)
}

// StreamServerQueryTagsInterceptor propagates the query tags from the gRPC metadata back to our context for streaming gRPC requests.
func StreamServerQueryTagsInterceptor(srv interface{}, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	return handler(srv, serverStream{
		ctx:          extractFromGRPCRequest(ss.Context()),
		ServerStream: ss,
	})
}

type serverStream struct {
	ctx context.Context
	grpc.ServerStream
}

func (ss serverStream) Context() context.Context {
	return ss.ctx
}
