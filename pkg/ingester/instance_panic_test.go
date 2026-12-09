package ingester

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestChunkMtxReleasedOnPanic(t *testing.T) {
	ctx := context.Background()
	streamLabels := `{host="agent"}`

	newPanickingInstance := func(t *testing.T, middleNil bool) (*instance, *stream) {
		t.Helper()
		inst := newEmptyInstance(t)
		err := inst.Push(ctx, &logproto.PushRequest{
			Streams: []logproto.Stream{
				{
					Labels: streamLabels,
					Entries: []logproto.Entry{
						{Timestamp: time.Unix(0, 100), Line: "ok"},
					},
				},
			},
		})
		require.NoError(t, err)

		var target *stream
		require.NoError(t, inst.streams.ForEach(func(s *stream) (bool, error) {
			target = s
			return false, nil
		}))
		require.NotNil(t, target)

		target.chunkMtx.Lock()
		if middleNil {
			// Keep first and last chunks valid so stream.Bounds() in shouldConsiderStream
			// succeeds, then panic inside the locked loop in GetStats / GetVolume.
			realChunk := target.chunks[0]
			target.chunks = []*chunkDesc{realChunk, {chunk: nil}, realChunk}
		} else {
			target.chunks = append(target.chunks, &chunkDesc{chunk: nil})
		}
		target.chunkMtx.Unlock()
		return inst, target
	}

	t.Run("PushWithTimestamp", func(t *testing.T) {
		inst, s := newPanickingInstance(t, false)
		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			_ = inst.Push(ctx, &logproto.PushRequest{
				Streams: []logproto.Stream{
					{
						Labels: streamLabels,
						Entries: []logproto.Entry{
							{Timestamp: time.Unix(0, 200), Line: "panic"},
						},
					},
				},
			})
		}()
		require.NotNil(t, recovered)
		require.True(t, s.chunkMtx.TryLock(), "chunkMtx must be unlocked after panic in PushWithTimestamp")
		s.chunkMtx.Unlock()
	})

	t.Run("GetStats", func(t *testing.T) {
		inst, s := newPanickingInstance(t, true)
		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			_, _ = inst.GetStats(ctx, &logproto.IndexStatsRequest{
				From:     0,
				Through:  1000,
				Matchers: streamLabels,
			})
		}()
		require.NotNil(t, recovered)
		require.True(t, s.chunkMtx.TryLock(), "chunkMtx must be unlocked after panic in GetStats")
		s.chunkMtx.Unlock()
	})

	t.Run("GetVolume", func(t *testing.T) {
		inst, s := newPanickingInstance(t, true)
		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			_, _ = inst.GetVolume(ctx, &logproto.VolumeRequest{
				From:     0,
				Through:  1000,
				Matchers: streamLabels,
			})
		}()
		require.NotNil(t, recovered)
		require.True(t, s.chunkMtx.TryLock(), "chunkMtx must be unlocked after panic in GetVolume")
		s.chunkMtx.Unlock()
	})
}
