package querylimits

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

func TestGRPCQueryLimits(t *testing.T) {
	var err error
	limits := QueryLimits{
		MaxQueryLength:          model.Duration(2 * 24 * time.Hour),
		MaxQueryLookback:        model.Duration(14 * 24 * time.Hour),
		MaxEntriesLimitPerQuery: 100,
	}
	c1 := InjectQueryLimitsIntoContext(context.Background(), limits)

	c1, err = injectIntoGRPCRequest(c1)
	require.NoError(t, err)

	c2, err := extractFromGRPCRequest(c1)
	require.NoError(t, err)
	require.Equal(t, limits, *(c2.Value(queryLimitsCtxKey).(*QueryLimits)))

	c3, err := extractFromGRPCRequest(context.Background())
	require.NoError(t, err)
	require.Nil(t, c3.Value(queryLimitsCtxKey))
}

func TestGRPCQueryLimitsContext(t *testing.T) {
	var err error
	limitsCtx := Context{
		Expr: "{app=\"test\"}",
		From: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
	}
	c1 := InjectQueryLimitsContextIntoContext(context.Background(), limitsCtx)

	c1, err = injectIntoGRPCRequest(c1)
	require.NoError(t, err)

	c2, err := extractFromGRPCRequest(c1)
	require.NoError(t, err)
	require.Equal(t, limitsCtx, *(c2.Value(queryLimitsContextCtxKey).(*Context)))

	c3, err := extractFromGRPCRequest(context.Background())
	require.NoError(t, err)
	require.Nil(t, c3.Value(queryLimitsContextCtxKey))
}

func outgoingToIncoming(ctx context.Context) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	return metadata.NewIncomingContext(context.Background(), md)
}

func TestGRPCQueryLimitsRoundTrip(t *testing.T) {
	limits := QueryLimits{MaxEntriesLimitPerQuery: 100}
	limitsCtx := Context{Expr: `{app="test"}`}

	for _, tt := range []struct {
		name string
		md   metadata.MD
	}{
		{name: "no outgoing metadata"},
		{name: "other outgoing keys", md: metadata.Pairs("x-foo", "bar")},
		{name: "existing outgoing keys", md: metadata.Pairs(lowerQueryLimitsHeaderName, "{}", lowerQueryLimitsContextHeaderName, "{}")},
		{name: "existing mixed-case outgoing keys", md: metadata.MD{HTTPHeaderQueryLimitsKey: {"{}"}, HTTPHeaderQueryLimitsContextKey: {"{}"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := InjectQueryLimitsIntoContext(context.Background(), limits)
			ctx = InjectQueryLimitsContextIntoContext(ctx, limitsCtx)
			if tt.md != nil {
				ctx = metadata.NewOutgoingContext(ctx, tt.md)
			}

			ctx, err := injectIntoGRPCRequest(ctx)
			require.NoError(t, err)
			out, _ := metadata.FromOutgoingContext(ctx)
			require.Len(t, out.Get(lowerQueryLimitsHeaderName), 1)
			require.Len(t, out.Get(lowerQueryLimitsContextHeaderName), 1)

			got, err := extractFromGRPCRequest(outgoingToIncoming(ctx))
			require.NoError(t, err)
			require.Equal(t, &limits, ExtractQueryLimitsFromContext(got))
			require.Equal(t, &limitsCtx, ExtractQueryLimitsContextFromContext(got))
		})
	}
}

func TestGRPCQueryLimitsNotSet(t *testing.T) {
	ctx := context.Background()
	got, err := injectIntoGRPCRequest(ctx)
	require.NoError(t, err)
	require.Equal(t, ctx, got)
	_, ok := metadata.FromOutgoingContext(got)
	require.False(t, ok)

	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("x-foo", "bar"))
	got, err = injectIntoGRPCRequest(ctx)
	require.NoError(t, err)
	require.Equal(t, ctx, got)
}

func TestGRPCQueryLimitsMixedCaseIncoming(t *testing.T) {
	limits := QueryLimits{MaxEntriesLimitPerQuery: 100}
	v, err := MarshalQueryLimits(&limits)
	require.NoError(t, err)

	ctx := metadata.NewIncomingContext(context.Background(), metadata.MD{HTTPHeaderQueryLimitsKey: {string(v)}})
	got, err := extractFromGRPCRequest(ctx)
	require.NoError(t, err)
	require.Equal(t, &limits, ExtractQueryLimitsFromContext(got))
}
