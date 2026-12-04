package compactor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

// tocReplacer is the subset of *metastore.TableOfContentsWriter the
// tocPublisher needs.
type tocReplacer interface {
	ReplaceIndexPointers(
		ctx context.Context,
		window time.Time,
		tenant string,
		oldPaths []string,
		newRuns []metastore.IndexRunEntries,
	) (bool, error)
}

// errSwapWaitStopped means that ctx ended while Replace waited for the lock of
// the ToC, so Replace did not swap. The error that Replace returns also wraps
// ctx.Err().
var errSwapWaitStopped = errors.New("ToC swap stopped while it waited for the lock")

// tocPublisher swaps compaction outputs into a window's ToC. The calls of one
// tocPublisher run at most one swap of each ToC at a time. Other writers of the
// ToC can still run at the same time.
//
// Each swap reads, rebuilds and writes the whole ToC with a conditional write.
// Concurrent swaps of one ToC each hold a rebuilt ToC in memory. All but one
// lose the conditional write and rebuild again.
//
// tocPublisher is safe for concurrent use if its writer is.
type tocPublisher struct {
	writer  tocReplacer
	timeout time.Duration
	dryRun  bool

	locks tocLocks
}

// Replace atomically replaces oldPaths with newRuns in the tenant's ToC for
// window. It returns true only when this call applied the swap.
//
// The swap applies only if the ToC holds every path in oldPaths. Otherwise it
// writes nothing.
//
// Replace returns false without an error in dry-run mode, and when the ToC
// already holds the swap, for example because an earlier attempt wrote it and
// lost the response. Callers treat every false as no progress. Replace returns
// an error if a concurrent writer removed a path in oldPaths first.
//
// Replace waits until no other call of this tocPublisher swaps the same ToC.
// ctx bounds only this wait. If ctx is done before the lock is free, Replace
// returns an error that wraps errSwapWaitStopped and ctx.Err(). If the lock is
// free at the call, Replace swaps even if ctx is done, so a finished job can
// still commit at shutdown.
//
// The swap does not stop when ctx is done. Only the timeout bounds it, and the
// timeout starts after the wait. So a DeadlineExceeded error from the swap
// comes from the timeout.
func (p *tocPublisher) Replace(
	ctx context.Context,
	tenant string,
	window time.Time,
	oldPaths []string,
	newRuns []metastore.IndexRunEntries,
) (bool, error) {
	if p.dryRun {
		return false, nil
	}

	tocPath := metastore.TableOfContentsPath(tenant, window.UTC().Truncate(metastore.MetastoreWindowSize))
	unlock, err := p.locks.lock(ctx, tocPath)
	if err != nil {
		return false, fmt.Errorf("%w: ToC %s: %w", errSwapWaitStopped, tocPath, err)
	}
	defer unlock()

	swapCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.timeout)
	defer cancel()
	return p.writer.ReplaceIndexPointers(swapCtx, window, tenant, oldPaths, newRuns)
}

// tocLocks holds a lock for each ToC path that a swap holds or waits for. It
// drops a lock when no swap uses it. This stops the locks of old windows from
// piling up.
//
// The zero value is ready to use. tocLocks is safe for concurrent use. It must
// not be copied after first use.
type tocLocks struct {
	locksMu sync.Mutex
	locks   map[string]*tocLock
}

// tocLock is the lock of one ToC path.
type tocLock struct {
	// held has one value in its buffer while a swap holds the lock. A wait on
	// a channel can stop when ctx is done. A wait on a sync.Mutex cannot.
	held chan struct{}

	// users counts the swaps that hold or wait for the lock. tocLocks.locksMu
	// guards it.
	users int
}

// lock blocks until the caller holds the lock of the ToC at tocPath, or until
// ctx is done. If the lock is free at the call, lock takes it even if ctx is
// done.
//
// On success the caller must call unlock once. A second call blocks or
// releases the lock of another swap. On error the caller holds no lock.
func (l *tocLocks) lock(ctx context.Context, tocPath string) (unlock func(), err error) {
	l.locksMu.Lock()
	if l.locks == nil {
		l.locks = make(map[string]*tocLock)
	}
	pathLock, ok := l.locks[tocPath]
	if !ok {
		pathLock = &tocLock{held: make(chan struct{}, 1)}
		l.locks[tocPath] = pathLock
	}
	pathLock.users++
	l.locksMu.Unlock()

	unlock = func() {
		<-pathLock.held
		l.leave(tocPath, pathLock)
	}

	// Try the lock before the wait. A select with a done ctx and a free lock
	// picks either case at random.
	select {
	case pathLock.held <- struct{}{}:
		return unlock, nil
	default:
	}

	select {
	case pathLock.held <- struct{}{}:
		return unlock, nil
	case <-ctx.Done():
		l.leave(tocPath, pathLock)
		return nil, ctx.Err()
	}
}

// leave ends one use of pathLock, which lock counted. It drops pathLock from l
// when no swap uses it. The caller must not hold l.locksMu.
func (l *tocLocks) leave(tocPath string, pathLock *tocLock) {
	l.locksMu.Lock()
	defer l.locksMu.Unlock()
	pathLock.users--
	if pathLock.users == 0 {
		delete(l.locks, tocPath)
	}
}
