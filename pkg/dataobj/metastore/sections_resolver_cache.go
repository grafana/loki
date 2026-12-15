package metastore

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unique"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/user"
	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/prometheus/model/labels"
	"golang.org/x/sync/singleflight"

	"github.com/grafana/loki/v3/pkg/util/flagext"
	"github.com/grafana/loki/v3/pkg/xcap"
)

// sectionsResolverCacheItemOverheadBytes estimates the memory of an item on top of its value. It
// counts the LRU node, the map slot, the item and the key. The strings of the key come on top of
// it.
//
// On 64-bit platforms the measured overhead is between 240 and 300 bytes. It changes with the load
// of the map. The constant lies near the typical size of 265 bytes.
const sectionsResolverCacheItemOverheadBytes = 272

// ErrResolveTimeout marks the error of a load that did not end within the resolve timeout of the
// sections resolver cache. The error does not wrap [context.DeadlineExceeded]. So a lookup cannot
// mistake it for the deadline error of its own context.
var ErrResolveTimeout = errors.New("the sections resolver cache took too long to load a value")

// SectionsResolverCacheConfig configures the sections resolver cache of an [ObjectMetastore].
//
// [ObjectMetastore.SectionsFromIndexRun] keeps what it reads from index runs in the cache.
// [ObjectMetastore.Sections] does not use the cache.
type SectionsResolverCacheConfig struct {
	// Enabled turns the cache on. The metastore ignores the other settings while it is off.
	Enabled bool `yaml:"enabled" category:"experimental"`

	// MaxMemoryBytes is the size limit of the memory that the cache uses. It must be positive.
	// The cache counts the estimated size of each value, the strings of its key and a fixed overhead.
	MaxMemoryBytes flagext.ByteSize `yaml:"max_memory_bytes" category:"experimental"`

	// ResolveTimeout is the time that one load of a value can take. It must be positive.
	ResolveTimeout time.Duration `yaml:"resolve_timeout" category:"experimental"`
}

// RegisterFlagsWithPrefix registers the flags of the sections resolver cache with the given prefix.
func (c *SectionsResolverCacheConfig) RegisterFlagsWithPrefix(prefix string, f *flag.FlagSet) {
	f.BoolVar(&c.Enabled, prefix+"enabled", true, "Experimental: Keep in memory what the metastore reads from the index objects of an index run, so a repeated lookup reads no index object. It has no effect unless -dataobj.enabled is set.")
	_ = c.MaxMemoryBytes.Set("1GB")
	f.Var(&c.MaxMemoryBytes, prefix+"max-memory-bytes", "Experimental: Size limit of the memory that the sections resolver cache uses for its values. The cache estimates the size of each value and adds the overhead of the cache. When a new value does not fit, the cache drops the least recently used values. It does not keep a value whose size, with the overhead of the cache, exceeds the limit. It must be positive.")
	f.DurationVar(&c.ResolveTimeout, prefix+"resolve-timeout", 2*time.Minute, "Experimental: Maximum time of one load of a value from the index objects of an index run. When the time ends, the lookups that wait for the value get an error. The load runs until it ends or the time ends, even when no lookup waits for it any more. It must be positive.")
}

// Validate returns an error when the cache is enabled with a setting that is not valid.
func (c SectionsResolverCacheConfig) Validate() error {
	if !c.Enabled {
		return nil
	}

	switch {
	case c.MaxMemoryBytes == 0:
		return errors.New("the size limit of the sections resolver cache must be positive")
	case uint64(c.MaxMemoryBytes) > math.MaxInt64:
		return errors.New("the size limit of the sections resolver cache is too large")
	case c.ResolveTimeout <= 0:
		return errors.New("the resolve timeout of the sections resolver cache must be positive")
	}
	return nil
}

// sectionsResolverCacheKind tells which value a key names.
type sectionsResolverCacheKind uint8

const (
	// sectionsResolverCacheMatches is the [bucketedSelectorSectionMatches] of one stream selector.
	sectionsResolverCacheMatches sectionsResolverCacheKind = iota + 1

	// sectionsResolverCachePredicateAdmission is the [predicateAdmission] of one equality predicate.
	sectionsResolverCachePredicateAdmission
)

