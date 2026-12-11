package querylimits

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

// outgoingToIncoming hands the sent metadata to a fresh server context, so
// extraction can't see values left in the client context.
func outgoingToIncoming(ctx context.Context) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	return metadata.NewIncomingContext(context.Background(), md)
}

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

	c2, err := extractFromGRPCRequest(outgoingToIncoming(c1))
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

	c2, err := extractFromGRPCRequest(outgoingToIncoming(c1))
	require.NoError(t, err)
	require.Equal(t, limitsCtx, *(c2.Value(queryLimitsContextCtxKey).(*Context)))

	c3, err := extractFromGRPCRequest(context.Background())
	require.NoError(t, err)
	require.Nil(t, c3.Value(queryLimitsContextCtxKey))
}

func TestGRPCQueryLimitsNotSet(t *testing.T) {
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("x-foo", "bar"))
	got, err := injectIntoGRPCRequest(ctx)
	require.NoError(t, err)
	require.Equal(t, ctx, got)
}
