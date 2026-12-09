package queryfrontend

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logline/store"
)

func TestAvailabilityHorizon(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	fallback := now.Add(-3 * time.Hour) // 09:00
	buffer := 15 * time.Minute
	maxAge := time.Minute
	fetchedAt := now.Add(-30 * time.Second) // 11:59:30, inside maxAge
	base := fetchedAt.Add(-buffer)          // 11:44:30

	caughtUp := partitionProgress{logStart: 0, highWatermark: 10, hasCommit: true, committed: 10}
	emptyLog := partitionProgress{logStart: 4, highWatermark: 4}
	behindAt := func(ts time.Time) partitionProgress {
		return partitionProgress{
			logStart: 0, highWatermark: 10,
			hasCommit: true, committed: 6,
			timestampOK: true, lastRecordTs: ts,
		}
	}

	tests := []struct {
		name string
		now  time.Time
		snap progressSnapshot
		want time.Time
	}{
		{
			name: "fetch error",
			snap: progressSnapshot{err: errors.New("fetch failed"), fetchedAt: fetchedAt, parts: []partitionProgress{caughtUp}},
			want: fallback,
		},
		{
			name: "empty result",
			snap: progressSnapshot{fetchedAt: fetchedAt},
			want: fallback,
		},
		{
			name: "incomplete",
			snap: progressSnapshot{incomplete: true, fetchedAt: fetchedAt, parts: []partitionProgress{caughtUp}},
			want: fallback,
		},
		{
			name: "stale",
			snap: progressSnapshot{fetchedAt: now.Add(-maxAge - time.Nanosecond), parts: []partitionProgress{caughtUp}},
			want: fallback,
		},
		{
			name: "exactly max age",
			snap: progressSnapshot{fetchedAt: now.Add(-maxAge), parts: []partitionProgress{caughtUp}},
			want: now.Add(-maxAge).Add(-buffer),
		},
		{
			name: "empty log",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{emptyLog}},
			want: base,
		},
		{
			name: "caught up at the high watermark",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{caughtUp}},
			want: base,
		},
		{
			name: "caught up past the high watermark",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{{
				logStart: 0, highWatermark: 10, hasCommit: true, committed: 11,
			}}},
			want: base,
		},
		{
			name: "behind, newer than the fallback",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{behindAt(time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC))}},
			want: time.Date(2026, 12, 3, 10, 45, 0, 0, time.UTC),
		},
		{
			name: "behind, older than the fallback",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{behindAt(time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC))}},
			want: time.Date(2026, 12, 3, 7, 45, 0, 0, time.UTC),
		},
		{
			name: "behind, record newer than the fetch",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{behindAt(fetchedAt.Add(time.Minute))}},
			want: base,
		},
		{
			name: "records and no commit",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{{
				logStart: 0, highWatermark: 10, hasCommit: false,
			}}},
			want: fallback,
		},
		{
			name: "behind without a timestamp",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{{
				logStart: 0, highWatermark: 10, hasCommit: true, committed: 6,
			}}},
			want: fallback,
		},
		{
			name: "behind with a zero timestamp",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{{
				logStart: 0, highWatermark: 10, hasCommit: true, committed: 6, timestampOK: true,
			}}},
			want: fallback,
		},
		{
			name: "oldest partition wins",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{
				caughtUp,
				emptyLog,
				behindAt(time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)),
				behindAt(time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)),
			}},
			want: time.Date(2026, 12, 3, 7, 45, 0, 0, time.UTC),
		},
		{
			name: "one unclassifiable partition",
			snap: progressSnapshot{fetchedAt: fetchedAt, parts: []partitionProgress{
				behindAt(time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)),
				{logStart: 0, highWatermark: 10, hasCommit: false},
			}},
			want: fallback,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			at := tt.now
			if at.IsZero() {
				at = now
			}
			got := availabilityHorizon(at, fallback, buffer, maxAge, tt.snap)
			require.True(t, tt.want.Equal(got), "got %s, want %s", got, tt.want)
		})
	}
}

