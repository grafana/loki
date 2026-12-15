package metastore

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	"github.com/grafana/loki/v3/pkg/xcap"
	"github.com/grafana/loki/v3/pkg/xcap/xcaptest"
)

func TestSectionsResolverCache_loadAndStore(t *testing.T) {
	t.Run("returns the stored value without calling load when the cache holds the value", func(t *testing.T) {
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
		stored := &testCacheValue{size: 10}
		cache.store(testCacheKey("a"), stored, stored.size)

		got, loaded, err := cache.loadAndStore(testCacheKey("a"), nil, func(context.Context) (sectionsResolverCacheValue, error) {
			t.Fatal("load must not run when the cache holds the value")
			return nil, nil
		})

		require.NoError(t, err)
		require.False(t, loaded)
		require.Same(t, stored, got)
	})
}

func TestSectionsResolverCache_store(t *testing.T) {
	t.Run("uses an item overhead within 25 percent of the heap that an item takes", func(t *testing.T) {
		if strconv.IntSize != 64 {
			t.Skip("the overhead constant comes from a measurement on 64-bit platforms")
		}

		// The keys exist before the first measurement, so the delta holds no key strings. The
		// number of items fixes the fill of the map, and the overhead of a map slot depends on it.
		const items = 100_000
		keys := make([]sectionsResolverCacheKey, items)
		for i := range keys {
			keys[i] = testCacheKey(fmt.Sprintf("selector-%023d", i))
		}
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{MaxMemoryBytes: 1 << 40})

		heapBytes := func() float64 {
			runtime.GC()
			runtime.GC()
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			return float64(stats.HeapAlloc)
		}
		before := heapBytes()
		for _, key := range keys {
			cache.store(key, &testCacheValue{}, 0)
		}
		after := heapBytes()
		runtime.KeepAlive(cache)
		runtime.KeepAlive(keys)

		overhead := (after-before)/items - float64(unsafe.Sizeof(testCacheValue{}))
		require.InDelta(t, sectionsResolverCacheItemOverheadBytes, overhead, 0.25*sectionsResolverCacheItemOverheadBytes,
			"the heap that one cache item takes moved away from sectionsResolverCacheItemOverheadBytes: measure it again and update the constant")
	})
}

