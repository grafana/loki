package ingester

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc/testdata"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/distributor/writefailures"
	"github.com/grafana/loki/v3/pkg/ingester/client"
	"github.com/grafana/loki/v3/pkg/ingester/wal"
	"github.com/grafana/loki/v3/pkg/logproto"
	loki_runtime "github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/util/constants"
	"github.com/grafana/loki/v3/pkg/util/flagext"
	"github.com/grafana/loki/v3/pkg/validation"
)

// replayAccountingIngester returns an ingester with small lz4 blocks, so the
// replayed chunks have several compressed blocks.
func replayAccountingIngester(t *testing.T, ceiling int) (*Ingester, *mockStore) {
	cfg := defaultIngesterTestConfig(t)
	cfg.BlockSize = 4 * 1024
	cfg.TargetChunkSize = 32 * 1024
	cfg.parsedEncoding = compression.LZ4_64k
	cfg.WAL.ReplayMemoryCeiling = flagext.ByteSize(ceiling)

	limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
	require.NoError(t, err)
	store := &mockStore{chunks: map[string][]chunk.Chunk{}}
	i, err := New(cfg, client.Config{}, store, limits, loki_runtime.DefaultTenantConfigs(), nil, writefailures.Cfg{}, constants.Loki, log.NewNopLogger(), nil, mockReadRingWithOneActiveIngester(), nil)
	require.NoError(t, err)
	return i, store
}

// chunksInMemory sums, over the chunks in memory, their compressed blocks plus
// uncompressed head, and their uncompressed size.
func chunksInMemory(t *testing.T, i *Ingester) (size, uncompressed int) {
	for _, inst := range i.getInstances() {
		require.NoError(t, inst.forAllStreams(context.Background(), func(s *stream) error {
			s.chunkMtx.RLock()
			defer s.chunkMtx.RUnlock()
			for _, c := range s.chunks {
				size += c.chunk.CompressedSize()
				uncompressed += c.chunk.UncompressedSize()
			}
			return nil
		}))
	}
	return size, uncompressed
}

func replayAccountingLine(n int) string {
	return fmt.Sprintf("%s n=%d", testdata.LogString(int64(n)), n)
}

// Chunks restored from a checkpoint count as compressed blocks plus head, and
// a flush subtracts all of it again.
func TestReplayAccountingCheckpoint(t *testing.T) {
	src, _ := replayAccountingIngester(t, 0)
	ctx := user.InjectOrgID(context.Background(), "test")
	for s := range 5 {
		req := &logproto.PushRequest{Streams: []logproto.Stream{{Labels: fmt.Sprintf(`{stream="%d"}`, s)}}}
		for n := range 500 {
			req.Streams[0].Entries = append(req.Streams[0].Entries, logproto.Entry{Timestamp: time.Unix(int64(n), 0), Line: replayAccountingLine(n)})
		}
		_, err := src.Push(ctx, req)
		require.NoError(t, err)
	}

	i, _ := replayAccountingIngester(t, 0)
	recoverer := newIngesterRecoverer(i)
	it := newIngesterSeriesIter(src).Iter()
	for it.Next() {
		require.NoError(t, recoverer.Series(it.Stream()))
	}

	size, uncompressed := chunksInMemory(t, i)
	require.Greater(t, size, 0)
	require.Equal(t, size, i.replayController.Cur())
	require.Less(t, i.replayController.Cur(), uncompressed/2)

	(&replayFlusher{i}).Flush()
	require.Equal(t, 0, i.replayController.Cur())
}

// Entries replayed from WAL segments stop counting at their line size once
// their head block is compressed. With a low ceiling the replay flushes on the
// way and still finishes.
func TestReplayAccountingSegments(t *testing.T) {
	for _, ceiling := range []int{0, 64 * 1024} {
		t.Run(fmt.Sprintf("ceiling=%d", ceiling), func(t *testing.T) {
			i, store := replayAccountingIngester(t, ceiling)
			recoverer := newIngesterRecoverer(i)

			reader := &MemoryWALReader{}
			var rawBytes int
			for s := range 5 {
				series := &wal.Record{UserID: "test", Series: []record.RefSeries{{
					Ref:    chunks.HeadSeriesRef(s),
					Labels: labels.FromStrings("stream", fmt.Sprint(s)),
				}}}
				reader.xs = append(reader.xs, series.EncodeSeries(nil))
				for r := range 10 {
					var entries []logproto.Entry
					for n := r * 50; n < (r+1)*50; n++ {
						line := replayAccountingLine(n)
						rawBytes += len(line)
						entries = append(entries, logproto.Entry{Timestamp: time.Unix(int64(n), 0), Line: line})
					}
					rec := &wal.Record{UserID: "test", RefEntries: []wal.RefEntries{{
						Ref: chunks.HeadSeriesRef(s), Counter: int64((r + 1) * 50), Entries: entries,
					}}}
					reader.xs = append(reader.xs, rec.EncodeEntries(wal.CurrentEntriesRec, nil))
				}
			}

			require.NoError(t, RecoverWAL(context.Background(), reader, recoverer))

			size, _ := chunksInMemory(t, i)
			require.Equal(t, size, i.replayController.Cur())
			require.Less(t, i.replayController.Cur(), rawBytes/2)

			store.mtx.Lock()
			flushed := len(store.chunks)
			store.mtx.Unlock()
			require.Equal(t, ceiling > 0, flushed > 0, "only a low ceiling should flush during replay")

			(&replayFlusher{i}).Flush()
			require.Equal(t, 0, i.replayController.Cur())
			recoverer.Close()
		})
	}
}
