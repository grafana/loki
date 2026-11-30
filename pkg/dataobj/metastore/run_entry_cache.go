package metastore

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/sync/semaphore"

	serverutil "github.com/grafana/loki/v3/pkg/util/server"
)

// ErrFlightQueueFull is the error of a request that waited too long for a free flight slot.
var ErrFlightQueueFull = errors.New("too many entries are being built: the flight queue timed out")

// entryKind tells which kind of value an entry key names.
type entryKind uint8

const (
	// entryKindSelectorMatches is a [bucketedSelectorMatches] of one stream selector, or a
	// [noShardBucketSpans] when the run has no shard bucket spans.
	entryKindSelectorMatches entryKind = iota + 1

	// entryKindPredicateAdmission is a [predicateAdmission] of one equality predicate.
	entryKindPredicateAdmission
)

// runEntryKey identifies one cached value.
type runEntryKey struct {
	kind   entryKind
	tenant string

	// runKey identifies the index objects that the value was built from.
	runKey string

	// query is the canonical stream selector, or the canonical equality predicate.
	query string

	// layoutBits is the bit count of the shard layout. It is zero for an admission, which does not
	// depend on the layout.
	layoutBits uint8
}

// cachedRunEntry is a value that the cache holds.
type cachedRunEntry interface {
	// sizeBytes estimates the memory of the value.
	sizeBytes() int64
}

// CacheResult tells how a resolver found the entries that it needed. The numeric order is the rank
// of the results: a higher value means more work for the request.
type CacheResult int

const (
	// CacheResultHit means every entry was in memory.
	CacheResultHit CacheResult = iota

	// CacheResultMissJoined means this request waited for another request to build an entry, and
	// built none itself.
	CacheResultMissJoined

	// CacheResultMissFilled means this request built at least one entry.
	CacheResultMissFilled

	// CacheResultUncached means the resolver read the run without the cache.
	CacheResultUncached
)

// String returns the name of the result. The resolver uses it as a metric label.
func (r CacheResult) String() string {
	switch r {
	case CacheResultHit:
		return "hit"
	case CacheResultMissFilled:
		return "miss_filled"
	case CacheResultMissJoined:
		return "miss_joined"
	case CacheResultUncached:
		return "uncached"
	default:
		return "unknown"
	}
}

// combine returns the result for a request that needed two entries, one with result r and one with
// result other. It returns the higher rank: a build outranks a wait, and a wait outranks a hit.
func (r CacheResult) combine(other CacheResult) CacheResult {
	return max(r, other)
}

// RunEntryCacheConfig configures the entry cache of a [RunResolver].
//
// A flight is one build of an entry, or one read of a run without the cache. All requests that need
// an entry wait for its build. Both kinds of flight take a slot of the tenant and a slot of the
// cache, so MaxFlights, MaxFlightsPerTenant, QueueTimeout and FlightTimeout apply to both.
type RunEntryCacheConfig struct {
	// MaxBytes is the memory budget for the entries. The cache evicts the least recently used
	// entries when a new entry does not fit. An entry larger than the budget is never kept, so a
	// budget of zero or less turns the cache into a single flight with no memory.
	MaxBytes int64

	// MaxFlights caps the flights that run at once. Zero means no cap.
	MaxFlights int

	// MaxFlightsPerTenant caps the flights that run at once for one tenant. Zero means no cap.
	MaxFlightsPerTenant int

	// QueueTimeout bounds the time that a flight waits for a free slot. Zero means no bound.
	QueueTimeout time.Duration

	// FlightTimeout bounds the time that a flight runs, to build its entry or to read its run without
	// the cache. The time that a flight waits for a slot does not count. Zero means no bound.
	FlightTimeout time.Duration

	// TTL is how long an entry stays valid. Index objects never change, so an entry never goes stale
	// by itself. The cache rebuilds an expired entry when a request asks for it. An entry that nobody
	// asks for stays in memory until eviction removes it, so the TTL does not free memory. Zero means
	// entries do not expire.
	TTL time.Duration
}

