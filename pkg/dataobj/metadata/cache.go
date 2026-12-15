package metadata

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"

	"github.com/grafana/loki/v3/pkg/dataobj/bucketstat"
	"github.com/grafana/loki/v3/pkg/logql/model/stats"
	"github.com/grafana/loki/v3/pkg/storage/chunk/cache"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	"github.com/grafana/loki/v3/pkg/xcap"
)

// keyPrefix namespaces entries and versions the on-wire format. Bump the version to invalidate old
// entries after a format change.
const keyPrefix = "dataobj-metadata/v1:"

// CacheConfig configures the metadata cache: the backend and the time limits of a Cache.
type CacheConfig struct {
	cache.Config `yaml:",inline"`

	// LookupTimeout limits a shared lookup in the backend. No call can cancel the lookup, so a stuck
	// backend would keep it open without this limit. It must be positive.
	LookupTimeout time.Duration `yaml:"lookup_timeout" category:"experimental"`
	// LoadTimeout limits a shared load from object storage and the store that follows it. It starts
	// when the lookup ends. It must be positive.
	LoadTimeout time.Duration `yaml:"load_timeout" category:"experimental"`
}

// RegisterFlags registers the flags of the config without a prefix.
func (c *CacheConfig) RegisterFlags(f *flag.FlagSet) {
	c.RegisterFlagsWithPrefix("", "", f)
}

// RegisterFlagsWithPrefix registers the flags of the config under prefix. The description of each
// flag starts with "Experimental:".
func (c *CacheConfig) RegisterFlagsWithPrefix(prefix, description string, f *flag.FlagSet) {
	flagext.RegisterExperimental(f, func(f *flag.FlagSet) {
		c.Config.RegisterFlagsWithPrefix(prefix, description, f)
		f.DurationVar(&c.LookupTimeout, prefix+"lookup-timeout", 2*time.Second, description+"The time limit of a lookup in the cache. When a lookup takes longer, the querier reads the object from object storage. The timeout of the cache backend, for example memcached.timeout, applies as well.")
		f.DurationVar(&c.LoadTimeout, prefix+"load-timeout", 15*time.Second, description+"The time limit of the read from object storage after a cache miss, including the write of the result to the cache. Concurrent queries for one object share the read.")
	})
}

// Validate returns an error when a timeout is not positive.
func (c *CacheConfig) Validate() error {
	if c.LookupTimeout <= 0 {
		return errors.New("the metadata cache lookup timeout must be positive")
	}
	if c.LoadTimeout <= 0 {
		return errors.New("the metadata cache load timeout must be positive")
	}
	return nil
}

// KindLogsCache, KindIndexCache and KindTOCCache label the counters of a Cache by the kind of object
// it serves. One backend can serve several Caches, and each Cache reports its own hits, misses and
// errors.
const (
	KindLogsCache  = "logs"
	KindIndexCache = "index"
	KindTOCCache   = "toc"
)

// NewBackend builds the cache backend that cfg describes. It also returns the largest item that the
// backend stores, or zero when the backend has no limit.
//
// The backend ignores a repeated Stop, so several Caches can share it. The limit is the memcached max
// item size. Other backends have no limit.
func NewBackend(cfg CacheConfig, reg prometheus.Registerer, logger log.Logger) (cache.Cache, int64, error) {
	c, err := cache.New(cfg.Config, reg, logger, stats.DataObjMetadataCache, constants.Loki)
	if err != nil {
		return nil, 0, err
	}

	var maxItemBytes int64
	if cache.IsMemcacheSet(cfg.Config) && cfg.MemcacheClient.MaxItemSize > 0 {
		maxItemBytes = int64(cfg.MemcacheClient.MaxItemSize)
	}
	return cache.StopOnce(c), maxItemBytes, nil
}

// Cache adapts a cache.Cache backend into a dataobj.MetadataCache. It prefixes and versions keys.
// Concurrent calls for the same key share one lookup and, when it gives no usable value, one load. It is
// safe for concurrent use.
type Cache struct {
	cache         cache.Cache
	maxItemBytes  int64
	logger        log.Logger
	lookupTimeout time.Duration
	loadTimeout   time.Duration
	sf            singleflight.Group

	// A misconfigured or oversize object hits the same error on every open; rate-limit the logs so it
	// cannot flood, while the counters below still record every occurrence.
	fetchErrLog rate.Sometimes
	storeErrLog rate.Sometimes

	hits   prometheus.Counter
	misses prometheus.Counter
	errors *prometheus.CounterVec
}

