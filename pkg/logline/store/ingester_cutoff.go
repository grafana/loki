package store

import (
	"time"
)

// ingesterCutoff is the time from which only ingesters are trusted to hold the
// data. With no index progress reader it is the fixed query_ingesters_within
// window, and the zero time when that is unset.
func (s *Store) ingesterCutoff() time.Time {
	if s.cfg.QueryIngestersWithin <= 0 {
		return time.Time{}
	}

	fallback := time.Now().Add(-s.cfg.QueryIngestersWithin)
	if s.indexProgress != nil {
		return s.indexProgress.IndexedThrough(fallback)
	}
	return fallback
}
