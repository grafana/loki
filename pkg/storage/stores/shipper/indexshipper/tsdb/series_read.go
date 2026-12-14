package tsdb

import (
	"context"
	"slices"
	"sync"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

const (
	seriesReadBatchSize    = 128
	bufferedChunkRefTarget = 4096

	// Allow slice capacity to grow past the read target while dropping larger outliers.
	maxRetainedChunkRefs = bufferedChunkRefTarget + bufferedChunkRefTarget/2
)

type chunkRefReadQuery struct {
	userID        string
	from, through int64
	fpFilter      index.FingerprintFilter
	filterer      chunk.Filterer
	by            map[string]struct{}
}

type lockedSeriesFilterer struct {
	chunk.Filterer
	mu sync.Mutex
}

// ShouldFilter serializes calls to a filter used by multiple scan workers.
func (f *lockedSeriesFilterer) ShouldFilter(lbls labels.Labels) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Filterer.ShouldFilter(lbls)
}

// ShouldFilterReadingLines serializes calls to a filter used by multiple scan workers.
func (f *lockedSeriesFilterer) ShouldFilterReadingLines(lbls labels.Labels) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Filterer.ShouldFilterReadingLines(lbls)
}

func (q *chunkRefReadQuery) setFilter(filterer chunk.Filterer, parallel bool) {
	if filterer == nil {
		return
	}
	if parallel {
		filterer = &lockedSeriesFilterer{Filterer: filterer}
	}
	names := filterer.RequiredLabelNames()
	q.filterer = filterer
	q.by = make(map[string]struct{}, len(names))
	for _, name := range names {
		q.by[name] = struct{}{}
	}
}

type chunkRefScan struct {
	scan   index.SeriesScan
	labels *labels.Labels
	chunks []index.ChunkMeta
}

func (i *TSDBIndex) newChunkRefScan(withLabels bool) chunkRefScan {
	scan := chunkRefScan{scan: i.reader.NewSeriesScan(), chunks: ChunkMetasPool.Get()}
	if withLabels {
		scan.labels = new(labels.Labels)
	}
	return scan
}

func (s *chunkRefScan) close() {
	_ = s.scan.Close()
	ChunkMetasPool.Put(s.chunks)
}

// keepSeries reports whether the series passes the fingerprint filter and the chunk filterer. The
// chunk refs it keeps are for reads of lines, so the filterer is asked whether it may read the lines.
func (q *chunkRefReadQuery) keepSeries(fp model.Fingerprint, lbls *labels.Labels) bool {
	if q.fpFilter != nil && !q.fpFilter.Match(fp) {
		return false
	}
	return lbls == nil || !q.filterer.ShouldFilterReadingLines(*lbls)
}

func (i *TSDBIndex) readChunkRefsSerial(p index.Postings, query chunkRefReadQuery, res []logproto.ChunkRefWithSizingInfo) ([]logproto.ChunkRefWithSizingInfo, error) {
	scan := i.newChunkRefScan(query.filterer != nil)
	defer scan.close()
	for p.Next() {
		hash, err := scan.scan.Series(p.At(), query.from, query.through, scan.labels, &scan.chunks, query.by)
		if err != nil {
			return res, err
		}
		fp := model.Fingerprint(hash)
		if query.keepSeries(fp, scan.labels) {
			res = appendChunkRefs(res, query.userID, fp, scan.chunks)
		}
	}
	return res, p.Err()
}

type chunkRefReadWorker struct {
	chunkRefScan
	refs      [seriesReadBatchSize]storage.SeriesRef
	remaining []storage.SeriesRef
	result    []logproto.ChunkRefWithSizingInfo
}

// fill starts at the current posting and reports whether another ref remains.
func (w *chunkRefReadWorker) fill(p index.Postings) bool {
	w.remaining = w.refs[:0]
	for len(w.remaining) < len(w.refs) {
		w.remaining = append(w.remaining, p.At())
		if !p.Next() {
			return false
		}
	}
	return true
}

