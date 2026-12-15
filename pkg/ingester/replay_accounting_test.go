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

// replayedChunks sums what the chunks in memory added to the replay counter
// and their uncompressed size.
func replayedChunks(t *testing.T, i *Ingester) (replayBytes, uncompressed, numChunks int) {
	for _, inst := range i.getInstances() {
		require.NoError(t, inst.forAllStreams(context.Background(), func(s *stream) error {
			s.chunkMtx.RLock()
			defer s.chunkMtx.RUnlock()
			for _, c := range s.chunks {
				replayBytes += c.replayBytes
				uncompressed += c.chunk.UncompressedSize()
				numChunks++
			}
			return nil
		}))
	}
	return replayBytes, uncompressed, numChunks
}

func replayAccountingLine(n int) string {
	return fmt.Sprintf("%s n=%d", testdata.LogString(int64(n)), n)
}

// replayAccountingSegments returns a WAL with one series record and ten entry
// records per stream, and the number of line bytes in it.
func replayAccountingSegments(streams, entriesPerStream int) (*MemoryWALReader, int) {
	reader := &MemoryWALReader{}
	var rawBytes int
	for s := range streams {
		series := &wal.Record{UserID: "test", Series: []record.RefSeries{{
			Ref:    chunks.HeadSeriesRef(s),
			Labels: labels.FromStrings("stream", fmt.Sprint(s)),
		}}}
		reader.xs = append(reader.xs, series.EncodeSeries(nil))
		for r := range 10 {
			var entries []logproto.Entry
			for n := r * entriesPerStream / 10; n < (r+1)*entriesPerStream/10; n++ {
				line := replayAccountingLine(n)
				rawBytes += len(line)
				entries = append(entries, logproto.Entry{Timestamp: time.Unix(int64(n), 0), Line: line})
			}
			rec := &wal.Record{UserID: "test", RefEntries: []wal.RefEntries{{
				Ref: chunks.HeadSeriesRef(s), Counter: int64((r + 1) * entriesPerStream / 10), Entries: entries,
			}}}
			reader.xs = append(reader.xs, rec.EncodeEntries(wal.CurrentEntriesRec, nil))
		}
	}
	return reader, rawBytes
}

// Chunks restored from a checkpoint count at the size they hold in memory,
// not at their uncompressed size, and a flush subtracts all of it again.
func TestReplayAccountingCheckpointChunks(t *testing.T) {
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

	replayBytes, uncompressed, numChunks := replayedChunks(t, i)
	require.Greater(t, numChunks, 0)
	require.Greater(t, i.replayController.Cur(), 0)
	require.Equal(t, replayBytes, i.replayController.Cur(), "the counter should equal what the chunks in memory added to it")
	require.Less(t, i.replayController.Cur(), uncompressed/2, "compressed blocks should count far less than their uncompressed size")

	(&replayFlusher{i}).Flush()
	require.Equal(t, 0, i.replayController.Cur(), "a full flush should bring the counter back to zero")
}

// Entries replayed from WAL segments count at their line size, and a flush
// subtracts all of it again.
func TestReplayAccountingSegmentEntries(t *testing.T) {
	i, _ := replayAccountingIngester(t, 0)
	recoverer := newIngesterRecoverer(i)
	reader, rawBytes := replayAccountingSegments(5, 500)

	require.NoError(t, RecoverWAL(context.Background(), reader, recoverer))

	replayBytes, _, numChunks := replayedChunks(t, i)
	require.Greater(t, numChunks, 0)
	require.Equal(t, rawBytes, i.replayController.Cur())
	require.Equal(t, replayBytes, i.replayController.Cur(), "the counter should equal what the chunks in memory added to it")

	(&replayFlusher{i}).Flush()
	require.Equal(t, 0, i.replayController.Cur(), "a full flush should bring the counter back to zero")
	recoverer.Close()
}

// With a ceiling far below the replayed data, the replay flushes several times
// and still finishes: every flush makes progress, and the counter keeps
// matching the chunks left in memory.
func TestReplayAccountingBackpressure(t *testing.T) {
	const ceiling = 64 * 1024
	i, store := replayAccountingIngester(t, ceiling)
	recoverer := newIngesterRecoverer(i)
	reader, rawBytes := replayAccountingSegments(5, 500)
	require.Greater(t, rawBytes, 4*ceiling)

	require.NoError(t, RecoverWAL(context.Background(), reader, recoverer))

	store.mtx.Lock()
	flushed := len(store.chunks)
	store.mtx.Unlock()
	require.Greater(t, flushed, 0, "the replay should have flushed chunks to stay under the ceiling")

	replayBytes, _, _ := replayedChunks(t, i)
	require.Equal(t, replayBytes, i.replayController.Cur(), "the counter should equal what the chunks in memory added to it")
	require.Less(t, i.replayController.Cur(), rawBytes, "flushed chunks should have been subtracted")

	(&replayFlusher{i}).Flush()
	require.Equal(t, 0, i.replayController.Cur(), "a full flush should bring the counter back to zero")
	recoverer.Close()
}
