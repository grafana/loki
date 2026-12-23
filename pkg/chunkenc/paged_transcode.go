package chunkenc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"time"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// ReencodeV4AsV5 converts a private, immutable decoded v4 chunk to v5. The caller
// must not pass a resident chunk shared with ingestion or queries. Each closed
// source block is decoded and handed to the paged builder separately; no query
// pipeline, timestamp filtering, name normalization or deduplication is applied.
// Conversion deliberately ignores the ingestion target size: v5 can be larger
// than v4, but every source row must remain in the same shadow chunk. AddBlock
// seals internal frames/pages only; it never rotates to another chunk.
// Compression frames cannot be interrupted, but cancellation is checked between
// frames and while decoding records. The returned chunk owns its encoded frames.
func ReencodeV4AsV5(ctx context.Context, c Chunk) (*PagedChunk, error) {
	return reencodeV4AsV5(ctx, c, nil)
}

// V4ToV5Stats describes the source rows visited during conversion. MetadataBytes
// counts expanded names/values per occurrence, not TSDB's dictionary/reference
// accounting. Timestamp deltas are compared only within source body blocks.
type V4ToV5Stats struct {
	Entries                  uint64
	LineBytes                uint64
	MetadataBytes            uint64
	TimestampPairs           uint64
	TimestampTies            uint64
	DifferentTimestampDeltas bool
	firstDelta               uint64
}

// ReencodeV4AsV5WithStats collects source characteristics during the existing
// decode pass, without retaining rows or performing another decompression pass.
// Statistics are returned only for a successful conversion.
func ReencodeV4AsV5WithStats(ctx context.Context, c Chunk) (*PagedChunk, V4ToV5Stats, error) {
	var stats V4ToV5Stats
	converted, err := reencodeV4AsV5(ctx, c, &stats)
	if err != nil {
		return nil, V4ToV5Stats{}, err
	}
	return converted, stats, nil
}

func reencodeV4AsV5(ctx context.Context, c Chunk, stats *V4ToV5Stats) (*PagedChunk, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source, ok := c.(*MemChunk)
	if !ok || source == nil || source.format != ChunkFormatV4 {
		return nil, fmt.Errorf("v4 to v5 conversion requires a decoded v4 MemChunk")
	}
	if source.head == nil || !source.head.IsEmpty() {
		return nil, fmt.Errorf("v4 to v5 conversion requires an empty, closed head")
	}
	if source.symbolizer == nil || len(source.blocks) == 0 {
		return nil, fmt.Errorf("v4 to v5 conversion requires nonempty closed blocks and a symbol table")
	}
	builder, err := NewPagedBuilder(source.encoding)
	if err != nil {
		return nil, err
	}
	reader := bufio.NewReader(nil)
	for i, block := range source.blocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := transcodeV4Block(ctx, source, block, reader, builder, stats); err != nil {
			return nil, fmt.Errorf("convert v4 block %d: %w", i, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result, err := builder.Snapshot()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func transcodeV4Block(ctx context.Context, source *MemChunk, block block, reader *bufio.Reader, builder *PagedBuilder, stats *V4ToV5Stats) error {
	if block.numEntries <= 0 || block.mint > block.maxt {
		return fmt.Errorf("invalid block entry count or bounds")
	}
	pool := compression.GetReaderPool(source.encoding)
	decompressor, err := pool.GetReader(bytes.NewReader(block.b))
	if err != nil {
		return err
	}
	reader.Reset(decompressor)
	defer func() {
		reader.Reset(nil)
		pool.PutReader(decompressor)
	}()
	var scratch []byte
	defer func() {
		if scratch != nil {
			BytesBufferPool.Put(scratch)
		}
	}()
	entries := make([]logproto.Entry, 0, min(block.numEntries, 1024))
	var previous int64
	for row := 0; row < block.numEntries; row++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		ts, err := binary.ReadVarint(reader)
		if err != nil {
			return fmt.Errorf("row %d timestamp: %w", row, err)
		}
		if (row == 0 && ts != block.mint) || (row > 0 && ts < previous) || ts > block.maxt {
			return fmt.Errorf("row %d timestamp outside sorted block bounds", row)
		}
		if stats != nil && row > 0 {
			// Unsigned subtraction represents even MinInt64 -> MaxInt64 exactly.
			delta := uint64(ts) - uint64(previous)
			if stats.TimestampPairs == 0 {
				stats.firstDelta = delta
			} else if delta != stats.firstDelta {
				stats.DifferentTimestampDeltas = true
			}
			stats.TimestampPairs++
			if delta == 0 {
				stats.TimestampTies++
			}
		}
		previous = ts
		length, err := binary.ReadUvarint(reader)
		if err != nil {
			return fmt.Errorf("row %d line length: %w", row, err)
		}
		if length >= maxLineLength {
			return ErrInvalidSize
		}
		if int(length) > cap(scratch) {
			if scratch != nil {
				BytesBufferPool.Put(scratch)
			}
			scratch = BytesBufferPool.Get(int(length)).([]byte)
		}
		scratch = scratch[:int(length)]
		if _, err := io.ReadFull(reader, scratch); err != nil {
			return fmt.Errorf("row %d line: %w", row, err)
		}
		entry := logproto.Entry{Timestamp: time.Unix(0, ts), Line: string(scratch)}
		if stats != nil {
			stats.Entries++
			stats.LineBytes += length
		}
		sectionLength, err := binary.ReadUvarint(reader)
		if err != nil {
			return fmt.Errorf("row %d metadata length: %w", row, err)
		}
		section := v4TranscodeSection{reader: reader, remaining: sectionLength}
		count, err := binary.ReadUvarint(&section)
		if err != nil {
			return fmt.Errorf("row %d metadata count: %w", row, err)
		}
		if count > section.remaining/2 {
			return fmt.Errorf("row %d metadata count exceeds section length", row)
		}
		for pair := uint64(0); pair < count; pair++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			name, err := binary.ReadUvarint(&section)
			if err != nil {
				return fmt.Errorf("row %d metadata name: %w", row, err)
			}
			value, err := binary.ReadUvarint(&section)
			if err != nil {
				return fmt.Errorf("row %d metadata value: %w", row, err)
			}
			if name >= uint64(len(source.symbolizer.labels)) || value >= uint64(len(source.symbolizer.labels)) {
				return fmt.Errorf("row %d invalid metadata symbol", row)
			}
			entry.StructuredMetadata = append(entry.StructuredMetadata, logproto.LabelAdapter{
				Name: source.symbolizer.labels[name], Value: source.symbolizer.labels[value],
			})
			if stats != nil {
				stats.MetadataBytes += uint64(len(source.symbolizer.labels[name])) + uint64(len(source.symbolizer.labels[value]))
			}
		}
		if section.remaining != 0 {
			return fmt.Errorf("row %d trailing metadata bytes", row)
		}
		entries = append(entries, entry)
	}
	if previous != block.maxt {
		return fmt.Errorf("last timestamp differs from block maximum")
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		if err == nil {
			return fmt.Errorf("trailing block data")
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// AddBlock preserves physical occurrences, unlike appending to a deduplicating
	// head. Only this block's uncompressed entries are live during the call.
	return builder.AddBlock(entries)
}

type v4TranscodeSection struct {
	reader    io.ByteReader
	remaining uint64
}

func (s *v4TranscodeSection) ReadByte() (byte, error) {
	if s.remaining == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	b, err := s.reader.ReadByte()
	if err == nil {
		s.remaining--
	}
	return b, err
}