func (k sectionsResolverCacheKind) String() string {
	switch k {
	case sectionsResolverCacheMatches:
		return "matches"
	case sectionsResolverCachePredicateAdmission:
		return "admission"
	default:
		return "unknown"
	}
}

// sectionsResolverCacheKey identifies a value of the sections resolver cache.
type sectionsResolverCacheKey struct {
	kind   sectionsResolverCacheKind
	tenant string

	// run identifies the index objects that the value reads.
	run indexRunCacheKey

	// query is the canonical text of the stream selector or of the equality predicate.
	query string
}

// newSectionsResolverCacheKey returns the key of the value of the given kind that the index
// objects of run hold for tenant. query is the canonical text of the stream selector or of the
// equality predicate.
func newSectionsResolverCacheKey(kind sectionsResolverCacheKind, tenant string, run indexRunCacheKey, query string) sectionsResolverCacheKey {
	return sectionsResolverCacheKey{kind: kind, tenant: tenant, run: run, query: query}
}

// bytesSize returns the length in bytes of the strings of the key: the tenant, the text of the run
// and the query. It does not count the key itself, which the overhead of an item counts.
//
// The text of the run counts once for each key, although the keys of one run share it. So the
// cache can hold less than its size limit allows, and never more.
func (k sectionsResolverCacheKey) bytesSize() int64 {
	return int64(len(k.tenant) + len(k.run.text.Value()) + len(k.query))
}

// getKeyString returns text that is the same for equal keys only. It holds binary data, so it is
// not fit for a log line.
func (k sectionsResolverCacheKey) getKeyString() string {
	// A length prefix on the tenant and on the run text keeps two different keys from giving the same
	// text. Without the prefixes, the tenant "ab" with the run text "c" would match the tenant "a"
	// with the run text "bc". The query comes last, so it needs no prefix.
	runText := k.run.text.Value()
	text := binary.AppendUvarint([]byte{byte(k.kind)}, uint64(len(k.tenant)))
	text = append(text, k.tenant...)
	text = binary.AppendUvarint(text, uint64(len(runText)))
	text = append(text, runText...)
	return string(append(text, k.query...))
}

// indexRunCacheKey identifies the index objects of an index run, with the shard layout that the
// ToC records for each of them. Two keys are equal when their runs hold the same index objects
// with the same layouts, in any order. They are not equal in any other case.
//
// The key holds the whole text of the run, interned. Equal runs share one copy of the text, and
// comparing two keys compares one pointer. The key covers the fields of [IndexEntry] that a load
// reads: the path and the recorded layout. A load that reads another field must add it to the
// text. The layout decides the shard buckets of the matches. An admission does not use it, but it
// shares the key.
type indexRunCacheKey struct {
	text unique.Handle[string]
}

// newIndexRunCacheKey returns the key of run. It does not change run. It costs a sort and a copy of
// the paths, so a request builds it once.
func newIndexRunCacheKey(run IndexRun) indexRunCacheKey {
	// shardBucketCount returns the number of shard buckets that the ToC records for the index
	// object. A layout that the ToC does not record gives zero.
	shardBucketCount := func(entry IndexEntry) uint32 {
		if layout, ok := entry.ShardBuckets.Layout(); ok {
			return layout.Buckets()
		}
		return 0
	}

	sorted := slices.Clone(run)
	slices.SortFunc(sorted, func(a, b IndexEntry) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), cmp.Compare(shardBucketCount(a), shardBucketCount(b)))
	})

	// The length of each path and the fixed size of the layout make the text unambiguous.
	var text []byte
	for _, entry := range sorted {
		text = binary.AppendUvarint(text, uint64(len(entry.Path)))
		text = append(text, entry.Path...)
		text = binary.BigEndian.AppendUint32(text, shardBucketCount(entry))
	}
	return indexRunCacheKey{text: unique.Make(string(text))}
}

// sectionsResolverCacheValue is a value that the sections resolver cache keeps. The value must not
// change once loaded, because every lookup that needs it shares it.
type sectionsResolverCacheValue interface {
	// sizeBytes estimates the memory that the value holds.
	sizeBytes() int64
}

