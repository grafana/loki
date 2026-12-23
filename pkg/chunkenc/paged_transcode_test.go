package chunkenc

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// Encode raw v4 records directly: a head or query iterator would normalize,
// deduplicate or filter some of the edge cases this conversion must preserve.
func transcodeV4Fixture(t *testing.T, codec compression.Codec, blocks [][]logproto.Entry) (*MemChunk, []byte) {
	t.Helper()
	c := NewMemChunk(ChunkFormatV4, codec, UnorderedWithStructuredMetadataHeadBlockFmt, 256<<10, 1<<20)
	for _, rows := range blocks {
		var raw []byte
		for _, row := range rows {
			raw = binary.AppendVarint(raw, row.Timestamp.UnixNano())
			raw = binary.AppendUvarint(raw, uint64(len(row.Line)))
			raw = append(raw, row.Line...)
			metadata := binary.AppendUvarint(nil, uint64(len(row.StructuredMetadata)))
			for _, pair := range row.StructuredMetadata {
				metadata = binary.AppendUvarint(metadata, uint64(c.symbolizer.add(pair.Name)))
				metadata = binary.AppendUvarint(metadata, uint64(c.symbolizer.add(pair.Value)))
			}
			raw = binary.AppendUvarint(raw, uint64(len(metadata)))
			raw = append(raw, metadata...)
		}
		encoded, err := pcCompress(codec, raw)
		require.NoError(t, err)
		c.blocks = append(c.blocks, block{b: encoded, numEntries: len(rows), mint: rows[0].Timestamp.UnixNano(), maxt: rows[len(rows)-1].Timestamp.UnixNano(), uncompressedSize: len(raw)})
		c.cutBlockSize += len(encoded)
	}
	wire, err := c.Bytes()
	require.NoError(t, err)
	decoded, err := NewByteChunk(wire, 256<<10, 1<<20)
	require.NoError(t, err)
	return decoded, wire
}

func TestReencodeV4AsV5PreservesRawOccurrences(t *testing.T) {
	entry := func(ts int64, line string, metadata ...logproto.LabelAdapter) logproto.Entry {
		return logproto.Entry{Timestamp: time.Unix(0, ts), Line: line, StructuredMetadata: metadata}
	}
	metadata := []logproto.LabelAdapter{{Name: "z", Value: ""}, {Name: "raw.name", Value: "first"}, {Name: "raw.name", Value: "second"}, {Name: "raw_name", Value: "collision"}, {Name: "a", Value: "世界"}}
	duplicate := entry(10, "same", metadata...)
	blocks := [][]logproto.Entry{
		{entry(math.MinInt64, ""), entry(-1, "negative"), entry(0, "zero"), entry(math.MaxInt64, "last")},
		{entry(5, "before"), duplicate, duplicate},
		{duplicate, entry(10, "same", logproto.LabelAdapter{Name: "raw.name", Value: "different"}), entry(11, "after")},
	}
	var expected []logproto.Entry
	for _, rows := range blocks {
		expected = append(expected, rows...)
	}
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		t.Run(codec.String(), func(t *testing.T) {
			source, sourceWire := transcodeV4Fixture(t, codec, blocks)
			before := append([]byte(nil), sourceWire...)
			converted, err := ReencodeV4AsV5(context.Background(), source)
			require.NoError(t, err)
			require.Equal(t, codec, converted.Encoding())
			require.Equal(t, len(expected), converted.Size())
			require.False(t, converted.BlocksAreOrdered())
			bodyFrames := 0
			for _, section := range converted.sections {
				if section.Kind == pcBody {
					bodyFrames++
				}
			}
			require.Equal(t, len(blocks), bodyFrames)
			require.Empty(t, source.symbolizer.normalizedNames, "conversion must not invoke name normalization")
			require.Equal(t, before, sourceWire)
			wire, err := converted.Bytes()
			require.NoError(t, err)
			again, err := ReencodeV4AsV5(context.Background(), source)
			require.NoError(t, err)
			againWire, err := again.Bytes()
			require.NoError(t, err)
			require.Equal(t, wire, againWire)
			lo, hi := converted.Bounds()
			require.Equal(t, int64(math.MinInt64), lo.UnixNano())
			require.Equal(t, int64(math.MaxInt64), hi.UnixNano())
			// Destroy the private source and reuse decompression/line scratch pools.
			clear(sourceWire)
			for i := range source.symbolizer.labels {
				source.symbolizer.labels[i] = "changed"
			}
			other, _ := transcodeV4Fixture(t, codec, [][]logproto.Entry{{entry(1, strings.Repeat("overwrite", 4096))}})
			_, err = ReencodeV4AsV5(context.Background(), other)
			require.NoError(t, err)
			for _, result := range []*PagedChunk{converted, again} {
				rows, err := result.rawEntries()
				require.NoError(t, err)
				require.Equal(t, expected, rows)
			}
			reopened, err := OpenPagedChunk(wire)
			require.NoError(t, err)
			rows, err := reopened.rawEntries()
			require.NoError(t, err)
			require.Equal(t, expected, rows)
		})
	}
}