func TestSectionsResolverCache_getOrLoadSelectorMatches(t *testing.T) {
	var (
		app     = labels.MustNewMatcher(labels.MatchEqual, "app", "foo")
		env     = labels.MustNewMatcher(labels.MatchNotEqual, "env", "dev")
		entries = []IndexEntry{{Path: "index-a"}, {Path: "index-b"}}
		run     = newIndexRunCacheKey(entries)
	)
	load := func(context.Context) (*bucketedSelectorSectionMatches, error) {
		return newEmptyBucketedSelectorSectionMatches(), nil
	}

	t.Run("counts the miss of the first lookup and the hit of the second, and records the load in the first lookup only", func(t *testing.T) {
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
		loads := 0
		countingLoad := func(ctx context.Context) (*bucketedSelectorSectionMatches, error) {
			loads++
			xcap.RegionFromContext(ctx).Record(dataobj.StatObjectsOpenedUncompacted.Observe(2))
			return newEmptyBucketedSelectorSectionMatches(), nil
		}

		firstCtx, firstRecorded := xcaptest.NewRegion(t)
		_, firstTriggeredLoad, err := cache.getOrLoadSelectorMatches(firstCtx, "tenant", run, []*labels.Matcher{app}, countingLoad)
		require.NoError(t, err)
		secondCtx, secondRecorded := xcaptest.NewRegion(t)
		_, secondTriggeredLoad, err := cache.getOrLoadSelectorMatches(secondCtx, "tenant", run, []*labels.Matcher{app}, countingLoad)
		require.NoError(t, err)

		require.Equal(t, 1, loads)
		require.True(t, firstTriggeredLoad)
		require.False(t, secondTriggeredLoad)
		require.Equal(t, int64(2), firstRecorded(dataobj.StatObjectsOpenedUncompacted))
		require.Zero(t, secondRecorded(dataobj.StatObjectsOpenedUncompacted))
		require.Equal(t, 1.0, testutil.ToFloat64(cache.lookups.WithLabelValues("matches", "miss")))
		require.Equal(t, 1.0, testutil.ToFloat64(cache.lookups.WithLabelValues("matches", "hit")))
	})

	for _, test := range []struct {
		name      string
		tenant    string
		run       []IndexEntry
		selectors []*labels.Matcher
		shared    bool
	}{
		{name: "shares the matches when the lookup repeats", tenant: "tenant", run: entries, selectors: []*labels.Matcher{app, env}, shared: true},
		{name: "shares the matches when the index objects come in another order", tenant: "tenant", run: []IndexEntry{{Path: "index-b"}, {Path: "index-a"}}, selectors: []*labels.Matcher{app, env}, shared: true},
		{name: "shares the matches when the selectors come in another order", tenant: "tenant", run: entries, selectors: []*labels.Matcher{env, app}, shared: true},
		{name: "shares the matches when a selector repeats", tenant: "tenant", run: entries, selectors: []*labels.Matcher{app, env, app}, shared: true},
		{name: "shares the matches when a selector is nil", tenant: "tenant", run: entries, selectors: []*labels.Matcher{app, nil, env}, shared: true},
		{name: "does not share the matches across tenants", tenant: "other-tenant", run: entries, selectors: []*labels.Matcher{app, env}},
		{name: "does not share the matches when an index object differs", tenant: "tenant", run: []IndexEntry{{Path: "index-a"}, {Path: "index-c"}}, selectors: []*labels.Matcher{app, env}},
		{name: "does not share the matches when an index object is missing", tenant: "tenant", run: entries[:1], selectors: []*labels.Matcher{app, env}},
		{name: "does not share the matches when the recorded shard layout of an index object differs", tenant: "tenant", run: []IndexEntry{{Path: "index-a", ShardBuckets: indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(8))}, {Path: "index-b"}}, selectors: []*labels.Matcher{app, env}},
		{name: "does not share the matches when a selector is missing", tenant: "tenant", run: entries, selectors: []*labels.Matcher{app}},
		{name: "does not share the matches when a selector value differs", tenant: "tenant", run: entries, selectors: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "bar"), env}},
		{name: "does not share the matches when a selector type differs", tenant: "tenant", run: entries, selectors: []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "app", "foo"), env}},
		{name: "does not share the matches when a selector name differs", tenant: "tenant", run: entries, selectors: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "application", "foo"), env}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
			first, firstTriggeredLoad, err := cache.getOrLoadSelectorMatches(t.Context(), "tenant", run, []*labels.Matcher{app, env}, load)
			require.NoError(t, err)

			got, gotTriggeredLoad, err := cache.getOrLoadSelectorMatches(t.Context(), test.tenant, newIndexRunCacheKey(test.run), test.selectors, load)
			require.NoError(t, err)

			require.True(t, firstTriggeredLoad)
			require.Equal(t, !test.shared, gotTriggeredLoad)
			if test.shared {
				require.Same(t, first, got)
			} else {
				require.NotSame(t, first, got)
			}
		})
	}
}