// sectionsResolverCache keeps the work of the metastore in memory. Its accessors return what the
// index objects of an index run hold. They answer for a stream selector or for an equality
// predicate.
//
// A value does not depend on the time window or on the hash range of a request. One value answers
// every request with the same tenant, the same index objects and the same selector or predicate.
//
// Lookups that wait for a missing value at the same time share one load. A load ends only when it
// finishes or times out. It does not stop when a lookup stops waiting.
//
// The cache is safe for concurrent use.
type sectionsResolverCache struct {
	cfg     SectionsResolverCacheConfig
	maxSize int64
	logger  log.Logger

	// loads makes the lookups that wait for the same missing value share one load.
	loads singleflight.Group

	// cacheMu guards cacheItems and cacheBytes.
	cacheMu    sync.Mutex
	cacheItems *simplelru.LRU[sectionsResolverCacheKey, *sectionsResolverCacheItem]
	cacheBytes int64

	// The cache registers its metrics itself. Two caches on one registerer panic, because the
	// metric names repeat.
	lookups      *prometheus.CounterVec
	evictions    prometheus.Counter
	oversized    prometheus.Counter
	loadDuration *prometheus.HistogramVec
}

// sectionsResolverCacheItem is a value with the size that the cache counts for it. That size holds
// the value, the strings of its key and the overhead of the cache.
type sectionsResolverCacheItem struct {
	value sectionsResolverCacheValue
	size  int64
}

// newSectionsResolverCache returns a cache for cfg. [SectionsResolverCacheConfig.Validate] must
// have accepted cfg. The function ignores cfg.Enabled. It writes its logs to logger and registers
// its metrics in reg.
func newSectionsResolverCache(cfg SectionsResolverCacheConfig, logger log.Logger, reg prometheus.Registerer) *sectionsResolverCache {
	factory := promauto.With(reg)
	c := &sectionsResolverCache{
		cfg:     cfg,
		maxSize: int64(cfg.MaxMemoryBytes),
		logger:  logger,

		lookups: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "loki_metastore_sections_resolver_cache_lookups_total",
			Help: "Lookups in the sections resolver cache, by kind of value and result. A miss waits for a load. Lookups that wait for the same value share one load.",
		}, []string{"kind", "result"}),
		evictions: factory.NewCounter(prometheus.CounterOpts{
			Name: "loki_metastore_sections_resolver_cache_evictions_total",
			Help: "Values that the sections resolver cache dropped because the cache was full.",
		}),
		oversized: factory.NewCounter(prometheus.CounterOpts{
			Name: "loki_metastore_sections_resolver_cache_oversized_values_total",
			Help: "Values that the sections resolver cache did not keep, because the size of the value, with the overhead of the cache, exceeds the size limit.",
		}),
		loadDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name:                            "loki_metastore_sections_resolver_cache_load_duration_seconds",
			Help:                            "Time to load one value, by kind of value and result: success, error or timeout.",
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}, []string{"kind", "result"}),
	}

	// The byte limit bounds the cache, so the LRU needs no limit on the number of items. The callback
	// keeps the byte count right for every removal.
	//
	// The LRU calls the callback inside Add, Remove and RemoveOldest. Every call into cacheItems
	// holds cacheMu, so the callback holds it too. It must not lock cacheMu again.
	items, err := simplelru.NewLRU(math.MaxInt, func(_ sectionsResolverCacheKey, item *sectionsResolverCacheItem) {
		c.cacheBytes -= item.size
	})
	if err != nil {
		// NewLRU fails only for a size of 0 or less.
		panic(fmt.Errorf("creating the sections resolver cache LRU: %w", err))
	}
	c.cacheItems = items

	factory.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "loki_metastore_sections_resolver_cache_entries",
		Help: "Values in the sections resolver cache.",
	}, func() float64 {
		c.cacheMu.Lock()
		defer c.cacheMu.Unlock()
		return float64(c.cacheItems.Len())
	})
	factory.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "loki_metastore_sections_resolver_cache_bytes",
		Help: "Estimated memory of the values in the sections resolver cache, with the overhead of the cache.",
	}, func() float64 {
		c.cacheMu.Lock()
		defer c.cacheMu.Unlock()
		return float64(c.cacheBytes)
	})
	return c
}