func TestReencodeV4AsV5OrdinaryWriterAndManyBlocks(t *testing.T) {
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		t.Run(codec.String(), func(t *testing.T) {
			c := NewMemChunk(ChunkFormatV4, codec, UnorderedWithStructuredMetadataHeadBlockFmt, 256<<10, 0)
			var expected []logproto.Entry
			for block := 0; block < 40; block++ {
				for row := 0; row < 64; row++ {
					entry := logproto.Entry{Timestamp: time.Unix(1, int64(block*64+row)), Line: strings.Repeat("log body ", 512), StructuredMetadata: []logproto.LabelAdapter{{Name: "raw.name", Value: "value"}}}
					_, err := c.Append(&entry)
					require.NoError(t, err)
					expected = append(expected, entry)
				}
				require.NoError(t, c.cut())
			}
			require.NoError(t, c.Close())
			wire, err := c.Bytes()
			require.NoError(t, err)
			decoded, err := NewByteChunk(wire, 256<<10, 0)
			require.NoError(t, err)
			converted, err := ReencodeV4AsV5(context.Background(), decoded)
			require.NoError(t, err)
			actual, err := converted.rawEntries()
			require.NoError(t, err)
			require.Equal(t, expected, actual)
			require.Empty(t, decoded.symbolizer.normalizedNames)
		})
	}
}

func TestReencodeV4AsV5ExceedsSourceTargetWithoutCutting(t *testing.T) {
	// Short distinct bodies make v5's per-row identity column significant. The
	// source fits the target, while its converted v5 representation exceeds it.
	blocks := make([][]logproto.Entry, 4)
	var expected []logproto.Entry
	for block := range blocks {
		for row := 0; row < 128; row++ {
			n := block*128 + row
			entry := logproto.Entry{Timestamp: time.Unix(1, int64(n)), Line: fmt.Sprintf("line-%04d", n)}
			blocks[block] = append(blocks[block], entry)
			expected = append(expected, entry)
		}
	}
	for _, codec := range []compression.Codec{compression.Snappy, compression.Zstd} {
		t.Run(codec.String(), func(t *testing.T) {
			_, sourceWire := transcodeV4Fixture(t, codec, blocks)
			targetSize := len(sourceWire) + 1
			source, err := NewByteChunk(sourceWire, 256<<10, targetSize)
			require.NoError(t, err)
			converted, err := ReencodeV4AsV5(context.Background(), source)
			require.NoError(t, err)
			wire, err := converted.Bytes()
			require.NoError(t, err)
			require.Greater(t, len(wire), targetSize, "fixture must exercise v5 expansion past the source target")
			reopened, err := OpenPagedChunk(wire)
			require.NoError(t, err)
			actual, err := reopened.rawEntries()
			require.NoError(t, err)
			require.Equal(t, expected, actual, "all rows, including the final block, must survive in one v5 chunk")
			bodyFrames := 0
			for _, section := range reopened.sections {
				if section.Kind == pcBody {
					bodyFrames++
				}
			}
			require.Equal(t, len(blocks), bodyFrames)
			t.Logf("v4=%d bytes, target=%d bytes, v5=%d bytes; retained all %d entries", len(sourceWire), targetSize, len(wire), len(actual))
		})
	}
}

type transcodeCancelContext struct {
	context.Context
	cancel context.CancelFunc
	calls  atomic.Int32
}

