package metastore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

// shortTimeout is a queue or flight timeout that ends within one test.
const shortTimeout = 20 * time.Millisecond

func TestRunEntryCache(t *testing.T) {
	newCache := func(cfg RunEntryCacheConfig) *runEntryCache {
		return newRunEntryCache(cfg, log.NewNopLogger(), nil)
	}
	keyOf := func(tenant, query string) runEntryKey {
		return runEntryKey{kind: entryKindSelectorMatches, tenant: tenant, runKey: "run", query: query}
	}
	// costOf is what the budget charges for an entry of the given size under the given key.
	costOf := func(key runEntryKey, size int64) int64 {
		return size + entryOverheadBytes + int64(len(key.tenant)+len(key.runKey)+len(key.query))
	}
	fillWith := func(entry cachedRunEntry, fills *atomic.Int32) func(context.Context) (cachedRunEntry, error) {
		return func(context.Context) (cachedRunEntry, error) {
			fills.Add(1)
			return entry, nil
		}
	}

	// blockedFlight starts a flight that holds its slot until the test ends. It returns once the fill
	// runs, which proves that the flight holds the slot.
	blockedFlight := func(t *testing.T, cache *runEntryCache, tenant, query string) {
		t.Helper()

		started, release := make(chan struct{}), make(chan struct{})
		t.Cleanup(func() { close(release) })
		go func() {
			_, _, _ = cache.get(t.Context(), keyOf(tenant, query), func(context.Context) (cachedRunEntry, error) {
				close(started)
				<-release
				return sizedEntry(1), nil
			})
		}()
		<-started
	}

	t.Run("builds an entry once and then serves it from memory", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20})
		var fills atomic.Int32

		entry, result, err := cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(10), &fills))
		require.NoError(t, err)
		require.Equal(t, sizedEntry(10), entry)
		require.Equal(t, CacheResultMissFilled, result)

		entry, result, err = cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(99), &fills))
		require.NoError(t, err)
		require.Equal(t, sizedEntry(10), entry)
		require.Equal(t, CacheResultHit, result)
		require.EqualValues(t, 1, fills.Load())
	})

	t.Run("builds an entry once for many concurrent requests and tells which request built it", func(t *testing.T) {
		const requests = 238
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20})

		type answer struct {
			result CacheResult
			err    error
		}
		var (
			fills   atomic.Int32
			release = make(chan struct{})
			answers = make(chan answer, requests)
			wg      sync.WaitGroup
		)
		fill := func(context.Context) (cachedRunEntry, error) {
			fills.Add(1)
			<-release
			return sizedEntry(1), nil
		}
		for range requests {
			wg.Go(func() {
				_, result, err := cache.get(t.Context(), keyOf("t", "q"), fill)
				answers <- answer{result, err}
			})
		}
		close(release)
		wg.Wait()
		close(answers)

		counts := map[CacheResult]int{}
		for a := range answers {
			require.NoError(t, a.err)
			counts[a.result]++
		}
		require.EqualValues(t, 1, fills.Load())
		require.Equal(t, 1, counts[CacheResultMissFilled])
		require.Equal(t, requests-1, counts[CacheResultMissJoined]+counts[CacheResultHit])
	})

	t.Run("keeps building after the request that started the build gives up, and keeps the entry", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20})
		started, release := make(chan struct{}), make(chan struct{})

		ctx, cancel := context.WithCancel(t.Context())
		errs := make(chan error, 1)
		go func() {
			_, _, err := cache.get(ctx, keyOf("t", "q"), func(fillCtx context.Context) (cachedRunEntry, error) {
				close(started)
				<-release
				if err := fillCtx.Err(); err != nil {
					return nil, err
				}
				return sizedEntry(1), nil
			})
			errs <- err
		}()
		<-started

		cancel()
		require.ErrorIs(t, <-errs, context.Canceled)

		close(release)
		var fills atomic.Int32
		require.Eventually(t, func() bool {
			_, result, err := cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(2), &fills))
			return err == nil && result == CacheResultHit
		}, time.Second, time.Millisecond)
		require.Zero(t, fills.Load())
	})

	t.Run("tells a caller that waits for another caller's build that it joined the flight", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20})
		blockedFlight(t, cache, "t", "q")

		left, cancel := context.WithCancel(t.Context())
		cancel()
		entry, result, err := cache.get(left, keyOf("t", "q"), fillWith(sizedEntry(1), new(atomic.Int32)))

		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, entry)
		require.Equal(t, CacheResultMissJoined, result)
	})

	t.Run("does not cache a failed build and builds again on the next request", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20})
		failure := errors.New("object store is down")

		_, _, err := cache.get(t.Context(), keyOf("t", "q"), func(context.Context) (cachedRunEntry, error) { return nil, failure })
		require.ErrorIs(t, err, failure)

		var fills atomic.Int32
		_, result, err := cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(1), &fills))
		require.NoError(t, err)
		require.Equal(t, CacheResultMissFilled, result)
	})

	t.Run("fails a build that returns no entry and no error", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20})

		_, _, err := cache.get(t.Context(), keyOf("t", "q"), func(context.Context) (cachedRunEntry, error) { return nil, nil })
		require.EqualError(t, err, "a flight built no entry")
	})

	t.Run("turns a panic of a build into an error and keeps serving", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20})

		_, _, err := cache.get(t.Context(), keyOf("t", "q"), func(context.Context) (cachedRunEntry, error) { panic("boom") })
		require.EqualError(t, err, "panic building a run entry: boom")

		var fills atomic.Int32
		_, _, err = cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(1), &fills))
		require.NoError(t, err)
	})

	t.Run("frees the flight slot after a build fails", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20, MaxFlights: 1, MaxFlightsPerTenant: 1})

		_, _, err := cache.get(t.Context(), keyOf("t", "bad"), func(context.Context) (cachedRunEntry, error) { return nil, errors.New("failed") })
		require.Error(t, err)
		_, _, err = cache.get(t.Context(), keyOf("t", "panic"), func(context.Context) (cachedRunEntry, error) { panic("boom") })
		require.Error(t, err)

		var fills atomic.Int32
		_, _, err = cache.get(t.Context(), keyOf("t", "good"), fillWith(sizedEntry(1), &fills))
		require.NoError(t, err)
	})

	t.Run("evicts the least recently used entry when a new entry exceeds the budget", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 3 * costOf(keyOf("t", "a"), 10)})
		var fills atomic.Int32
		get := func(query string) CacheResult {
			_, result, err := cache.get(t.Context(), keyOf("t", query), fillWith(sizedEntry(10), &fills))
			require.NoError(t, err)
			return result
		}

		get("a")
		get("b")
		get("c")
		require.Equal(t, CacheResultHit, get("a"), "a is now the most recently used")
		get("d")

		require.Equal(t, CacheResultMissFilled, get("b"), "b was the least recently used")
		require.Equal(t, CacheResultHit, get("d"))
	})

	t.Run("hands an entry that exceeds the budget to its waiters without keeping it", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: costOf(keyOf("t", "q"), 11) - 1})
		var fills atomic.Int32

		entry, _, err := cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(11), &fills))
		require.NoError(t, err)
		require.Equal(t, sizedEntry(11), entry)

		_, result, err := cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(11), &fills))
		require.NoError(t, err)
		require.Equal(t, CacheResultMissFilled, result)
	})

	t.Run("charges the overhead of the cache and the strings of the key to the budget", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 2 * costOf(keyOf("t", "a"), 1)})
		var fills atomic.Int32
		get := func(query string) CacheResult {
			_, result, err := cache.get(t.Context(), keyOf("t", query), fillWith(sizedEntry(1), &fills))
			require.NoError(t, err)
			return result
		}

		get("a")
		get("b")
		get("c")

		require.Equal(t, CacheResultMissFilled, get("a"), "three entries of one byte exceed the budget of two entries with their overhead")
	})

	t.Run("does not keep an entry whose key alone exceeds the budget", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: costOf(keyOf("t", "q"), 1) - 1})
		var fills atomic.Int32
		get := func() CacheResult {
			_, result, err := cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(1), &fills))
			require.NoError(t, err)
			return result
		}

		get()

		require.Equal(t, CacheResultMissFilled, get())
	})

	t.Run("builds an entry again after its time to live ends", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20, TTL: time.Hour})
		now := time.Unix(1000, 0)
		cache.now = func() time.Time { return now }
		var fills atomic.Int32

		_, _, err := cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(1), &fills))
		require.NoError(t, err)

		now = now.Add(time.Hour - time.Second)
		_, result, err := cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(1), &fills))
		require.NoError(t, err)
		require.Equal(t, CacheResultHit, result)

		now = now.Add(time.Second)
		_, result, err = cache.get(t.Context(), keyOf("t", "q"), fillWith(sizedEntry(1), &fills))
		require.NoError(t, err)
		require.Equal(t, CacheResultMissFilled, result)
	})

	t.Run("fails a build that waits longer than the queue timeout for a free flight slot", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20, MaxFlights: 1, QueueTimeout: shortTimeout})
		blockedFlight(t, cache, "t", "slow")

		var fills atomic.Int32
		_, _, err := cache.get(t.Context(), keyOf("t", "other"), fillWith(sizedEntry(1), &fills))
		require.ErrorIs(t, err, ErrFlightQueueFull)
		require.Zero(t, fills.Load())
	})

	t.Run("limits the builds of one tenant without blocking another tenant", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20, MaxFlights: 4, MaxFlightsPerTenant: 1, QueueTimeout: shortTimeout})
		blockedFlight(t, cache, "busy", "slow")

		var fills atomic.Int32
		_, _, err := cache.get(t.Context(), keyOf("busy", "other"), fillWith(sizedEntry(1), &fills))
		require.ErrorIs(t, err, ErrFlightQueueFull)

		_, _, err = cache.get(t.Context(), keyOf("quiet", "other"), fillWith(sizedEntry(1), &fills))
		require.NoError(t, err)
	})

	t.Run("returns the slot of a tenant when the cache has no free slot for its build", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20, MaxFlights: 1, MaxFlightsPerTenant: 1, QueueTimeout: shortTimeout})
		release := make(chan struct{})
		started := make(chan struct{})
		go func() {
			_, _, _ = cache.get(t.Context(), keyOf("holder", "slow"), func(context.Context) (cachedRunEntry, error) {
				close(started)
				<-release
				return sizedEntry(1), nil
			})
		}()
		<-started

		var fills atomic.Int32
		_, _, err := cache.get(t.Context(), keyOf("waiter", "first"), fillWith(sizedEntry(1), &fills))
		require.ErrorIs(t, err, ErrFlightQueueFull, "the only cache slot is taken")

		close(release)
		require.Eventually(t, func() bool {
			_, _, err := cache.get(t.Context(), keyOf("waiter", "second"), fillWith(sizedEntry(1), &fills))
			return err == nil
		}, time.Second, time.Millisecond, "the failed build left the slot of the waiter tenant free")
	})

	t.Run("gives a build the tenant of the key", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20})

		_, _, err := cache.get(t.Context(), keyOf("tenant-a", "q"), func(ctx context.Context) (cachedRunEntry, error) {
			tenant, err := user.ExtractOrgID(ctx)
			if err != nil || tenant != "tenant-a" {
				return nil, fmt.Errorf("the fill has tenant %q and error %v", tenant, err)
			}
			return sizedEntry(1), nil
		})
		require.NoError(t, err)
	})

	t.Run("ends a build that runs longer than the flight timeout", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20, FlightTimeout: shortTimeout})

		_, _, err := cache.get(t.Context(), keyOf("t", "q"), func(ctx context.Context) (cachedRunEntry, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestRunEntryCacheLimit(t *testing.T) {
	newCache := func(cfg RunEntryCacheConfig) *runEntryCache {
		return newRunEntryCache(cfg, log.NewNopLogger(), nil)
	}

	t.Run("runs the function while it holds a flight slot", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20, MaxFlights: 1, QueueTimeout: shortTimeout})
		entered, release := make(chan struct{}), make(chan struct{})

		done := make(chan error, 1)
		go func() {
			done <- cache.limit(t.Context(), "t", func(context.Context) error {
				close(entered)
				<-release
				return nil
			})
		}()
		<-entered

		err := cache.limit(t.Context(), "t", func(context.Context) error { return nil })
		require.ErrorIs(t, err, ErrFlightQueueFull)

		close(release)
		require.NoError(t, <-done)
		require.NoError(t, cache.limit(t.Context(), "t", func(context.Context) error { return nil }), "the slot is free again")
	})

	t.Run("ends the context of the function after the flight timeout", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20, FlightTimeout: shortTimeout})

		err := cache.limit(t.Context(), "t", func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})

		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("counts the function as an active flight while it runs", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20})
		var active float64

		err := cache.limit(t.Context(), "t", func(context.Context) error {
			active = testutil.ToFloat64(cache.metrics.flightsActive)
			return nil
		})

		require.NoError(t, err)
		require.EqualValues(t, 1, active)
		require.Zero(t, testutil.ToFloat64(cache.metrics.flightsActive))
	})

	t.Run("returns the error of the function", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20})
		failure := errors.New("read failed")

		require.ErrorIs(t, cache.limit(t.Context(), "t", func(context.Context) error { return failure }), failure)
	})

	t.Run("returns the error of the caller instead of a full queue when the caller leaves", func(t *testing.T) {
		cache := newCache(RunEntryCacheConfig{MaxBytes: 1 << 20, MaxFlights: 1})
		entered, release := make(chan struct{}), make(chan struct{})
		t.Cleanup(func() { close(release) })
		go func() {
			_ = cache.limit(t.Context(), "t", func(context.Context) error {
				close(entered)
				<-release
				return nil
			})
		}()
		<-entered

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := cache.limit(ctx, "t", func(context.Context) error { return nil })
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, ErrFlightQueueFull)
	})
}