func TestSectionsResolverCache_getOrLoadPredicateAdmission(t *testing.T) {
	var (
		trace   = labels.MustNewMatcher(labels.MatchEqual, "traceID", "abcd")
		entries = []IndexEntry{{Path: "index-a"}, {Path: "index-b"}}
		run     = newIndexRunCacheKey(entries)
	)
	load := func(context.Context) (*predicateAdmission, error) {
		return &predicateAdmission{predicate: trace}, nil
	}
	lookup := func(ctx context.Context, cache *sectionsResolverCache, value string, load func(context.Context) (*predicateAdmission, error)) (*predicateAdmission, error) {
		admission, _, err := cache.getOrLoadPredicateAdmission(ctx, "tenant", run, testPredicate(value), load)
		return admission, err
	}

	for _, test := range []struct {
		name      string
		tenant    string
		run       []IndexEntry
		predicate *labels.Matcher
		shared    bool
	}{
		{name: "shares the admission when the lookup repeats", tenant: "tenant", run: entries, predicate: trace, shared: true},
		{name: "shares the admission when the index objects come in another order", tenant: "tenant", run: []IndexEntry{{Path: "index-b"}, {Path: "index-a"}}, predicate: trace, shared: true},
		{name: "does not share the admission across tenants", tenant: "other-tenant", run: entries, predicate: trace},
		{name: "does not share the admission when an index object differs", tenant: "tenant", run: []IndexEntry{{Path: "index-a"}}, predicate: trace},
		{name: "does not share the admission when the predicate value differs", tenant: "tenant", run: entries, predicate: labels.MustNewMatcher(labels.MatchEqual, "traceID", "efgh")},
		{name: "does not share the admission when the predicate name differs", tenant: "tenant", run: entries, predicate: labels.MustNewMatcher(labels.MatchEqual, "spanID", "abcd")},
	} {
		t.Run(test.name, func(t *testing.T) {
			cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
			first, _, err := cache.getOrLoadPredicateAdmission(t.Context(), "tenant", run, trace, load)
			require.NoError(t, err)

			got, _, err := cache.getOrLoadPredicateAdmission(t.Context(), test.tenant, newIndexRunCacheKey(test.run), test.predicate, load)
			require.NoError(t, err)

			if test.shared {
				require.Same(t, first, got)
			} else {
				require.NotSame(t, first, got)
			}
		})
	}

	t.Run("keeps the matches and the admission of the same index objects apart", func(t *testing.T) {
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
		predicate := labels.MustNewMatcher(labels.MatchEqual, "app", "foo")

		matches, _, err := cache.getOrLoadSelectorMatches(t.Context(), "tenant", run, []*labels.Matcher{predicate}, func(context.Context) (*bucketedSelectorSectionMatches, error) {
			return newEmptyBucketedSelectorSectionMatches(), nil
		})
		require.NoError(t, err)
		admission, _, err := cache.getOrLoadPredicateAdmission(t.Context(), "tenant", run, predicate, load)

		require.NoError(t, err)
		require.NotNil(t, matches)
		require.NotNil(t, admission)
	})

	t.Run("returns the stored admission without calling load again", func(t *testing.T) {
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
		loads := atomic.NewInt32(0)
		load := func(context.Context) (*predicateAdmission, error) {
			loads.Inc()
			return testAdmission(1), nil
		}

		first, err := lookup(t.Context(), cache, "a", load)
		require.NoError(t, err)
		second, err := lookup(t.Context(), cache, "a", load)
		require.NoError(t, err)

		require.Same(t, first, second)
		require.Equal(t, int32(1), loads.Load())
		require.Equal(t, 1.0, testutil.ToFloat64(cache.lookups.WithLabelValues("admission", "miss")))
		require.Equal(t, 1.0, testutil.ToFloat64(cache.lookups.WithLabelValues("admission", "hit")))
	})

	t.Run("calls load once for lookups that wait for the same admission together, and records its statistics in the lookup that ran it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
			loads := atomic.NewInt32(0)
			release := make(chan struct{})
			load := func(ctx context.Context) (*predicateAdmission, error) {
				loads.Inc()
				xcap.RegionFromContext(ctx).Record(dataobj.StatObjectsOpenedUncompacted.Observe(2))
				<-release
				return testAdmission(1), nil
			}

			const lookups = 5
			var (
				admissions    = make([]*predicateAdmission, lookups)
				triggeredLoad = make([]bool, lookups)
				recorded      = make([]func(xcap.Statistic) int64, lookups)
				wg            sync.WaitGroup
			)
			for i := range lookups {
				ctx, regionRecorded := xcaptest.NewRegion(t)
				recorded[i] = regionRecorded
				wg.Go(func() {
					admission, triggered, err := cache.getOrLoadPredicateAdmission(ctx, "tenant", run, testPredicate("a"), load)
					require.NoError(t, err)
					admissions[i], triggeredLoad[i] = admission, triggered
				})
			}
			synctest.Wait()
			close(release)
			wg.Wait()

			require.Equal(t, int32(1), loads.Load())
			for _, admission := range admissions {
				require.Same(t, admissions[0], admission)
			}
			triggeredLoads := 0
			for i := range lookups {
				if triggeredLoad[i] {
					triggeredLoads++
					require.Equal(t, int64(2), recorded[i](dataobj.StatObjectsOpenedUncompacted))
				} else {
					require.Zero(t, recorded[i](dataobj.StatObjectsOpenedUncompacted))
				}
			}
			require.Equal(t, 1, triggeredLoads)
		})
	})

	t.Run("loads a value for each lookup that differs in one part, also when the loads overlap", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
			loads := atomic.NewInt32(0)
			release := make(chan struct{})
			loadAdmission := func(context.Context) (*predicateAdmission, error) {
				loads.Inc()
				<-release
				return testAdmission(1), nil
			}
			loadMatches := func(context.Context) (*bucketedSelectorSectionMatches, error) {
				loads.Inc()
				<-release
				return newEmptyBucketedSelectorSectionMatches(), nil
			}
			ctx := t.Context()
			lookups := map[string]func() (any, error){
				"base": func() (any, error) {
					admission, _, err := cache.getOrLoadPredicateAdmission(ctx, "tenant", run, trace, loadAdmission)
					return admission, err
				},
				"kind": func() (any, error) {
					matches, _, err := cache.getOrLoadSelectorMatches(ctx, "tenant", run, []*labels.Matcher{trace}, loadMatches)
					return matches, err
				},
				"tenant": func() (any, error) {
					admission, _, err := cache.getOrLoadPredicateAdmission(ctx, "tenanx", run, trace, loadAdmission)
					return admission, err
				},
				"run": func() (any, error) {
					admission, _, err := cache.getOrLoadPredicateAdmission(ctx, "tenant", newIndexRunCacheKey([]IndexEntry{{Path: "other"}}), trace, loadAdmission)
					return admission, err
				},
				"predicate": func() (any, error) {
					admission, _, err := cache.getOrLoadPredicateAdmission(ctx, "tenant", run, testPredicate("efgh"), loadAdmission)
					return admission, err
				},
			}

			var (
				mu     sync.Mutex
				values = make(map[string]any)
				wg     sync.WaitGroup
			)
			for part, get := range lookups {
				wg.Go(func() {
					value, err := get()
					require.NoError(t, err)
					mu.Lock()
					values[part] = value
					mu.Unlock()
				})
			}
			synctest.Wait()
			close(release)
			wg.Wait()

			require.Equal(t, int32(len(lookups)), loads.Load())
			for part, value := range values {
				for otherPart, other := range values {
					if part != otherPart {
						require.NotSame(t, value, other, "lookups that differ in the %s and the %s", part, otherPart)
					}
				}
			}
		})
	})

	t.Run("keeps nothing of a failed load and gives its error to the lookups that wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
			release := make(chan struct{})
			failing := func(context.Context) (*predicateAdmission, error) {
				<-release
				return nil, errors.New("read failed")
			}

			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() {
					_, err := lookup(t.Context(), cache, "a", failing)
					require.EqualError(t, err, "read failed")
				})
			}
			synctest.Wait()
			close(release)
			wg.Wait()

			admission, err := lookup(t.Context(), cache, "a", func(context.Context) (*predicateAdmission, error) {
				return testAdmission(1), nil
			})
			require.NoError(t, err)
			require.NotNil(t, admission)
			require.Equal(t, 1.0, loadCount(t, cache, "admission", "error"))
			require.Equal(t, 1.0, loadCount(t, cache, "admission", "success"))
		})
	})

	t.Run("does not keep an admission that load returns together with an error", func(t *testing.T) {
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
		loads := atomic.NewInt32(0)
		load := func(context.Context) (*predicateAdmission, error) {
			loads.Inc()
			return testAdmission(1), errors.New("closing failed")
		}

		for range 2 {
			_, err := lookup(t.Context(), cache, "a", load)
			require.EqualError(t, err, "closing failed")
		}

		require.Equal(t, int32(2), loads.Load())
	})

	t.Run("logs the kind, the tenant and the error of a failed load", func(t *testing.T) {
		var logs bytes.Buffer
		cache := newSectionsResolverCache(SectionsResolverCacheConfig{MaxMemoryBytes: 1 << 20, ResolveTimeout: time.Minute}, log.NewLogfmtLogger(&logs), prometheus.NewRegistry())

		_, err := lookup(t.Context(), cache, "a", func(context.Context) (*predicateAdmission, error) {
			return nil, errors.New("read failed")
		})

		require.EqualError(t, err, "read failed")
		require.Contains(t, logs.String(), `level=warn msg="the sections resolver cache failed to load a value" kind=admission tenant=tenant result=error`)
		require.Contains(t, logs.String(), `err="read failed"`)
	})

	t.Run("gives load a context with the tenant of the lookup, and with no region when the lookup has none", func(t *testing.T) {
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})

		var (
			got        string
			loadRegion *xcap.Region
		)
		_, _, err := cache.getOrLoadPredicateAdmission(t.Context(), "tenant-a", run, trace, func(ctx context.Context) (*predicateAdmission, error) {
			var err error
			got, err = user.ExtractOrgID(ctx)
			loadRegion = xcap.RegionFromContext(ctx)
			return testAdmission(1), err
		})
		require.NoError(t, err)

		require.Equal(t, "tenant-a", got)
		require.Nil(t, loadRegion)
	})

	t.Run("stops the wait of a lookup whose context ended, and gives the admission to the lookups that stay", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
			release := make(chan struct{})
			load := func(context.Context) (*predicateAdmission, error) {
				<-release
				return testAdmission(1), nil
			}

			cause := errors.New("query canceled")
			leaving, cancel := context.WithCancelCause(t.Context())
			var wg sync.WaitGroup
			wg.Go(func() {
				_, err := lookup(leaving, cache, "a", load)
				require.ErrorIs(t, err, cause)
				require.ErrorIs(t, err, context.Canceled)
			})
			var stayed *predicateAdmission
			wg.Go(func() {
				var err error
				stayed, err = lookup(t.Context(), cache, "a", load)
				require.NoError(t, err)
			})
			synctest.Wait()
			cancel(cause)
			synctest.Wait()
			close(release)
			wg.Wait()

			require.NotNil(t, stayed)
		})
	})

	t.Run("goes on with the load when every lookup left, so the next lookup finds the admission", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{})
			loads := atomic.NewInt32(0)
			release := make(chan struct{})
			load := func(ctx context.Context) (*predicateAdmission, error) {
				loads.Inc()
				<-release
				return testAdmission(1), ctx.Err()
			}

			ctx, cancel := context.WithCancel(t.Context())
			var wg sync.WaitGroup
			wg.Go(func() {
				_, err := lookup(ctx, cache, "a", load)
				require.ErrorIs(t, err, context.Canceled)
			})
			synctest.Wait()
			cancel()
			wg.Wait()

			close(release)
			synctest.Wait()
			_, err := lookup(t.Context(), cache, "a", load)
			require.NoError(t, err)
			require.Equal(t, int32(1), loads.Load())
		})
	})

	t.Run("ends the context of load after the resolve timeout and returns an error that is not a deadline error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{ResolveTimeout: time.Minute})

			start := time.Now()
			_, err := lookup(t.Context(), cache, "a", func(ctx context.Context) (*predicateAdmission, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})

			require.ErrorIs(t, err, ErrResolveTimeout)
			require.NotErrorIs(t, err, context.DeadlineExceeded)
			require.EqualError(t, err, "the sections resolver cache took too long to load a value: loading the admission took longer than 1m0s: context deadline exceeded")
			require.Equal(t, time.Minute, time.Since(start))
			require.Equal(t, 1.0, loadCount(t, cache, "admission", "timeout"))
		})
	})

	t.Run("drops the least recently used admission when the size limit is exceeded", func(t *testing.T) {
		itemBytes := testAdmissionItemBytes(run, "a", 2)
		roomForTwoItems := flagext.ByteSize(2*itemBytes + itemBytes/2)
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{MaxMemoryBytes: roomForTwoItems})
		loads := atomic.NewInt32(0)
		load := func(context.Context) (*predicateAdmission, error) {
			loads.Inc()
			return testAdmission(2), nil
		}
		get := func(value string) {
			_, err := lookup(t.Context(), cache, value, load)
			require.NoError(t, err)
		}

		get("a")
		get("b")
		get("a")
		get("c")
		require.Equal(t, int32(3), loads.Load())

		get("a")
		get("c")
		require.Equal(t, int32(3), loads.Load(), "a and c stay in the cache")
		get("b")
		require.Equal(t, int32(4), loads.Load(), "b was the least recently used")
		require.Equal(t, 2.0, testutil.ToFloat64(cache.evictions))
	})

	t.Run("counts the overhead of an item and its key in the size limit", func(t *testing.T) {
		itemBytes := testAdmissionItemBytes(run, "k0", 0)
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{MaxMemoryBytes: flagext.ByteSize(3 * itemBytes)})
		loads := atomic.NewInt32(0)
		load := func(context.Context) (*predicateAdmission, error) {
			loads.Inc()
			return testAdmission(0), nil
		}
		get := func(value string) {
			_, err := lookup(t.Context(), cache, value, load)
			require.NoError(t, err)
		}

		for _, value := range []string{"k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7", "k8", "k9"} {
			get(value)
		}
		require.Equal(t, int32(10), loads.Load())

		for _, value := range []string{"k7", "k8", "k9"} {
			get(value)
		}
		require.Equal(t, int32(10), loads.Load(), "the last three admissions stay")
		get("k0")
		require.Equal(t, int32(11), loads.Load(), "the first admission left")
	})

	t.Run("keeps an admission whose item exactly fits the size limit", func(t *testing.T) {
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{MaxMemoryBytes: flagext.ByteSize(testAdmissionItemBytes(run, "a", 2))})
		loads := atomic.NewInt32(0)
		load := func(context.Context) (*predicateAdmission, error) {
			loads.Inc()
			return testAdmission(2), nil
		}

		for range 2 {
			_, err := lookup(t.Context(), cache, "a", load)
			require.NoError(t, err)
		}

		require.Equal(t, int32(1), loads.Load())
	})

	t.Run("hands an admission that does not fit the size limit to its lookups, without keeping it and without dropping the other values", func(t *testing.T) {
		cache, _ := newTestSectionsResolverCache(SectionsResolverCacheConfig{MaxMemoryBytes: flagext.ByteSize(2 * testAdmissionItemBytes(run, "small", 2))})
		loads := atomic.NewInt32(0)
		loadOf := func(sections int) func(context.Context) (*predicateAdmission, error) {
			return func(context.Context) (*predicateAdmission, error) {
				loads.Inc()
				return testAdmission(sections), nil
			}
		}

		_, err := lookup(t.Context(), cache, "small", loadOf(2))
		require.NoError(t, err)
		first, err := lookup(t.Context(), cache, "huge", loadOf(10_000))
		require.NoError(t, err)
		second, err := lookup(t.Context(), cache, "huge", loadOf(10_000))
		require.NoError(t, err)
		_, err = lookup(t.Context(), cache, "small", loadOf(2))
		require.NoError(t, err)

		require.NotNil(t, first)
		require.NotSame(t, first, second)
		require.Equal(t, int32(3), loads.Load(), "the small admission loads once and the huge admission loads each time")
		require.Equal(t, 2.0, testutil.ToFloat64(cache.oversized))
		require.Zero(t, testutil.ToFloat64(cache.evictions))
	})

	t.Run("reports the number and the size of the values it keeps", func(t *testing.T) {
		itemBytes := testAdmissionItemBytes(run, "a", 2)
		cache, reg := newTestSectionsResolverCache(SectionsResolverCacheConfig{MaxMemoryBytes: flagext.ByteSize(2*itemBytes + itemBytes/2)})
		load := func(context.Context) (*predicateAdmission, error) { return testAdmission(2), nil }

		for _, value := range []string{"a", "b"} {
			_, err := lookup(t.Context(), cache, value, load)
			require.NoError(t, err)
		}
		require.Equal(t, 2.0, gaugeValue(t, reg, "loki_metastore_sections_resolver_cache_entries"))
		require.Equal(t, float64(2*itemBytes), gaugeValue(t, reg, "loki_metastore_sections_resolver_cache_bytes"))

		_, err := lookup(t.Context(), cache, "c", load)
		require.NoError(t, err)
		require.Equal(t, 2.0, gaugeValue(t, reg, "loki_metastore_sections_resolver_cache_entries"))
		require.Equal(t, float64(2*itemBytes), gaugeValue(t, reg, "loki_metastore_sections_resolver_cache_bytes"))
	})
}