func TestActiveIndexHorizon(t *testing.T) {
	readStart := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	readEnd := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	at := func(hour, min int) time.Time {
		return time.Date(2026, 12, 3, hour, min, 0, 0, time.UTC)
	}
	// log spans the whole read, so overlap is not what these cases vary.
	index := func(count, value, recHour int) store.Meta {
		return store.Meta{
			ShardCount: count, ShardAlgorithm: "first_byte", ShardValue: value,
			MinLogTs: readStart, MaxLogTs: readEnd, MinRecordTs: at(recHour, 0),
		}
	}

	tests := []struct {
		name      string
		maxActive int
		metas     []store.Meta
		want      time.Time
	}{
		{
			name:      "zero cap leaves the horizon unchanged",
			maxActive: 0,
			metas:     []store.Meta{index(10, 0, 8), index(10, 0, 9), index(10, 0, 10)},
		},
		{
			name:      "shard at the cap",
			maxActive: 2,
			metas:     []store.Meta{index(10, 0, 8), index(10, 0, 9)},
		},
		{
			name:      "third index on one shard sets the cutoff",
			maxActive: 2,
			metas:     []store.Meta{index(10, 0, 10), index(10, 0, 8), index(10, 0, 9)},
			want:      at(10, 0),
		},
		{
			name:      "record time orders the indexes, not log time",
			maxActive: 1,
			metas: []store.Meta{
				{ShardCount: 10, ShardValue: 0, MinLogTs: at(1, 0), MaxLogTs: at(2, 0), MinRecordTs: at(11, 0)},
				{ShardCount: 10, ShardValue: 0, MinLogTs: at(3, 0), MaxLogTs: at(4, 0), MinRecordTs: at(8, 0)},
				{ShardCount: 10, ShardValue: 0, MinLogTs: at(5, 0), MaxLogTs: at(6, 0), MinRecordTs: at(9, 0)},
			},
			want: at(9, 0),
		},
		{
			name:      "unsharded indexes share one group",
			maxActive: 2,
			metas: []store.Meta{
				index(0, 0, 8),
				index(1, 0, 9),
				index(0, 0, 10),
			},
			want: at(10, 0),
		},
		{
			name:      "each shard value has its own cap",
			maxActive: 2,
			metas: []store.Meta{
				index(10, 0, 8), index(10, 0, 9),
				index(10, 1, 8), index(10, 1, 9),
			},
		},
		{
			name:      "different shard counts are different groups",
			maxActive: 2,
			metas: []store.Meta{
				index(4, 0, 8), index(4, 0, 9),
				index(10, 0, 8), index(10, 0, 9),
			},
		},
		{
			name:      "earliest shard cutoff wins",
			maxActive: 1,
			metas: []store.Meta{
				index(10, 0, 8), index(10, 0, 11),
				index(10, 1, 7), index(10, 1, 10),
			},
			want: at(10, 0),
		},
		{
			name:      "an index outside the read does not count",
			maxActive: 1,
			metas: []store.Meta{
				index(10, 0, 8),
				{ShardCount: 10, ShardValue: 0, MinLogTs: at(13, 0), MaxLogTs: at(14, 0), MinRecordTs: at(9, 0)},
			},
		},
		{
			name:      "a zero record time at the boundary skips the shard",
			maxActive: 1,
			metas: []store.Meta{
				{ShardCount: 10, ShardValue: 0, MinLogTs: readStart, MaxLogTs: readEnd},
				{ShardCount: 10, ShardValue: 0, MinLogTs: readStart, MaxLogTs: readEnd},
				index(10, 0, 9),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := activeIndexHorizon(tt.metas, readStart, readEnd, tt.maxActive)
			require.True(t, tt.want.Equal(got), "got %s, want %s", got, tt.want)
		})
	}
}
