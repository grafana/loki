package indexprogress

import (
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestIndexedThrough(t *testing.T) {
	now := time.Now()
	caughtUp := partitionProgress{logStart: 0, highWatermark: 10, committed: 10}
	empty := partitionProgress{logStart: 5, highWatermark: 5, committed: -1}
	behind := func(ts time.Time) partitionProgress {
		return partitionProgress{highWatermark: 10, committed: 4, lastRecordTs: ts}
	}

	tests := []struct {
		name   string
		parts  []partitionProgress
		want   time.Time
		wantOK bool
	}{
		{name: "no partitions"},
		{name: "partition with records but no committed timestamp", parts: []partitionProgress{caughtUp, behind(time.Time{})}},
		{name: "caught up and empty partitions are indexed through now", parts: []partitionProgress{caughtUp, empty}, want: now, wantOK: true},
		{
			name:   "oldest lagging partition limits progress",
			parts:  []partitionProgress{caughtUp, behind(now.Add(-10 * time.Minute)), behind(now.Add(-30 * time.Minute))},
			want:   now.Add(-30 * time.Minute),
			wantOK: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := indexedThrough(now, tt.parts)
			require.Equal(t, tt.wantOK, ok)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestPoller_IndexedThrough(t *testing.T) {
	now := time.Now()
	cutoff := now.Add(-10 * time.Minute).UTC()
	fresh := &progressSnapshot{fetchedAt: now, indexedThrough: now, cutoff: cutoff}

	tests := []struct {
		name         string
		snap         *progressSnapshot
		dryRun       bool
		wantFallback bool
	}{
		{name: "fresh snapshot"},
		{name: "no snapshot yet", wantFallback: true},
		{name: "old snapshot is still used", snap: &progressSnapshot{fetchedAt: now.Add(-time.Hour), cutoff: cutoff}},
		{name: "progress unavailable", snap: &progressSnapshot{fetchedAt: now}, wantFallback: true},
		{name: "dry run", snap: fresh, dryRun: true, wantFallback: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Poller{fallback: time.Hour, dryRun: tt.dryRun}
			if tt.snap == nil && !tt.wantFallback {
				tt.snap = fresh
			}
			if tt.snap != nil {
				p.latest.Store(tt.snap)
			}
			got := p.IndexedThrough()
			if tt.wantFallback {
				require.WithinDuration(t, time.Now().Add(-time.Hour), got, time.Minute)
			} else {
				require.Equal(t, cutoff, got)
			}
		})
	}
}

func TestPoller_NilIsModeOff(t *testing.T) {
	var p *Poller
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

func TestNew_ClientNamesAvoidMetricCollisions(t *testing.T) {
	cfg := Config{Mode: ModeLive, PollInterval: time.Minute}
	cfg.Source.Kafka.Topic = "t"
	cfg.Source.Kafka.ReaderConfig.Address = "localhost:9092"
	reg := prometheus.NewRegistry()

	a, err := New(cfg, log.NewNopLogger(), reg)
	require.NoError(t, err)
	defer a.Close()

	cfg.ClientName = "other"
	b, err := New(cfg, log.NewNopLogger(), reg)
	require.NoError(t, err)
	defer b.Close()
}

func TestPoller_CutoffMetric(t *testing.T) {
	cfg := Config{Mode: ModeDryRun, PollInterval: time.Minute}
	cfg.Source.Kafka.Topic = "t"
	cfg.Source.Kafka.ReaderConfig.Address = "localhost:9092"
	reg := prometheus.NewRegistry()
	p, err := New(cfg, log.NewNopLogger(), reg)
	require.NoError(t, err)
	defer p.Close()

	cutoff := time.Now().Add(-10 * time.Minute).UTC()
	p.latest.Store(&progressSnapshot{fetchedAt: time.Now(), cutoff: cutoff})

	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == "logline_index_progress_cutoff_timestamp_seconds" {
			require.InDelta(t, float64(cutoff.Unix()), mf.GetMetric()[0].GetGauge().GetValue(), 1)
			return
		}
	}
	t.Fatal("cutoff metric not registered")
}
