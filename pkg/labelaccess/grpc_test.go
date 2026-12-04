package labelaccess

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"

	"github.com/grafana/loki/v3/pkg/labelaccess/types"
)

func TestGRPCLabelPolicyRoundTrip(t *testing.T) {
	policies := LabelPolicySet{
		"tenant1": {
			{Selector: []*types.LabelMatcher{{Type: types.LABEL_MATCHER_TYPE_EQ, Name: "env", Value: "prod"}}},
			{Selector: []*types.LabelMatcher{{Type: types.LABEL_MATCHER_TYPE_NEQ, Name: "classification", Value: "secret"}}},
		},
		"tenant2": {
			{Selector: []*types.LabelMatcher{{Type: types.LABEL_MATCHER_TYPE_RE, Name: "level", Value: "info|warn"}}},
		},
	}

	for _, tt := range []struct {
		name string
		md   metadata.MD
	}{
		{name: "no outgoing metadata"},
		{name: "other outgoing keys", md: metadata.Pairs("x-foo", "bar")},
		{name: "existing outgoing key", md: metadata.Pairs(lowerLBACHeaderName, "tenant3:%7Benv%3D%22dev%22%7D")},
		{name: "existing mixed-case outgoing key", md: metadata.MD{HTTPHeaderKey: {"tenant3:%7Benv%3D%22dev%22%7D"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := InjectLabelMatchersContext(t.Context(), policies)
			if tt.md != nil {
				ctx = metadata.NewOutgoingContext(ctx, tt.md)
			}

			ctx, err := injectIntoGRPCRequest(ctx)
			require.NoError(t, err)
			out, _ := metadata.FromOutgoingContext(ctx)
			// One value per policy: an existing key must be replaced, not appended to.
			require.Len(t, out.Get(lowerLBACHeaderName), 3)

			got, err := extractFromGRPCRequest(metadata.NewIncomingContext(t.Context(), out))
			require.NoError(t, err)
			extracted, err := ExtractLabelMatchersContext(got)
			require.NoError(t, err)
			require.Len(t, extracted, len(policies))
			for tenant, expected := range policies {
				require.ElementsMatch(t, expected, extracted[tenant])
			}
		})
	}
}

func TestGRPCLabelPolicyEmptySet(t *testing.T) {
	ctx := InjectLabelMatchersContext(t.Context(), LabelPolicySet{})
	got, err := injectIntoGRPCRequest(ctx)
	require.NoError(t, err)
	_, ok := metadata.FromOutgoingContext(got)
	require.False(t, ok)
}

func TestGRPCLabelPolicyExtract(t *testing.T) {
	const value = "tenant1:%7Benv%3D%22prod%22%7D"

	t.Run("mixed-case incoming key", func(t *testing.T) {
		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{HTTPHeaderKey: {value}})
		got, err := extractFromGRPCRequest(ctx)
		require.NoError(t, err)
		extracted, err := ExtractLabelMatchersContext(got)
		require.NoError(t, err)
		require.Len(t, extracted["tenant1"], 1)
	})

	t.Run("missing key", func(t *testing.T) {
		ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("x-foo", "bar"))
		got, err := extractFromGRPCRequest(ctx)
		require.NoError(t, err)
		_, err = ExtractLabelMatchersContext(got)
		require.ErrorIs(t, err, errNoMatcherSource)
	})

	t.Run("no incoming metadata", func(t *testing.T) {
		got, err := extractFromGRPCRequest(t.Context())
		require.NoError(t, err)
		_, err = ExtractLabelMatchersContext(got)
		require.ErrorIs(t, err, errNoMatcherSource)
	})
}