// runEntryCache holds entries in memory. It builds a missing entry once, whatever the number of
// requests that wait for it. It is safe for concurrent use.
type runEntryCache struct {
	cfg     RunEntryCacheConfig
	logger  log.Logger
	metrics *runEntryCacheMetrics
	now     func() time.Time

	// slots limits the flights of the cache. A nil value means no limit.
	slots *semaphore.Weighted

	// mu guards items, lru, bytes, flights and tenantSlots.
	mu          sync.Mutex
	items       map[runEntryKey]*list.Element
	lru         *list.List // of *cacheItem, the most recently used first
	bytes       int64
	flights     map[runEntryKey]*entryFlight
	tenantSlots map[string]*semaphore.Weighted
}

type cacheItem struct {
	key     runEntryKey
	entry   cachedRunEntry
	size    int64
	expires time.Time
}

// entryFlight is one build of an entry. The requests that need the entry wait for done.
type entryFlight struct {
	done  chan struct{}
	entry cachedRunEntry
	err   error
}

func newRunEntryCache(cfg RunEntryCacheConfig, logger log.Logger, reg prometheus.Registerer) *runEntryCache {
	if logger == nil {
		logger = log.NewNopLogger()
	}
	c := &runEntryCache{
		cfg:         cfg,
		logger:      logger,
		metrics:     newRunEntryCacheMetrics(reg),
		now:         time.Now,
		items:       map[runEntryKey]*list.Element{},
		lru:         list.New(),
		flights:     map[runEntryKey]*entryFlight{},
		tenantSlots: map[string]*semaphore.Weighted{},
	}
	if cfg.MaxFlights > 0 {
		c.slots = semaphore.NewWeighted(int64(cfg.MaxFlights))
	}
	return c
}

// get returns the entry of key. On a miss it calls fill once for all concurrent callers. The fill
// runs on its own context. The context carries the tenant of the key and ends after the flight
// timeout, if the config sets one. A caller that stops waiting leaves the flight running for the
// others.
//
// A fill that fails caches nothing. A fill whose entry is larger than the memory budget hands the
// entry to the waiting callers and caches nothing.
func (c *runEntryCache) get(ctx context.Context, key runEntryKey, fill func(context.Context) (cachedRunEntry, error)) (cachedRunEntry, CacheResult, error) {
	c.mu.Lock()
	if item := c.lookupLocked(key); item != nil {
		c.mu.Unlock()
		return item.entry, CacheResultHit, nil
	}

	result := CacheResultMissJoined
	flight, joining := c.flights[key]
	if !joining {
		result = CacheResultMissFilled
		flight = &entryFlight{done: make(chan struct{})}
		c.flights[key] = flight
		go c.runFlight(key, flight, fill)
	}
	c.mu.Unlock()

	select {
	case <-flight.done:
		if flight.err != nil {
			return nil, result, flight.err
		}
		return flight.entry, result, nil
	case <-ctx.Done():
		return nil, result, context.Cause(ctx)
	}
}

// lookupLocked returns the live item of key and marks it as used. It drops an expired item. Call it
// with mu held.
func (c *runEntryCache) lookupLocked(key runEntryKey) *cacheItem {
	element, ok := c.items[key]
	if !ok {
		return nil
	}
	item := element.Value.(*cacheItem)
	if c.cfg.TTL > 0 && !c.now().Before(item.expires) {
		c.removeLocked(element)
		return nil
	}
	c.lru.MoveToFront(element)
	return item
}

func (c *runEntryCache) removeLocked(element *list.Element) {
	item := element.Value.(*cacheItem)
	c.lru.Remove(element)
	delete(c.items, item.key)
	c.bytes -= item.size
	c.metrics.bytes.Set(float64(c.bytes))
	c.metrics.entries.Set(float64(len(c.items)))
}

