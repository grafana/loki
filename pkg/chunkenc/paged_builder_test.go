package chunkenc

import (
	"bytes"
	"context"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func TestPagedBuilderNativeFramesSnapshotsAndRestore(t *testing.T) {
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		t.Run(codec.String(), func(t *testing.T) {
			builder, err := NewPagedBuilder(codec)
			require.NoError(t, err)
			first := pagedSyntheticEntries("", 1057, time.Unix(1000, 0), 0)
			require.NoError(t, builder.AddBlock(first))
			estimated := builder.CompressedSize()
			before, err := builder.Snapshot()
			require.NoError(t, err)
			require.Nil(t, before.data, "snapshot must not concatenate bodies")
			require.Equal(t, estimated, builder.CompressedSize(), "query snapshot must not change flush sizing")
			again, err := builder.Snapshot()
			require.NoError(t, err)
			require.Same(t, before, again)
			for i := range builder.sections {
				require.Same(t, &builder.sections[i].Data[0], &before.native[i].Data[0], "snapshot copies descriptors, not frames")
			}
			sealedFrames := len(builder.sections)
			second := pagedSyntheticEntries("", 300, time.Unix(1050, 0), 0)
			require.NoError(t, builder.AddBlock(second))
			after, err := builder.Snapshot()
			require.NoError(t, err)
			require.Equal(t, 1057, before.Size())
			require.Equal(t, 1357, after.Size())
			require.False(t, after.BlocksAreOrdered())
			require.Equal(t, 2, builder.BlockCount())
			require.Equal(t, 2, len(builder.BlockBounds()))
			require.Zero(t, after.DecodeStats().BodyBytes)
			for i := range before.native[:sealedFrames] {
				require.Equal(t, before.native[i].Data, after.native[i].Data, "old compressed frames changed on new cut")
			}
			wire, err := after.Bytes()
			require.NoError(t, err)
			wireAgain, err := after.Bytes()
			require.NoError(t, err)
			require.Equal(t, wire, wireAgain)
			require.Zero(t, after.DecodeStats().BodyBytes, "serialization must not decode logs")
			persisted, err := OpenPagedChunk(wire)
			require.NoError(t, err)
			require.False(t, persisted.BlocksAreOrdered())
			restored, err := RestorePagedBuilder(persisted)
			require.NoError(t, err)
			stats := persisted.DecodeStats()
			require.Positive(t, stats.DictionaryBytes)
			require.Zero(t, stats.BodyBytes)
			require.Positive(t, stats.CoreBytes)
			require.Positive(t, stats.MetadataBytes)
			restoreSnapshot, err := restored.Snapshot()
			require.NoError(t, err)
			restoredWire, err := restoreSnapshot.Bytes()
			require.NoError(t, err)
			require.Equal(t, wire, restoredWire, "native checkpoint restore must preserve wire identity")
			expected := append(append([]logproto.Entry(nil), first...), second...)
			sort.SliceStable(expected, func(i, j int) bool { return expected[i].Timestamp.Before(expected[j].Timestamp) })
			require.Equal(t, expected, pagedReadAll(t, persisted))
			require.Equal(t, first, pagedReadAll(t, before))
		})
	}
}

