package queryfrontend

import (
	"sort"
	"time"

	"github.com/grafana/loki/v3/pkg/logline/store"
)

type progressSnapshot struct {
	err       error
	fetchedAt time.Time
	parts     []partitionProgress
}

type partitionProgress struct {
	logStart      int64
	highWatermark int64
	committed     int64
	lastRecordTs  time.Time
}

type shard struct {
	count int
	value int
}

// storePollSlack is added to the store poll interval in storePollBuffer. It covers
// the time a store poll takes to list and fetch the new indexes.
const storePollSlack = time.Minute

// storePollBuffer is how long an index the builder has committed may still be
// missing from the frontend's store snapshot: one store poll interval, plus slack
// for the poll itself.
func storePollBuffer(storePollInterval time.Duration) time.Duration {
	if storePollInterval <= 0 {
		storePollInterval = store.DefaultPollInterval
	}
	return storePollInterval + storePollSlack
}

// lastIndexedCutoff returns the time up to which the builder has indexed, minus
// storePollBuffer for the store to see the uploaded indexes. This is essential for correctness:
// if we return a cutoff that's too recent, the store may serve data that's not yet indexed.
// Defaults to fallback (usually 3h).
func lastIndexedCutoff(now, fallback time.Time, storePollBuffer, maxAge time.Duration, snap progressSnapshot) time.Time {
	if snap.err != nil || len(snap.parts) == 0 || now.Sub(snap.fetchedAt) > maxAge {
		return fallback
	}

	cutoff := snap.fetchedAt

	for _, p := range snap.parts {
		switch {
		case p.logStart == p.highWatermark: // Empty log.
		case p.committed >= p.highWatermark: // Caught up. A missing commit is -1, so never here.
		case !p.lastRecordTs.IsZero():
			if p.lastRecordTs.Before(cutoff) {
				cutoff = p.lastRecordTs
			}
		default:
			return fallback
		}
	}
	return cutoff.Add(-storePollBuffer)
}

// activeIndexesCutoff returns the time up to which the number of active indexes
// is under the maxActive limit. This is valuable for performance: if we search too many indexes,
// performance suffers and hint lookup can outweigh time saved.
func activeIndexesCutoff(active []store.Meta, readStart, readEnd time.Time, maxActive int) time.Time {
	if maxActive <= 0 {
		return time.Time{}
	}
	byShard := activeIndexesByShard(active, readStart, readEnd)

	var cutoff time.Time
	for _, metas := range byShard {
		if len(metas) <= maxActive {
			continue
		}

		sort.Slice(metas, func(i, j int) bool {
			return metas[i].MinRecordTs.Before(metas[j].MinRecordTs)
		})

		// metas[maxActive] is the first index past the limit. Cut off at its
		// MinRecordTs, so only the maxActive oldest indexes are consulted.
		shardCutoff := metas[maxActive].MinRecordTs
		if shardCutoff.IsZero() {
			continue // zero MinRecordTs (legacy index), don't adjust the cutoff
		}

		// One cutoff applies to the whole query, so keep the earliest one.
		if cutoff.IsZero() || shardCutoff.Before(cutoff) {
			cutoff = shardCutoff
		}
	}

	return cutoff
}

// group active indexes by shard, so we can later compare to the shard maxActive limit.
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