func TestNewIndexRunCacheKey(t *testing.T) {
	layout := func(buckets uint32) indexpointers.ShardBuckets {
		return indexpointers.NewShardBuckets(streams.MustShardLayoutFromBuckets(buckets))
	}
	base := []IndexEntry{{Path: "index-a", ShardBuckets: layout(8)}, {Path: "index-b"}}

	t.Run("returns the same key for the same index objects in any order", func(t *testing.T) {
		reversed := []IndexEntry{base[1], base[0]}

		require.Equal(t, newIndexRunCacheKey(base), newIndexRunCacheKey(reversed))
	})

	t.Run("returns the same key for two index objects with one path and different layouts in any order", func(t *testing.T) {
		first := []IndexEntry{{Path: "index-a", ShardBuckets: layout(4)}, {Path: "index-a", ShardBuckets: layout(8)}}
		second := []IndexEntry{{Path: "index-a", ShardBuckets: layout(8)}, {Path: "index-a", ShardBuckets: layout(4)}}

		require.Equal(t, newIndexRunCacheKey(first), newIndexRunCacheKey(second))
	})

	t.Run("returns the same key when only a field that no load reads differs", func(t *testing.T) {
		other := []IndexEntry{
			{Path: "index-a", ShardBuckets: layout(8), Start: now, End: now.Add(time.Hour), TableOfContentsPath: "toc", RunID: 7, RunLength: 2},
			{Path: "index-b"},
		}

		require.Equal(t, newIndexRunCacheKey(base), newIndexRunCacheKey(other))
	})

	t.Run("does not change the order of the index objects it gets", func(t *testing.T) {
		run := []IndexEntry{{Path: "index-b"}, {Path: "index-a"}}

		newIndexRunCacheKey(run)

		require.Equal(t, []IndexEntry{{Path: "index-b"}, {Path: "index-a"}}, run)
	})

	for _, test := range []struct {
		name string
		run  []IndexEntry
	}{
		{name: "an index object has another path", run: []IndexEntry{{Path: "index-a", ShardBuckets: layout(8)}, {Path: "index-c"}}},
		{name: "an index object is missing", run: base[:1]},
		{name: "an index object is extra", run: append(slices.Clone(base), IndexEntry{Path: "index-c"})},
		{name: "an index object repeats", run: append(slices.Clone(base), base[1])},
		{name: "the recorded layout of an index object differs", run: []IndexEntry{{Path: "index-a", ShardBuckets: layout(16)}, {Path: "index-b"}}},
		{name: "the layout of an index object is not recorded", run: []IndexEntry{{Path: "index-a"}, {Path: "index-b"}}},
		{name: "the paths split at another place", run: []IndexEntry{{Path: "index-aindex"}, {Path: "-b"}}},
		{name: "one path holds the text of two index objects", run: []IndexEntry{{Path: "index-a\x00\x00\x00\x08index-b"}}},
		{name: "the run is empty", run: nil},
	} {
		t.Run("returns another key when "+test.name, func(t *testing.T) {
			require.NotEqual(t, newIndexRunCacheKey(base), newIndexRunCacheKey(test.run))
		})
	}
}

