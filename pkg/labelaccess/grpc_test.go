package labelaccess

import (
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

func TestGRPCLabelPolicyRoundTrip(t *testing.T) {
	policies := LabelPolicySet{
		"tenant1": {
			{Selector: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "env", "prod")}},
			{Selector: []*labels.Matcher{labels.MustNewMatcher(labels.MatchNotEqual, "classification", "secret")}},
		},
		"tenant2": {
			{Selector: []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "level", "info|warn")}},
		},
	}

	for _, tt := range []struct {
		name string
		md   metadata.MD
	}{
		{name: "no outgoing metadata"},
		// The server merges every value, so a stale header must be replaced, not appended to.
		{name: "existing outgoing header", md: metadata.Pairs(lowerLBACHeaderName, "tenant3:%7Benv%3D%22dev%22%7D")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := InjectLabelMatchersContext(t.Context(), policies)
			if tt.md != nil {
				ctx = metadata.NewOutgoingContext(ctx, tt.md)
			}

			ctx, err := injectIntoGRPCRequest(ctx)
			require.NoError(t, err)
			md, _ := metadata.FromOutgoingContext(ctx)

			got, err := extractFromGRPCRequest(metadata.NewIncomingContext(t.Context(), md))
			require.NoError(t, err)
			extracted, err := ExtractLabelMatchersContext(got)
			require.NoError(t, err)
			require.Len(t, extracted, len(policies))
			for tenant, expected := range policies {
				require.ElementsMatch(t, withoutCompiledRegex(expected), withoutCompiledRegex(extracted[tenant]))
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

func TestGRPCLabelPolicyMissingHeader(t *testing.T) {
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("x-foo", "bar"))
	got, err := extractFromGRPCRequest(ctx)
	require.NoError(t, err)
	_, err = ExtractLabelMatchersContext(got)
	require.ErrorIs(t, err, errNoMatcherSource)
}
