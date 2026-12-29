package push

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
)

// Track the same label combinations for both counters. Neither the rejection
// reason nor the input format should multiply the configured series budget.
type labelUsageTracker struct {
	limits  func(string) ([]string, int)
	mu      sync.Mutex
	tenants map[string]*tenantUsage
}

type tenantUsage struct {
	names    []string
	limit    int
	groups   map[string]*usageCounters
	overflow *usageCounters
}

type usageCounters struct {
	received, discarded prometheus.Counter
	lastUsed            time.Time
}

// NewUsageTracker registers a collector for the configured stream labels of each tenant.
func NewUsageTracker(limits func(string) ([]string, int), reg prometheus.Registerer) UsageTracker {
	t := &labelUsageTracker{limits: limits, tenants: make(map[string]*tenantUsage)}
	reg.MustRegister(t)
	return t
}

// Skip the extra parsing work for tenants that haven't enabled tracking.
func trackerForTenant(tracker UsageTracker, tenant string) UsageTracker {
	if t, ok := tracker.(*labelUsageTracker); ok {
		if names, _ := t.limits(tenant); len(names) == 0 {
			return nil
		}
	}
	return tracker
}

func (t *labelUsageTracker) ReceivedBytesAdd(_ context.Context, tenant string, _ time.Duration, lbs labels.Labels, value float64, _ string) {
	if value == 0 {
		return
	}
	if c := t.counters(tenant, lbs); c != nil {
		c.received.Add(value)
	}
}

func (t *labelUsageTracker) DiscardedBytesAdd(_ context.Context, tenant, _ string, lbs labels.Labels, value float64, _ string) {
	if value == 0 {
		return
	}
	if c := t.counters(tenant, lbs); c != nil {
		c.discarded.Add(value)
	}
}

func (t *labelUsageTracker) counters(tenant string, lbs labels.Labels) *usageCounters {
	t.mu.Lock()
	defer t.mu.Unlock()
	names, limit := t.limits(tenant)
	if len(names) == 0 || limit <= 0 {
		return nil
	}
	u := t.tenants[tenant]
	if u == nil || u.limit != limit || !slices.Equal(u.names, names) {
		u = &tenantUsage{names: slices.Clone(names), limit: limit, groups: make(map[string]*usageCounters)}
		t.tenants[tenant] = u
	}

	// 0xff cannot occur in a UTF-8 label value. Missing labels and empty
	// values share a series, as they do in Prometheus.
	var key strings.Builder
	overflow := false
	for _, name := range names {
		v := lbs.Get(name)
		if !utf8.ValidString(v) {
			overflow = true
			break
		}
		key.WriteString(v)
		key.WriteByte(0xff)
	}
	c := u.groups[key.String()]
	if overflow || (c == nil && len(u.groups) >= limit) {
		overflow = true
		c = u.overflow
	}
	if c == nil {
		values := prometheus.Labels{"tenant": tenant, "overflow": strconv.FormatBool(overflow)}
		for _, name := range names {
			v := ""
			if !overflow {
				// A stream's label values may share a much larger backing string.
				v = strings.Clone(lbs.Get(name))
			}
			values["label_"+name] = v
		}
		c = &usageCounters{
			received:  prometheus.NewCounter(prometheus.CounterOpts{Name: "loki_usage_tracker_bytes_received_total", Help: "Bytes received by stream labels before validation.", ConstLabels: values}),
			discarded: prometheus.NewCounter(prometheus.CounterOpts{Name: "loki_usage_tracker_bytes_discarded_total", Help: "Bytes discarded by stream labels.", ConstLabels: values}),
		}
		if overflow {
			u.overflow = c
		} else {
			u.groups[key.String()] = c
		}
	}
	c.lastUsed = time.Now()
	return c
}

// Describe is empty because the label names vary by tenant and can change on reload.
func (*labelUsageTracker) Describe(chan<- *prometheus.Desc) {}

func (t *labelUsageTracker) Collect(ch chan<- prometheus.Metric) {
	// Avoid holding the ingestion lock while sending to the scraper.
	var active []*usageCounters
	cutoff := time.Now().Add(-15 * time.Minute)
	t.mu.Lock()
	for tenant, u := range t.tenants {
		names, limit := t.limits(tenant)
		if u.limit != limit || !slices.Equal(u.names, names) {
			delete(t.tenants, tenant)
			continue
		}
		for k, c := range u.groups {
			if c.lastUsed.Before(cutoff) {
				delete(u.groups, k)
				continue
			}
			active = append(active, c)
		}
		if u.overflow != nil {
			if u.overflow.lastUsed.Before(cutoff) {
				u.overflow = nil
			} else {
				active = append(active, u.overflow)
			}
		}
		if len(u.groups) == 0 && u.overflow == nil {
			delete(t.tenants, tenant)
		}
	}
	t.mu.Unlock()
	for _, c := range active {
		ch <- c.received
		ch <- c.discarded
	}
}