// NewCache wraps c as a dataobj.MetadataCache for objects of the given kind. The Cache counts its
// hits, misses and errors under kind in m, which several Caches can share.
//
// The Cache takes the lookup and load timeouts from cfg and ignores the rest of it, because c is
// already built. Both timeouts must be positive.
//
// Several Caches can share one backend c. Stop on each of them calls c.Stop, so c must ignore a
// repeated Stop. The backend that NewBackend returns does. Keys are object paths, so objects of
// different kinds that share a backend must not share a path.
//
// maxItemBytes is the largest item that the Cache stores. A non-positive value means no limit, and
// MaxItemBytes then returns math.MaxInt64.
//
// The decoder bounds the metadata that it reads for an item by MaxItemBytes. Without a limit, a corrupt
// layout can make it read and allocate a huge region. A caller that cannot trust the objects must set a
// limit.
func NewCache(c cache.Cache, cfg CacheConfig, maxItemBytes int64, kind string, m *CacheMetrics, logger log.Logger) *Cache {
	if logger == nil {
		logger = log.NewNopLogger()
	}
	if maxItemBytes <= 0 {
		maxItemBytes = math.MaxInt64
	}
	return &Cache{
		cache:         c,
		maxItemBytes:  maxItemBytes,
		logger:        logger,
		lookupTimeout: cfg.LookupTimeout,
		loadTimeout:   cfg.LoadTimeout,
		fetchErrLog:   rate.Sometimes{Interval: 10 * time.Second},
		storeErrLog:   rate.Sometimes{Interval: 10 * time.Second},
		hits:          m.hits.WithLabelValues(kind),
		misses:        m.misses.WithLabelValues(kind),
		errors:        m.errors.MustCurryWith(prometheus.Labels{"kind": kind}),
	}
}

// GetOrLoadMetadataRegion returns the metadata region for key, loading and caching it via load on a miss. It is GetOrLoad
// with a nil accept function.
func (c *Cache) GetOrLoadMetadataRegion(ctx context.Context, key string, load func(context.Context) ([]byte, error)) ([]byte, error) {
	return c.GetOrLoad(ctx, key, nil, load)
}

