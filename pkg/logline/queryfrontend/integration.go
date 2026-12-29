package queryfrontend

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/loki/v3/pkg/logline/indexprogress"
	logline_query_limits "github.com/grafana/loki/v3/pkg/logline/queryfrontend/limits"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/querier/queryrange/queryrangebase"
	"github.com/grafana/loki/v3/pkg/storage/bucket"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/storage/config"

	"github.com/grafana/loki/v3/pkg/logline/hintprovider"
	"github.com/grafana/loki/v3/pkg/logline/store"
)

// lenientRegisterer wraps a prometheus.Registerer to swallow duplicate
// registration errors instead of panicking. Loki's middleware stack creates
// multiple caches that each initialise a DNS provider registering the same
// metrics; in the full Loki binary these are de-duped, but this integration
// can initialize additional cache clients.
type lenientRegisterer struct {
	prometheus.Registerer
}

func (r lenientRegisterer) Register(c prometheus.Collector) error {
	err := r.Registerer.Register(c)
	if err == nil {
		return nil
	}
	var are prometheus.AlreadyRegisteredError
	if errors.As(err, &are) {
		return nil
	}
	return err
}

func (r lenientRegisterer) MustRegister(cs ...prometheus.Collector) {
	for _, c := range cs {
		if err := r.Register(c); err != nil {
			panic(err)
		}
	}
}

// Deps is what the middleware needs from the surrounding Loki config.
type Deps struct {
	// Store is the shared logline.store section.
	Store store.Config
	// SchemaConfig and ObjectStore locate the bucket the index lives in.
	SchemaConfig config.SchemaConfig
	ObjectStore  bucket.ConfigWithNamedStores
	// ResultsCache is the query-range results cache config. The hint cache
	// reuses its backend under its own key prefix.
	ResultsCache cache.Config
	// QueryIngestersWithin is querier.query_ingesters_within.
	QueryIngestersWithin time.Duration
	// IndexProgress is the shared logline.index_progress section, with its
	// Source filled in from the root kafka_config and the builder's consumer
	// group. Mode off reads no Kafka.
	IndexProgress indexprogress.Config
}

type identityMiddleware struct{}

func (identityMiddleware) Wrap(next queryrangebase.Handler) queryrangebase.Handler { return next }

// WrapMiddleware builds and injects logline query middlewares around an
// existing Loki queryrange middleware stack. It creates and owns a store
// service lifecycle for index polling.
//
// Returns:
//   - wrapped middleware
//   - store polling service (start/stop managed by caller)
//   - cleanup function (idempotent; stops hint cache)
func WrapMiddleware(
	cfg Config,
	deps Deps,
	limits logline_query_limits.Limits,
	existing queryrangebase.Middleware,
	logger log.Logger,
	reg prometheus.Registerer,
) (queryrangebase.Middleware, services.Service, func(), error) {
	if !cfg.Enabled {
		if existing == nil {
			existing = identityMiddleware{}
		}
		return existing, nil, func() {}, nil
	}
	if err := cfg.Validate(); err != nil {
		return nil, nil, nil, fmt.Errorf("invalid logline config: %w", err)
	}

	lokiQIW := deps.QueryIngestersWithin
	if lokiQIW == 0 {
		lokiQIW = store.DefaultQueryIngestersWithin
	}
	// The store comes from the shared logline.store section, the single owner
	// of it, so the read path cannot drift from the index the builder writes.
	storeCfg := deps.Store
	storeCfg.QueryIngestersWithin = lokiQIW
	if storeCfg.PollInterval == 0 {
		storeCfg.PollInterval = store.DefaultPollInterval
	}

	// The poller is created first so the store can hold it. In mode off it is
	// nil: no Kafka is read and the cutoff is the default (lokiQIW before now).
	progressCfg := deps.IndexProgress
	progressCfg.Fallback = storeCfg.QueryIngestersWithin
	progress, err := indexprogress.New(progressCfg, logger, reg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create index progress poller: %w", err)
	}

	// A nil poller must not reach WithIndexProgress: it takes an interface, so it would hold a typed nil pointer.
	var storeOpts []store.Option
	if progress != nil {
		storeOpts = append(storeOpts, store.WithIndexProgress(progress))
	}

	indexStore, err := store.New(
		context.Background(),
		deps.SchemaConfig,
		deps.ObjectStore,
		storeCfg,
		logger,
		prometheus.WrapRegistererWith(prometheus.Labels{"component": "query-frontend"}, reg),
		storeOpts...,
	)
	if err != nil {
		progress.Close()
		return nil, nil, nil, fmt.Errorf("create logline index store: %w", err)
	}

	wrapped, hintCache, err := WrapMiddlewareWithStore(
		cfg,
		deps,
		limits,
		indexStore,
		existing,
		logger,
		reg,
	)
	if err != nil {
		progress.Close()
		return nil, nil, nil, err
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			if hintCache != nil {
				hintCache.Stop()
			}
		})
	}

	var svc = store.NewPollingService(indexStore, "", func(_ error) error {
		cleanup()
		return nil
	})
	svc = progress.RunWith(svc)

	return wrapped, svc, cleanup, nil
}

