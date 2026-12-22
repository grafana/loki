package chunkenc

import (
	"context"
	"encoding/binary"
	"hash/crc32"
	"testing"
	"time"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	storagechunk "github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func pagedTestEntries(n int) []logproto.Entry {
	out := make([]logproto.Entry, n)
	for i := range out {
		out[i] = logproto.Entry{Timestamp: time.Unix(100, int64(i/2)), Line: "line", StructuredMetadata: []logproto.LabelAdapter{{Name: "region", Value: "east"}}}
	}
	return out
}
func pagedReadAll(t *testing.T, c Chunk) []logproto.Entry {
	t.Helper()
	a, b := c.Bounds()
	it, err := c.Iterator(context.Background(), a, b.Add(time.Nanosecond), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
	require.NoError(t, err)
	var rows []logproto.Entry
	for it.Next() {
		e := it.At()
		e.StructuredMetadata = append([]logproto.LabelAdapter(nil), e.StructuredMetadata...)
		rows = append(rows, e)
	}
	require.NoError(t, it.Err())
	require.NoError(t, it.Close())
	return rows
}
func TestPagedFacadeLegacyAndV5(t *testing.T) {
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		t.Run(codec.String(), func(t *testing.T) {
			entries := pagedTestEntries(1057)
			c, err := BuildPagedChunk(entries, []int{377, 680}, codec)
			require.NoError(t, err)
			encoded, err := c.Bytes()
			require.NoError(t, err)
			require.True(t, IsPagedChunk(encoded))
			require.Equal(t, ChunkFormatV5, encoded[4])
			var facade Facade
			require.NoError(t, facade.UnmarshalFromBuf(encoded))
			require.Equal(t, entries, pagedReadAll(t, facade.LokiChunk()))
			legacy := NewMemChunk(ChunkFormatV4, codec, UnorderedWithStructuredMetadataHeadBlockFmt, 256<<10, 1<<20)
			for _, entry := range entries {
				_, err := legacy.Append(&entry)
				require.NoError(t, err)
			}
			require.NoError(t, legacy.Close())
			old, err := legacy.Bytes()
			require.NoError(t, err)
			require.NoError(t, facade.UnmarshalFromBuf(old))
			require.IsType(t, &MemChunk{}, facade.LokiChunk())
			require.Equal(t, pagedReadAll(t, legacy), pagedReadAll(t, facade.LokiChunk()))
		})
	}
}
func TestPagedRewriteDeletion(t *testing.T) {
	entries := pagedTestEntries(10)
	entries[0].StructuredMetadata = []logproto.LabelAdapter{{Name: "secret", Value: "delete-only-value"}}
	c, err := BuildPagedChunk(entries, []int{4, 6}, compression.Snappy)
	require.NoError(t, err)
	rewritten, err := c.Rewrite(func(ts time.Time, _ string, _ labels.Labels) bool { return ts == entries[0].Timestamp })
	require.NoError(t, err)
	require.Equal(t, entries[2:], pagedReadAll(t, rewritten))
	dict, err := rewritten.(*PagedChunk).dictionary()
	require.NoError(t, err)
	require.NotContains(t, dict, "delete-only-value")
	require.NotContains(t, dict, "secret")
	_, err = c.Rewrite(func(time.Time, string, labels.Labels) bool { return true })
	require.ErrorIs(t, err, storagechunk.ErrRewriteNoDataLeft)
	clone, err := c.Rewrite(nil)
	require.NoError(t, err)
	require.Equal(t, pagedReadAll(t, c), pagedReadAll(t, clone))
}
func TestPagedRejectsMalformedBuffers(t *testing.T) {
	c, err := BuildPagedChunk(pagedTestEntries(8), []int{3, 5}, compression.Snappy)
	require.NoError(t, err)
	encoded, _ := c.Bytes()
	for i := 0; i < len(encoded); i++ {
		_, err := OpenPagedChunk(encoded[:i])
		require.Error(t, err, "prefix %d", i)
	}
	bad := append([]byte(nil), encoded...)
	bad[c.sections[0].Offset] ^= 1
	_, err = OpenPagedChunk(bad)
	require.ErrorIs(t, err, ErrInvalidChecksum)
	bad = append([]byte(nil), encoded...)
	bad[5] = 1
	_, err = OpenPagedChunk(bad)
	require.Error(t, err)
	bad = append([]byte(nil), encoded...)
	binary.LittleEndian.PutUint64(bad[9:17], ^uint64(0))
	_, err = OpenPagedChunk(bad)
	require.Error(t, err)
	// A checksum-valid directory mutation must still fail structural validation.
	bad = append([]byte(nil), encoded...)
	off := int(binary.LittleEndian.Uint64(bad[9:17]))
	bad[off] = 0
	binary.LittleEndian.PutUint32(bad[len(bad)-4:], crc32.Checksum(bad[off:len(bad)-4], pcCRC))
	_, err = OpenPagedChunk(bad)
	require.Error(t, err)
}
func TestPagedRangeRetainsOrdinaryBlockContract(t *testing.T) {
	entries := pagedTestEntries(1057)
	c, err := BuildPagedChunk(entries, []int{377, 680}, compression.Snappy)
	require.NoError(t, err)
	from, to := entries[1048].Timestamp, entries[1050].Timestamp
	it, err := c.Iterator(context.Background(), from, to, logproto.BACKWARD, log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
	require.NoError(t, err)
	n := 0
	for it.Next() {
		require.True(t, !it.At().Timestamp.Before(from) && it.At().Timestamp.Before(to))
		n++
	}
	require.NoError(t, it.Err())
	require.NoError(t, it.Close())
	require.Equal(t, 2, n)
	for _, b := range c.Blocks(from, to) {
		it := b.Iterator(context.Background(), log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
		n := 0
		for it.Next() {
			n++
		}
		require.NoError(t, it.Err())
		require.NoError(t, it.Close())
		require.Equal(t, b.Entries(), n)
	}
}

func pagedSyntheticEntries(_ string, n int, base time.Time, _ int) []logproto.Entry {
	entries := pagedTestEntries(n)
	for i := range entries {
		entries[i].Timestamp = base.Add(time.Duration(i) * 100 * time.Millisecond)
	}
	return entries
}
func TestPagedSampleIdentityVersions(t *testing.T) {
	for _, version := range []uint8{util.SampleHashLegacy, util.SampleHashV2} {
		entries := pagedTestEntries(12)
		c, err := BuildPagedChunk(entries, []int{12}, compression.Snappy)
		require.NoError(t, err)
		ctx := ContextWithProjectionPlan(util.WithSampleHashVersion(context.Background(), version), ProjectionPlan{NeedMetadata: true, NeedLength: true})
		ex, err := log.NewLineSampleExtractor(log.BytesExtractor, nil, nil, false, false)
		require.NoError(t, err)
		a, b := c.Bounds()
		it := c.SampleIterator(ctx, a, b.Add(time.Nanosecond), ex.ForStream(labels.FromStrings("job", "test")))
		hash := util.NewSampleHasher(ctx)
		n := 0
		for it.Next() {
			require.Equal(t, float64(len(entries[n].Line)), it.At().Value)
			require.Equal(t, hash.Hash(it.Labels(), []byte(entries[n].Line)), it.At().Hash)
			n++
		}
		require.NoError(t, it.Err())
		require.NoError(t, it.Close())
		require.Len(t, entries, n)
		if version == util.SampleHashV2 {
			require.Zero(t, c.DecodeStats().BodyBytes)
		} else {
			require.Positive(t, c.DecodeStats().BodyBytes)
		}
	}
}

func TestPagedRewritePreservesOriginalMetadataOccurrences(t *testing.T) {
	entries := pagedTestEntries(4)
	for i := range entries {
		entries[i].StructuredMetadata = []logproto.LabelAdapter{{Name: "a.b", Value: "dot"}, {Name: "a_b", Value: "underscore"}, {Name: "dup", Value: "first"}, {Name: "dup", Value: "second"}, {Name: "empty", Value: ""}, {Name: "q", Value: "1"}, {Name: "r", Value: "2"}, {Name: "s", Value: "3"}, {Name: "t", Value: "4"}}
	}
	c, err := BuildPagedChunk(entries, []int{4}, compression.Snappy)
	require.NoError(t, err)
	out, err := c.Rewrite(nil)
	require.NoError(t, err)
	r := pcNewRaw(context.Background(), pcBlock{c: out.(*PagedChunk), page: 0}, ProjectionPlan{NeedBody: true, NeedMetadata: true})
	r.retainMetadata = true
	n := 0
	for r.Next() {
		require.Equal(t, []logproto.LabelAdapter(entries[n].StructuredMetadata), r.originalMetadata)
		n++
	}
	require.NoError(t, r.err)
	require.NoError(t, r.Close())
	require.Equal(t, len(entries), n)
}
