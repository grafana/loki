package store

import (
	"time"
)

// IngesterCutoff is the public read of the cutoff frozen with the current
// snapshot. Query frontend and correctness cannot see snap.ingesterCutoff.
func (s *Store) IngesterCutoff() time.Time {
	snap := s.snapshot.Load()
	if snap == nil {
		// A missing snapshot must not look like "no window", or queries would trust the index for every log.
		return time.Unix(0, 0)
	}
	return snap.ingesterCutoff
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
	} else {
		return s.staticCutoff()
	}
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
