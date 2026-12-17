package tsdb

import (
	"container/heap"
	"context"
	"errors"
	"io/fs"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/sharding"
)

func (f *TSDBFile) openChunkCursors(ctx context.Context, tenant string, from, through model.Time, filter index.FingerprintFilter, matchers ...*labels.Matcher) ([]sharding.ChunkCursor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tsdb := f.TSDBIndex

	f.leaseMu.Lock()
	if f.closed {
		f.leaseMu.Unlock()
		return nil, fs.ErrClosed
	}
	f.leases++
	f.leaseMu.Unlock()

	postings, err := tsdb.postings(ctx, filter, matchers)
	if err != nil {
		f.releaseCursor()
		return nil, err
	}
	// Skip opening a scan when there are no candidate postings.
	if !postings.Next() {
		err := postings.Err()
		postings.Close()
		f.releaseCursor()
		return nil, err
	}

	scan, err := f.fileReader.NewOrderedChunkScan()
	if err != nil {
		postings.Close()
		f.releaseCursor()
		return nil, err
	}
	var filterer chunk.Filterer
	if requestFilter := tsdb.getChunkFilter(); requestFilter != nil {
		filterer = requestFilter.ForRequest(ctx)
	}
	cursor := &fileChunkCursor{
		ctx: ctx, file: f, tenant: tenant, from: int64(from), through: int64(through),
		postings: postings, scan: scan, fpFilter: filter,
		filterer: filterer,
	}
	if cursor.err = ctx.Err(); cursor.err == nil {
		cursor.err = cursor.readLookahead()
	}
	if cursor.err == nil && !cursor.hasSeries {
		cursor.advanceSeries()
	}
	if !cursor.hasSeries {
		return nil, errors.Join(cursor.err, cursor.Close())
	}
	return []sharding.ChunkCursor{cursor}, nil
}

type fileChunkCursor struct {
	ctx           context.Context
	file          *TSDBFile
	tenant        string
	from, through int64
	postings      index.Postings
	scan          *index.OrderedChunkScan
	fpFilter      index.FingerprintFilter
	filterer      chunk.Filterer
	labels        labels.Labels

	fp          uint64            // Fingerprint whose chunks this cursor is emitting from its index file.
	chunkBuffer []index.ChunkMeta // Reused when decoding the first non-empty chunk list for each fingerprint.
	lists       chunkListHeap     // Min-heap of the remaining chunk lists for fp.
	current     index.ChunkMeta   // Chunk selected by the last successful Next call.

	lookaheadFP uint64 // Fingerprint of the next posting that passes fpFilter. Valid when hasSeries is true.
	hasSeries   bool
	err         error
}

func (c *fileChunkCursor) Next() bool {
	if c.err != nil || c.file == nil {
		return false
	}
	for {
		if len(c.lists) > 0 {
			head := &c.lists[0]
			c.current = head.chunks[0]
			head.chunks = head.chunks[1:]
			if len(head.chunks) == 0 {
				// Fill the empty root with the last list before restoring heap order.
				*head = c.lists[len(c.lists)-1]
				c.lists.Pop()
			}
			if len(c.lists) > 1 {
				heap.Fix(&c.lists, 0)
			}
			return true
		}
		if c.err = c.ctx.Err(); c.err != nil {
			return false
		}
		if !c.hasSeries {
			return false
		}
		if c.err = c.readFingerprint(); c.err != nil {
			return false
		}
	}
}

func (c *fileChunkCursor) advanceSeries() bool {
	c.hasSeries = false
	for {
		if c.err = c.ctx.Err(); c.err != nil {
			return false
		}
		if !c.postings.Next() {
			c.err = c.postings.Err()
			return false
		}
		if c.err = c.readLookahead(); c.err != nil {
			return false
		}
		if c.hasSeries {
			return true
		}
	}
}

func (c *fileChunkCursor) readLookahead() error {
	fp, err := c.scan.SeriesFingerprint(c.postings.At())
	if err != nil {
		return err
	}
	c.lookaheadFP = fp
	c.hasSeries = c.fpFilter == nil || c.fpFilter.Match(model.Fingerprint(fp))
	return nil
}

func (c *fileChunkCursor) readFingerprint() error {
	c.fp = c.lookaheadFP
	chunks := c.chunkBuffer
	var seriesLabels *labels.Labels
	if c.filterer != nil {
		seriesLabels = &c.labels
	}
	// Series sharing a fingerprint can have overlapping chunk lists. Keep
	// their lists until the fingerprint changes, then merge them in order.
	for {
		if _, err := c.scan.Series(c.postings.At(), c.from, c.through, seriesLabels, &chunks); err != nil {
			return err
		}
		if c.filterer != nil && c.filterer.ShouldFilterReadingLines(c.labels) {
			chunks = chunks[:0]
		}
		if len(chunks) > 0 {
			c.lists = append(c.lists, chunkList{chunks: chunks, order: len(c.lists)})
			chunks = nil
		}
		if !c.advanceSeries() || c.lookaheadFP != c.fp {
			break
		}
	}
	if len(c.lists) > 0 {
		// Save the first list's backing array before heap.Init reorders the lists.
		chunks = c.lists[0].chunks
		if len(c.lists) > 1 {
			heap.Init(&c.lists)
		}
	}
	c.chunkBuffer = chunks[:0]
	return c.err
}

func (c *fileChunkCursor) At() logproto.ChunkRefWithSizingInfo {
	meta := c.current
	return logproto.ChunkRefWithSizingInfo{
		Fingerprint: c.fp,
		UserID:      c.tenant,
		From:        meta.From(),
		Through:     meta.Through(),
		Checksum:    meta.Checksum,
		KB:          meta.KB,
		Entries:     meta.Entries,
	}
}

func (c *fileChunkCursor) Err() error { return c.err }

func (c *fileChunkCursor) Close() error {
	if c.file == nil {
		return nil
	}
	err := c.scan.Close()
	c.postings.Close()
	c.file.releaseCursor()
	c.file, c.scan, c.postings, c.chunkBuffer = nil, nil, nil, nil
	c.lists = nil
	return err
}

type chunkList struct {
	chunks []index.ChunkMeta
	order  int
}

type chunkListHeap []chunkList

func (h chunkListHeap) Len() int      { return len(h) }
func (h chunkListHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h chunkListHeap) Less(i, j int) bool {
	a, b := h[i].chunks[0], h[j].chunks[0]
	if a.Less(b) {
		return true
	}
	// If two lists contain the same ref, prefer the sizing from the first series.
	return !b.Less(a) && h[i].order < h[j].order
}

func (h *chunkListHeap) Push(x any) { *h = append(*h, x.(chunkList)) }
func (h *chunkListHeap) Pop() any {
	last := len(*h) - 1
	list := (*h)[last]
	(*h)[last] = chunkList{}
	*h = (*h)[:last]
	return list
}