func TestSectionsResolverCacheKey_getKeyString(t *testing.T) {
	run := newIndexRunCacheKey([]IndexEntry{{Path: "a"}})
	base := newSectionsResolverCacheKey(sectionsResolverCacheMatches, "tenant", run, "query")

	t.Run("returns the same text for equal keys", func(t *testing.T) {
		same := newSectionsResolverCacheKey(sectionsResolverCacheMatches, "tenant", newIndexRunCacheKey([]IndexEntry{{Path: "a"}}), "query")

		require.Equal(t, base.getKeyString(), same.getKeyString())
	})

	for _, test := range []struct {
		name string
		key  sectionsResolverCacheKey
	}{
		{name: "the kind differs", key: newSectionsResolverCacheKey(sectionsResolverCachePredicateAdmission, "tenant", run, "query")},
		{name: "the tenant differs", key: newSectionsResolverCacheKey(sectionsResolverCacheMatches, "tenanx", run, "query")},
		{name: "the run differs", key: newSectionsResolverCacheKey(sectionsResolverCacheMatches, "tenant", newIndexRunCacheKey([]IndexEntry{{Path: "b"}}), "query")},
		{name: "the query differs", key: newSectionsResolverCacheKey(sectionsResolverCacheMatches, "tenant", run, "queru")},
	} {
		t.Run("returns another text when "+test.name, func(t *testing.T) {
			require.NotEqual(t, base.getKeyString(), test.key.getKeyString())
		})
	}

	t.Run("returns another text when the bytes of the run move into the query", func(t *testing.T) {
		const encodedEntryB = "\x01b\x00\x00\x00\x00"
		longerRun := newSectionsResolverCacheKey(sectionsResolverCacheMatches, "tenant", newIndexRunCacheKey([]IndexEntry{{Path: "a"}, {Path: "b"}}), "")
		movedIntoQuery := newSectionsResolverCacheKey(sectionsResolverCacheMatches, "tenant", run, encodedEntryB)

		require.NotEqual(t, longerRun.getKeyString(), movedIntoQuery.getKeyString())
	})
}

