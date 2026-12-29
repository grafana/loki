package store

import (
	"context"
	"time"
)

type snapshotKey struct{}

// WithSnapshot returns a context carrying snap, so every step of a request can
// use the same snapshot and cutoff.
func WithSnapshot(ctx context.Context, snap *Snapshot) context.Context {
	return context.WithValue(ctx, snapshotKey{}, snap)
}

// requestSnapshot is the snapshot pinned on ctx, or the current one.
func (s *Store) requestSnapshot(ctx context.Context) *Snapshot {
	if snap, ok := ctx.Value(snapshotKey{}).(*Snapshot); ok {
		return snap
	}
	// Request paths always pin a snapshot, so we only expect to reach this in tests.
	return s.snapshot.Load()
}

// IsTooNew is the shared exclusive cutoff check, so the store, query frontend,
// and correctness treat the same instant as the last trusted index time.
func IsTooNew(ts, cutoff time.Time) bool {
	return !cutoff.IsZero() && ts.After(cutoff)
}

// computeIngesterCutoff samples the cutoff once per poll so it stays matched
// to the files published in that snapshot.
func (s *Store) computeIngesterCutoff() time.Time {
	if !s.hasIngesterWindow() {
		return time.Time{}
	}
	if s.indexProgress != nil {
		return s.dynamicCutoff()
	}
	return s.staticCutoff()
}

// hasIngesterWindow guards the static path: a zero window would make the
// cutoff equal to now and hide almost every recent index.
func (s *Store) hasIngesterWindow() bool {
	return s.cfg.QueryIngestersWithin > 0
}

// dynamicCutoff follows builder lag, so the index can be trusted past the
// fixed window when Kafka progress is fresh.
func (s *Store) dynamicCutoff() time.Time {
	return s.indexProgress.IndexedThrough()
}

// staticCutoff is the fallback window used when progress is off or unavailable.
func (s *Store) staticCutoff() time.Time {
	return time.Now().Add(-s.cfg.QueryIngestersWithin).UTC()
}
