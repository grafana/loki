// Package obslock provides an observed [sync.RWMutex] that records how long
// callers wait to acquire a lock and how long they hold it. The scheduler and
// worker share it so both emit lock_wait_seconds and lock_hold_seconds with the
// same lock, mode, and reason labels.
//
// Callers acquire a lock through a site: a [ReadSite] or [WriteSite] that a
// mutex creates once for each call site. A site resolves its histogram
// children when it is created. Lock and unlock then never look up a metric
// vec, so they never wait on the lock of a vec.
//
// That matters because a registry scrape can hold the lock of a vec while it
// waits for the scrape to make progress. A lock release that waits on that vec
// stalls every goroutine queued on the observed mutex, and can deadlock the
// scrape when the scrape itself takes the observed mutex.
package obslock

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Metrics holds the wait and hold histograms shared by observed mutexes. Wait
// and hold are partitioned by lock (the mutex name), mode (read or write), and
// reason (the acquisition call site).
type Metrics struct {
	waitSeconds *prometheus.HistogramVec
	holdSeconds *prometheus.HistogramVec
}

// NewMetrics registers the wait and hold histograms under the provided metric
// names and returns the Metrics that observed mutexes record into.
func NewMetrics(reg prometheus.Registerer, waitName, holdName string) *Metrics {
	return &Metrics{
		waitSeconds: newNativeHistogramVec(reg, prometheus.HistogramOpts{
			Name: waitName,
			Help: "Time spent waiting to acquire a lock before the acquisition succeeded",
		}, []string{"lock", "mode", "reason"}),
		holdSeconds: newNativeHistogramVec(reg, prometheus.HistogramOpts{
			Name: holdName,
			Help: "Time a lock was held by a single critical section, from acquisition to release",
		}, []string{"lock", "mode", "reason"}),
	}
}

func newNativeHistogramVec(r prometheus.Registerer, opts prometheus.HistogramOpts, labels []string) *prometheus.HistogramVec {
	opts.NativeHistogramBucketFactor = 1.1
	opts.NativeHistogramMaxBucketNumber = 100
	opts.NativeHistogramMinResetDuration = time.Hour
	return promauto.With(r).NewHistogramVec(opts, labels)
}

// Describe sends the descriptors of the wait and hold histograms to ch so
// callers can enumerate the lock metrics (for example, in a metric-inventory
// test). A nil *Metrics describes nothing.
func (m *Metrics) Describe(ch chan<- *prometheus.Desc) {
	if m == nil {
		return
	}
	m.waitSeconds.Describe(ch)
	m.holdSeconds.Describe(ch)
}

// siteObservers returns the wait and hold histogram children for one call
// site. A nil *Metrics returns observers that record nothing.
func (m *Metrics) siteObservers(lock, mode, reason string) siteObservers {
	if m == nil {
		return siteObservers{}
	}
	return siteObservers{
		wait: m.waitSeconds.WithLabelValues(lock, mode, reason),
		hold: m.holdSeconds.WithLabelValues(lock, mode, reason),
	}
}

// siteObservers holds resolved histogram children. A nil observer records
// nothing.
type siteObservers struct {
	wait prometheus.Observer
	hold prometheus.Observer
}

func (o siteObservers) observeWait(d time.Duration) {
	if o.wait != nil {
		o.wait.Observe(d.Seconds())
	}
}

func (o siteObservers) observeHold(d time.Duration) {
	if o.hold != nil {
		o.hold.Observe(d.Seconds())
	}
}

// Lock and mode label values.
const (
	modeRead  = "read"
	modeWrite = "write"
)

// RWMutex wraps a [sync.RWMutex] with instrumentation for acquisition wait time
// and critical-section hold time. Acquire it through a [ReadSite] from
// [RWMutex.ReadSite] or a [WriteSite] from [RWMutex.WriteSite].
//
// Call [RWMutex.Init] before creating sites. Sites created without metrics
// lock the mutex but record nothing.
type RWMutex struct {
	mu   sync.RWMutex
	name string
	m    *Metrics
}

