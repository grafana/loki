package compactor

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

type deadlineRecorder struct {
	deadline    time.Time
	hasDeadline bool
}

func (d *deadlineRecorder) ReplaceIndexPointers(ctx context.Context, _ time.Time, _ string, _ []string, _ []metastore.IndexRunEntries) (bool, error) {
	d.deadline, d.hasDeadline = ctx.Deadline()
	return true, nil
}

func TestPublisherReplace(t *testing.T) {
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC)
	oldPaths := []string{"indexes/old"}
	newEntries := []metastore.IndexRunEntries{{{Path: "indexes/new"}}}

	t.Run("forwards the runs to the writer and reports the swap applied", func(t *testing.T) {
		writer := &fakeReplacer{swapped: true}
		p := &tocPublisher{writer: writer, timeout: time.Second}
		runs := []metastore.IndexRunEntries{{{Path: "indexes/new-a"}, {Path: "indexes/new-b"}}, {{Path: "indexes/new-c"}}}

		swapped, err := p.Replace(context.Background(), "acme", window, oldPaths, runs)
		require.NoError(t, err)
		require.True(t, swapped)
		require.Equal(t, []replaceCall{{
			window: window, tenant: "acme", oldPaths: oldPaths,
			newRuns:    runs,
			newEntries: []metastore.TableOfContentsEntry{{Path: "indexes/new-a"}, {Path: "indexes/new-b"}, {Path: "indexes/new-c"}},
		}}, writer.snapshot())
	})

	t.Run("reports not swapped when the writer writes nothing", func(t *testing.T) {
		p := &tocPublisher{writer: &fakeReplacer{swapped: false}, timeout: time.Second}

		swapped, err := p.Replace(context.Background(), "acme", window, oldPaths, newEntries)
		require.NoError(t, err)
		require.False(t, swapped)
	})

	t.Run("returns the writer error and releases the lock", func(t *testing.T) {
		boom := errors.New("boom")
		p := &tocPublisher{writer: &fakeReplacer{err: boom}, timeout: time.Second}

		swapped, err := p.Replace(context.Background(), "acme", window, oldPaths, newEntries)
		require.ErrorIs(t, err, boom)
		require.False(t, swapped)
		require.Zero(t, lockCount(p))
	})

	t.Run("skips the writer and reports not swapped in dry-run mode", func(t *testing.T) {
		writer := &fakeReplacer{swapped: true}
		p := &tocPublisher{writer: writer, timeout: time.Second, dryRun: true}

		swapped, err := p.Replace(context.Background(), "acme", window, oldPaths, newEntries)
		require.NoError(t, err)
		require.False(t, swapped)
		require.Empty(t, writer.snapshot())
	})

	t.Run("bounds the writer call with the timeout", func(t *testing.T) {
		const timeout = time.Minute
		writer := &deadlineRecorder{}
		p := &tocPublisher{writer: writer, timeout: timeout}

		before := time.Now()
		_, err := p.Replace(context.Background(), "acme", window, oldPaths, newEntries)
		after := time.Now()
		require.NoError(t, err)
		require.True(t, writer.hasDeadline)
		require.False(t, writer.deadline.Before(before.Add(timeout)), "deadline is earlier than the timeout allows")
		require.False(t, writer.deadline.After(after.Add(timeout)), "deadline is later than the timeout allows")
	})

	t.Run("runs one swap of a ToC at a time, also for times in one ToC window and in other time zones", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			writer := newBlockingReplacer(t)
			p := &tocPublisher{writer: writer, timeout: time.Minute}
			sameToC := window.Add(time.Hour).In(time.FixedZone("UTC+1", 3600))

			first := goReplace(context.Background(), p, "acme", window)
			second := goReplace(context.Background(), p, "acme", sameToC)
			synctest.Wait()
			require.Equal(t, 1, writer.running())

			writer.release <- struct{}{}
			synctest.Wait()
			require.Equal(t, 1, writer.running())

			writer.release <- struct{}{}
			synctest.Wait()
			require.Equal(t, 2, writer.callCount())
			requireSwapped(t, first)
			requireSwapped(t, second)
		})
	})

	t.Run("does not start a new swap of a ToC while a waiter that took over the lock runs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			writer := newBlockingReplacer(t)
			p := &tocPublisher{writer: writer, timeout: time.Minute}

			first := goReplace(context.Background(), p, "acme", window)
			second := goReplace(context.Background(), p, "acme", window)
			synctest.Wait()
			require.Equal(t, 1, lockCount(p))

			writer.release <- struct{}{}
			synctest.Wait()
			third := goReplace(context.Background(), p, "acme", window)
			synctest.Wait()
			require.Equal(t, 1, writer.running())
			require.Equal(t, 2, writer.callCount())

			writer.release <- struct{}{}
			synctest.Wait()
			require.Equal(t, 1, writer.running())

			writer.release <- struct{}{}
			synctest.Wait()
			require.Equal(t, 3, writer.callCount())
			require.Zero(t, lockCount(p))
			requireSwapped(t, first)
			requireSwapped(t, second)
			requireSwapped(t, third)
		})
	})

	t.Run("runs swaps of different ToCs at the same time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			writer := newBlockingReplacer(t)
			p := &tocPublisher{writer: writer, timeout: time.Minute}

			results := []<-chan replaceResult{
				goReplace(context.Background(), p, "acme", window),
				goReplace(context.Background(), p, "other", window),
				goReplace(context.Background(), p, "acme", window.Add(metastore.MetastoreWindowSize)),
			}
			synctest.Wait()
			require.Equal(t, 3, writer.running())

			for range results {
				writer.release <- struct{}{}
			}
			synctest.Wait()
			for _, result := range results {
				requireSwapped(t, result)
			}
			require.Zero(t, lockCount(p))
		})
	})

	t.Run("starts the timeout after the wait for the lock", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const timeout = time.Minute
			writer := newBlockingReplacer(t)
			p := &tocPublisher{writer: writer, timeout: timeout}

			first := goReplace(context.Background(), p, "acme", window)
			synctest.Wait()
			second := goReplace(context.Background(), p, "acme", window)
			synctest.Wait()

			time.Sleep(10 * timeout)
			writer.release <- struct{}{}
			synctest.Wait()
			calls := writer.snapshot()
			require.Len(t, calls, 2)
			require.Equal(t, calls[1].start.Add(timeout), calls[1].deadline)

			writer.release <- struct{}{}
			synctest.Wait()
			requireSwapped(t, first)
			requireSwapped(t, second)
		})
	})

	t.Run("returns errSwapWaitStopped and the context error without calling the writer when ctx ends during the wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			writer := newBlockingReplacer(t)
			p := &tocPublisher{writer: writer, timeout: time.Minute}

			first := goReplace(context.Background(), p, "acme", window)
			synctest.Wait()
			ctx, cancel := context.WithCancel(context.Background())
			waiter := goReplace(ctx, p, "acme", window)
			synctest.Wait()
			cancel()
			synctest.Wait()

			result := <-waiter
			require.ErrorIs(t, result.err, context.Canceled)
			require.ErrorIs(t, result.err, errSwapWaitStopped)
			require.False(t, result.swapped)
			require.Equal(t, 1, writer.callCount())

			writer.release <- struct{}{}
			synctest.Wait()
			requireSwapped(t, first)
			require.Zero(t, lockCount(p))
		})
	})

	t.Run("swaps with a live writer ctx when ctx is done before the call and the lock is free", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			writer := newBlockingReplacer(t)
			p := &tocPublisher{writer: writer, timeout: time.Minute}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			result := goReplace(ctx, p, "acme", window)
			synctest.Wait()
			writer.release <- struct{}{}
			synctest.Wait()

			requireSwapped(t, result)
			calls := writer.snapshot()
			require.Len(t, calls, 1)
			require.NoError(t, calls[0].ctxErr)
		})
	})

	t.Run("keeps the writer ctx live when ctx ends during the swap", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			writer := newBlockingReplacer(t)
			p := &tocPublisher{writer: writer, timeout: time.Minute}
			ctx, cancel := context.WithCancel(context.Background())

			result := goReplace(ctx, p, "acme", window)
			synctest.Wait()
			cancel()
			writer.release <- struct{}{}
			synctest.Wait()

			requireSwapped(t, result)
			calls := writer.snapshot()
			require.Len(t, calls, 1)
			require.NoError(t, calls[0].ctxErr)
		})
	})

	t.Run("ignores calls of unlock after the first and keeps the lock usable", func(t *testing.T) {
		p := &tocPublisher{}
		unlock, err := p.locks.lock(context.Background(), "toc")
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() {
			unlock()
			unlock()
			again, err := p.locks.lock(context.Background(), "toc")
			if err == nil {
				again()
			}
			done <- err
		}()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "unlock or lock blocked after a second call of unlock")
		}
		require.Zero(t, lockCount(p))
	})

	t.Run("drops the lock of a ToC once no swap holds or waits for it", func(t *testing.T) {
		p := &tocPublisher{writer: &fakeReplacer{swapped: true}, timeout: time.Second}

		_, err := p.Replace(context.Background(), "acme", window, oldPaths, newEntries)
		require.NoError(t, err)
		_, err = p.Replace(context.Background(), "other", window, oldPaths, newEntries)
		require.NoError(t, err)
		require.Zero(t, lockCount(p))
	})
}

