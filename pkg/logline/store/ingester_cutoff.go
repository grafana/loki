package store

import (
	"time"
)

// IngesterCutoff is the time from which only ingesters are trusted to hold the
// data. With no index progress reader it is the fixed query_ingesters_within
// window, and the zero time when that is unset. It is always in UTC.
func (s *Store) IngesterCutoff() time.Time {
	if s.cfg.QueryIngestersWithin <= 0 {
		return time.Time{}
	}

	fallback := time.Now().Add(-s.cfg.QueryIngestersWithin).UTC()
	if s.indexProgress != nil {
		return s.indexProgress.IndexedThrough(fallback)
	}
	return fallback
}