// getOrLoadSelectorMatches returns what the stream selector matches in the index objects of run,
// for tenant. On a miss it calls load. Lookups that wait for the same matches at the same time
// share one load.
//
// load gets a context that holds the tenant and the xcap region of ctx, and ends after the resolve
// timeout. It holds no other value of ctx. So the load records its statistics in the region of the
// lookup that started it, and a lookup that does not start a load records none of them.
//
// The result triggeredLoad is true when this lookup started the load that returned the matches. It
// is false when the lookup found the matches in the cache, or waited for the load of another
// lookup. Then the lookup read nothing. It is false when err is not nil.
//
// The cache keeps the matches under the tenant, the index objects of run and the stream selector.
// The order of the selectors does not matter. The matches do not depend on the time window, the
// hash range or the equality predicates of a request.
//
// If ctx ends first, it returns an error that wraps the error of ctx. The load goes on, and the
// cache keeps its value.
//
// A load that fails keeps nothing. Matches that exceed the size limit reach the lookups that wait
// for them. The cache does not keep them.
func (c *sectionsResolverCache) getOrLoadSelectorMatches(ctx context.Context, tenant string, run indexRunCacheKey, selectors []*labels.Matcher, load func(context.Context) (*bucketedSelectorSectionMatches, error)) (matches *bucketedSelectorSectionMatches, triggeredLoad bool, err error) {
	key := newSectionsResolverCacheKey(sectionsResolverCacheMatches, tenant, run, canonicalSelectors(selectors))
	value, triggeredLoad, err := c.getOrLoadValue(ctx, key, func(ctx context.Context) (sectionsResolverCacheValue, error) { return load(ctx) })
	if err != nil {
		return nil, false, err
	}
	return value.(*bucketedSelectorSectionMatches), triggeredLoad, nil
}

// getOrLoadPredicateAdmission returns the answer of the index objects of run to the equality
// predicate, for tenant. On a miss it calls load. Lookups that wait for the same admission at the
// same time share one load.
//
// load gets a context that holds the tenant and the xcap region of ctx, and ends after the resolve
// timeout. It holds no other value of ctx. The result triggeredLoad has the same meaning as in
// getOrLoadSelectorMatches.
//
// The cache keeps the admission under the tenant, the index objects of run and the predicate. The
// admission does not depend on the stream selector or on the time window of a request.
//
// If ctx ends first, it returns an error that wraps the error of ctx. The load goes on, and the
// cache keeps its value. A load that fails keeps nothing. An admission that exceeds the size limit
// reaches the lookups that wait for it. The cache does not keep it.
func (c *sectionsResolverCache) getOrLoadPredicateAdmission(ctx context.Context, tenant string, run indexRunCacheKey, predicate *labels.Matcher, load func(context.Context) (*predicateAdmission, error)) (admission *predicateAdmission, triggeredLoad bool, err error) {
	key := newSectionsResolverCacheKey(sectionsResolverCachePredicateAdmission, tenant, run, predicate.String())
	value, triggeredLoad, err := c.getOrLoadValue(ctx, key, func(ctx context.Context) (sectionsResolverCacheValue, error) { return load(ctx) })
	if err != nil {
		return nil, false, err
	}
	return value.(*predicateAdmission), triggeredLoad, nil
}

// getOrLoadValue returns the value of key, and calls load on a miss. The value of a key has the
// type that its kind names. The result triggeredLoad is true when this lookup called load and the
// value comes from that load. It is false when err is not nil.
//
// The load records its statistics in the xcap region of ctx. Lookups that share the load record
// none of them, so the statistics of a read count once.
func (c *sectionsResolverCache) getOrLoadValue(ctx context.Context, key sectionsResolverCacheKey, load func(context.Context) (sectionsResolverCacheValue, error)) (sectionsResolverCacheValue, bool, error) {
	if value, ok := c.lookup(key); ok {
		c.lookups.WithLabelValues(key.kind.String(), "hit").Inc()
		return value, false, nil
	}
	c.lookups.WithLabelValues(key.kind.String(), "miss").Inc()

	// The lookup that starts a load of the key runs the function below. A lookup that joins the load
	// does not run it, so its triggeredLoad stays false. The function sets triggeredLoad before the
	// load sends its result, so reading triggeredLoad after the result is safe.
	var triggeredLoad bool
	region := xcap.RegionFromContext(ctx)

	// The load runs on its own goroutine, so it goes on when this lookup stops waiting.
	result := c.loads.DoChan(key.getKeyString(), func() (any, error) {
		value, loaded, err := c.loadAndStore(key, region, load)
		triggeredLoad = loaded
		return value, err
	})
	select {
	case res := <-result:
		if res.Err != nil {
			return nil, false, res.Err
		}
		return res.Val.(sectionsResolverCacheValue), triggeredLoad, nil
	case <-ctx.Done():
		return nil, false, contextError(ctx)
	}
}