// WrapMiddlewareWithStore injects logline middlewares around an existing
// middleware stack using a caller-provided index store.
func WrapMiddlewareWithStore(
	cfg Config,
	deps Deps,
	limits logline_query_limits.Limits,
	indexStore *store.Store,
	existing queryrangebase.Middleware,
	logger log.Logger,
	reg prometheus.Registerer,
) (queryrangebase.Middleware, cache.Cache, error) {
	if indexStore == nil {
		return nil, nil, fmt.Errorf("index store cannot be nil")
	}
	if err := cfg.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid query frontend config: %w", err)
	}

	if logger == nil {
		logger = log.NewNopLogger()
	}
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	reg = lenientRegisterer{reg}

	metrics := NewMetrics(reg)
	baseHintProvider, err := hintprovider.NewLoglineHintProvider(
		indexStore,
		cfg.NgramLength,
		cfg.MaxHintParallel,
		cfg.MaxConjunctions,
		nil,
		logger,
		// QF should not have a metadata cache
		nil,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("create hint provider: %w", err)
	}

	var hintCache cache.Cache
	if cfg.HintCacheTTL > 0 {
		hintCacheCfg := deps.ResultsCache
		hintCacheCfg.Prefix = "logline-hint-cache."
		hintCacheCfg.DefaultValidity = cfg.HintCacheTTL
		hintCacheCfg.Memcache.Expiration = cfg.HintCacheTTL
		hintCacheCfg.Redis.Expiration = cfg.HintCacheTTL
		hintCacheCfg.EmbeddedCache.TTL = cfg.HintCacheTTL

		// Fall back to an in-process embedded cache when the Loki config
		// doesn't provide an external cache backend (memcached/redis).
		if !cache.IsMemcacheSet(hintCacheCfg) && !cache.IsRedisSet(hintCacheCfg) {
			hintCacheCfg.EmbeddedCache.Enabled = true
			hintCacheCfg.EmbeddedCache.MaxSizeMB = cfg.HintCacheMaxSizeMB
		}

		if cache.IsCacheConfigured(hintCacheCfg) {
			hintCache, err = cache.New(hintCacheCfg, reg, logger, stats.CacheType("logline-hints"), "logline")
			if err != nil {
				return nil, nil, fmt.Errorf("create hint cache: %w", err)
			}
		}
	}

	prefetchMW := NewLoglinePrefetchMiddleware(baseHintProvider, hintCache, cfg, indexStore.IngesterCutoff, limits, metrics, logger, reg)
	filterMW := NewLoglineFilterMiddleware(cfg.HintTimeout, metrics, logger)

	if existing == nil {
		existing = identityMiddleware{}
	}

	wrapped := queryrangebase.MergeMiddlewares(prefetchMW, existing, filterMW)
	return wrapped, hintCache, nil
}