// runFlight builds the entry of key and stores it. It always finishes the flight, even when a step
// panics, because waiters block on it.
func (c *runEntryCache) runFlight(key runEntryKey, flight *entryFlight, fill func(context.Context) (cachedRunEntry, error)) {
	entry, size, err := c.build(key, fill)
	c.finishFlight(key, flight, entry, size, err)
}

// build runs fill while it holds a flight slot, and measures the entry. A panic of a step becomes an
// error, because the goroutine of a flight has no caller that could recover it.
func (c *runEntryCache) build(key runEntryKey, fill func(context.Context) (cachedRunEntry, error)) (entry cachedRunEntry, size int64, err error) {
	defer func() {
		if panicked := recover(); panicked != nil {
			serverutil.RecordPanic()
			level.Error(c.logger).Log(
				"msg", "panic building a run entry",
				"tenant", key.tenant,
				"query", key.query,
				"panic", panicked,
				"stack", string(debug.Stack()),
			)
			entry, size, err = nil, 0, fmt.Errorf("panic building a run entry: %v", panicked)
		}
	}()

	err = c.limit(user.InjectOrgID(context.Background(), key.tenant), key.tenant, func(ctx context.Context) error {
		start := c.now()
		defer func() { c.metrics.flightDuration.Observe(c.now().Sub(start).Seconds()) }()

		var fillErr error
		entry, fillErr = fill(ctx)
		switch {
		case fillErr != nil:
			return fillErr
		case entry == nil:
			return errors.New("a flight built no entry")
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return entry, entry.sizeBytes(), nil
}

// acquireSlots waits for a slot of the tenant and a slot of the cache. The caller must call the
// returned function when the flight ends. It returns [ErrFlightQueueFull] when the queue timeout
// ends first, and the error of ctx when ctx ends first.
func (c *runEntryCache) acquireSlots(ctx context.Context, tenant string) (release func(), _ error) {
	queued := c.now()
	defer func() { c.metrics.flightQueueWait.Observe(c.now().Sub(queued).Seconds()) }()

	waitCtx := ctx
	if c.cfg.QueueTimeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, c.cfg.QueueTimeout)
		defer cancel()
	}

	var releases []func()
	releaseAll := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	failure := func() error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return ErrFlightQueueFull
	}

	if tenantSlots := c.tenantSlotsOf(tenant); tenantSlots != nil {
		if err := tenantSlots.Acquire(waitCtx, 1); err != nil {
			return nil, failure()
		}
		releases = append(releases, func() { tenantSlots.Release(1) })
	}
	if c.slots != nil {
		if err := c.slots.Acquire(waitCtx, 1); err != nil {
			releaseAll()
			return nil, failure()
		}
		releases = append(releases, func() { c.slots.Release(1) })
	}

	return releaseAll, nil
}

// limit runs fn as a flight: it holds a slot of the tenant and a slot of the cache, and counts as an
// active flight. The context of fn ends after the flight timeout, if the config sets one. A build
// and a read of a run without the cache both run through limit, because both load the object store.
func (c *runEntryCache) limit(ctx context.Context, tenant string, fn func(ctx context.Context) error) error {
	release, err := c.acquireSlots(ctx, tenant)
	if err != nil {
		return err
	}
	defer release()

	c.metrics.flightsActive.Inc()
	defer c.metrics.flightsActive.Dec()

	if c.cfg.FlightTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.cfg.FlightTimeout)
		defer cancel()
	}
	return fn(ctx)
}

