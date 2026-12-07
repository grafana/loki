package grpcmeta

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

// setOutgoingCopy is the copy-based pattern that SetOutgoing replaces.
func setOutgoingCopy(ctx context.Context, key string, vals ...string) context.Context {
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		md = metadata.New(map[string]string{})
	}
	md = md.Copy()
	md.Set(key, vals...)
	return metadata.NewOutgoingContext(ctx, md)
}

func TestSetOutgoing(t *testing.T) {
	withMD := func(kv ...string) func() context.Context {
		return func() context.Context {
			return metadata.NewOutgoingContext(context.Background(), metadata.Pairs(kv...))
		}
	}

	for _, tt := range []struct {
		name   string
		ctx    func() context.Context
		vals   []string
		expect metadata.MD
	}{
		{
			name:   "appends when key is absent",
			ctx:    withMD("x-b", "2"),
			vals:   []string{"1"},
			expect: metadata.MD{"x-a": {"1"}, "x-b": {"2"}},
		},
		{
			name:   "replaces existing key",
			ctx:    withMD("x-a", "old", "x-b", "2"),
			vals:   []string{"1"},
			expect: metadata.MD{"x-a": {"1"}, "x-b": {"2"}},
		},
		{
			name: "replaces key set by an earlier call",
			ctx: func() context.Context {
				return SetOutgoing(context.Background(), "x-a", "old")
			},
			vals:   []string{"1"},
			expect: metadata.MD{"x-a": {"1"}},
		},
		{
			name:   "appends multiple values",
			ctx:    context.Background,
			vals:   []string{"1", "2", "3"},
			expect: metadata.MD{"x-a": {"1", "2", "3"}},
		},
		{
			name:   "replaces existing key with multiple values",
			ctx:    withMD("x-a", "old"),
			vals:   []string{"1", "2", "3"},
			expect: metadata.MD{"x-a": {"1", "2", "3"}},
		},
		{
			name:   "no values leaves metadata untouched",
			ctx:    withMD("x-a", "old"),
			expect: metadata.MD{"x-a": {"old"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := metadata.FromOutgoingContext(SetOutgoing(tt.ctx(), "x-a", tt.vals...))
			require.Equal(t, tt.expect, got)

			want, _ := metadata.FromOutgoingContext(setOutgoingCopy(tt.ctx(), "x-a", tt.vals...))
			require.Equal(t, want, got, "differs from the copy-based pattern")
		})
	}
}

func BenchmarkSetOutgoing(b *testing.B) {
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
		"x-scope-orgid", "tenant-a",
		"traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
	))
	for _, bc := range []struct {
		name string
		fn   func(context.Context, string, ...string) context.Context
	}{
		{name: "copy", fn: setOutgoingCopy},
		{name: "append", fn: SetOutgoing},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = bc.fn(ctx, "x-query-tags", "source=bench")
			}
		})
	}
}
