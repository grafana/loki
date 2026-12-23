package chunkenc

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestReencodeV4AsV5Stats(t *testing.T) {
	for _, tc := range []struct {
		name      string
		blocks    [][]int64
		pairs     uint64
		ties      uint64
		different bool
	}{
		{"regular-overlapping-blocks", [][]int64{{1, 2, 3}, {1, 2, 3}}, 4, 0, false},
		{"irregular", [][]int64{{1, 2, 4}}, 2, 0, true},
		{"ties", [][]int64{{1, 1, 2}}, 2, 1, true},
		{"all-tied", [][]int64{{1, 1, 1}}, 2, 2, false},
		{"singletons", [][]int64{{1}, {2}}, 0, 0, false},
		{"extreme-delta", [][]int64{{math.MinInt64, math.MaxInt64}, {math.MinInt64, math.MaxInt64}}, 2, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var blocks [][]logproto.Entry
			var count uint64
			for _, timestamps := range tc.blocks {
				var rows []logproto.Entry
				for _, ts := range timestamps {
					rows = append(rows, logproto.Entry{Timestamp: time.Unix(0, ts), Line: "abc", StructuredMetadata: []logproto.LabelAdapter{{Name: "n", Value: "世界"}, {Name: "n", Value: "世界"}}})
					count++
				}
				blocks = append(blocks, rows)
			}
			source, _ := transcodeV4Fixture(t, compression.Snappy, blocks)
			withStats, stats, err := ReencodeV4AsV5WithStats(context.Background(), source)
			require.NoError(t, err)
			require.Equal(t, count, stats.Entries)
			require.Equal(t, count*3, stats.LineBytes)
			require.Equal(t, count*14, stats.MetadataBytes, "expanded UTF-8 bytes count every occurrence, not dictionary entries")
			require.Equal(t, tc.pairs, stats.TimestampPairs)
			require.Equal(t, tc.ties, stats.TimestampTies)
			require.Equal(t, tc.different, stats.DifferentTimestampDeltas)
			plain, err := ReencodeV4AsV5(context.Background(), source)
			require.NoError(t, err)
			want, err := plain.Bytes()
			require.NoError(t, err)
			got, err := withStats.Bytes()
			require.NoError(t, err)
			require.Equal(t, want, got, "telemetry must not change the stored representation")
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, stats, err := ReencodeV4AsV5WithStats(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, V4ToV5Stats{}, stats)
}

func TestPagedLogicalSizeMatchesV4Accounting(t *testing.T) {
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		for _, withMetadata := range []bool{false, true} {
			t.Run(codec.String()+"/metadata="+map[bool]string{false: "false", true: "true"}[withMetadata], func(t *testing.T) {
				v4 := NewMemChunk(ChunkFormatV4, codec, UnorderedWithStructuredMetadataHeadBlockFmt, 256, 1<<20)
				native := NewMemChunk(ChunkFormatV5, codec, UnorderedWithStructuredMetadataHeadBlockFmt, 256, 1<<20)
				// Calculate the existing index convention from input rows, independently
				// of either encoder: body bytes + 8 per metadata pair + distinct strings.
				want := 0
				symbols := map[string]struct{}{}
				for row := 0; row < 20; row++ {
					e := logproto.Entry{Timestamp: time.Unix(1, int64(row)), Line: strings.Repeat("x", 513+row)}
					if withMetadata {
						e.StructuredMetadata = []logproto.LabelAdapter{{Name: "shared", Value: "shared"}, {Name: "unicode", Value: "世界"}}
					}
					want += len(e.Line) + 8*len(e.StructuredMetadata)
					for _, pair := range e.StructuredMetadata {
						symbols[pair.Name] = struct{}{}
						symbols[pair.Value] = struct{}{}
					}
					_, err := v4.Append(&e)
					require.NoError(t, err)
					_, err = native.Append(&e)
					require.NoError(t, err)
				}
				for symbol := range symbols {
					want += len(symbol)
				}
				require.Equal(t, want, v4.UncompressedSize())
				require.Equal(t, want, native.UncompressedSize())
				require.NoError(t, v4.Close())
				require.NoError(t, native.Close())
				v4Wire, err := v4.Bytes()
				require.NoError(t, err)
				decoded, err := NewByteChunk(v4Wire, 256, 1<<20)
				require.NoError(t, err)
				shadow, err := ReencodeV4AsV5(context.Background(), decoded)
				require.NoError(t, err)
				for _, c := range []Chunk{decoded, native, shadow} {
					require.Equal(t, want, c.UncompressedSize())
					wire, err := c.Bytes()
					require.NoError(t, err)
					facade := &Facade{}
					require.NoError(t, facade.UnmarshalFromBuf(wire))
					require.Equal(t, want, facade.UncompressedSize())
					require.NotEqual(t, len(wire), facade.UncompressedSize(), "compressed bytes must not replace logical index size")
				}
			})
		}
	}
}
