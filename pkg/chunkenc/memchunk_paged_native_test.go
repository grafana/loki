package chunkenc

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/util"
)

func TestPagedNativeCutAndOrderedWrite(t *testing.T) {
	c := NewMemChunk(ChunkFormatV5, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 64, 1<<20)
	for i := 0; i < 40; i++ {
		e := logproto.Entry{Timestamp: time.Unix(10+int64(i), 0), Line: "long enough to trigger native head cuts", StructuredMetadata: []logproto.LabelAdapter{{Name: "key", Value: "value"}}}
		_, err := c.Append(&e)
		require.NoError(t, err)
	}
	require.Empty(t, c.blocks, "native ingestion must not create legacy compressed blocks")
	require.Greater(t, c.paged.BlockCount(), 0, "sections must already exist before Close/flush")
	var bodies [][]byte
	for _, s := range c.paged.sections {
		if s.Kind == pcBody {
			bodies = append(bodies, bytes.Clone(s.Data))
		}
	}
	require.NoError(t, c.Close())
	require.Empty(t, c.blocks)
	before := c.pagedClosed.DecodeStats()
	var first, second bytes.Buffer
	_, err := c.WriteTo(&first)
	require.NoError(t, err)
	_, err = c.WriteTo(&second)
	require.NoError(t, err)
	require.Equal(t, first.Bytes(), second.Bytes())
	require.Equal(t, before, c.pagedClosed.DecodeStats(), "ordered serialization must not decode any native columns or body")
	stored, err := OpenPagedChunk(first.Bytes())
	require.NoError(t, err)
	var finalBodies [][]byte
	for id, s := range stored.sections {
		if s.Kind == pcBody {
			b, _ := stored.sectionBytes(id)
			finalBodies = append(finalBodies, b)
		}
	}
	require.GreaterOrEqual(t, len(finalBodies), len(bodies))
	for i, b := range bodies {
		require.Equal(t, b, finalBodies[i], "already encoded body frames must survive Close/WriteTo byte-for-byte")
	}
	require.Equal(t, len(first.Bytes()), c.CompressedSize())
}

func TestPagedNativeCheckpointPendingPage(t *testing.T) {
	for _, at := range []int{1, 17, 1023, 1025} {
		t.Run(fmt.Sprint(at), func(t *testing.T) {
			makeChunk := func() *MemChunk {
				return NewMemChunk(ChunkFormatV5, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 256, 1<<20)
			}
			original := makeChunk()
			entry := func(i int) logproto.Entry {
				return logproto.Entry{Timestamp: time.Unix(10+int64(i), 0), Line: fmt.Sprintf("line-%d", i), StructuredMetadata: []logproto.LabelAdapter{{Name: "raw.name", Value: fmt.Sprint(i % 19)}}}
			}
			for i := 0; i < at; i++ {
				e := entry(i)
				_, err := original.Append(&e)
				require.NoError(t, err)
			}
			var data, head bytes.Buffer
			require.NoError(t, original.SerializeForCheckpointTo(&data, &head))
			recovered, err := MemchunkFromCheckpoint(data.Bytes(), head.Bytes(), UnorderedWithStructuredMetadataHeadBlockFmt, 256, 1<<20)
			require.NoError(t, err)
			require.Empty(t, recovered.blocks)
			for i := at; i < 1100; i++ {
				e := entry(i)
				_, err := original.Append(&e)
				require.NoError(t, err)
				_, err = recovered.Append(&e)
				require.NoError(t, err)
			}
			require.NoError(t, original.Close())
			require.NoError(t, recovered.Close())
			want, err := original.Bytes()
			require.NoError(t, err)
			got, err := recovered.Bytes()
			require.NoError(t, err)
			require.True(t, bytes.Equal(want, got), "checkpoint must preserve pending page boundaries and dictionary identity")
		})
	}
}

func TestPagedNativeLiveHeadAndProjection(t *testing.T) {
	c := NewMemChunk(ChunkFormatV5, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 1024, 1<<20)
	for _, ts := range []int64{20, 30} {
		e := logproto.Entry{Timestamp: time.Unix(ts, 0), Line: "cut body"}
		_, err := c.Append(&e)
		require.NoError(t, err)
	}
	require.NoError(t, c.cut())
	for _, ts := range []int64{10, 25} {
		e := logproto.Entry{Timestamp: time.Unix(ts, 0), Line: "open head"}
		_, err := c.Append(&e)
		require.NoError(t, err)
	}
	from, through := time.Unix(0, 0), time.Unix(40, 0)
	for _, direction := range []logproto.Direction{logproto.FORWARD, logproto.BACKWARD} {
		it, err := c.Iterator(context.Background(), from, through, direction, log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
		require.NoError(t, err)
		var got []int64
		for it.Next() {
			got = append(got, it.At().Timestamp.Unix())
		}
		require.NoError(t, it.Err())
		require.NoError(t, it.Close())
		want := []int64{10, 20, 25, 30}
		if direction == logproto.BACKWARD {
			want = []int64{30, 25, 20, 10}
		}
		require.Equal(t, want, got)
	}
	snapshot, err := c.paged.Snapshot()
	require.NoError(t, err)
	bodyBefore := snapshot.DecodeStats().BodyBytes
	extractor, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
	require.NoError(t, err)
	ctx := ContextWithProjectionPlan(util.WithSampleHashVersion(context.Background(), util.SampleHashV2), ProjectionPlan{NeedMetadata: true})
	it := c.SampleIterator(ctx, from, through, extractor.ForStream(labels.EmptyLabels()))
	var got []int64
	for it.Next() {
		got = append(got, it.At().Timestamp)
	}
	require.NoError(t, it.Err())
	require.NoError(t, it.Close())
	require.Len(t, got, 4)
	require.Equal(t, bodyBefore, snapshot.DecodeStats().BodyBytes, "native cut blocks should honor body-independent projection")
}
