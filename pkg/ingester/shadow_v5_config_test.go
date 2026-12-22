package ingester

import (
	"flag"
	"strings"
	"testing"

	"github.com/grafana/dskit/tenant"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestShadowV5Config(t *testing.T) {
	var cfg Config
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlags(flags)
	require.Empty(t, cfg.V5ShadowTenant)
	require.False(t, cfg.shadowV5EnabledFor(shadowV5SourceTenant))
	require.NoError(t, flags.Parse([]string{"-ingester.v5-shadow-tenant=" + shadowV5SourceTenant}))
	require.Equal(t, shadowV5SourceTenant, cfg.V5ShadowTenant)
	require.True(t, cfg.shadowV5EnabledFor(shadowV5SourceTenant))
	require.False(t, cfg.shadowV5EnabledFor(shadowV5Tenant))
	require.NoError(t, cfg.Validate())

	var fromYAML Config
	decoder := yaml.NewDecoder(strings.NewReader("v5_shadow_tenant: example-tenant\n"))
	decoder.KnownFields(true)
	require.NoError(t, decoder.Decode(&fromYAML))
	require.Equal(t, "example-tenant", fromYAML.V5ShadowTenant)

	for _, tc := range []struct {
		name, source, wantError string
	}{
		{"disabled", "", ""},
		{"valid", "example-tenant", ""},
		{"federated", "one|two", "source tenant"},
		{"path", "../tenant", "source tenant"},
		{"reserved", ".", "source tenant"},
		{"derived-too-long", strings.Repeat("a", tenant.MaxTenantIDLength), "derived"},
		{"max-derived-length", strings.Repeat("a", tenant.MaxTenantIDLength-len(shadowV5TenantSuffix)), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.V5ShadowTenant = tc.source
			err := cfg.Validate()
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
		})
	}
}
