package ruler

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/rulefmt"

	"github.com/go-kit/log"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/rules"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/util"
)

const ruleName = "testrule"

func labelsToMatchers(ls labels.Labels) (res []*labels.Matcher) {
	ls.Range(func(l labels.Label) {
		res = append(res, labels.MustNewMatcher(labels.MatchEqual, l.Name, l.Value))
	})
	return res
}

type MockRuleIter []rulefmt.Rule

func (xs MockRuleIter) AlertingRules() []rulefmt.Rule { return xs }

func testStore(queryFunc rules.QueryFunc) *MemStore {
	return NewMemStore("test", queryFunc, newMemstoreMetrics(nil), time.Minute, log.NewNopLogger())

}

func TestSelectRestores(t *testing.T) {
	forDuration := time.Minute
	ars := []rulefmt.Rule{
		{
			Alert:  ruleName,
			Expr:   "unused",
			For:    model.Duration(forDuration),
			Labels: map[string]string{"foo": "bar"},
		},
	}

	callCount := 0
	fn := rules.QueryFunc(func(_ context.Context, _ string, t time.Time) (promql.Vector, error) {
		callCount++
		return promql.Vector{
			promql.Sample{
				Metric: labels.FromMap(map[string]string{
					model.MetricNameLabel: "some_metric",
					"foo":                 "bar",  // from the AlertingRule.labels spec
					"bazz":                "buzz", // an extra label
				}),
				T: util.TimeToMillis(t),
				F: 1,
			},
			promql.Sample{
				Metric: labels.FromMap(map[string]string{
					model.MetricNameLabel: "some_metric",
					"foo":                 "bar",  // from the AlertingRule.labels spec
					"bazz":                "bork", // an extra label (second variant)
				}),
				T: util.TimeToMillis(t),
				F: 1,
			},
		}, nil
	})

	store := testStore(fn)
	store.Start(MockRuleIter(ars))

	tNow := time.Now()
	now := util.TimeToMillis(tNow)

	q, err := store.Querier(0, now)
	require.Nil(t, err)

	ls := ForStateMetric(labels.FromMap(map[string]string{
		"foo":  "bar",
		"bazz": "buzz",
	}), ruleName)

	// First call evaluates the rule at ts-ForDuration and populates the cache
	sset := q.Select(context.Background(), false, nil, labelsToMatchers(ls)...)

	require.Equal(t, true, sset.Next())
	require.Equal(t, ls, sset.At().Labels())
	iter := sset.At().Iterator(nil)
	require.Equal(t, chunkenc.ValFloat, iter.Next())
	ts, v := iter.At()
	require.Equal(t, now, ts)
	require.Equal(t, float64(tNow.Add(-forDuration).Unix()), v)
	require.Equal(t, chunkenc.ValNone, iter.Next())
	require.Equal(t, false, sset.Next())

	// Second call uses cache
	ls = ForStateMetric(labels.FromMap(map[string]string{
		"foo":  "bar",
		"bazz": "bork",
	}), ruleName)

	sset = q.Select(context.Background(), false, nil, labelsToMatchers(ls)...)
	require.Equal(t, true, sset.Next())
	require.Equal(t, ls, sset.At().Labels())
	iter = sset.At().Iterator(iter)
	require.Equal(t, chunkenc.ValFloat, iter.Next())
	ts, v = iter.At()
	require.Equal(t, now, ts)
	require.Equal(t, float64(tNow.Add(-forDuration).Unix()), v)
	require.Equal(t, chunkenc.ValNone, iter.Next())
	require.Equal(t, false, sset.Next())
	require.Equal(t, 1, callCount)

	// Third call uses cache & has no match
	ls = ForStateMetric(labels.FromMap(map[string]string{
		"foo":  "bar",
		"bazz": "unknown",
	}), ruleName)

	sset = q.Select(context.Background(), false, nil, labelsToMatchers(ls)...)
	require.Equal(t, false, sset.Next())
	require.Equal(t, 1, callCount)
}

func TestMemstoreStart(_ *testing.T) {
	ars := []rulefmt.Rule{
		{
			Alert:  ruleName,
			Expr:   "unused",
			For:    model.Duration(time.Minute),
			Labels: map[string]string{"foo": "bar"},
		},
	}

	fn := rules.QueryFunc(func(_ context.Context, _ string, _ time.Time) (promql.Vector, error) {
		return nil, nil
	})

	store := testStore(fn)

	store.Start(MockRuleIter(ars))
}

func TestMemStoreStopBeforeStart(t *testing.T) {
	store := testStore(nil)
	done := make(chan struct{})
	go func() {
		store.Stop()
		done <- struct{}{}
	}()
	select {
	case <-time.After(100 * time.Millisecond):
		t.FailNow()
	case <-done:
	}
}

