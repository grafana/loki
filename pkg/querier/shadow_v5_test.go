package querier

import (
	"context"
	"flag"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/tenant"
	"github.com/grafana/dskit/user"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"

	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	"github.com/grafana/loki/v3/pkg/querier/testutil"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/validation"
)

func TestQuerierV5ShadowTenantConfig(t *testing.T) {
	var cfg Config
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlags(flags)
	require.Empty(t, cfg.V5ShadowTenant)
	require.NoError(t, flags.Parse([]string{"-querier.v5-shadow-tenant=example-v5"}))
	require.Equal(t, "example-v5", cfg.V5ShadowTenant)
	require.NoError(t, cfg.Validate())

	var decoded Config
	decoder := yaml.NewDecoder(strings.NewReader("v5_shadow_tenant: example-v5\n"))
	decoder.KnownFields(true)
	require.NoError(t, decoder.Decode(&decoded))
	require.Equal(t, "example-v5", decoded.V5ShadowTenant)

	for _, tc := range []struct {
		name, id string
		valid    bool
	}{
		{"disabled", "", true},
		{"exact-tenant-without-suffix", "example", true},
		{"shadow", "example-v5", true},
		{"federated", "one|two", false},
		{"path", "../example", false},
		{"reserved", ".", false},
		{"max-length", strings.Repeat("a", tenant.MaxTenantIDLength), true},
		{"too-long", strings.Repeat("a", tenant.MaxTenantIDLength+1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.V5ShadowTenant = tc.id
			if tc.valid {
				require.NoError(t, cfg.Validate())
			} else {
				require.ErrorContains(t, cfg.Validate(), "invalid querier v5 shadow tenant")
			}
		})
	}
}

func TestQuerierV5ShadowTenantSelectSamples(t *testing.T) {
	for _, tc := range []struct {
		name, shadowTenant, queryTenants string
		schemaV5                         bool
		want                             map[string]uint8
	}{
		{"default-legacy", "", "source-v5", false, map[string]uint8{"source-v5": util.SampleHashLegacy}},
		{"schema-default-preserved", "", "source", true, map[string]uint8{"source": util.SampleHashV2}},
		{"shadow-without-schema-override", "source-v5", "other|source|source-v5", false, map[string]uint8{"other": util.SampleHashLegacy, "source": util.SampleHashLegacy, "source-v5": util.SampleHashV2}},
		{"shadow-restricts-schema-enablement", "source-v5", "other|source|source-v5", true, map[string]uint8{"other": util.SampleHashLegacy, "source": util.SampleHashLegacy, "source-v5": util.SampleHashV2}},
		{"exact-match-only", "source-v5", "source-v5-other", true, map[string]uint8{"source-v5-other": util.SampleHashLegacy}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			store := newStoreMock()
			for id, version := range tc.want {
				store.On("SelectSamples", mock.MatchedBy(func(ctx context.Context) bool {
					actualID, err := tenant.TenantID(ctx)
					return err == nil && actualID == id && util.SampleHashVersionFromContext(ctx) == version
				}), mock.Anything).Return(iter.NewSeriesIterator(logproto.Series{
					Labels: `{job="test"}`, StreamHash: 1,
					Samples: []logproto.Sample{{Timestamp: now.UnixNano(), Value: 1, Hash: 1}},
				}), nil).Once()
			}
			limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
			require.NoError(t, err)
			cfg := Config{QueryStoreOnly: true, EnableChunkV5: tc.schemaV5, V5ShadowTenant: tc.shadowTenant}
			q, err := New(cfg, store, nil, nil, limits, &mockDeleteGettter{}, log.NewNopLogger(), nil, 0, 0)
			require.NoError(t, err)
			query := `count_over_time({job="test"}[1m])`
			params := logql.SelectSampleParams{SampleQueryRequest: &logproto.SampleQueryRequest{
				Selector: query, Start: now.Add(-time.Minute), End: now.Add(time.Second),
				Plan: testutil.MustPlan(query), Order: logproto.SAMPLE_ORDER_BY_TIMESTAMP,
			}}
			// A preexisting V2 context must not leak into nonmatching tenants.
			ctx := user.InjectOrgID(util.WithSampleHashVersion(context.Background(), util.SampleHashV2), tc.queryTenants)
			it, err := NewMultiTenantQuerier(q, log.NewNopLogger()).SelectSamples(ctx, params)
			require.NoError(t, err)
			count := 0
			for it.Next() {
				count++
				require.Equal(t, float64(1), it.At().Value)
			}
			require.NoError(t, it.Err())
			require.NoError(t, it.Close())
			require.Equal(t, len(tc.want), count)
			store.AssertExpectations(t)
		})
	}
}
