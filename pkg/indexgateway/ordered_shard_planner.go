package indexgateway

import (
	"container/heap"
	"context"
	"errors"

	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/sharding"
)

type cursorChunk struct {
	cursorIndex int
	ref         logproto.ChunkRefWithSizingInfo
}

type chunkMergeHeap []cursorChunk

func (h chunkMergeHeap) Len() int           { return len(h) }
func (h chunkMergeHeap) Less(i, j int) bool { return h[i].ref.Less(h[j].ref.ChunkRef) }
func (h chunkMergeHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *chunkMergeHeap) Push(x any)        { *h = append(*h, x.(cursorChunk)) }
func (h *chunkMergeHeap) Pop() any {
	last := len(*h) - 1
	x := (*h)[last]
	*h = (*h)[:last]
	return x
}

func planShardsFromCursors(ctx context.Context, req *logproto.ShardsRequest, precompute bool, cursors []sharding.ChunkCursor) (*logproto.ShardsResponse, error) {
	walk := func(add func(logproto.ChunkRefWithSizingInfo) error) error {
		return walkMergedChunkCursors(ctx, cursors, add)
	}
	if req.StreamSizing {
		return shardsSizingResponse(ctx, precompute, walk)
	}
	return planShardResponse(ctx, req, precompute, walk)
}

// walkMergedChunkCursors takes ownership of the cursors and merges their ordered
// chunk refs. Each cursor walks all matching chunks in one index file and
// buffers decoded chunk lists for one fingerprint at a time. The merge heap
// holds one ref from each active cursor. After consuming the smallest ref, the
// planner advances the cursor that supplied it. Duplicate chunk refs are
// adjacent in the merged order, so the planner only needs to remember the last
// chunk ref it saw.
func walkMergedChunkCursors(ctx context.Context, cursors []sharding.ChunkCursor, add func(logproto.ChunkRefWithSizingInfo) error) (err error) {
	defer func() {
		if closeErr := sharding.CloseChunkCursors(cursors); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	h := make(chunkMergeHeap, 0, len(cursors))
	for i, cursor := range cursors {
		if cursor.Next() {
			h = append(h, cursorChunk{cursorIndex: i, ref: cursor.At()})
			continue
		}
		if err := cursor.Err(); err != nil {
			return err
		}
		cursors[i] = nil
		if err := cursor.Close(); err != nil {
			return err
		}
	}
	heap.Init(&h)
	var last logproto.ChunkRef
	haveLast := false
	for h.Len() != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		head := h[0]
		if haveLast && head.ref.Less(last) {
			panic("chunk cursor returned a key out of order")
		}
		if !haveLast || head.ref.ChunkRef != last {
			if err := add(head.ref); err != nil {
				return err
			}
			last, haveLast = head.ref.ChunkRef, true
		}
		cursor := cursors[head.cursorIndex]
		if cursor.Next() {
			h[0].ref = cursor.At()
			heap.Fix(&h, 0)
		} else {
			if err := cursor.Err(); err != nil {
				return err
			}
			cursors[head.cursorIndex] = nil
			if err := cursor.Close(); err != nil {
				return err
			}
			heap.Pop(&h)
		}
	}
	return ctx.Err()
}

func planShardResponse(ctx context.Context, req *logproto.ShardsRequest, precompute bool, walk func(func(logproto.ChunkRefWithSizingInfo) error) error) (*logproto.ShardsResponse, error) {
	resp := &logproto.ShardsResponse{}
	acc := sharding.NewShardAccumulator(req.TargetBytesPerShard)
	var current sharding.SizedFP
	// With precompute enabled, the response retains every unique chunk ref, so
	// memory for these refs grows with the total number of matching chunks.
	// TODO: Send precomputed refs in batches over the GetShards stream so the
	// gateway can release refs after sending each batch.
	var precomputed []*logproto.ChunkRef
	err := walk(func(ref logproto.ChunkRefWithSizingInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fp := model.Fingerprint(ref.Fingerprint)
		if current.Stats.Chunks > 0 && current.Fp != fp {
			acc.Add(current)
			current = sharding.SizedFP{}
		}
		if current.Stats.Chunks == 0 {
			resp.Statistics.Index.TotalStreams++
		}
		current.Fp = fp
		current.Stats.Chunks++
		current.Stats.Entries += uint64(ref.Entries)
		current.Stats.Bytes += uint64(ref.KB) << 10
		resp.Statistics.Index.TotalChunks++
		if precompute {
			cp := ref.ChunkRef
			precomputed = append(precomputed, &cp)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if current.Stats.Chunks > 0 {
		acc.Add(current)
	}
	resp.Shards = acc.Shards()
	resp.Statistics.Index.PostFilterChunks = resp.Statistics.Index.TotalChunks
	if len(precomputed) > 0 {
		for _, shard := range resp.Shards {
			n := 0
			for n < len(precomputed) && precomputed[n].Fingerprint <= uint64(shard.Bounds.Max) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				n++
			}
			resp.ChunkGroups = append(resp.ChunkGroups, logproto.ChunkRefGroup{Refs: precomputed[:n:n]})
			precomputed = precomputed[n:]
		}
	}
	return resp, nil
}