func TestMemstoreBlocks(t *testing.T) {
	ars := []rulefmt.Rule{
		{
			Alert:  ruleName,
			Expr:   "unused",
			For:    model.Duration(time.Minute),
			Labels: map[string]string{"foo": "bar"},
		},
	}

	fn := rules.QueryFunc(func(_ context.Context, _ string, _ time.Time) (promql.Vector, error) {
		return nil, nil
	})

	store := testStore(fn)
	t.Cleanup(store.Stop)

	done := make(chan struct{})
	go func() {
		_, _ = store.Querier(0, 1)
		close(done)
	}()

	select {
	case <-time.After(time.Millisecond):
	case <-done:
		t.Fatal("Querier returned before Start was called")
	}

	store.Start(MockRuleIter(ars))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Querier did not return after Start was called")
	}
}

// restoreMatchers builds the matchers RestoreForState uses for the given alert.
func restoreMatchers(alert string) []*labels.Matcher {
	return labelsToMatchers(ForStateMetric(labels.FromMap(map[string]string{"foo": "bar"}), alert))
}

func alertingRules(n int) []rulefmt.Rule {
	ars := make([]rulefmt.Rule, 0, n)
	for i := 0; i < n; i++ {
		ars = append(ars, rulefmt.Rule{
			Alert: fmt.Sprintf("%s-%d", ruleName, i),
			Expr:  "unused",
			For:   model.Duration(time.Minute),
		})
	}
	return ars
}

// Restore queries for a tenant must not be serialized behind one another, but
// must stay bounded so a large tenant cannot flood the query path.
func TestSelectRestoresRunConcurrentlyAndBounded(t *testing.T) {
	const (
		numRules   = 100
		queryDelay = 20 * time.Millisecond
	)

	var inFlight, maxInFlight atomic.Int64
	fn := rules.QueryFunc(func(_ context.Context, _ string, _ time.Time) (promql.Vector, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(queryDelay)
		inFlight.Add(-1)
		return nil, nil
	})

	store := testStore(fn)
	const limit = 8
	store.restoreSem = make(chan struct{}, limit)
	ars := alertingRules(numRules)
	store.Start(MockRuleIter(ars))

	q, err := store.Querier(0, util.TimeToMillis(time.Now()))
	require.NoError(t, err)

	start := time.Now()
	var wg sync.WaitGroup
	for _, r := range ars {
		wg.Add(1)
		go func(alert string) {
			defer wg.Done()
			sset := q.Select(context.Background(), false, nil, restoreMatchers(alert)...)
			require.False(t, sset.Next())
		}(r.Alert)
	}
	wg.Wait()
	elapsed := time.Since(start)

	require.Greater(t, maxInFlight.Load(), int64(1), "restore queries were serialized")
	require.LessOrEqual(t, maxInFlight.Load(), int64(limit), "restore concurrency limit exceeded")
	// Serial execution would take numRules*queryDelay (2s). Allow generous slack for slow CI.
	require.Less(t, elapsed, numRules*queryDelay/2)
}

// A Select waiting for a concurrency slot must give up when its context is done.
func TestSelectRestoreCancelledWhileWaitingForSlot(t *testing.T) {
	var calls atomic.Int64
	fn := rules.QueryFunc(func(_ context.Context, _ string, _ time.Time) (promql.Vector, error) {
		calls.Add(1)
		return nil, nil
	})

	store := testStore(fn)
	store.restoreSem = make(chan struct{}, 2)
	ars := alertingRules(1)
	store.Start(MockRuleIter(ars))

	// Occupy every slot.
	for i := 0; i < cap(store.restoreSem); i++ {
		store.restoreSem <- struct{}{}
	}

	q, err := store.Querier(0, util.TimeToMillis(time.Now()))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sset := q.Select(ctx, false, nil, restoreMatchers(ars[0].Alert)...)
		require.False(t, sset.Next())
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Select did not return after context cancellation")
	}
	require.Zero(t, calls.Load(), "query must not run when no slot was acquired")
}

// A restore in flight when the store is stopped must not repopulate the cache.
func TestSelectRestoreDoesNotResurrectCacheAfterStop(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fn := rules.QueryFunc(func(_ context.Context, _ string, t time.Time) (promql.Vector, error) {
		close(started)
		<-release
		return promql.Vector{promql.Sample{
			Metric: labels.FromMap(map[string]string{model.MetricNameLabel: "m", "foo": "bar"}),
			T:      util.TimeToMillis(t),
			F:      1,
		}}, nil
	})

	store := testStore(fn)
	ars := alertingRules(1)
	store.Start(MockRuleIter(ars))

	q, err := store.Querier(0, util.TimeToMillis(time.Now()))
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = q.Select(context.Background(), false, nil, restoreMatchers(ars[0].Alert)...)
	}()

	<-started
	// Stop must not block on the in-flight query, because no lock is held across it.
	stopped := make(chan struct{})
	go func() { store.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop blocked behind an in-flight restore query")
	}

	close(release)
	<-done

	store.mtx.Lock()
	defer store.mtx.Unlock()
	require.Empty(t, store.rules)
}

type swappableRuleIter struct {
	rules atomic.Pointer[[]rulefmt.Rule]
}