// read checks the target between series so one series can exceed it.
// A target of zero reads the rest of the batch into dst.
func (w *chunkRefReadWorker) read(ctx context.Context, query *chunkRefReadQuery, scan *chunkRefScan, dst []logproto.ChunkRefWithSizingInfo, target int) ([]logproto.ChunkRefWithSizingInfo, error) {
	for len(w.remaining) > 0 && (target == 0 || len(dst) < target) {
		if err := ctx.Err(); err != nil {
			return dst, err
		}
		hash, err := scan.scan.Series(w.remaining[0], query.from, query.through, scan.labels, &scan.chunks, query.by)
		if err != nil {
			return dst, err
		}
		w.remaining = w.remaining[1:]

		fp := model.Fingerprint(hash)
		if query.keepSeries(fp, scan.labels) {
			dst = appendChunkRefs(dst, query.userID, fp, scan.chunks)
		}
	}
	return dst, nil
}

func readBatchesInParallel(ctx context.Context, query *chunkRefReadQuery, ready []*chunkRefReadWorker) error {
	group, batchCtx := errgroup.WithContext(ctx)
	for _, worker := range ready {
		group.Go(func() error {
			var err error
			worker.result, err = worker.read(batchCtx, query, &worker.chunkRefScan, worker.result, bufferedChunkRefTarget)
			return err
		})
	}
	return group.Wait()
}

func readReadyBatches(ctx context.Context, query *chunkRefReadQuery, ready []*chunkRefReadWorker, releaseExtraScans func(), res []logproto.ChunkRefWithSizingInfo) ([]logproto.ChunkRefWithSizingInfo, error) {
	if len(ready) > 1 {
		if err := readBatchesInParallel(ctx, query, ready); err != nil {
			return res, err
		}
	}
	if slices.ContainsFunc(ready, func(worker *chunkRefReadWorker) bool { return len(worker.remaining) > 0 }) {
		// If we're here, all parallel goroutines have finished because of the
		// wait in readBatchesInParallel. The base scan can finish the remaining
		// series in postings order, so free up scan slots for other queries.
		releaseExtraScans()
	}
	for _, worker := range ready {
		res = append(res, worker.result...)
		if worker.scan == nil || cap(worker.result) > maxRetainedChunkRefs {
			worker.result = nil
		} else {
			worker.result = worker.result[:0]
		}
		var err error
		res, err = worker.read(ctx, query, &ready[0].chunkRefScan, res, 0)
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// readChunkRefsInBatches consumes postings on the caller's goroutine. Each
// active batch has its own scan and scratch, and the caller appends batches in
// postings order after the workers finish.
func (i *TSDBIndex) readChunkRefsInBatches(ctx context.Context, p index.Postings, query chunkRefReadQuery, res []logproto.ChunkRefWithSizingInfo) ([]logproto.ChunkRefWithSizingInfo, error) {
	if err := ctx.Err(); err != nil {
		return res, err
	}
	hasRef := p.Next()
	if !hasRef {
		return res, p.Err()
	}
	// Every request can scan one batch at a time. Permits let it add more scans.
	withLabels := query.filterer != nil
	base := &chunkRefReadWorker{chunkRefScan: i.newChunkRefScan(withLabels)}
	defer base.close()
	workers := []*chunkRefReadWorker{base}
	slots := i.seriesReadWorkerSlots
	activeWorkers := 1
	releaseExtraScans := func() {
		if activeWorkers == 1 {
			return
		}
		for _, worker := range workers[1:activeWorkers] {
			worker.close()
			worker.chunkRefScan = chunkRefScan{}
			if len(worker.result) == 0 {
				worker.result = nil
			}
		}
		slots.Release(int64(activeWorkers - 1))
		activeWorkers = 1
	}
	defer releaseExtraScans()

	ready := 0
	for hasRef {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if ready == activeWorkers {
			if slots.TryAcquire(1) {
				if activeWorkers == len(workers) {
					workers = append(workers, &chunkRefReadWorker{})
				}
				workers[activeWorkers].chunkRefScan = i.newChunkRefScan(withLabels)
				activeWorkers++
			} else {
				var err error
				res, err = readReadyBatches(ctx, &query, workers[:ready], releaseExtraScans, res)
				if err != nil {
					return res, err
				}
				ready = 0
			}
		}
		hasRef = workers[ready].fill(p)
		ready++
	}
	if err := p.Err(); err != nil {
		return res, err
	}
	return readReadyBatches(ctx, &query, workers[:ready], releaseExtraScans, res)
}
