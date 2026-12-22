package util

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// SampleHashVersionHeader negotiates sample identity on ingester RPCs. Absence
// means legacy, so old clients never receive a changed identity accidentally.
const SampleHashVersionHeader = "loki-sample-hash-version"

// ErrSampleHashVersionUnsupported requires retrying all query sources with the
// legacy identity, before consuming any of their samples.
var ErrSampleHashVersionUnsupported = errors.New("ingester did not acknowledge sample hash version 2")

// SampleHashOutgoingContext propagates the local choice without mutating shared
// metadata. A legacy retry removes any inherited V2 request.
func SampleHashOutgoingContext(ctx context.Context) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Delete(SampleHashVersionHeader)
	if SampleHashVersionFromContext(ctx) == SampleHashV2 {
		md.Set(SampleHashVersionHeader, "2")
	}
	return metadata.NewOutgoingContext(ctx, md)
}

// AcceptSampleHashVersion enables V2 only for an explicit RPC request, and
// acknowledges it before sending samples. Unknown versions fail closed.
func AcceptSampleHashVersion(ctx context.Context, sendHeader func(metadata.MD) error) (context.Context, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get(SampleHashVersionHeader)
	if len(values) == 0 {
		return WithSampleHashVersion(ctx, SampleHashLegacy), nil
	}
	if len(values) != 1 || values[0] != "2" {
		return nil, status.Error(codes.InvalidArgument, "unsupported sample hash version")
	}
	if err := sendHeader(metadata.Pairs(SampleHashVersionHeader, "2")); err != nil {
		return nil, err
	}
	return WithSampleHashVersion(ctx, SampleHashV2), nil
}

// CheckSampleHashVersion rejects silently ignored negotiation by older servers.
func CheckSampleHashVersion(ctx context.Context, header metadata.MD) error {
	if SampleHashVersionFromContext(ctx) != SampleHashV2 {
		return nil
	}
	values := header.Get(SampleHashVersionHeader)
	if len(values) != 1 || values[0] != "2" {
		return ErrSampleHashVersionUnsupported
	}
	return nil
}