// loadAndStore calls load unless the cache holds the value, and keeps the value. The result loaded
// is false when the cache held the value already. The load records its statistics in region.
func (c *sectionsResolverCache) loadAndStore(key sectionsResolverCacheKey, region *xcap.Region, load func(context.Context) (sectionsResolverCacheValue, error)) (_ sectionsResolverCacheValue, loaded bool, _ error) {
	// Another load of the key can store the value after this lookup missed and before this load
	// starts.
	if value, ok := c.lookup(key); ok {
		return value, false, nil
	}

	ctx, cancel := context.WithTimeout(user.InjectOrgID(context.Background(), key.tenant), c.cfg.ResolveTimeout)
	defer cancel()
	if region != nil {
		ctx = xcap.ContextWithRegion(ctx, region)
	}

	start := time.Now()
	value, err := load(ctx)
	elapsed := time.Since(start)

	result := "success"
	if err != nil {
		result = "error"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			result = "timeout"
			// Format err with %v, not %w. The error must not match context.DeadlineExceeded.
			err = fmt.Errorf("%w: loading the %s took longer than %s: %v", ErrResolveTimeout, key.kind, c.cfg.ResolveTimeout, err)
		}

		// Every lookup can have left by now, so the load reports its own failure.
		level.Warn(c.logger).Log("msg", "the sections resolver cache failed to load a value", "kind", key.kind, "tenant", key.tenant, "result", result, "duration", elapsed, "err", err)
	}
	c.loadDuration.WithLabelValues(key.kind.String(), result).Observe(elapsed.Seconds())
	if err != nil {
		return nil, true, err
	}

	// Measure the value before it takes the lock of the cache.
	c.store(key, value, value.sizeBytes())
	return value, true, nil
}

// lookup returns the value of key and marks it as used.
func (c *sectionsResolverCache) lookup(key sectionsResolverCacheKey) (sectionsResolverCacheValue, bool) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	item, ok := c.cacheItems.Get(key)
	if !ok {
		return nil, false
	}
	return item.value, true
}

// store adds the value and drops the least recently used items until the cache fits its size limit.
// The size of an item counts the value, the overhead of the cache and the strings of the key. A
// value whose item exceeds the limit stays out of the cache.
func (c *sectionsResolverCache) store(key sectionsResolverCacheKey, value sectionsResolverCacheValue, size int64) {
	size += sectionsResolverCacheItemOverheadBytes + key.bytesSize()
	if size > c.maxSize {
		c.oversized.Inc()
		return
	}

	item := &sectionsResolverCacheItem{value: value, size: size}

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	// A load only starts for a key without an item, so this removes nothing. It keeps the byte count
	// right if that ever changes.
	c.cacheItems.Remove(key)
	c.cacheItems.Add(key, item)
	c.cacheBytes += size

	for c.cacheBytes > c.maxSize {
		c.cacheItems.RemoveOldest()
		c.evictions.Inc()
	}
}

// contextError returns the error of a context that ended. It also wraps the cause of the context
// when the cause is not that error. So errors.Is finds both.
func contextError(ctx context.Context) error {
	err, cause := ctx.Err(), context.Cause(ctx)
	if errors.Is(cause, err) {
		return cause
	}
	return fmt.Errorf("%w: %w", err, cause)
}

// canonicalSelectors returns the sorted text of the selectors, without repeats and without nil
// selectors. Lists that hold the same selectors in any order give the same text.
func canonicalSelectors(selectors []*labels.Matcher) string {
	texts := make([]string, 0, len(selectors))
	for _, selector := range selectors {
		if selector != nil {
			texts = append(texts, selector.String())
		}
	}
	slices.Sort(texts)
	texts = slices.Compact(texts)

	// The text of a selector quotes its value, so it holds no NUL byte.
	return strings.Join(texts, "\x00")
}