type replaceResult struct {
	swapped bool
	err     error
}

// goReplace runs Replace of one swap for tenant and window in a new
// goroutine. The returned channel receives its result.
func goReplace(ctx context.Context, p *tocPublisher, tenant string, window time.Time) <-chan replaceResult {
	result := make(chan replaceResult, 1)
	go func() {
		swapped, err := p.Replace(ctx, tenant, window, []string{"indexes/old"}, []metastore.IndexRunEntries{{{Path: "indexes/new"}}})
		result <- replaceResult{swapped: swapped, err: err}
	}()
	return result
}

// requireSwapped requires that the call of result returned. It must have
// applied its swap without an error.
func requireSwapped(t *testing.T, result <-chan replaceResult) {
	t.Helper()
	select {
	case got := <-result:
		require.NoError(t, got.err)
		require.True(t, got.swapped)
	default:
		require.Fail(t, "Replace did not return")
	}
}

func lockCount(p *tocPublisher) int {
	p.locks.locksMu.Lock()
	defer p.locks.locksMu.Unlock()
	return len(p.locks.locks)
}

// blockingReplacer blocks each call until the test sends on release. It
// records the start and the deadline of each call, and the error of its ctx
// when the call returns.
//
// newBlockingReplacer closes release when the test ends. Then every blocked
// call returns, so a failed test inside a synctest bubble does not leave
// goroutines blocked.
type blockingReplacer struct {
	release chan struct{}

	callsMu sync.Mutex
	calls   []blockedCall
	active  int
}