func TestSectionsResolverCacheConfig_Validate(t *testing.T) {
	valid := SectionsResolverCacheConfig{Enabled: true, MaxMemoryBytes: 1, ResolveTimeout: time.Minute}

	t.Run("accepts the default settings, which enable the cache", func(t *testing.T) {
		var cfg SectionsResolverCacheConfig
		cfg.RegisterFlagsWithPrefix("test.", flag.NewFlagSet("test", flag.PanicOnError))

		require.True(t, cfg.Enabled)
		require.NoError(t, cfg.Validate())
	})

	t.Run("accepts any settings when the cache is disabled", func(t *testing.T) {
		require.NoError(t, SectionsResolverCacheConfig{}.Validate())
	})

	for _, test := range []struct {
		name   string
		change func(*SectionsResolverCacheConfig)
		want   string
	}{
		{"rejects a size limit of zero", func(c *SectionsResolverCacheConfig) { c.MaxMemoryBytes = 0 }, "the size limit of the sections resolver cache must be positive"},
		{"rejects a size limit above the largest size", func(c *SectionsResolverCacheConfig) { c.MaxMemoryBytes = math.MaxInt64 + 1 }, "the size limit of the sections resolver cache is too large"},
		{"rejects a resolve timeout of zero", func(c *SectionsResolverCacheConfig) { c.ResolveTimeout = 0 }, "the resolve timeout of the sections resolver cache must be positive"},
		{"rejects a negative resolve timeout", func(c *SectionsResolverCacheConfig) { c.ResolveTimeout = -time.Second }, "the resolve timeout of the sections resolver cache must be positive"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := valid
			test.change(&cfg)

			require.EqualError(t, cfg.Validate(), test.want)
		})
	}
}