func (c *transcodeCancelContext) Err() error {
	if c.calls.Add(1) == 4 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestReencodeV4AsV5RejectsInputAndCancellation(t *testing.T) {
	rows := [][]logproto.Entry{{{Timestamp: time.Unix(1, 0), Line: "first"}, {Timestamp: time.Unix(2, 0), Line: "second"}}}
	source, _ := transcodeV4Fixture(t, compression.Snappy, rows)
	var nilMem *MemChunk
	for _, input := range []Chunk{nil, nilMem, NewMemChunk(ChunkFormatV3, compression.Snappy, UnorderedHeadBlockFmt, 256<<10, 0), NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 256<<10, 0)} {
		_, err := ReencodeV4AsV5(context.Background(), input)
		require.Error(t, err)
	}
	open := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 256<<10, 0)
	_, err := open.Append(&rows[0][0])
	require.NoError(t, err)
	_, err = ReencodeV4AsV5(context.Background(), open)
	require.ErrorContains(t, err, "closed head")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ReencodeV4AsV5(ctx, source)
	require.ErrorIs(t, err, context.Canceled)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	_, err = ReencodeV4AsV5(&transcodeCancelContext{Context: ctx, cancel: cancel}, source)
	require.ErrorIs(t, err, context.Canceled)
	// The canceled decode returned its pooled resources and did not mutate input.
	converted, err := ReencodeV4AsV5(context.Background(), source)
	require.NoError(t, err)
	actual, err := converted.rawEntries()
	require.NoError(t, err)
	require.Equal(t, rows[0], actual)
}

func TestReencodeV4AsV5RejectsMalformedBlocks(t *testing.T) {
	for name, mutate := range map[string]func(*MemChunk){
		"too-few-rows":    func(c *MemChunk) { c.blocks[0].numEntries-- },
		"too-many-rows":   func(c *MemChunk) { c.blocks[0].numEntries++ },
		"wrong-minimum":   func(c *MemChunk) { c.blocks[0].mint-- },
		"wrong-maximum":   func(c *MemChunk) { c.blocks[0].maxt++ },
		"bad-compression": func(c *MemChunk) { c.blocks[0].b = []byte{1, 2, 3} },
		"missing-symbol":  func(c *MemChunk) { c.symbolizer.labels = nil },
	} {
		t.Run(name, func(t *testing.T) {
			source, _ := transcodeV4Fixture(t, compression.Snappy, [][]logproto.Entry{{
				{Timestamp: time.Unix(1, 0), Line: "one", StructuredMetadata: []logproto.LabelAdapter{{Name: "a", Value: "b"}}},
				{Timestamp: time.Unix(2, 0), Line: "two"},
			}})
			mutate(source)
			result, err := ReencodeV4AsV5(context.Background(), source)
			require.Error(t, err)
			require.Nil(t, result)
		})
	}
}

func TestReencodeV4AsV5MalformedRecordFraming(t *testing.T) {
	// One timestamp-zero, empty-line row, followed by its metadata section.
	prefix := []byte{0, 0}
	for name, raw := range map[string][]byte{
		"empty-metadata-section":   append(append([]byte(nil), prefix...), 0),
		"metadata-count-too-large": append(append([]byte(nil), prefix...), 1, 1),
		"trailing-metadata":        append(append([]byte(nil), prefix...), 2, 0, 0),
		"truncated-symbol":         append(append([]byte(nil), prefix...), 3, 1, 0),
		"overflow-timestamp":       {255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 1},
		"oversized-line":           binary.AppendUvarint([]byte{0}, maxLineLength),
		"truncated-line":           {0, 5, 'a'},
	} {
		t.Run(name, func(t *testing.T) {
			source, _ := transcodeV4Fixture(t, compression.Snappy, [][]logproto.Entry{{{Timestamp: time.Unix(0, 0)}}})
			encoded, err := pcCompress(compression.Snappy, raw)
			require.NoError(t, err)
			source.blocks[0].b = encoded
			result, err := ReencodeV4AsV5(context.Background(), source)
			require.Error(t, err)
			require.Nil(t, result)
		})
	}
}

func TestReencodeV4AsV5ConcurrentPrivateInputs(t *testing.T) {
	for i := 0; i < 4; i++ {
		t.Run(string(rune('a'+i)), func(t *testing.T) {
			t.Parallel()
			rows := pagedTestEntries(1057)
			source, _ := transcodeV4Fixture(t, compression.Zstd, [][]logproto.Entry{rows[:37], rows[37:]})
			converted, err := ReencodeV4AsV5(context.Background(), source)
			require.NoError(t, err)
			actual, err := converted.rawEntries()
			require.NoError(t, err)
			require.Equal(t, rows, actual)
		})
	}
}
