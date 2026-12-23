package storage

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/util"
)

type rangeTrackingChunk struct {
	chunkenc.Chunk
	full, ranged int
}

func (c *rangeTrackingChunk) Blocks(from, through time.Time) []chunkenc.Block {
	blocks := c.Chunk.Blocks(from, through)
	for i := range blocks {
		blocks[i] = rangeTrackingBlock{Block: blocks[i], owner: c}
	}
	return blocks
}

type rangeTrackingBlock struct {
	chunkenc.Block
	owner *rangeTrackingChunk
}

func (b rangeTrackingBlock) Iterator(ctx context.Context, p log.StreamPipeline) iter.EntryIterator {
	b.owner.full++
	return b.Block.Iterator(ctx, p)
}
func (b rangeTrackingBlock) IteratorForRange(ctx context.Context, from, through time.Time, p log.StreamPipeline) iter.EntryIterator {
	b.owner.ranged++
	return iter.NewTimeRangedIterator(b.Block.Iterator(ctx, p), from, through)
}
func (b rangeTrackingBlock) SampleIterator(ctx context.Context, ex log.StreamSampleExtractor) iter.SampleIterator {
	b.owner.full++
	return b.Block.SampleIterator(ctx, ex)
}
func (b rangeTrackingBlock) SampleIteratorForRange(ctx context.Context, from, through time.Time, ex log.StreamSampleExtractor) iter.SampleIterator {
	b.owner.ranged++
	return iter.NewTimeRangedSampleIterator(b.Block.SampleIterator(ctx, ex), from.UnixNano(), through.UnixNano())
}

func TestLazyChunkRangeAwareCache(t *testing.T) {
	for _, samples := range []bool{false, true} {
		for _, cached := range []bool{false, true} {
			t.Run(map[bool]string{false: "logs", true: "samples"}[samples]+"/"+map[bool]string{false: "uncached", true: "cached"}[cached], func(t *testing.T) {
				c := newLazyChunk(chunkenc.ChunkFormatV4, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, mkStream("a", 0, 1, 2, 3))
				tracked := &rangeTrackingChunk{Chunk: c.Chunk.Data.(*chunkenc.Facade).LokiChunk()}
				c.Chunk.Data = chunkenc.NewFacade(tracked, 0, 0)
				var next *LazyChunk
				if cached {
					next = newLazyChunk(chunkenc.ChunkFormatV4, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, mkStream("a", 1, 4))
				}
				ex, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
				require.NoError(t, err)
				streamLabels := labels.FromStrings("foo", "a")
				for batch := 0; batch < 2; batch++ {
					lo, hi := time.Unix(0, int64(batch*2)*int64(time.Millisecond)), time.Unix(0, int64(batch*2+2)*int64(time.Millisecond))
					var timestamps []int64
					if samples {
						it, err := c.SampleIterator(context.Background(), lo, hi, next, ex.ForStream(streamLabels), iter.HintTimeRanges{})
						require.NoError(t, err)
						for it.Next() {
							timestamps = append(timestamps, it.At().Timestamp/int64(time.Millisecond))
						}
						require.NoError(t, it.Err())
						require.NoError(t, it.Close())
					} else {
						it, err := c.Iterator(context.Background(), lo, hi, logproto.FORWARD, log.NewNoopPipeline().ForStream(streamLabels), next, iter.HintTimeRanges{})
						require.NoError(t, err)
						for it.Next() {
							timestamps = append(timestamps, it.At().Timestamp.UnixNano()/int64(time.Millisecond))
						}
						require.NoError(t, it.Err())
						require.NoError(t, it.Close())
					}
					require.Equal(t, []int64{int64(batch * 2), int64(batch*2 + 1)}, timestamps)
					next = nil
				}
				if cached {
					require.Equal(t, 1, tracked.full)
					require.Zero(t, tracked.ranged)
				} else {
					require.Zero(t, tracked.full)
					require.Equal(t, 2, tracked.ranged)
				}
			})
		}
	}
}