// testCacheValue is a value of the cache with a chosen size.
type testCacheValue struct{ size int64 }

func (v *testCacheValue) sizeBytes() int64 { return v.size }

// testCacheKey returns the key of a matches value of tenant "tenant". The query tells the keys apart.
func testCacheKey(query string) sectionsResolverCacheKey {
	return newSectionsResolverCacheKey(sectionsResolverCacheMatches, "tenant", newIndexRunCacheKey([]IndexEntry{{Path: "index"}}), query)
}

// testPredicate returns an equality predicate on traceID.
func testPredicate(value string) *labels.Matcher {
	return labels.MustNewMatcher(labels.MatchEqual, "traceID", value)
}

// testAdmission returns an admission whose size grows with the number of sections.
func testAdmission(sections int) *predicateAdmission {
	hits := make(map[postings.SectionRef]struct{}, sections)
	for i := range sections {
		hits[postings.SectionRef{ObjectPath: "index-a", SectionIndex: int64(i)}] = struct{}{}
	}
	return &predicateAdmission{predicate: testPredicate("abcd"), bloomHitSections: hits}
}

// testAdmissionItemBytes returns the size that the cache counts for the admission of the predicate
// traceID=value, for the tenant "tenant" and the index objects of run. The admission has the given
// number of sections.
func testAdmissionItemBytes(run indexRunCacheKey, value string, sections int) int64 {
	key := newSectionsResolverCacheKey(sectionsResolverCachePredicateAdmission, "tenant", run, testPredicate(value).String())
	return testItemBytes(key, testAdmission(sections).sizeBytes())
}

