package chunkbuilder

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/prometheus/tsdb/fileutil"

	"github.com/grafana/loki/v3/pkg/chunkenc"
)

const (
	// blockStoreDir is the block store's directory, in the checkpoint
	// directory.
	blockStoreDir = "blocks"
	// blockSegmentPrefix names the segment files of a block store.
	blockSegmentPrefix = "blocks-"
	// blockStoreRetryPeriod is how long a block store keeps blocks on the
	// heap after it failed to create a segment, before it tries again.
	blockStoreRetryPeriod = 30 * time.Second
)

// Why a block store left a block on the heap.
const (
	blockFallbackFull     = "full"      // The segments reached the max bytes.
	blockFallbackError    = "error"     // Creating a segment or writing to it failed.
	blockFallbackTooLarge = "too_large" // The block is larger than a segment.
	blockFallbackClosed   = "closed"    // The store is not open.
)

var blockFallbackReasons = []string{blockFallbackFull, blockFallbackError, blockFallbackTooLarge, blockFallbackClosed}

// A blockStore keeps the compressed bytes of the blocks that chunks cut in
// memory-mapped segment files, so the chunks that the chunk-builder builds
// keep only the blocks' metadata on the heap (chunkenc.BlockStore). It writes
// each block with pwrite, so a full or failing disk is an error, which leaves
// the block on the heap, rather than a fault, and reads it through a
// read-only mapping of the whole segment. A segment is deleted once it is
// full and none of its blocks are live.
//
// The segments are scratch: open removes those of an earlier process, since
// checkpoints hold the blocks themselves.
type blockStore struct {
	dir         string
	segmentSize int
	// maxBytes caps the bytes of all segments, or is 0.
	maxBytes int64
	metrics  *metrics
	logger   log.Logger

	mtx      sync.Mutex
	open     bool
	segments map[uint32]*blockSegment
	active   *blockSegment
	lastSeq  uint32
	// retryAt is when the store tries to create a segment again after a
	// failure.
	retryAt time.Time
	// live is the bytes of the live blocks, and size the bytes of the
	// segments.
	live, size int64
}

// A blockSegment is one segment file of a block store. The store's lock
// guards all of it.
type blockSegment struct {
	seq  uint32
	path string
	// f writes the file, and m maps it, read-only.
	f    *os.File
	m    *fileutil.MmapFile
	data []byte
	// next is where the next block goes, and live the bytes of its live
	// blocks.
	next, live int
	sealed     bool
}

var _ chunkenc.BlockStore = (*blockStore)(nil)

func newBlockStore(dir string, segmentSize int, maxBytes int64, m *metrics, logger log.Logger) *blockStore {
	return &blockStore{
		dir:         dir,
		segmentSize: segmentSize,
		maxBytes:    maxBytes,
		metrics:     m,
		logger:      logger,
		segments:    map[uint32]*blockSegment{},
	}
}

// start creates the directory and removes the segments of an earlier
// process.
func (s *blockStore) start() error {
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return fmt.Errorf("failed to create the block store directory: %w", err)
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return fmt.Errorf("failed to list the block store directory: %w", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), blockSegmentPrefix) {
			if err := os.Remove(filepath.Join(s.dir, e.Name())); err != nil {
				return fmt.Errorf("failed to remove an old block segment: %w", err)
			}
		}
	}
	s.mtx.Lock()
	s.open = true
	s.mtx.Unlock()
	return nil
}

// Store implements chunkenc.BlockStore.
func (s *blockStore) Store(b []byte) (chunkenc.BlockRef, []byte) {
	n := len(b)
	s.mtx.Lock()
	seg, off, reason := s.reserve(n)
	s.mtx.Unlock()
	if reason != "" {
		s.metrics.blockStoreFallbacks.WithLabelValues(reason).Inc()
		return 0, b
	}
	// The reservation holds the segment, so it outlives the write.
	if _, err := seg.f.WriteAt(b, int64(off)); err != nil {
		level.Warn(s.logger).Log("msg", "failed to write a block to its segment, so it stays in memory", "segment", seg.path, "err", err)
		s.Release(blockRef(seg.seq, off), n)
		s.metrics.blockStoreFallbacks.WithLabelValues(blockFallbackError).Inc()
		return 0, b
	}
	// The full slice expression keeps an append from writing to the
	// mapping.
	return blockRef(seg.seq, off), seg.data[off : off+n : off+n]
}

// reserve reserves n bytes in the active segment, which it creates if needed,
// or returns why the block stays on the heap. It must be called with the lock
// held.
func (s *blockStore) reserve(n int) (*blockSegment, int, string) {
	switch {
	case !s.open:
		return nil, 0, blockFallbackClosed
	case n == 0 || n > s.segmentSize:
		return nil, 0, blockFallbackTooLarge
	}
	if s.active != nil && s.active.next+n > s.segmentSize {
		s.seal(s.active)
	}
	if s.active == nil {
		if reason := s.createSegment(); reason != "" {
			return nil, 0, reason
		}
	}
	seg := s.active
	off := seg.next
	seg.next += n
	seg.live += n
	s.live += int64(n)
	s.metrics.blockStoreLiveBytes.Set(float64(s.live))
	return seg, off, ""
}