// tenantSlotsOf returns the slots of tenant, or nil when the cache sets no cap for a tenant.
func (c *runEntryCache) tenantSlotsOf(tenant string) *semaphore.Weighted {
	if c.cfg.MaxFlightsPerTenant <= 0 {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	slots, ok := c.tenantSlots[tenant]
	if !ok {
		slots = semaphore.NewWeighted(int64(c.cfg.MaxFlightsPerTenant))
		c.tenantSlots[tenant] = slots
	}
	return slots
}

// finishFlight stores the entry, removes the flight, and wakes the waiters. size is the size of the
// entry. build measures it, so sizeBytes never runs under mu.
func (c *runEntryCache) finishFlight(key runEntryKey, flight *entryFlight, entry cachedRunEntry, size int64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	flight.entry, flight.err = entry, err
	delete(c.flights, key)
	if err == nil {
		c.storeLocked(key, entry, size)
	}
	close(flight.done)
}

// entryOverheadBytes estimates the memory that the cache spends on an entry outside the entry: the
// map slot, the list element and the item. The strings of the key come on top of it.
const entryOverheadBytes = 256

// storeLocked adds the entry and evicts the least recently used entries until the cache fits its
// budget. The budget counts the size of the entry, the overhead of the cache and the strings of the
// key, so many small entries cannot outgrow it. It drops an entry that exceeds the budget and counts
// it as oversized. Call it with mu held.
func (c *runEntryCache) storeLocked(key runEntryKey, entry cachedRunEntry, size int64) {
	size += entryOverheadBytes + int64(len(key.tenant)+len(key.runKey)+len(key.query))
	if size > c.cfg.MaxBytes {
		c.metrics.oversized.Inc()
		return
	}

	item := &cacheItem{key: key, entry: entry, size: size}
	if c.cfg.TTL > 0 {
		item.expires = c.now().Add(c.cfg.TTL)
	}
	c.items[key] = c.lru.PushFront(item)
	c.bytes += size

	for c.bytes > c.cfg.MaxBytes {
		oldest := c.lru.Back()
		c.removeLocked(oldest)
		c.metrics.evictions.Inc()
	}
	c.metrics.bytes.Set(float64(c.bytes))
	c.metrics.entries.Set(float64(len(c.items)))
}

type runEntryCacheMetrics struct {
	bytes           prometheus.Gauge
	entries         prometheus.Gauge
	evictions       prometheus.Counter
	oversized       prometheus.Counter
	flightsActive   prometheus.Gauge
	flightDuration  prometheus.Histogram
	flightQueueWait prometheus.Histogram
}

func newRunEntryCacheMetrics(reg prometheus.Registerer) *runEntryCacheMetrics {
	factory := promauto.With(reg)
	return &runEntryCacheMetrics{
		bytes: factory.NewGauge(prometheus.GaugeOpts{
			Name: "loki_dataobj_resolver_cache_bytes",
			Help: "Estimated memory of the entries that the resolver holds.",
		}),
		entries: factory.NewGauge(prometheus.GaugeOpts{
			Name: "loki_dataobj_resolver_cache_entries",
			Help: "Number of entries that the resolver holds.",
		}),
		evictions: factory.NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_resolver_cache_evictions_total",
			Help: "Number of entries that the resolver evicted to stay in its memory budget.",
		}),
		oversized: factory.NewCounter(prometheus.CounterOpts{
			Name: "loki_dataobj_resolver_cache_oversized_total",
			Help: "Number of entries that the resolver did not keep because one entry exceeds the memory budget.",
		}),
		flightsActive: factory.NewGauge(prometheus.GaugeOpts{
			Name: "loki_dataobj_resolver_flights_active",
			Help: "Number of flights that run now. A flight builds one entry, or reads one index run without the cache.",
		}),
		flightDuration: factory.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_dataobj_resolver_flight_duration_seconds",
			Help:                            "Time that the resolver takes to build one entry.",
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}),
		flightQueueWait: factory.NewHistogram(prometheus.HistogramOpts{
			Name:                            "loki_dataobj_resolver_flight_queue_wait_seconds",
			Help:                            "Time that a flight waits for a free slot before it starts.",
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: time.Hour,
		}),
	}
}