// testItemBytes returns the size that the cache counts for the value of a key.
func testItemBytes(key sectionsResolverCacheKey, valueBytes int64) int64 {
	return valueBytes + sectionsResolverCacheItemOverheadBytes + int64(len(key.tenant)+len(key.run.text.Value())+len(key.query))
}

// newTestSectionsResolverCache returns a cache. A zero MaxMemoryBytes gives a limit that no
// test reaches. A zero ResolveTimeout gives a timeout that no test reaches.
func newTestSectionsResolverCache(cfg SectionsResolverCacheConfig) (*sectionsResolverCache, *prometheus.Registry) {
	if cfg.MaxMemoryBytes == 0 {
		cfg.MaxMemoryBytes = 1 << 30
	}
	if cfg.ResolveTimeout == 0 {
		cfg.ResolveTimeout = 10 * time.Hour
	}
	reg := prometheus.NewRegistry()
	return newSectionsResolverCache(cfg, log.NewNopLogger(), reg), reg
}

// loadCount returns the number of loads of the given kind and result that the cache ran.
func loadCount(t *testing.T, cache *sectionsResolverCache, kind, result string) float64 {
	t.Helper()

	var metric dto.Metric
	require.NoError(t, cache.loadDuration.WithLabelValues(kind, result).(prometheus.Metric).Write(&metric))
	return float64(metric.GetHistogram().GetSampleCount())
}

// gaugeValue returns the value of the gauge with the given name.
func gaugeValue(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == name {
			return family.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("no metric %s", name)
	return 0
}
