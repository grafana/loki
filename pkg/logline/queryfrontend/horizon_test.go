package queryfrontend

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
