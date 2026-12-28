package store

import (
	"time"
)

// IngesterCutoff is the time from which only ingesters are trusted to hold the
// data. Without index progress it is the fixed query_ingesters_within
// window, and the zero time when that is unset. With index progress it is the
// cutoff stored on the current snapshot. It is always in UTC.
func (s *Store) IngesterCutoff() time.Time {
	if s.cfg.QueryIngestersWithin <= 0 {
		return time.Time{}
	}
	if s.indexProgress != nil {
		if snap := s.snapshot.Load(); snap != nil && !snap.ingesterCutoff.IsZero() {
			return snap.ingesterCutoff.UTC()
		}
	}
	return time.Now().Add(-s.cfg.QueryIngestersWithin).UTC()
}
