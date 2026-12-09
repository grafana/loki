package queryfrontend

import (
	"sort"
	"time"

	"github.com/grafana/loki/v3/pkg/logline/store"
)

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
	partition     int32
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

type shard struct {
	count int
	value int
}

// activeIndexesByShard keeps the active indexes that overlap the read window
// and groups them by shard. Unsharded indexes share one group.
func activeIndexesByShard(active []store.Meta, readStart, readEnd time.Time) map[shard][]store.Meta {
	byShard := map[shard][]store.Meta{}
	for _, m := range active {
		if m.MaxLogTs.Before(readStart) || m.MinLogTs.After(readEnd) {
			continue
		}
		k := shard{m.ShardCount, m.ShardValue}
		if m.ShardCount <= 1 {
			k = shard{} // unsharded: one group
		}
		byShard[k] = append(byShard[k], m)
	}
	return byShard
}

// activeIndexHorizon returns the cutoff time before which each shard has at most
// maxActive active indexes. A zero maxActive or a zero result leaves the horizon unchanged.
func activeIndexHorizon(active []store.Meta, readStart, readEnd time.Time, maxActive int) time.Time {
	if maxActive <= 0 {
		return time.Time{}
	}
	byShard := activeIndexesByShard(active, readStart, readEnd)

	var horizon time.Time
	for _, metas := range byShard {
		if len(metas) <= maxActive {
			continue
		}

		sort.Slice(metas, func(i, j int) bool {
			return metas[i].MinRecordTs.Before(metas[j].MinRecordTs)
		})

		// metas[maxActive] is the first index past the limit. Cut off at its
		// MinRecordTs, so only the maxActive oldest indexes are consulted.
		cutoff := metas[maxActive].MinRecordTs
		if cutoff.IsZero() {
			continue // zero MinRecordTs (legacy index), don't adjust the horizon
		}

		// One cutoff applies to the whole query, so keep the earliest one.
		if horizon.IsZero() || cutoff.Before(horizon) {
			horizon = cutoff
		}
	}

	return horizon
}