// createSegment creates and maps the active segment, or returns why it
// cannot. It must be called with the lock held.
func (s *blockStore) createSegment() string {
	if s.maxBytes > 0 && s.size+int64(s.segmentSize) > s.maxBytes {
		return blockFallbackFull
	}
	now := time.Now()
	if now.Before(s.retryAt) {
		return blockFallbackError
	}
	seg, err := openBlockSegment(s.dir, s.lastSeq+1, s.segmentSize)
	if err != nil {
		level.Warn(s.logger).Log("msg", "failed to create a block segment, so blocks stay in memory for a while", "retry_in", blockStoreRetryPeriod, "err", err)
		s.retryAt = now.Add(blockStoreRetryPeriod)
		return blockFallbackError
	}
	s.lastSeq = seg.seq
	s.segments[seg.seq] = seg
	s.active = seg
	s.size += int64(s.segmentSize)
	s.metrics.blockStoreSegments.Set(float64(len(s.segments)))
	s.metrics.blockStoreSegmentBytes.Set(float64(s.size))
	return ""
}

// openBlockSegment creates segment seq of size bytes in dir, with its space
// allocated, so a read through the mapping never finds a hole, and maps it.
func openBlockSegment(dir string, seq uint32, size int) (_ *blockSegment, err error) {
	path := filepath.Join(dir, fmt.Sprintf("%s%010d", blockSegmentPrefix, seq))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()
	if err := fileutil.Preallocate(f, int64(size), true); err != nil {
		return nil, fmt.Errorf("failed to allocate the segment: %w", err)
	}
	m, err := fileutil.OpenMmapFileWithSize(path, size)
	if err != nil {
		return nil, fmt.Errorf("failed to map the segment: %w", err)
	}
	return &blockSegment{seq: seq, path: path, f: f, m: m, data: m.Bytes()}, nil
}

// seal stops writing to seg, and deletes it if none of its blocks are live.
// It must be called with the lock held.
func (s *blockStore) seal(seg *blockSegment) {
	seg.sealed = true
	if s.active == seg {
		s.active = nil
	}
	if seg.live == 0 {
		s.deleteSegment(seg)
	}
}

// deleteSegment unmaps and removes seg. Nothing may read its blocks any more.
// It must be called with the lock held.
func (s *blockStore) deleteSegment(seg *blockSegment) {
	err := errors.Join(seg.m.Close(), seg.f.Close(), os.Remove(seg.path))
	if err != nil {
		level.Warn(s.logger).Log("msg", "failed to remove a block segment", "segment", seg.path, "err", err)
	}
	delete(s.segments, seg.seq)
	s.size -= int64(s.segmentSize)
	s.metrics.blockStoreSegments.Set(float64(len(s.segments)))
	s.metrics.blockStoreSegmentBytes.Set(float64(s.size))
}

// Release implements chunkenc.BlockStore.
func (s *blockStore) Release(ref chunkenc.BlockRef, n int) {
	seq, _ := splitBlockRef(ref)
	s.mtx.Lock()
	defer s.mtx.Unlock()
	seg, ok := s.segments[seq]
	if !ok || seg.live < n {
		// A release of a block that the store does not hold would delete a
		// segment that other blocks still read.
		level.Error(s.logger).Log("msg", "released a block that the block store does not hold, so it is ignored", "segment", seq, "bytes", n)
		s.metrics.blockStoreBadReleases.Inc()
		return
	}
	seg.live -= n
	s.live -= int64(n)
	s.metrics.blockStoreLiveBytes.Set(float64(s.live))
	if seg.sealed && seg.live == 0 {
		s.deleteSegment(seg)
	}
}

// close unmaps and removes every segment. Nothing may read a block it holds
// any more, so it is called once every chunk was released.
func (s *blockStore) close() {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.live > 0 {
		level.Warn(s.logger).Log("msg", "closing the block store with live blocks", "bytes", s.live)
	}
	for _, seg := range s.segments {
		s.deleteSegment(seg)
	}
	s.active, s.open, s.live = nil, false, 0
	s.metrics.blockStoreLiveBytes.Set(0)
}

// cool tells the kernel that the pages of the segments are unlikely to be
// read soon, after a checkpoint read all of them, so they leave the working
// set first (see adviseCold).
func (s *blockStore) cool() {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	for _, seg := range s.segments {
		adviseCold(seg.data[:seg.next])
	}
}

// blockRef returns the ref of the block at off in segment seq. Segments are
// numbered from 1, so no ref is zero.
func blockRef(seq uint32, off int) chunkenc.BlockRef {
	return chunkenc.BlockRef(uint64(seq)<<32 | uint64(off))
}

func splitBlockRef(ref chunkenc.BlockRef) (seq uint32, off int) {
	return uint32(ref >> 32), int(uint64(ref) & math.MaxUint32)
}
