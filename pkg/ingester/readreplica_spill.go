package ingester

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-kit/log/level"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/validation"
)

// spillChunks moves the data of the closed chunks of s to chunk files, oldest
// first, and drops it from memory. It stops at the first chunk it fails to
// move, which stays in memory until the next sweep retries it. It writes no
// file under the stream's lock. It encodes the chunks into buf, and returns
// it for reuse.
func (r *ReadReplica) spillChunks(s *stream, buf []byte, now time.Time) []byte {
	for {
		s.chunkMtx.Lock()
		c := nextChunkToSpill(s)
		if c == nil {
			s.chunkMtx.Unlock()
			return buf
		}
		h := spillHeader(s, c)
		// The chunk is closed, so its data is all in blocks.
		data, err := c.chunk.BytesWith(buf)
		s.chunkMtx.Unlock()
		if err == nil {
			buf = data[:0]
			start := time.Now()
			err = r.spillChunk(s, c, h, data, now)
			r.replicaMetrics.chunkSpillDuration.Observe(time.Since(start).Seconds())
		}
		if err != nil {
			r.replicaMetrics.chunkSpillFailures.Inc()
			level.Warn(r.logger).Log("msg", "failed to move a chunk to a file, keeping it in memory", "tenant", s.tenant, "stream", s.labelsString, "err", err)
			return buf
		}
	}
}

// A spillOp asks a spill worker to move the closed chunks of a stream to
// chunk files.
type spillOp struct {
	tenant string
	fp     model.Fingerprint
	// cutAt is when the stream's oldest chunk to move was cut. Workers move
	// the streams with the oldest chunks first.
	cutAt time.Time
}

// Key identifies the stream, so that a stream is queued once.
func (o *spillOp) Key() string { return o.tenant + "/" + o.fp.String() }

// Priority makes workers move the oldest chunks first.
func (o *spillOp) Priority() int64 { return -o.cutAt.UnixNano() }

// startSpillWorkers starts the workers that move the closed chunks sweeps
// queue to chunk files, unless sweeps move them themselves.
func (r *ReadReplica) startSpillWorkers() {
	if r.cfg.ConcurrentSpills == 0 {
		return
	}
	r.spillQueues = make([]*util.PriorityQueue, r.cfg.ConcurrentSpills)
	r.spillWorkers.Add(len(r.spillQueues))
	for i := range r.spillQueues {
		r.spillQueues[i] = util.NewPriorityQueue(r.replicaMetrics.spillQueueLength)
		go r.spillLoop(r.spillQueues[i])
	}
}

// stopSpillWorkers stops the spill workers once they moved the chunks queued
// so far. Nothing may queue spills meanwhile: the sweeps must have stopped.
// Later sweeps move the chunks themselves.
func (r *ReadReplica) stopSpillWorkers() {
	for _, q := range r.spillQueues {
		q.Close()
	}
	r.spillWorkers.Wait()
	r.spillQueues = nil
}

func (r *ReadReplica) spillLoop(q *util.PriorityQueue) {
	defer r.spillWorkers.Done()
	var buf []byte
	for {
		o := q.Dequeue()
		if o == nil {
			return
		}
		op := o.(*spillOp)
		inst, ok := r.getInstance(op.tenant)
		if !ok {
			continue
		}
		// The stream may be gone, if eviction emptied it.
		s, ok := inst.streams.LoadByFP(op.fp)
		if !ok {
			continue
		}
		buf = r.spillChunks(s, buf, time.Now())
	}
}

// enqueueSpill queues s, which must be locked, for a spill worker if it has
// closed chunks to move to files. A stream always goes to the same queue, so
// only one worker moves its chunks, oldest first.
func (r *ReadReplica) enqueueSpill(s *stream) {
	c := nextChunkToSpill(s)
	if c == nil {
		return
	}
	q := r.spillQueues[uint64(s.fp)%uint64(len(r.spillQueues))]
	q.Enqueue(&spillOp{tenant: s.tenant, fp: s.fp, cutAt: c.cutAt})
}