// Init binds the mutex to its metrics and lock name. Init must be called once,
// before the mutex creates any site and before any goroutine can acquire it.
func (o *RWMutex) Init(name string, m *Metrics) {
	o.name = name
	o.m = m
}

// ReadSite returns the site that read-locks o for the given reason.
//
// ReadSite looks up the metric vec, so call it when the owner of o is built,
// not on every acquisition.
func (o *RWMutex) ReadSite(reason string) ReadSite {
	return ReadSite{mu: &o.mu, observers: o.m.siteObservers(o.name, modeRead, reason)}
}

// WriteSite returns the site that write-locks o for the given reason.
//
// WriteSite looks up the metric vec, so call it when the owner of o is built,
// not on every acquisition.
func (o *RWMutex) WriteSite(reason string) WriteSite {
	return WriteSite{mu: &o.mu, observers: o.m.siteObservers(o.name, modeWrite, reason)}
}

// Mutex wraps a [sync.Mutex] with instrumentation for acquisition wait time and
// critical-section hold time. It is the exclusive-only counterpart to
// [RWMutex] for locks that never need a shared read mode. Acquire it through a
// [WriteSite] from [Mutex.Site]; its acquisitions are always recorded with mode
// "write".
//
// Sites created before [Mutex.Init] lock the mutex but record nothing.
type Mutex struct {
	mu   sync.Mutex
	name string
	m    *Metrics
}

// Init binds the mutex to its metrics and lock name. Sites created after Init
// record into m.
func (o *Mutex) Init(name string, m *Metrics) {
	o.name = name
	o.m = m
}

// Site returns the site that locks o for the given reason.
//
// Site looks up the metric vec, so call it when the owner of o is built, not
// on every acquisition.
func (o *Mutex) Site(reason string) WriteSite {
	return WriteSite{mu: &o.mu, observers: o.m.siteObservers(o.name, modeWrite, reason)}
}

// ReadSite read-locks one [RWMutex] for one call site. The zero value is not
// usable.
type ReadSite struct {
	mu        *sync.RWMutex
	observers siteObservers
}

// RLock acquires the read lock and returns a guard that releases it. The guard
// must be released exactly once with [Guard.RUnlock].
func (s ReadSite) RLock() Guard {
	waitStart := time.Now()
	s.mu.RLock()
	wait := time.Since(waitStart)
	s.observers.observeWait(wait)

	holdStart := time.Now()
	return Guard{
		Wait: wait,
		release: func() {
			hold := time.Since(holdStart)
			s.mu.RUnlock()
			s.observers.observeHold(hold)
		},
	}
}

// WriteSite exclusively locks one [RWMutex] or [Mutex] for one call site. The
// zero value is not usable.
type WriteSite struct {
	mu        sync.Locker
	observers siteObservers
}

// Lock acquires the lock and returns a guard that releases it. The guard must
// be released exactly once with [Guard.Unlock].
func (s WriteSite) Lock() Guard {
	waitStart := time.Now()
	s.mu.Lock()
	wait := time.Since(waitStart)
	s.observers.observeWait(wait)

	holdStart := time.Now()
	return Guard{
		Wait: wait,
		release: func() {
			hold := time.Since(holdStart)
			s.mu.Unlock()
			s.observers.observeHold(hold)
		},
	}
}

// Guard releases a lock acquired from a [ReadSite] or [WriteSite]. Wait is the
// time spent waiting to acquire the lock. The guard must be released exactly
// once with the method matching how it was acquired.
type Guard struct {
	Wait    time.Duration
	release func()
}

// Unlock releases a lock acquired by [WriteSite.Lock].
func (g Guard) Unlock() {
	if g.release != nil {
		g.release()
	}
}

// RUnlock releases a read lock acquired by [ReadSite.RLock].
func (g Guard) RUnlock() { g.Unlock() }
