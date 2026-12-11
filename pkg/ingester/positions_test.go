package ingester

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compactor/retention"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	loki_runtime "github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/validation"
)

func TestPosition_Skip(t *testing.T) {
	p := position{offset: 5, index: 2}
	for _, tc := range []struct {
		name   string
		offset int64
		n      int
		want   int
	}{
		{name: "a record before the position", offset: 4, n: 3, want: 3},
		{name: "the entries of the position's record before it", offset: 5, n: 4, want: 2},
		{name: "a record with fewer entries than the index", offset: 5, n: 1, want: 1},
		{name: "a record after the position", offset: 6, n: 4, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, p.skip(tc.offset, tc.n))
		})
	}
	require.Zero(t, position{}.skip(0, 3), "the zero position skips nothing")
}

func TestPosition_Before(t *testing.T) {
	require.True(t, position{offset: 1, index: 9}.before(position{offset: 2}))
	require.True(t, position{offset: 2, index: 1}.before(position{offset: 2, index: 2}))
	require.False(t, position{offset: 2, index: 2}.before(position{offset: 2, index: 2}))
	require.False(t, position{offset: 3}.before(position{offset: 2, index: 5}))
	require.Equal(t, position{offset: 7, index: 3}, recordEnd(7, 3))
}

// newPositionsTestInstance returns an instance that tracks positions, whose
// chunks hold two of the entries lineEntries returns.
func newPositionsTestInstance(t *testing.T) (*instance, *ingesterMetrics) {
	t.Helper()
	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})

	cfg := defaultConfig()
	cfg.TargetChunkSize = 100
	metrics := newIngesterMetrics(prometheus.NewRegistry(), constants.Loki)
	inst, err := newInstance(cfg, defaultPeriodConfigs, "test", limiter, loki_runtime.DefaultTenantConfigs(), noopWAL{}, metrics, &OnceSwitch{}, nil, nil, nil, NewStreamRateCalculator(), nil, nil, retention.NewTenantsRetention(limits))
	require.NoError(t, err)
	inst.trackPositions = true
	return inst, metrics
}

// lineEntries returns entries with 40-byte lines, a second apart, the first
// at ts, with each line made of the matching letter of names.
func lineEntries(ts time.Time, names string) []logproto.Entry {
	entries := make([]logproto.Entry, 0, len(names))
	for i, name := range names {
		entries = append(entries, logproto.Entry{Timestamp: ts.Add(time.Duration(i) * time.Second), Line: strings.Repeat(string(name), 40)})
	}
	return entries
}

func pushRecord(t *testing.T, inst *instance, offset int64, lbs string, entries ...logproto.Entry) {
	t.Helper()
	require.NoError(t, inst.PushWithTimestamp(context.Background(), TimestampedPush{
		PushRequest: &logproto.PushRequest{Streams: []logproto.Stream{{Labels: lbs, Entries: entries}}},
		Offset:      offset,
	}))
}

func mustLoadStream(t *testing.T, inst *instance, lbs string) *stream {
	t.Helper()
	ls, err := syntax.ParseLabels(lbs)
	require.NoError(t, err)
	s, ok := inst.streams.Load(ls.String())
	require.True(t, ok)
	return s
}

// chunkPositions returns the start and end of each chunk of s, and the entries
// it holds.
func chunkPositions(s *stream) (starts, ends []position, sizes []int) {
	s.chunkMtx.RLock()
	defer s.chunkMtx.RUnlock()
	for _, c := range s.chunks {
		starts = append(starts, c.start)
		ends = append(ends, c.end)
		sizes = append(sizes, c.chunk.Size())
	}
	return starts, ends, sizes
}

func TestPositions_ChunksCutWithinARecord(t *testing.T) {
	inst, _ := newPositionsTestInstance(t)
	pushRecord(t, inst, 7, `{app="a"}`, lineEntries(time.Now().Add(-time.Hour), "abcde")...)

	s := mustLoadStream(t, inst, `{app="a"}`)
	starts, ends, sizes := chunkPositions(s)
	require.Equal(t, []int{2, 2, 1}, sizes)
	require.Equal(t, []position{{7, 0}, {7, 2}, {7, 4}}, starts)
	// The open chunk has no end of its own: it ends at the stream's next position.
	require.Equal(t, []position{{7, 2}, {7, 4}, {}}, ends)
	require.Equal(t, position{offset: 7, index: 5}, s.next)
}

// The index of an entry counts the entries of its record that the stream
// discarded, so it stays the same whenever the record is read again.
func TestPositions_CountDiscardedEntries(t *testing.T) {
	inst, _ := newPositionsTestInstance(t)
	entries := lineEntries(time.Now().Add(-time.Hour), "abc")
	// The second entry repeats the first one, so the stream drops it.
	entries = append(entries[:1], append([]logproto.Entry{entries[0]}, entries[1:]...)...)
	pushRecord(t, inst, 3, `{app="a"}`, entries...)

	s := mustLoadStream(t, inst, `{app="a"}`)
	starts, ends, sizes := chunkPositions(s)
	require.Equal(t, []int{2, 1}, sizes)
	require.Equal(t, []position{{3, 0}, {3, 3}}, starts)
	require.Equal(t, position{offset: 3, index: 3}, ends[0])
	require.Equal(t, position{offset: 3, index: 4}, s.next)
}

// A restored stream drops the entries before its resume position, which it
// applied before it was restored.
func TestPositions_Resume(t *testing.T) {
	inst, metrics := newPositionsTestInstance(t)
	ts := time.Now().Add(-time.Hour)
	pushRecord(t, inst, 1, `{app="a"}`, lineEntries(ts, "a")...)

	s := mustLoadStream(t, inst, `{app="a"}`)
	s.chunkMtx.Lock()
	s.chunks[0].closed, s.chunks[0].end = true, s.next
	s.resume = position{offset: 5, index: 2}
	s.chunkMtx.Unlock()

	pushRecord(t, inst, 4, `{app="a"}`, lineEntries(ts.Add(time.Minute), "bcd")...)
	pushRecord(t, inst, 5, `{app="a"}`, lineEntries(ts.Add(2*time.Minute), "efgh")...)
	pushRecord(t, inst, 6, `{app="a"}`, lineEntries(ts.Add(3*time.Minute), "i")...)

	starts, ends, sizes := chunkPositions(s)
	require.Equal(t, []int{1, 2, 1}, sizes)
	require.Equal(t, []position{{1, 0}, {5, 2}, {6, 0}}, starts)
	require.Equal(t, position{offset: 1, index: 1}, ends[0], "a chunk closed before keeps its end")
	require.Equal(t, position{offset: 6, index: 0}, ends[1])
	require.Equal(t, position{offset: 6, index: 1}, s.next)
	require.Equal(t, 5.0, promtestutil.ToFloat64(metrics.resumeSkippedEntries))
}

func TestPositions_NotTrackedByDefault(t *testing.T) {
	inst, _ := newPositionsTestInstance(t)
	inst.trackPositions = false
	pushRecord(t, inst, 7, `{app="a"}`, lineEntries(time.Now().Add(-time.Hour), "abc")...)

	s := mustLoadStream(t, inst, `{app="a"}`)
	require.False(t, s.trackPositions)
	require.Zero(t, s.next)
	for _, c := range s.chunks {
		require.False(t, c.hasStart)
		require.Zero(t, c.start)
		require.Zero(t, c.end)
	}
}