// spillChunk writes the data of c, a chunk of s with header h, to a chunk
// file, and points c to the file.
func (r *ReadReplica) spillChunk(s *stream, c *chunkDesc, h chunkFileHeader, data []byte, now time.Time) error {
	path, size, err := writeChunkFile(r.cfg.chunksDir(), h, data)
	if err != nil {
		return err
	}
	h.dataSize = len(data)

	s.chunkMtx.Lock()
	// Only sweeps remove chunks, but don't count on it.
	kept := slices.Contains(s.chunks, c)
	if kept {
		c.disk, c.chunk, c.flushed = newDiskChunk(path, size, h), nil, now
	}
	s.chunkMtx.Unlock()

	if !kept {
		r.removeChunkFile(path)
		return nil
	}
	r.metrics.memoryChunks.Dec()
	r.replicaMetrics.chunksSpilled.Inc()
	return nil
}

// nextChunkToSpill returns the oldest chunk of s, which must be locked, whose
// data can move to a file: a closed chunk in memory that has a cut time and a
// start position.
func nextChunkToSpill(s *stream) *chunkDesc {
	for _, c := range s.chunks {
		if c.closed && !c.cutAt.IsZero() && c.inMemory() && c.hasStart {
			return c
		}
	}
	return nil
}

// spillHeader returns the chunk file header of c, a chunk of s, which must be
// locked.
func spillHeader(s *stream, c *chunkDesc) chunkFileHeader {
	from, through := c.chunk.Bounds()
	return chunkFileHeader{
		tenant:           s.tenant,
		labels:           s.labelsString,
		policy:           s.policy,
		from:             from,
		through:          through,
		entries:          c.chunk.Size(),
		uncompressedSize: c.chunk.UncompressedSize(),
		cutAt:            c.cutAt,
		start:            c.start,
		end:              c.end,
	}
}

func (r *ReadReplica) removeChunkFile(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		level.Warn(r.logger).Log("msg", "failed to remove a chunk file", "path", path, "err", err)
	}
}

// A chunkFile is a chunk file found at startup.
type chunkFile struct {
	path   string
	size   int64
	header chunkFileHeader
}

// restoreChunkFiles rebuilds the streams of the chunk files in the chunks
// directory, and where each resumes: after the newest entry its files hold,
// so that consuming the partition again doesn't store an entry twice. It
// removes the files a crash left half written, and the corrupt ones. It keeps
// the files past the retain period, for the streams to resume after them,
// and leaves their eviction to the next sweep.
func (r *ReadReplica) restoreChunkFiles() error {
	dir := r.cfg.chunksDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	type streamKey struct{ tenant, labels string }
	streams := map[streamKey][]chunkFile{}
	for _, e := range dirEntries {
		name := e.Name()
		path := filepath.Join(dir, name)
		if strings.HasSuffix(name, chunkFileTmpSuffix) {
			r.removeOrphanChunkFile(path, orphanChunkFileTmp, nil)
			continue
		}
		if !strings.HasSuffix(name, chunkFileSuffix) || !e.Type().IsRegular() {
			continue
		}
		h, err := readChunkFileHeader(path)
		if errors.Is(err, errCorruptChunkFile) {
			r.removeOrphanChunkFile(path, orphanChunkFileCorrupt, err)
			continue
		}
		if err != nil {
			return fmt.Errorf("reading the header of %s: %w", path, err)
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		k := streamKey{tenant: h.tenant, labels: h.labels}
		streams[k] = append(streams[k], chunkFile{path: path, size: info.Size(), header: h})
	}

	restored := 0
	for k, files := range streams {
		inst, err := r.getOrCreateInstance(k.tenant)
		if err != nil {
			return err
		}
		if err := restoreStream(inst, k.labels, files); err != nil {
			// Files the replica can't serve would never be evicted.
			for _, f := range files {
				r.removeOrphanChunkFile(f.path, orphanChunkFileCorrupt, err)
			}
			continue
		}
		restored += len(files)
	}
	level.Info(r.logger).Log("msg", "restored the chunk files", "dir", dir, "chunks", restored, "streams", len(streams))
	return nil
}

// restoreStream adds the chunks of files to the stream of inst with labels
// lbs, and makes the stream resume after the newest entry they hold.
func restoreStream(inst *instance, lbs string, files []chunkFile) error {
	slices.SortFunc(files, func(a, b chunkFile) int {
		switch {
		case a.header.start.before(b.header.start):
			return -1
		case b.header.start.before(a.header.start):
			return 1
		}
		return 0
	})

	ctx := context.Background()
	// The policy came with the stream's records, which the newest file has
	// the latest of.
	if policy := files[len(files)-1].header.policy; policy != "" {
		ctx = validation.InjectIngestionPolicyContext(ctx, policy)
	}
	s, err := inst.getOrCreateStream(ctx, logproto.Stream{Labels: lbs}, nil, "loki")
	if err != nil {
		return fmt.Errorf("creating the stream %s: %w", lbs, err)
	}

	now := time.Now()
	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	for _, f := range files {
		h := f.header
		s.chunks = append(s.chunks, &chunkDesc{
			disk:     newDiskChunk(f.path, f.size, h),
			closed:   true,
			flushed:  now,
			cutAt:    h.cutAt,
			start:    h.start,
			end:      h.end,
			hasStart: true,
		})
		if s.next.before(h.end) {
			s.next = h.end
		}
		if s.highestTs.Before(h.through) {
			s.highestTs = h.through
		}
	}
	s.resume = s.next
	return nil
}

func (r *ReadReplica) removeOrphanChunkFile(path, reason string, cause error) {
	l := level.Warn(r.logger)
	if reason == orphanChunkFileTmp {
		l = level.Info(r.logger)
	}
	l.Log("msg", "removing a chunk file", "path", path, "reason", reason, "err", cause)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		level.Warn(r.logger).Log("msg", "failed to remove a chunk file", "path", path, "err", err)
		return
	}
	r.replicaMetrics.orphanChunkFilesRemoved.WithLabelValues(reason).Inc()
}

