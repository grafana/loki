package queryfrontend

import "time"

// progressSnapshot is one read of the builder group's offsets.
type progressSnapshot struct {
	err        error
	incomplete bool
	fetchedAt  time.Time
	parts      []partitionProgress
}

// partitionProgress is one partition in a progressSnapshot.
// committed is the group's next offset, so the last indexed record is committed-1.
type partitionProgress struct {
	logStart      int64
	highWatermark int64
	hasCommit     bool
	committed     int64
	timestampOK   bool
	lastRecordTs  time.Time
}

// availabilityHorizon returns how far the logline index covers, from one read.
// A read that cannot be classified returns fallback.
func availabilityHorizon(now, fallback time.Time, buffer, maxAge time.Duration, snap progressSnapshot) time.Time {
	if snap.err != nil || snap.incomplete || len(snap.parts) == 0 || now.Sub(snap.fetchedAt) > maxAge {
		return fallback
	}

	horizon := snap.fetchedAt.Add(-buffer)

	for _, p := range snap.parts {
		switch {
		case p.logStart == p.highWatermark: // Empty log.
		case p.hasCommit && p.committed >= p.highWatermark: // Caught up.
		case p.hasCommit && p.timestampOK && !p.lastRecordTs.IsZero():
			if t := p.lastRecordTs.Add(-buffer); t.Before(horizon) {
				horizon = t
			}
		default:
			return fallback
		}
	}
	return horizon
}