func TestCacheResultCombine(t *testing.T) {
	t.Run("a build outranks a wait and a wait outranks a hit", func(t *testing.T) {
		require.Equal(t, CacheResultMissFilled, CacheResultHit.combine(CacheResultMissFilled))
		require.Equal(t, CacheResultMissFilled, CacheResultMissJoined.combine(CacheResultMissFilled))
		require.Equal(t, CacheResultMissJoined, CacheResultHit.combine(CacheResultMissJoined))
		require.Equal(t, CacheResultHit, CacheResultHit.combine(CacheResultHit))
	})

	t.Run("an uncached read outranks every other result", func(t *testing.T) {
		require.Equal(t, CacheResultUncached, CacheResultMissFilled.combine(CacheResultUncached))
		require.Equal(t, CacheResultUncached, CacheResultUncached.combine(CacheResultHit))
	})
}

func TestCacheResultString(t *testing.T) {
	t.Run("names every result for the metric label", func(t *testing.T) {
		require.Equal(t, "hit", CacheResultHit.String())
		require.Equal(t, "miss_joined", CacheResultMissJoined.String())
		require.Equal(t, "miss_filled", CacheResultMissFilled.String())
		require.Equal(t, "uncached", CacheResultUncached.String())
		require.Equal(t, "unknown", CacheResult(42).String())
	})
}

// sizedEntry is a cache entry with a fixed size.
type sizedEntry int64

func (e sizedEntry) sizeBytes() int64 { return int64(e) }