func TestPagedBuilderConcurrentSnapshotReaders(t *testing.T) {
	b, err := NewPagedBuilder(compression.Snappy)
	require.NoError(t, err)
	entries := pagedSyntheticEntries("", 1200, time.Unix(1000, 0), 0)
	require.NoError(t, b.AddBlock(entries))
	estimate := b.CompressedSize()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := b.Snapshot()
			if err != nil {
				errs <- err
				return
			}
			wire, err := c.Bytes()
			if err != nil {
				errs <- err
				return
			}
			var buf bytes.Buffer
			_, err = c.WriteTo(&buf)
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(wire, buf.Bytes()) {
				errs <- ErrInvalidChecksum
				return
			}
			a, z := c.Bounds()
			it, err := c.Iterator(context.Background(), a, z.Add(time.Nanosecond), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
			if err != nil {
				errs <- err
				return
			}
			n := 0
			for it.Next() {
				n++
			}
			err = it.Err()
			_ = it.Close()
			if err != nil {
				errs <- err
				return
			}
			if n != len(entries) {
				errs <- ErrInvalidSize
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, estimate, b.CompressedSize())
}

func TestPagedBuilderOverlapsPreservePhysicalDuplicates(t *testing.T) {
	b, err := NewPagedBuilder(compression.Snappy)
	require.NoError(t, err)
	a := []logproto.Entry{{Timestamp: time.Unix(100, 0), Line: "same"}, {Timestamp: time.Unix(102, 0), Line: "later"}}
	require.NoError(t, b.AddBlock(a))
	require.NoError(t, b.AddBlock(a[:1]))
	c, err := b.Snapshot()
	require.NoError(t, err)
	rows := pagedReadAll(t, c)
	require.Len(t, rows, 3)
	require.Equal(t, "same", rows[0].Line)
	require.Equal(t, "same", rows[1].Line)
	ex, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
	require.NoError(t, err)
	it := c.SampleIterator(context.Background(), time.Unix(100, 0), time.Unix(103, 0), ex.ForStream(labels.EmptyLabels()))
	n := 0
	for it.Next() {
		n++
	}
	require.NoError(t, it.Err())
	require.NoError(t, it.Close())
	require.Equal(t, 3, n)
}

func TestPagedBuilderPendingColumnsCrossCutsAndCheckpoint(t *testing.T) {
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		t.Run(codec.String(), func(t *testing.T) {
			uninterrupted, err := NewPagedBuilder(codec)
			require.NoError(t, err)
			entries := pagedSyntheticEntries("", 17*64, time.Unix(1000, 0), 0)
			var resumed *PagedBuilder
			for block := 0; block < 17; block++ {
				part := entries[block*64 : (block+1)*64]
				require.NoError(t, uninterrupted.AddBlock(part))
				if resumed != nil {
					require.NoError(t, resumed.AddBlock(part))
				}
				if block == 8 {
					snapshot, err := uninterrupted.Snapshot()
					require.NoError(t, err)
					require.Len(t, snapshot.pages, 1)
					require.Equal(t, 576, snapshot.pages[0].N)
					var checkpoint bytes.Buffer
					_, err = snapshot.WriteTo(&checkpoint)
					require.NoError(t, err)
					require.Nil(t, snapshot.data, "checkpoint must stream, not retain concatenated body copy")
					decoded, err := OpenPagedChunk(checkpoint.Bytes())
					require.NoError(t, err)
					resumed, err = RestorePagedBuilder(decoded)
					require.NoError(t, err)
					require.Zero(t, decoded.DecodeStats().BodyBytes)
					require.Equal(t, 576, resumed.pendingRows)
				}
			}
			a, err := uninterrupted.Snapshot()
			require.NoError(t, err)
			b, err := resumed.Snapshot()
			require.NoError(t, err)
			require.Len(t, a.pages, 2)
			require.Equal(t, 1024, a.pages[0].N)
			require.Equal(t, 64, a.pages[1].N)
			require.Equal(t, 17, uninterrupted.BlockCount())
			av, err := a.Bytes()
			require.NoError(t, err)
			bv, err := b.Bytes()
			require.NoError(t, err)
			require.Equal(t, av, bv, "checkpoint must preserve pending-page boundaries and identities")
			require.Zero(t, a.DecodeStats().BodyBytes)
			require.Zero(t, b.DecodeStats().BodyBytes)
			require.Equal(t, entries, pagedReadAll(t, a))
		})
	}
}

func TestPagedNativeMemChunkProjectionReads(t *testing.T) {
	c := NewMemChunk(ChunkFormatV5, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 128, 1<<20)
	entries := pagedSyntheticEntries("", 128, time.Unix(1000, 0), 0)
	for i := range entries {
		entries[i].Line = strings.Repeat("body ", 16)
		_, err := c.Append(&entries[i])
		require.NoError(t, err)
	}
	require.NotNil(t, c.paged)
	require.Positive(t, c.paged.BlockCount())
	require.Empty(t, c.blocks, "v5 cuts must never create v4 blocks")
	snapshot, err := c.paged.Snapshot()
	require.NoError(t, err)
	for _, query := range []struct {
		name    string
		version uint8
		body    bool
	}{{"v2-projected", util.SampleHashV2, false}, {"legacy", util.SampleHashLegacy, false}, {"v2-body", util.SampleHashV2, true}} {
		t.Run(query.name, func(t *testing.T) {
			before := snapshot.DecodeStats().BodyBytes
			ctx := ContextWithProjectionPlan(util.WithSampleHashVersion(context.Background(), query.version), ProjectionPlan{NeedMetadata: true, NeedBody: query.body})
			ex, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
			require.NoError(t, err)
			it := c.SampleIterator(ctx, entries[0].Timestamp, entries[len(entries)-1].Timestamp.Add(time.Nanosecond), ex.ForStream(labels.EmptyLabels()))
			n := 0
			for it.Next() {
				n++
			}
			require.NoError(t, it.Err())
			require.NoError(t, it.Close())
			require.Equal(t, len(entries), n)
			delta := snapshot.DecodeStats().BodyBytes - before
			if query.version == util.SampleHashV2 && !query.body {
				require.Zero(t, delta)
			} else {
				require.Positive(t, delta)
			}
		})
	}
}
