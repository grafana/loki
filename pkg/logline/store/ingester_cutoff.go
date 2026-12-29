package store

import (
	"context"
	"time"

	"github.com/go-kit/log/level"
)

// noCutoff is the cutoff before the first poll. It is the epoch, so IsTooNew
// hides every index until a poll sets a real cutoff.
var noCutoff = time.Unix(0, 0)

type snapshotKey struct{}

// WithSnapshot returns a context carrying snap, so every step of a request can
// use the same snapshot and cutoff.
func WithSnapshot(ctx context.Context, snap *Snapshot) context.Context {
	return context.WithValue(ctx, snapshotKey{}, snap)
}

// SnapshotFromContext returns the snapshot pinned on ctx by WithSnapshot.
func SnapshotFromContext(ctx context.Context) (*Snapshot, bool) {
	snap, ok := ctx.Value(snapshotKey{}).(*Snapshot)
	return snap, ok
}

// requestSnapshot is the snapshot pinned on ctx, or the current one.
func (s *Store) requestSnapshot(ctx context.Context) *Snapshot {
	if snap, ok := SnapshotFromContext(ctx); ok {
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
func (s *Store) computeIngesterCutoff(ctx context.Context) time.Time {
	if !s.hasIngesterWindow() {
		return time.Time{}
	}
	if s.indexProgress != nil {
		return s.dynamicCutoff(ctx)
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
func (s *Store) dynamicCutoff(ctx context.Context) time.Time {
	cutoff, err := s.indexProgress.IndexedThrough(ctx)
	if err != nil {
		level.Warn(s.logger).Log("msg", "reading index progress failed, keeping the previous ingester cutoff", "err", err)
		// Progress only moves forward, so the last cutoff stays a safe lower bound.
		if prev := s.snapshot.Load().IngesterCutoff; prev.After(noCutoff) {
			return prev
		}
		return s.staticCutoff()
	}
	return cutoff
}

// staticCutoff is the fallback window used when progress is off or unavailable.
func (s *Store) staticCutoff() time.Time {
	return time.Now().Add(-s.cfg.QueryIngestersWithin).UTC()
}
