package chunkenc

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"

	"github.com/grafana/loki/pkg/push"
)

// fillForView appends n entries from start to c. Unordered heads get them out
// of order. Every entry has structured metadata with a new label, so the
// symbolizer grows.
func fillForView(t *testing.T, c *MemChunk, start, n int) {
	t.Helper()
	for i := start; i < start+n; i++ {
		ts := i
		if c.headFmt >= UnorderedHeadBlockFmt && i%3 == 0 {
			ts = i - 2
		}
		_, err := c.Append(&logproto.Entry{
			Timestamp:          time.Unix(0, int64(ts)),
			Line:               fmt.Sprintf("line %d of the chunk with some padding to cut blocks", i),
			StructuredMetadata: push.LabelsAdapter{{Name: fmt.Sprintf("name%d", i%7), Value: fmt.Sprintf("val%d", i)}},
		})
		require.NoError(t, err)
	}
}

func entriesOf(t *testing.T, c *MemChunk) []logproto.Entry {
	t.Helper()
	it, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, 1<<40), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
	require.NoError(t, err)
	defer it.Close()
	var out []logproto.Entry
	for it.Next() {
		out = append(out, it.At())
	}
	require.NoError(t, it.Err())
	return out
}

func TestCheckpointView_WritesWhatSerializeForCheckpointToWroteWhenTaken(t *testing.T) {
	for _, f := range allPossibleFormats {
		t.Run(testNameWithFormats(compression.Snappy, f.chunkFormat, f.headBlockFmt), func(t *testing.T) {
			// A small block size cuts several blocks and leaves a head.
			c := newMemChunkWithFormat(f.chunkFormat, compression.Snappy, f.headBlockFmt, 512, 1<<20)
			fillForView(t, c, 0, 40)
			require.Greater(t, len(c.blocks), 1)
			require.False(t, c.head.IsEmpty())
			want := entriesOf(t, c)

			view, err := c.CheckpointView()
			require.NoError(t, err)
			var chk, head bytes.Buffer
			require.NoError(t, c.SerializeForCheckpointTo(&chk, &head))

			// The chunk keeps changing after the view: appends, new symbols,
			// new blocks, then the close and encoding of a flush.
			fillForView(t, c, 40, 40)
			require.NoError(t, c.Close())
			_, err = c.Bytes()
			require.NoError(t, err)

			var got bytes.Buffer
			_, err = view.WriteTo(&got)
			require.NoError(t, err)
			require.Equal(t, chk.Bytes(), got.Bytes())
			require.Equal(t, head.Bytes(), view.Head())

			restored, err := MemchunkFromCheckpoint(got.Bytes(), view.Head(), f.headBlockFmt, 512, 1<<20)
			require.NoError(t, err)
			require.Equal(t, want, entriesOf(t, restored))
		})
	}
}

func TestCheckpointView_WriteToIsSafeWhileTheChunkIsEncoded(t *testing.T) {
	c := newMemChunkWithFormat(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 512, 1<<20)
	fillForView(t, c, 0, 200)
	view, err := c.CheckpointView()
	require.NoError(t, err)
	var want bytes.Buffer
	_, err = view.WriteTo(&want)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// A flush closes and encodes the chunk, which reads the same blocks.
		require.NoError(t, c.Close())
		for range 5 {
			_, err := c.Bytes()
			require.NoError(t, err)
		}
	}()
	for range 5 {
		var got bytes.Buffer
		_, err := view.WriteTo(&got)
		require.NoError(t, err)
		require.Equal(t, want.Bytes(), got.Bytes())
	}
	wg.Wait()
}
