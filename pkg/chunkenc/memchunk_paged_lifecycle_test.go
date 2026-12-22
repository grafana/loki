package chunkenc

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
)

func TestPagedMemChunkCheckpointAndRetry(t *testing.T) {
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		t.Run(codec.String(), func(t *testing.T) {
			newChunk := func() *MemChunk {
				return NewMemChunk(ChunkFormatV5, codec, UnorderedWithStructuredMetadataHeadBlockFmt, 128, 1<<20)
			}
			original := newChunk()
			entries := make([]logproto.Entry, 30)
			for i := range entries {
				entries[i] = logproto.Entry{Timestamp: time.Unix(100+int64(i), 123), Line: "body to cross block boundaries", StructuredMetadata: []logproto.LabelAdapter{{Name: "original.name", Value: "keep"}, {Name: "empty", Value: ""}}}
				if i < 13 {
					_, err := original.Append(&entries[i])
					require.NoError(t, err)
				}
			}
			var blocks, head bytes.Buffer
			require.NoError(t, original.SerializeForCheckpointTo(&blocks, &head))
			require.Equal(t, ChunkFormatV5, blocks.Bytes()[4])
			_, err := NewByteChunk(blocks.Bytes(), 128, 1<<20)
			require.Error(t, err, "checkpoint envelope must not be treated as a paged object")
			recovered, err := MemchunkFromCheckpoint(blocks.Bytes(), head.Bytes(), UnorderedWithStructuredMetadataHeadBlockFmt, 128, 1<<20)
			require.NoError(t, err)
			require.Equal(t, ChunkFormatV5, recovered.Format())
			for _, c := range []*MemChunk{original, recovered} {
				for i := 13; i < len(entries); i++ {
					_, err := c.Append(&entries[i])
					require.NoError(t, err)
				}
				require.NoError(t, c.Close())
			}
			want, err := original.Bytes()
			require.NoError(t, err)
			got, err := recovered.Bytes()
			require.NoError(t, err)
			require.Equal(t, want, got, "checkpoint timing must not change stored object identity")
			again, err := recovered.Bytes()
			require.NoError(t, err)
			require.Equal(t, got, again)
			require.Equal(t, len(got), recovered.CompressedSize())
			paged, err := OpenPagedChunk(got)
			require.NoError(t, err)
			it, err := paged.Iterator(context.Background(), entries[0].Timestamp, entries[len(entries)-1].Timestamp.Add(time.Nanosecond), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
			require.NoError(t, err)
			count := 0
			for it.Next() {
				require.Equal(t, entries[count].Timestamp, it.At().Timestamp)
				require.Equal(t, entries[count].Line, it.At().Line)
				count++
			}
			require.NoError(t, it.Err())
			require.NoError(t, it.Close())
			require.Equal(t, len(entries), count)
		})
	}
}

func TestPagedMemChunkRawMetadataAndOrdering(t *testing.T) {
	entries := []logproto.Entry{
		{Timestamp: time.Unix(10, 0), Line: "a", StructuredMetadata: []logproto.LabelAdapter{{Name: "raw.name", Value: "v"}}},
		{Timestamp: time.Unix(10, 0), Line: "b", StructuredMetadata: []logproto.LabelAdapter{{Name: "raw.name", Value: "different"}}},
		{Timestamp: time.Unix(11, 0), Line: ""},
	}
	c := NewMemChunk(ChunkFormatV5, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 1024, 1<<20)
	for i := range entries {
		_, err := c.Append(&entries[i])
		require.NoError(t, err)
	}
	_, err := c.Bytes()
	require.Error(t, err, "do not silently omit an open head")
	require.NoError(t, c.Close())
	got, err := c.Bytes()
	require.NoError(t, err)
	persisted, err := OpenPagedChunk(got)
	require.NoError(t, err)
	raw, err := persisted.rawEntries()
	require.NoError(t, err)
	require.Equal(t, entries, raw, "serialization must retain original metadata names")
	_, err = c.WriteTo(shortPagedWriter{})
	require.ErrorIs(t, err, io.ErrShortWrite)
	retry, err := c.Bytes()
	require.NoError(t, err)
	require.Equal(t, got, retry)
}

type shortPagedWriter struct{}

func (shortPagedWriter) Write(b []byte) (int, error) { return len(b) - 1, nil }

func TestLegacyCheckpointFormatUnchanged(t *testing.T) {
	for _, format := range []byte{ChunkFormatV3, ChunkFormatV4} {
		c := NewMemChunk(format, compression.Snappy, ChunkHeadFormatFor(format), 1024, 1<<20)
		e := logproto.Entry{Timestamp: time.Unix(10, 0), Line: "legacy"}
		_, err := c.Append(&e)
		require.NoError(t, err)
		var blocks, head bytes.Buffer
		require.NoError(t, c.SerializeForCheckpointTo(&blocks, &head))
		require.Equal(t, format, blocks.Bytes()[4])
		r, err := MemchunkFromCheckpoint(blocks.Bytes(), head.Bytes(), ChunkHeadFormatFor(format), 1024, 1<<20)
		require.NoError(t, err)
		require.Equal(t, format, r.Format())
		var blocks2, head2 bytes.Buffer
		require.NoError(t, r.SerializeForCheckpointTo(&blocks2, &head2))
		require.Equal(t, blocks.Bytes(), blocks2.Bytes())
		require.Equal(t, head.Bytes(), head2.Bytes())
	}
}

func TestPagedMemChunkOutOfOrderRawMetadata(t *testing.T) {
	c := NewMemChunk(ChunkFormatV5, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 1, 1<<20)
	entries := []logproto.Entry{
		{Timestamp: time.Unix(20, 0), Line: "second", StructuredMetadata: []logproto.LabelAdapter{{Name: "raw.name", Value: "two"}}},
		{Timestamp: time.Unix(10, 0), Line: "first", StructuredMetadata: []logproto.LabelAdapter{{Name: "raw.name", Value: "one"}}},
		{Timestamp: time.Unix(10, 0), Line: "first", StructuredMetadata: []logproto.LabelAdapter{{Name: "raw.name", Value: "other"}}},
	}
	for i := range entries {
		_, err := c.Append(&entries[i])
		require.NoError(t, err)
	}
	require.NoError(t, c.Close())
	got, counts, err := c.pagedSourceEntries()
	require.NoError(t, err)
	want := []logproto.Entry{entries[1], entries[2], entries[0]}
	require.Equal(t, want, got)
	require.NotEmpty(t, counts)
	actual, err := c.Bytes()
	require.NoError(t, err)
	persisted, err := OpenPagedChunk(actual)
	require.NoError(t, err)
	roundtrip, err := persisted.rawEntries()
	require.NoError(t, err)
	require.Equal(t, want, roundtrip)
}

// pagedSourceEntries is a lifecycle test/reorder helper, not the flush path.
func (c *MemChunk) pagedSourceEntries() ([]logproto.Entry, []int, error) {
	snapshot, err := c.paged.Snapshot()
	if err != nil {
		return nil, nil, err
	}
	entries, err := snapshot.rawEntries()
	if err != nil {
		return nil, nil, err
	}
	var counts []int
	previous := -1
	for _, u := range snapshot.units {
		if u.Body != previous {
			counts = append(counts, u.N)
			previous = u.Body
		} else {
			counts[len(counts)-1] += u.N
		}
	}
	return entries, counts, nil
}