// checkDisk pauses consumption while the filesystem of the directory is
// fuller than the disk full threshold, and resumes it once eviction freed
// space. It keeps the current state if it can't tell.
func (r *ReadReplica) checkDisk() {
	if r.cfg.DiskFullThreshold <= 0 {
		return
	}
	usage, err := r.diskUsage(r.cfg.Directory)
	if err != nil {
		level.Warn(r.logger).Log("msg", "failed to check the disk usage", "dir", r.cfg.Directory, "err", err)
		return
	}
	full := usage >= r.cfg.DiskFullThreshold
	if !full && r.diskFull.Load() && r.cfg.Ring.Enabled {
		// Set it before clearing diskFull, so that queries never see the
		// replica serving in between.
		r.behindAfterDiskFull.Store(true)
		r.caughtUpTarget = -1
		r.replicaMetrics.behindAfterDiskFull.Set(1)
	}
	if r.diskFull.Swap(full) != full {
		if full {
			level.Warn(r.logger).Log("msg", "the disk is full, pausing consumption", "usage", usage, "threshold", r.cfg.DiskFullThreshold)
		} else {
			level.Info(r.logger).Log("msg", "the disk has space again, resuming consumption", "usage", usage, "threshold", r.cfg.DiskFullThreshold)
		}
	}
	var v float64
	if full {
		v = 1
	}
	r.replicaMetrics.diskFull.Set(v)
}

// caughtUpCheckTimeout bounds how long a sweep waits for the partition's end
// offset, while the replica catches up after its disk was full.
const caughtUpCheckTimeout = 10 * time.Second

// checkCaughtUpAfterDiskFull lets the replica answer queries again once it
// consumed every record its partition had at the previous sweep, after a
// full disk paused its consumption. Its lag is then below a sweep interval.
func (r *ReadReplica) checkCaughtUpAfterDiskFull() {
	if !r.behindAfterDiskFull.Load() || r.diskFull.Load() {
		return
	}
	if r.caughtUpTarget < 0 || r.nextOffset.Load() < r.caughtUpTarget {
		ctx, cancel := context.WithTimeout(context.Background(), caughtUpCheckTimeout)
		end, err := r.endOffset(ctx)
		cancel()
		if err != nil {
			level.Warn(r.logger).Log("msg", "failed to list the partition's end offset, still not answering queries", "err", err)
			return
		}
		if r.nextOffset.Load() < end {
			r.caughtUpTarget = end
			return
		}
	}
	r.behindAfterDiskFull.Store(false)
	r.replicaMetrics.behindAfterDiskFull.Set(0)
	level.Info(r.logger).Log("msg", "caught up with the partition after the disk was full, answering queries again", "next_offset", r.nextOffset.Load())
}
