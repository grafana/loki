// Package grpcmeta has helpers for gRPC metadata that avoid copying the whole map.
package grpcmeta

import (
	"context"

	"google.golang.org/grpc/metadata"
)

// SetOutgoing sets key to vals in the outgoing metadata of ctx, replacing any
// existing values, like metadata.MD.Set. It returns ctx unchanged if vals is empty.
func SetOutgoing(ctx context.Context, key string, vals ...string) context.Context {
	if len(vals) == 0 {
		return ctx
	}

	// Appending would duplicate an existing key, so replace it instead.
	if len(metadata.ValueFromOutgoingContext(ctx, key)) > 0 {
		md, _ := metadata.FromOutgoingContext(ctx)
		md.Set(key, vals...)
		return metadata.NewOutgoingContext(ctx, md)
	}

	if len(vals) == 1 {
		return metadata.AppendToOutgoingContext(ctx, key, vals[0])
	}
	kv := make([]string, 0, 2*len(vals))
	for _, v := range vals {
		kv = append(kv, key, v)
	}
	return metadata.AppendToOutgoingContext(ctx, kv...)
}
