package chunkenc

import (
	"context"
	"sort"
	"time"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/util/filter"
)

// Rewrite rebuilds retained rows, including their original metadata names and
// occurrence order. Deleted-only strings are never copied into the new dictionary.
func (c *PagedChunk) Rewrite(remove filter.Func) (Chunk, error) {
	var entries []logproto.Entry
	var counts []int
	bytesInBlock, rowsInBlock := 0, 0
	for page := range c.pages {
		r := pcNewRaw(context.Background(), pcBlock{c: c, page: page}, ProjectionPlan{NeedBody: true, NeedMetadata: true})
		r.retainMetadata = true
		for r.Next() {
			ts := time.Unix(0, r.ts)
			line := string(r.line)
			if remove != nil && remove(ts, line, r.labels) {
				continue
			}
			if rowsInBlock > 0 && bytesInBlock+len(line) > 256<<10 {
				counts = append(counts, rowsInBlock)
				rowsInBlock = 0
				bytesInBlock = 0
			}
			entries = append(entries, logproto.Entry{Timestamp: ts, Line: line, StructuredMetadata: append([]logproto.LabelAdapter(nil), r.originalMetadata...)})
			rowsInBlock++
			bytesInBlock += len(line)
		}
		err := r.err
		_ = r.Close()
		if err != nil {
			return nil, err
		}
	}
	if len(entries) == 0 {
		return nil, chunk.ErrRewriteNoDataLeft
	}
	if rowsInBlock > 0 {
		counts = append(counts, rowsInBlock)
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp.Before(entries[j].Timestamp) })
	return BuildPagedChunk(entries, counts, c.codec)
}

// rawEntries is used only for the existing rare close-time overlap reorder. It
// preserves original dictionary names and physical occurrence order.
func (c *PagedChunk) rawEntries() ([]logproto.Entry, error) {
	entries := make([]logproto.Entry, 0, c.entries)
	for page := range c.pages {
		r := pcNewRaw(context.Background(), pcBlock{c: c, page: page}, ProjectionPlan{NeedBody: true, NeedMetadata: true})
		r.retainMetadata = true
		for r.Next() {
			entries = append(entries, logproto.Entry{Timestamp: time.Unix(0, r.ts), Line: string(r.line), StructuredMetadata: append([]logproto.LabelAdapter(nil), r.originalMetadata...)})
		}
		err := r.err
		_ = r.Close()
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}
