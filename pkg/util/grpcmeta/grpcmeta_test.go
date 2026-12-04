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
	for _, tt := range []struct {
		name   string
		ctx    func() context.Context
		key    string
		vals   []string
		expect metadata.MD
	}{
		{
			name:   "no outgoing metadata",
			ctx:    context.Background,
			key:    "x-a",
			vals:   []string{"1"},
			expect: metadata.MD{"x-a": {"1"}},
		},
		{
			name: "keeps other keys",
			ctx: func() context.Context {
				return metadata.NewOutgoingContext(context.Background(), metadata.Pairs("x-b", "2"))
			},
			key:    "x-a",
			vals:   []string{"1"},
			expect: metadata.MD{"x-a": {"1"}, "x-b": {"2"}},
		},
		{
			name: "replaces existing key",
			ctx: func() context.Context {
				return metadata.NewOutgoingContext(context.Background(), metadata.Pairs("x-a", "old", "x-b", "2"))
			},
			key:    "x-a",
			vals:   []string{"1"},
			expect: metadata.MD{"x-a": {"1"}, "x-b": {"2"}},
		},
		{
			name: "replaces existing appended key",
			ctx: func() context.Context {
				return metadata.AppendToOutgoingContext(context.Background(), "x-a", "old")
			},
			key:    "x-a",
			vals:   []string{"1"},
			expect: metadata.MD{"x-a": {"1"}},
		},
		{
			name: "replaces existing mixed-case key",
			ctx: func() context.Context {
				return metadata.NewOutgoingContext(context.Background(), metadata.MD{"X-A": {"old"}})
			},
			key:    "X-a",
			vals:   []string{"1"},
			expect: metadata.MD{"x-a": {"1"}},
		},
		{
			name:   "lowercases key",
			ctx:    context.Background,
			key:    "X-A",
			vals:   []string{"1"},
			expect: metadata.MD{"x-a": {"1"}},
		},
		{
			name: "multiple values",
			ctx: func() context.Context {
				return metadata.NewOutgoingContext(context.Background(), metadata.Pairs("x-a", "old"))
			},
			key:    "x-a",
			vals:   []string{"1", "2", "3"},
			expect: metadata.MD{"x-a": {"1", "2", "3"}},
		},
		{
			name:   "multiple values without existing key",
			ctx:    context.Background,
			key:    "x-a",
			vals:   []string{"1", "2", "3"},
			expect: metadata.MD{"x-a": {"1", "2", "3"}},
		},
		{
			name: "no values leaves metadata untouched",
			ctx: func() context.Context {
				return metadata.NewOutgoingContext(context.Background(), metadata.Pairs("x-a", "old"))
			},
			key:    "x-a",
			expect: metadata.MD{"x-a": {"old"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := metadata.FromOutgoingContext(SetOutgoing(tt.ctx(), tt.key, tt.vals...))
			require.Equal(t, tt.expect, got)

			want, _ := metadata.FromOutgoingContext(setOutgoingCopy(tt.ctx(), tt.key, tt.vals...))
			require.Equal(t, want, got, "differs from the copy-based pattern")
		})
	}
}

func TestSetOutgoingRepeated(t *testing.T) {
	ctx := SetOutgoing(context.Background(), "x-a", "1")
	ctx = SetOutgoing(ctx, "x-a", "2")
	require.Equal(t, []string{"2"}, metadata.ValueFromOutgoingContext(ctx, "x-a"))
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
