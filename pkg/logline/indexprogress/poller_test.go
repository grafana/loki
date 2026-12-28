package indexprogress

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPoller_IndexedThrough(t *testing.T) {
	now := time.Now()
	fallback := now.Add(-time.Hour)
	buffer := 15*time.Minute + storePollSlack

	caughtUp := partitionProgress{logStart: 0, highWatermark: 10, committed: 10}
	empty := partitionProgress{logStart: 5, highWatermark: 5, committed: -1}
	behind := func(ts time.Time) partitionProgress {
		return partitionProgress{highWatermark: 10, committed: 4, lastRecordTs: ts}
	}

	tests := []struct {
		name   string
		snap   *progressSnapshot
		dryRun bool
		want   time.Time
	}{
		{
			name: "no snapshot yet",
			want: fallback,
		},
		{
			name: "failed read",
			snap: &progressSnapshot{err: errors.New("boom"), fetchedAt: now, parts: []partitionProgress{caughtUp}},
			want: fallback,
		},
		{
			name: "stale snapshot",
			snap: &progressSnapshot{fetchedAt: now.Add(-4 * time.Minute), parts: []partitionProgress{caughtUp}},
			want: fallback,
		},
		{
			name: "no partitions",
			snap: &progressSnapshot{fetchedAt: now},
			want: fallback,
		},
		{
			name: "partition with records but no committed timestamp",
			snap: &progressSnapshot{fetchedAt: now, parts: []partitionProgress{caughtUp, behind(time.Time{})}},
			want: fallback,
		},
		{
			name: "caught up and empty partitions are indexed through now",
			snap: &progressSnapshot{fetchedAt: now, parts: []partitionProgress{caughtUp, empty}},
			want: now.Add(-buffer).UTC(),
		},
		{
			name: "oldest lagging partition limits the cutoff",
			snap: &progressSnapshot{fetchedAt: now, parts: []partitionProgress{
				caughtUp, behind(now.Add(-10 * time.Minute)), behind(now.Add(-30 * time.Minute)),
			}},
			want: now.Add(-30*time.Minute - buffer).UTC(),
		},
		{
			name:   "dry run keeps the fallback",
			snap:   &progressSnapshot{fetchedAt: now, parts: []partitionProgress{caughtUp}},
			dryRun: true,
			want:   fallback,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Poller{storePollInterval: 15 * time.Minute, maxAge: 3 * time.Minute, dryRun: tt.dryRun}
			if tt.snap != nil {
				p.latest.Store(tt.snap)
			}
			require.Equal(t, tt.want, p.IndexedThrough(fallback))
		})
	}
}

func TestPoller_NilIsModeOff(t *testing.T) {
	var p *Poller
	fallback := time.Now().Add(-time.Hour)

	require.Equal(t, fallback, p.IndexedThrough(fallback))
	require.NotPanics(t, p.Close)
}

func TestCommitRecordTime(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)

	got, ok := commitRecordTime("1767323045000000006")
	require.True(t, ok)
	require.Equal(t, ts, got)

	for _, metadata := range []string{"", "member-id", "0", "-5"} {
		_, ok := commitRecordTime(metadata)
		require.False(t, ok, "metadata %q", metadata)
	}
}

func TestPartitionOffsets_Progress(t *testing.T) {
	o := partitionOffsets{start: 2, end: 9}
	o.committed.Offset = 5
	o.committed.Metadata = "1767323045000000006"

	require.Equal(t, partitionProgress{
		logStart:      2,
		highWatermark: 9,
		committed:     5,
		lastRecordTs:  time.Unix(0, 1767323045000000006).UTC(),
	}, o.progress())
}
