package logsobj

import (
	"errors"

	"github.com/go-kit/log"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/scratch"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// A BuilderFactory is used to create builders.
type BuilderFactory struct {
	cfg          BuilderBaseConfig
	scratchStore scratch.Store
	overrides    TenantOverrides
	logger       log.Logger
	metrics      *BuilderMetrics

	newRangeIOConfig func() (rangeio.Config, error)
}

// NewBuilderFactory validates the config, reports related metrics, and returns a factory that is prepared to create new
// builders. It returns an error if overrides or newRangeIOConfig is nil.
//
// Each object that a builder flushes reads with a new config from newRangeIOConfig. See
// [dataobj.WithRangeIOConfig].
func NewBuilderFactory(
	cfg BuilderBaseConfig,
	scratchStore scratch.Store,
	metrics *BuilderMetrics,
	logger log.Logger,
	overrides TenantOverrides,
	newRangeIOConfig func() (rangeio.Config, error),
) (*BuilderFactory, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if overrides == nil {
		return nil, errNilOverrides
	}
	if newRangeIOConfig == nil {
		return nil, errors.New("range I/O config function is required")
	}
	metrics.ObserveConfig(cfg)

	return &BuilderFactory{
		cfg:          cfg,
		scratchStore: scratchStore,
		metrics:      metrics,
		logger:       logger,
		overrides:    overrides,

		newRangeIOConfig: newRangeIOConfig,
	}, nil
}

// NewBuilder returns a new builder for tenant, or an error. The returned
// builder shares the factory's [BuilderMetrics].
func (f *BuilderFactory) NewBuilder(tenant string) (*Builder, error) {
	return NewBuilder(tenant, f.cfg, f.scratchStore, f.metrics, f.logger, f.overrides, dataobj.WithRangeIOConfig(f.newRangeIOConfig))
}
