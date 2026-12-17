package querylimits

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/grafana/loki/v3/pkg/util/grpcmeta"
)

const (
	lowerQueryLimitsHeaderName        = "x-loki-query-limits"
	lowerQueryLimitsContextHeaderName = "x-loki-query-limits-context"
)

func injectIntoGRPCRequest(ctx context.Context) (context.Context, error) {
	limits := ExtractQueryLimitsFromContext(ctx)
	limitsCtx := ExtractQueryLimitsContextFromContext(ctx)

	if limits != nil {
		headerValue, err := MarshalQueryLimits(limits)
		if err != nil {
			return nil, err
		}
		ctx = grpcmeta.SetOutgoing(ctx, lowerQueryLimitsHeaderName, string(headerValue))
	}

	if limitsCtx != nil {
		headerValue, err := MarshalQueryLimitsContext(limitsCtx)
		if err != nil {
			return nil, err
		}
		ctx = grpcmeta.SetOutgoing(ctx, lowerQueryLimitsContextHeaderName, string(headerValue))
	}

	return ctx, nil
}

func ClientQueryLimitsInterceptor(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	ctx, err := injectIntoGRPCRequest(ctx)
	if err != nil {
		return err
	}

	return invoker(ctx, method, req, reply, cc, opts...)
}

func StreamClientQueryLimitsInterceptor(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	ctx, err := injectIntoGRPCRequest(ctx)
	if err != nil {
		return nil, err
	}

	return streamer(ctx, desc, cc, method, opts...)
}

func extractFromGRPCRequest(ctx context.Context) (context.Context, error) {
	headerValues := metadata.ValueFromIncomingContext(ctx, lowerQueryLimitsHeaderName)
	if len(headerValues) > 0 {
		// Pick first header
		limits, err := UnmarshalQueryLimits([]byte(headerValues[0]))
		if err != nil {
			return ctx, err
		}
		ctx = InjectQueryLimitsIntoContext(ctx, *limits)
	}

	// Extract QueryLimitsContext if present
	headerContextValues := metadata.ValueFromIncomingContext(ctx, lowerQueryLimitsContextHeaderName)
	if len(headerContextValues) > 0 {
		// Pick first header
		limitsCtx, err := UnmarshalQueryLimitsContext([]byte(headerContextValues[0]))
		if err != nil {
			return ctx, err
		}
		ctx = InjectQueryLimitsContextIntoContext(ctx, *limitsCtx)
	}

	return ctx, nil
}

func ServerQueryLimitsInterceptor(ctx context.Context, req interface{}, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	ctx, err := extractFromGRPCRequest(ctx)
	if err != nil {
		return nil, err
	}

	return handler(ctx, req)
}

func StreamServerQueryLimitsInterceptor(srv interface{}, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	ctx, err := extractFromGRPCRequest(ss.Context())
	if err != nil {
		return err
	}

	return handler(srv, serverStream{
		ctx:          ctx,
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
