package ingester

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
)

const (
	testIdle   = time.Hour
	testMaxAge = 2 * time.Hour
	testRetain = 3 * time.Hour
)

// pushAt pushes the entries as the record at offset, whose timestamp is
// ingestedAt.
func pushAt(t *testing.T, inst *instance, offset int64, ingestedAt time.Time, lbs string, entries ...logproto.Entry) {
	t.Helper()
	require.NoError(t, inst.PushWithTimestamp(context.Background(), TimestampedPush{
		PushRequest: &logproto.PushRequest{Streams: []logproto.Stream{{Labels: lbs, Entries: entries}}},
		IngestedAt:  ingestedAt,
		Offset:      offset,
	}))
}

func TestCloseChunks(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		// ingestedAt is the time of the chunk's record, relative to now.
		ingestedAt time.Duration
		// span is how far apart the chunk's entries are.
		span       time.Duration
		wantReason string
		wantCutAt  time.Duration
	}{
		{name: "a recent record keeps the chunk open", ingestedAt: -time.Minute},
		{name: "an idle chunk is cut one idle period after its newest record", ingestedAt: -2 * time.Hour, wantReason: closeReasonIdle, wantCutAt: -time.Hour},
		{name: "a chunk past its max age is cut now", ingestedAt: -time.Minute, span: testMaxAge + time.Minute, wantReason: closeReasonMaxAge},
		{name: "a chunk just idle is cut now", ingestedAt: -testIdle - time.Second, wantReason: closeReasonIdle, wantCutAt: -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, _ := newPositionsTestInstance(t)
			ts := now.Add(-3 * time.Hour)
			pushAt(t, inst, 5, now.Add(tc.ingestedAt), `{app="a"}`,
				logproto.Entry{Timestamp: ts, Line: "a"},
				logproto.Entry{Timestamp: ts.Add(tc.span), Line: "b"},
			)
			s := mustLoadStream(t, inst, `{app="a"}`)

			s.chunkMtx.Lock()
			closed := closeChunks(s, testIdle, testMaxAge, now)
			s.chunkMtx.Unlock()

			c := s.chunks[0]
			if tc.wantReason == "" {
				require.Empty(t, closed)
				require.False(t, c.closed)
				require.Zero(t, c.cutAt)
				return
			}
			require.Equal(t, map[string]int{tc.wantReason: 1}, closed)
			require.True(t, c.closed)
			require.Equal(t, now.Add(tc.wantCutAt).Round(0), c.cutAt)
			require.Equal(t, position{offset: 5, index: 2}, c.end)
		})
	}
}

// Chunks cut because they were full get their cut time on the next sweep.
func TestCloseChunks_FullChunks(t *testing.T) {
	inst, _ := newPositionsTestInstance(t)
	now := time.Now()
	pushAt(t, inst, 1, now.Add(-time.Minute), `{app="a"}`, lineEntries(now.Add(-time.Hour), "abc")...)
	s := mustLoadStream(t, inst, `{app="a"}`)
	require.Len(t, s.chunks, 2)

	s.chunkMtx.Lock()
	closed := closeChunks(s, testIdle, testMaxAge, now)
	s.chunkMtx.Unlock()
	require.Equal(t, map[string]int{closeReasonFull: 1}, closed)
	require.Equal(t, now.Round(0), s.chunks[0].cutAt)
	require.False(t, s.chunks[1].closed)

	s.chunkMtx.Lock()
	require.Empty(t, closeChunks(s, testIdle, testMaxAge, now.Add(time.Minute)), "a chunk is cut once")
	s.chunkMtx.Unlock()
	require.Equal(t, now.Round(0), s.chunks[0].cutAt)
}

// Cut times are on the wall clock: now has a monotonic clock reading, and
// the cut times must not.
func TestCutTime(t *testing.T) {
	now := time.Now()
	recent := &chunkDesc{ingestedAt: now.Add(-time.Minute)}
	require.Equal(t, now.Round(0), recent.cutTime(testIdle, now), "a live chunk is cut when it closes")

	old := &chunkDesc{ingestedAt: now.Add(-5 * time.Hour)}
	require.Equal(t, now.Add(-4*time.Hour).Round(0), old.cutTime(testIdle, now), "a chunk rebuilt from old records is cut when it would have been idle")

	noRecordTime := &chunkDesc{lastUpdated: now.Add(-2 * time.Hour)}
	require.Equal(t, now.Add(-time.Hour).Round(0), noRecordTime.cutTime(testIdle, now), "without a record time, the last append counts")
}

func TestEvictChunks(t *testing.T) {
	now := time.Now()
	cut := func(ago time.Duration) *chunkDesc {
		return &chunkDesc{closed: true, cutAt: now.Add(-ago)}
	}
	open := &chunkDesc{ingestedAt: now.Add(-10 * time.Hour)}
	for _, tc := range []struct {
		name      string
		chunks    []*chunkDesc
		wantKept  int
		wantFirst *chunkDesc
	}{
		{name: "nothing past the retain period", chunks: []*chunkDesc{cut(time.Hour), open}, wantKept: 2},
		{name: "the oldest chunks", chunks: []*chunkDesc{cut(5 * time.Hour), cut(4 * time.Hour), cut(time.Hour), open}, wantKept: 2},
		{name: "never an open chunk", chunks: []*chunkDesc{cut(5 * time.Hour), open}, wantKept: 1, wantFirst: open},
		{name: "only from the front", chunks: []*chunkDesc{cut(time.Hour), cut(5 * time.Hour)}, wantKept: 2},
		{name: "a closed chunk without a cut time yet", chunks: []*chunkDesc{{closed: true}, cut(5 * time.Hour)}, wantKept: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &stream{chunks: append([]*chunkDesc(nil), tc.chunks...)}
			evicted := evictChunks(s, testRetain, now)
			require.Len(t, s.chunks, tc.wantKept)
			require.Len(t, evicted, len(tc.chunks)-tc.wantKept)
			for i, c := range evicted {
				require.Same(t, tc.chunks[i], c)
			}
			if tc.wantFirst != nil {
				require.Same(t, tc.wantFirst, s.chunks[0])
			}
		})
	}
}

// A chunk closed because it's idle keeps the entries of its head block.
func TestCloseChunks_KeepsTheHeadBlock(t *testing.T) {
	inst, _ := newPositionsTestInstance(t)
	now := time.Now()
	ts := now.Add(-3 * time.Hour).Round(0)
	entries := []logproto.Entry{{Timestamp: ts, Line: "a"}, {Timestamp: ts.Add(time.Second), Line: "b"}}
	pushAt(t, inst, 1, now.Add(-2*time.Hour), `{app="a"}`, entries...)
	s := mustLoadStream(t, inst, `{app="a"}`)

	s.chunkMtx.Lock()
	closeChunks(s, testIdle, testMaxAge, now)
	s.chunkMtx.Unlock()
	require.True(t, s.chunks[0].closed)
	require.Equal(t, 1, s.chunks[0].chunk.BlockCount(), "the head block was cut")

	it, err := s.Iterator(context.Background(), nil, entries[0].Timestamp, now, logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.FromStrings("app", "a")))
	require.NoError(t, err)
	require.Equal(t, entries, readEntries(t, it))
}
