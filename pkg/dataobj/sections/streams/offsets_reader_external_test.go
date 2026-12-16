package streams_test

import (
	"strconv"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

func TestOffsetsReader_ReadOffsets(t *testing.T) {
	// Three full read batches and a fourth batch of one row.
	const manyStreams = streams.OffsetsReadBatchSize*3 + 1

	t.Run("returns where each stream starts and the total rows, over many pages", func(t *testing.T) {
		sec := buildTestStreamsSection(t, 1, 0)

		offsets, err := streams.NewOffsetsReader(sec).ReadOffsets(t.Context())
		require.NoError(t, err)
		require.Equal(t, []int64{0, 2, 4, 6}, offsets)
	})

	t.Run("returns the offsets of a section that needs several read batches", func(t *testing.T) {
		list := make([]streams.Stream, manyStreams)
		want := make([]int64, 1, manyStreams+1)
		for i := range list {
			rows := i%3 + 1
			list[i] = newTestStream(int64(i+1), rows)
			want = append(want, want[i]+int64(rows))
		}

		offsets, err := streams.NewOffsetsReader(buildStreamsSectionOf(t, list)).ReadOffsets(t.Context())
		require.NoError(t, err)
		require.Equal(t, want, offsets)
	})

	t.Run("returns an error when a stream has a negative row count", func(t *testing.T) {
		sec := buildStreamsSectionOf(t, []streams.Stream{newTestStream(1, 3), newTestStream(2, -1)})

		_, err := streams.NewOffsetsReader(sec).ReadOffsets(t.Context())
		require.EqualError(t, err, "stream 2 has -1 rows")
	})

	t.Run("returns an error when the stream IDs are not 1, 2, 3 and so on", func(t *testing.T) {
		sec := buildStreamsSectionOf(t, []streams.Stream{newTestStream(1, 1), newTestStream(3, 1)})

		_, err := streams.NewOffsetsReader(sec).ReadOffsets(t.Context())
		require.EqualError(t, err, "stream ID 3 where 2 is next")
	})
}

func newTestStream(id int64, rows int) streams.Stream {
	return streams.Stream{
		ID:           id,
		Labels:       labels.FromStrings("id", strconv.FormatInt(id, 10)),
		MinTimestamp: unixTime(id),
		MaxTimestamp: unixTime(id),
		Rows:         rows,
	}
}

func buildStreamsSectionOf(t *testing.T, list []streams.Stream) *streams.Section {
	t.Helper()

	s := streams.NewBuilder(nil, 1024*1024, 10000, streams.DefaultShardLayout())
	for _, stream := range list {
		s.AppendValue(stream)
	}
	return openStreamsSection(t, s)
}