func (s *swappableRuleIter) set(r []rulefmt.Rule) { s.rules.Store(&r) }
func (s *swappableRuleIter) AlertingRules() []rulefmt.Rule {
	if r := s.rules.Load(); r != nil {
		return *r
	}
	return nil
}

// If the periodic cleanup drops a rule's cache while its restore query is in
// flight, the result must still be returned and must not leak into the samples
// gauge once cleanup runs again.
func TestSelectRestoreWithCleanupDuringQuery(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fn := rules.QueryFunc(func(_ context.Context, _ string, t time.Time) (promql.Vector, error) {
		close(started)
		<-release
		return promql.Vector{promql.Sample{
			Metric: labels.FromMap(map[string]string{model.MetricNameLabel: "m", "foo": "bar"}),
			T:      util.TimeToMillis(t),
			F:      1,
		}}, nil
	})

	metrics := newMemstoreMetrics(nil)
	store := NewMemStore("test", fn, metrics, 10*time.Millisecond, log.NewNopLogger())
	ars := alertingRules(1)
	iter := &swappableRuleIter{}
	iter.set(ars)
	store.Start(iter)
	t.Cleanup(store.Stop)

	q, err := store.Querier(0, util.TimeToMillis(time.Now()))
	require.NoError(t, err)

	var got bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		got = q.Select(context.Background(), false, nil, restoreMatchers(ars[0].Alert)...).Next()
	}()

	<-started
	// Make the rule untracked so the next cleanup tick removes its (empty) cache.
	iter.set(nil)
	require.Eventually(t, func() bool {
		store.mtx.Lock()
		defer store.mtx.Unlock()
		return len(store.rules) == 0
	}, 2*time.Second, 5*time.Millisecond, "cleanup did not remove the cache")

	close(release)
	<-done
	require.True(t, got, "restored series must be returned even if cleanup ran mid-query")

	// The cache written after the query belongs to an untracked rule, so a later
	// cleanup tick must remove it and bring the gauge back to zero.
	require.Eventually(t, func() bool {
		store.mtx.Lock()
		defer store.mtx.Unlock()
		return len(store.rules) == 0 && testutil.ToFloat64(metrics.samples) == 0
	}, 2*time.Second, 5*time.Millisecond, "samples leaked after cleanup")
}

// The limit is process-wide: separate MemStores (tenants) must share it.
func TestRestoreLimitIsSharedAcrossStores(t *testing.T) {
	a := testStore(nil)
	b := testStore(nil)
	require.Equal(t, cap(a.restoreSem), maxConcurrentRestores)
	a.restoreSem <- struct{}{}
	defer func() { <-a.restoreSem }()
	require.Equal(t, 1, len(b.restoreSem), "stores must share one semaphore")
}

// Cleanup must not be able to detach a rule's cache between a restore resolving
// it and writing to it, nor clear it before the result is read back. Every restore
// must return its series and the samples gauge must settle at zero.
func TestSelectRestoreWriteIsAtomicWithCleanup(t *testing.T) {
	const numRules = 200

	iter := &swappableRuleIter{}
	ars := alertingRules(numRules)
	iter.set(ars)

	var inQuery atomic.Int64
	release := make(chan struct{})
	fn := rules.QueryFunc(func(_ context.Context, _ string, ts time.Time) (promql.Vector, error) {
		inQuery.Add(1)
		<-release
		return promql.Vector{promql.Sample{
			Metric: labels.FromMap(map[string]string{model.MetricNameLabel: "m", "foo": "bar"}),
			T:      util.TimeToMillis(ts),
			F:      1,
		}}, nil
	})

	metrics := newMemstoreMetrics(nil)
	store := NewMemStore("test", fn, metrics, time.Millisecond, log.NewNopLogger())
	store.restoreSem = make(chan struct{}, numRules) // let every restore reach its query
	store.Start(iter)
	t.Cleanup(store.Stop)

	q, err := store.Querier(0, util.TimeToMillis(time.Now()))
	require.NoError(t, err)

	var wg sync.WaitGroup
	var dropped atomic.Int64
	for _, r := range ars {
		wg.Add(1)
		go func(alert string) {
			defer wg.Done()
			if !q.Select(context.Background(), false, nil, restoreMatchers(alert)...).Next() {
				dropped.Add(1)
			}
		}(r.Alert)
	}

	// Once every restore is inside its query, all rules have been found. Untrack
	// them so cleanup removes and clears their caches as aggressively as it can
	// while the restores complete.
	require.Eventually(t, func() bool { return inQuery.Load() == numRules }, 5*time.Second, time.Millisecond)
	iter.set(nil)
	close(release)
	wg.Wait()

	require.Zero(t, dropped.Load(), "restores dropped because cleanup cleared the cache")
	require.Eventually(t, func() bool {
		store.mtx.Lock()
		defer store.mtx.Unlock()
		return len(store.rules) == 0 && testutil.ToFloat64(metrics.samples) == 0
	}, 2*time.Second, 5*time.Millisecond, "samples leaked into the gauge")
}