type blockedCall struct {
	start    time.Time
	deadline time.Time
	ctxErr   error
}

func newBlockingReplacer(t *testing.T) *blockingReplacer {
	b := &blockingReplacer{release: make(chan struct{})}
	t.Cleanup(func() { close(b.release) })
	return b
}

func (b *blockingReplacer) ReplaceIndexPointers(ctx context.Context, _ time.Time, _ string, _ []string, _ []metastore.IndexRunEntries) (bool, error) {
	deadline, _ := ctx.Deadline()
	b.callsMu.Lock()
	call := len(b.calls)
	b.calls = append(b.calls, blockedCall{start: time.Now(), deadline: deadline})
	b.active++
	b.callsMu.Unlock()

	<-b.release

	b.callsMu.Lock()
	b.calls[call].ctxErr = ctx.Err()
	b.active--
	b.callsMu.Unlock()
	return true, nil
}

// running returns the number of calls that started and did not return.
func (b *blockingReplacer) running() int {
	b.callsMu.Lock()
	defer b.callsMu.Unlock()
	return b.active
}

func (b *blockingReplacer) callCount() int {
	b.callsMu.Lock()
	defer b.callsMu.Unlock()
	return len(b.calls)
}

func (b *blockingReplacer) snapshot() []blockedCall {
	b.callsMu.Lock()
	defer b.callsMu.Unlock()
	return append([]blockedCall(nil), b.calls...)
}