// GetOrLoad returns the value for key, loading and caching it via load on a miss.
//
// A value that accept rejects counts as a miss: the call loads a new value and stores it over the old one. A nil accept
// accepts every value. accept runs on every cached value that a lookup returns. It must be cheap. It must not keep or
// modify its argument.
//
// Concurrent calls for the same key share one lookup. They share one load when the lookup finds no usable value or
// fails. The call that starts the lookup supplies the accept and load functions for all of them. A call that waits for
// the lookup of another in-flight call for the same key does not run its own functions. Both functions can run after
// GetOrLoad returns.
//
// A cache fetch or store error is counted (and logged, rate limited) but never fails the call. A fetch error, or a
// lookup that takes longer than CacheConfig.LookupTimeout, degrades to a load. A store error returns the loaded value
// without caching it.
//
// A loaded value larger than MaxItemBytes is never stored, even if the backend would accept it; load's result is still
// returned to the caller.
//
// The returned slice is read-only and shared between callers.
//
// A call returns the error of its context when the context ends before the result is ready. A call whose context is
// done on entry starts no lookup.
//
// The lookup runs on a context that ends after CacheConfig.LookupTimeout. The load and the store run on a context that
// ends after CacheConfig.LoadTimeout. Both contexts keep the values of the context of the call that starts the lookup.
// A call that leaves does not stop them, and does not fail the other calls. When every call has left, the lookup, the
// load and the store still finish or reach their time limit.
//
// A load that fails with a deadline error fails every waiting call with an error that does not match
// context.DeadlineExceeded. The deadline belongs to the shared load, and not to the request of a call.
//
// It records these statistics in the xcap region of ctx:
//   - [StatMetadataRequestsToCache]
//   - [StatMetadataBytesFromCache]
//   - [StatMetadataRequestsToStorage]
//   - [StatMetadataBytesFromStorage]
//
// Only the call that starts a shared lookup records these statistics. It records the lookup and, when it loads, the
// load. A call that waits for the lookup of another in-flight call for the same key records none. A call that returns
// before the lookup ends can lose them, because its region can end first. The cache backend counts the lookup in the
// stats.Context of the call that starts it.
func (c *Cache) GetOrLoad(ctx context.Context, key string, accept func([]byte) bool, load func(context.Context) ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ch := c.sf.DoChan(keyPrefix+key, func() (any, error) {
		// Detach from the call that starts the lookup. Its cancellation must not abort a lookup or a load that
		// other calls still need. WithoutCancel keeps request-scoped values (tracing, stats.Context), so
		// tracing and stats still reach the work.
		return c.getOrLoadSingleFlight(context.WithoutCancel(ctx), key, accept, load)
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.([]byte), nil
	}
}

// getOrLoadSingleFlight returns the cached value for key when the cache holds one that accept approves.
// Otherwise it calls load and stores the result. A fetch error or a store error does not fail it. GetOrLoad
// runs it once for all concurrent calls for key.
func (c *Cache) getOrLoadSingleFlight(ctx context.Context, key string, accept func([]byte) bool, load func(context.Context) ([]byte, error)) ([]byte, error) {
	k := keyPrefix + key

	lookupCtx, cancelLookup := context.WithTimeout(ctx, c.lookupTimeout)
	_, bufs, _, err := c.cache.Fetch(lookupCtx, []string{k})
	recordCacheLookup(ctx)
	cancelLookup()
	switch {
	case err != nil:
		// A hit or a miss is a fact about the key; an error means Fetch could not establish that fact
		// at all, so it must not also count as a miss.
		c.errors.WithLabelValues(operationFetch).Inc()
		c.fetchErrLog.Do(func() {
			level.Warn(c.logger).Log("msg", "data object metadata cache fetch failed", "key", key, "err", err)
		})
	case len(bufs) == 1 && (accept == nil || accept(bufs[0])):
		c.hits.Inc()
		recordCacheBytes(ctx, int64(len(bufs[0])))
		return bufs[0], nil
	default:
		c.misses.Inc()
	}

	loadCtx, cancelLoad := context.WithTimeout(ctx, c.loadTimeout)
	defer cancelLoad()

	// An isolated region holds only the storage reads of this load. The load can read object storage
	// with any request, so the count adds the range requests and the whole object requests. The
	// instrumented bucket counts a request before it sends it, so the count includes the failed
	// requests.
	md, err := xcap.RunIsolated(loadCtx, "metadata_cache_load", load,
		xcap.MergeDerived(
			xcap.Derive(StatMetadataRequestsToStorage, bucketstat.StatObjectRequestsGetRange),
			xcap.Derive(StatMetadataRequestsToStorage, bucketstat.StatObjectRequestsGet),
			xcap.Derive(StatMetadataBytesFromStorage, bucketstat.StatObjectBytesDownloaded),
		))
	if err != nil {
		// No deadline of a call reaches the load, so a deadline error comes from the load itself. The query API turns it
		// into a 504 "request timed out". A call that joined the load just before it ended would get that 504 at once,
		// although its query did not run out of time. Format err with %v, not %w, so the error does not match
		// context.DeadlineExceeded.
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("loading the metadata of %s failed: %v", key, err)
		}
		return nil, err
	}

	// The cache does not store a value above the item limit. A cached value that accept rejected stays in the cache,
	// so the next call loads again.
	if int64(len(md)) > c.maxItemBytes {
		c.errors.WithLabelValues(operationStore).Inc()
		c.storeErrLog.Do(func() {
			level.Warn(c.logger).Log("msg", "data object metadata cache store skipped: region exceeds configured max item size",
				"key", key, "region_bytes", len(md), "max_item_bytes", c.maxItemBytes)
		})
		return md, nil
	}

	// A write-back backend stores the value later. Until then a call can find the old value, reject it and load again.
	if err := c.cache.Store(loadCtx, []string{k}, [][]byte{md}); err != nil {
		c.errors.WithLabelValues(operationStore).Inc()
		c.storeErrLog.Do(func() {
			level.Warn(c.logger).Log("msg", "data object metadata cache store failed", "key", key, "err", err)
		})
	}
	return md, nil
}

// MaxItemBytes returns the largest item that the Cache stores, or math.MaxInt64 when it has no limit.
func (c *Cache) MaxItemBytes() int64 {
	return c.maxItemBytes
}

// Stop releases the underlying cache. Caches that share a backend each call it, so the backend must
// ignore a repeated Stop. See cache.StopOnce.
func (c *Cache) Stop() {
	c.cache.Stop()
}