func TestLazyChunkOverlappingPagesPreserveOccurrences(t *testing.T) {
	for _, direction := range []logproto.Direction{logproto.FORWARD, logproto.BACKWARD} {
		for _, cached := range []bool{false, true} {
			for _, samples := range []bool{false, true} {
				if samples && direction == logproto.BACKWARD {
					continue
				}
				t.Run(fmt.Sprintf("direction=%v/cached=%v/samples=%v", direction, cached, samples), func(t *testing.T) {
					a := newLazyChunk(chunkenc.ChunkFormatV4, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, mkStream("a", 1, 3))
					builder, err := chunkenc.NewPagedBuilder(compression.Snappy)
					require.NoError(t, err)
					require.NoError(t, builder.AddBlock(mkStream("a", 1, 3).Entries))
					require.NoError(t, builder.AddBlock(mkStream("a", 2, 3, 4).Entries))
					native, err := builder.Snapshot()
					require.NoError(t, err)
					require.False(t, native.BlocksAreOrdered())
					// Exercise both the live snapshot and its persisted representation.
					if !cached {
						wire, err := native.Bytes()
						require.NoError(t, err)
						native, err = chunkenc.OpenPagedChunk(wire)
						require.NoError(t, err)
						require.False(t, native.BlocksAreOrdered())
					}
					a.Chunk.Data = chunkenc.NewFacade(native, 0, 0)
					var next *LazyChunk
					if cached {
						next = newLazyChunk(chunkenc.ChunkFormatV4, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, mkStream("a", 0, 5))
					}
					ex, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
					require.NoError(t, err)
					lbs := labels.FromStrings("foo", "a")
					read := func(from, to int64) []int64 {
						var got []int64
						start, end := time.Unix(0, from*int64(time.Millisecond)), time.Unix(0, to*int64(time.Millisecond))
						if samples {
							it, err := a.SampleIterator(context.Background(), start, end, next, ex.ForStream(lbs), iter.HintTimeRanges{})
							require.NoError(t, err)
							for it.Next() {
								got = append(got, it.At().Timestamp/int64(time.Millisecond))
							}
							require.NoError(t, it.Err())
							require.NoError(t, it.Close())
						} else {
							it, err := a.Iterator(context.Background(), start, end, direction, log.NewNoopPipeline().ForStream(lbs), next, iter.HintTimeRanges{})
							require.NoError(t, err)
							for it.Next() {
								got = append(got, it.At().Timestamp.UnixNano()/int64(time.Millisecond))
							}
							require.NoError(t, it.Err())
							require.NoError(t, it.Close())
						}
						return got
					}
					if !cached {
						want := []int64{1, 2, 3, 3, 4}
						if direction == logproto.BACKWARD {
							want = []int64{4, 3, 3, 2, 1}
						}
						require.Equal(t, want, read(0, 5))
					} else if direction == logproto.FORWARD {
						require.Equal(t, []int64{1, 2}, read(0, 3))
						next = nil
						require.Equal(t, []int64{3, 3, 4}, read(3, 5))
					} else {
						require.Equal(t, []int64{4, 3, 3}, read(3, 5))
						next = nil
						require.Equal(t, []int64{2, 1}, read(0, 3))
					}
				})
			}
		}
	}
}

// A single storage block must own the whole body frame even when it contains
// more than the original 1024 rows. Exercise the block iterator path used by
// the store, rather than only PagedChunk.SampleIterator.
func TestLazyChunkBodyAlignedProjection(t *testing.T) {
	for _, needBody := range []bool{false, true} {
		t.Run(fmt.Sprintf("body=%v", needBody), func(t *testing.T) {
			entries := make([]logproto.Entry, 2500)
			var bodyBytes int64
			for i := range entries {
				entries[i] = logproto.Entry{Timestamp: time.Unix(0, int64(i)*int64(time.Millisecond)), Line: fmt.Sprintf("line %d", i)}
				bodyBytes += int64(len(entries[i].Line))
			}
			pc, err := chunkenc.BuildPagedChunk(entries, []int{len(entries)}, compression.Snappy)
			require.NoError(t, err)
			c := newLazyChunk(chunkenc.ChunkFormatV4, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, mkStream("a", 0, 2499))
			c.Chunk.Data = chunkenc.NewFacade(pc, 0, 0)
			ctx := chunkenc.ContextWithProjectionPlan(util.WithSampleHashVersion(context.Background(), util.SampleHashV2), chunkenc.ProjectionPlan{NeedBody: needBody})
			ex, err := log.NewLineSampleExtractor(log.CountExtractor, nil, nil, false, false)
			require.NoError(t, err)
			it, err := c.SampleIterator(ctx, entries[0].Timestamp, entries[len(entries)-1].Timestamp.Add(time.Nanosecond), nil, ex.ForStream(labels.FromStrings("foo", "a")), iter.HintTimeRanges{})
			require.NoError(t, err)
			count := 0
			for it.Next() {
				require.Equal(t, entries[count].Timestamp.UnixNano(), it.At().Timestamp)
				count++
			}
			require.NoError(t, it.Err())
			require.NoError(t, it.Close())
			require.Equal(t, len(entries), count)
			if needBody {
				require.Equal(t, bodyBytes, pc.DecodeStats().BodyBytes)
			} else {
				require.Zero(t, pc.DecodeStats().BodyBytes)
			}
		})
	}
}
