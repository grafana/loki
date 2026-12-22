package logsobj

import (
	"testing"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/scratch"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

func newTestBuilderFactory(t *testing.T, reg prometheus.Registerer, overrides TenantOverrides) *BuilderFactory {
	t.Helper()
	metrics := NewBuilderMetrics()
	require.NoError(t, metrics.Register(reg))
	bf, err := NewBuilderFactory(testBuilderConfig, scratch.NewMemory(), metrics, log.NewNopLogger(), overrides, rangeio.NewDefaultConfig)
	require.NoError(t, err)
	return bf
}

func TestBuilderFactory_NewBuilder(t *testing.T) {
	bf := newTestBuilderFactory(t, prometheus.NewRegistry(), NoTenantOverrides{})

	b, err := bf.NewBuilder(testTenant)
	require.NoError(t, err)
	require.NotNil(t, b)
}

func TestBuilderFactory_RegistersMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	newTestBuilderFactory(t, reg, NoTenantOverrides{})

	// Should be able to gather registered metrics.
	n, err := testutil.GatherAndCount(reg)
	require.NoError(t, err)
	require.Greater(t, n, 0)
}

func TestNewBuilderFactory(t *testing.T) {
	t.Run("returns an error when the overrides are nil", func(t *testing.T) {
		bf, err := NewBuilderFactory(testBuilderConfig, scratch.NewMemory(), NewBuilderMetrics(), log.NewNopLogger(), nil, rangeio.NewDefaultConfig)
		require.EqualError(t, err, "tenant overrides must not be nil")
		require.Nil(t, bf)
	})
}

func TestBuilderFactory_SetsOverridesOnBuilders(t *testing.T) {
	overrides := tenantOverrides{"tenant": {"label"}}
	bf := newTestBuilderFactory(t, prometheus.NewRegistry(), overrides)

	b, err := bf.NewBuilder(testTenant)
	require.NoError(t, err)
	require.Equal(t, overrides, b.overrides)
}
