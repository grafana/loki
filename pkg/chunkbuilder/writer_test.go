package chunkbuilder

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	chunkclient "github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/config"
)

func TestPeriodWriter(t *testing.T) {
	schemaCfg := testSchemaConfig("2020-10-24:v13", "2024-01-01:v14")
	v13, v14 := &recordingClient{}, &recordingClient{}
	clients := map[config.DayTime]chunkclient.Client{
		schemaCfg.Configs[0].From: v13,
		schemaCfg.Configs[1].From: v14,
	}

	t.Run("uploads each chunk with the client of its period, in order", func(t *testing.T) {
		v13.puts, v14.puts = nil, nil
		w, err := newPeriodWriter(schemaCfg, clients)
		require.NoError(t, err)

		chunks := []chunk.Chunk{
			chunkFrom(time.Date(2023, 12, 31, 0, 0, 0, 0, time.UTC)),
			chunkFrom(time.Date(2023, 12, 31, 23, 0, 0, 0, time.UTC)),
			chunkFrom(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)),
			chunkFrom(time.Date(2023, 12, 30, 0, 0, 0, 0, time.UTC)),
		}
		require.NoError(t, w.PutChunks(context.Background(), chunks))
		require.Equal(t, [][]chunk.Chunk{chunks[0:1], chunks[1:2], chunks[3:4]}, v13.puts)
		require.Equal(t, [][]chunk.Chunk{chunks[2:3]}, v14.puts)

		w.stop()
		require.True(t, v13.stopped)
		require.True(t, v14.stopped)
	})

	t.Run("uploads a chunk whose through is the start of the next period with both clients", func(t *testing.T) {
		v13.puts, v14.puts = nil, nil
		w, err := newPeriodWriter(schemaCfg, clients)
		require.NoError(t, err)
		boundary := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		across := chunkFrom(boundary.Add(-time.Hour))
		across.Through = model.TimeFromUnixNano(boundary.UnixNano())
		before := chunkFrom(boundary.Add(-time.Hour))
		before.Through = model.TimeFromUnixNano(boundary.Add(-time.Millisecond).UnixNano())
		require.NoError(t, w.PutChunks(context.Background(), []chunk.Chunk{across, before}))
		require.Equal(t, [][]chunk.Chunk{{across}, {before}}, v13.puts)
		require.Equal(t, [][]chunk.Chunk{{across}}, v14.puts, "the next period's index tables hold it, so its store must too")
	})

	t.Run("fails for a chunk before the first period", func(t *testing.T) {
		w, err := newPeriodWriter(schemaCfg, clients)
		require.NoError(t, err)
		err = w.PutChunks(context.Background(), []chunk.Chunk{chunkFrom(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))})
		require.EqualError(t, err, "no schema period holds the chunk from 2020-01-01 00:00:00 +0000 UTC")
	})

	t.Run("needs a client for every period", func(t *testing.T) {
		_, err := newPeriodWriter(schemaCfg, map[config.DayTime]chunkclient.Client{schemaCfg.Configs[0].From: v13})
		require.EqualError(t, err, "no chunk client for the schema period from 2024-01-01")
	})

	t.Run("needs a period", func(t *testing.T) {
		_, err := newPeriodWriter(config.SchemaConfig{}, clients)
		require.EqualError(t, err, "the schema config has no periods")
	})
}

func chunkFrom(from time.Time) chunk.Chunk {
	return chunk.Chunk{ChunkRef: logproto.ChunkRef{UserID: "tenant", From: model.TimeFromUnixNano(from.UnixNano())}}
}

// A recordingClient records the chunks of each PutChunks.
type recordingClient struct {
	chunkclient.Client
	puts    [][]chunk.Chunk
	stopped bool
}

func (c *recordingClient) PutChunks(_ context.Context, chunks []chunk.Chunk) error {
	c.puts = append(c.puts, chunks)
	return nil
}

func (c *recordingClient) Stop() {
	c.stopped = true
}
