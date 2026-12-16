package chunkbuilder

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"strconv"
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
	// blockHeaderSize is the size of the header before each block in a
	// segment: the block's length and its CRC32C, little-endian.
	blockHeaderSize = 8
)

// Why a block store left a block on the heap.
const (
	blockFallbackFull     = "full"      // The segments reached the max bytes.
	blockFallbackError    = "error"     // Creating a segment or writing to it failed.
	blockFallbackTooLarge = "too_large" // The block is larger than a segment.
	blockFallbackClosed   = "closed"    // The store is not open.
)

var blockFallbackReasons = []string{blockFallbackFull, blockFallbackError, blockFallbackTooLarge, blockFallbackClosed}

var blockCRCTable = crc32.MakeTable(crc32.Castagnoli)

// errBadBlock means a checkpoint references a block that the block store
// does not hold, or whose checksum does not match.
var errBadBlock = errors.New("a block of the checkpoint is missing from the block store or corrupt")

// A blockStore keeps the compressed bytes of the blocks that chunks cut in
// memory-mapped segment files, so the chunks that the chunk-builder builds
// keep only the blocks' metadata on the heap (chunkenc.BlockStore). It writes
// each block with pwrite, after a header with its length and checksum, so a
// full or failing disk is an error, which leaves the block on the heap,
// rather than a fault, and reads it through a read-only mapping of the whole
// segment.
//
// Checkpoints reference the blocks rather than copy them, so segments
// outlive the process, and a start adopts those of the last one. A segment
// whose blocks are all released is removed only once two checkpoints that
// started after that completed: the kept checkpoints may reference it until
// then.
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
	// live is the bytes of the live blocks and their headers, and size the
	// bytes of the segments.
	live, size int64
	// begun is the sequence number of the newest checkpoint that began, and
	// completed those of the two newest that completed, newest first.
	begun     uint64
	completed [2]uint64
	// wipe makes close remove every segment.
	wipe bool
}

// A blockSegment is one segment file of a block store. The store's lock
// guards all of it.
type blockSegment struct {
	seq  uint32
	path string
	// f writes the file, or is nil for a segment of an earlier process,
	// which is only read; m maps it, read-only.
	f    *os.File
	m    *fileutil.MmapFile
	data []byte
	// next is where the next block goes, and live the bytes of its live
	// blocks and their headers.
	next, live int
	sealed     bool
	// dirty means blocks were written since the last sync.
	dirty bool
	// diedAt is the newest checkpoint that began when the segment's last
	// live block was released: only it, and older ones, can reference the
	// segment.
	diedAt uint64
}

// dead reports whether nothing writes to seg and none of its blocks are live.
func (seg *blockSegment) dead() bool {
	return seg.sealed && seg.live == 0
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

// start creates the directory and adopts the segments of an earlier process,
// which the checkpoints up to newest, the newest checkpoint in the directory,
// may reference. Without a checkpoint, it removes them.
func (s *blockStore) start(newest uint64) error {
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return fmt.Errorf("failed to create the block store directory: %w", err)
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return fmt.Errorf("failed to list the block store directory: %w", err)
	}
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.begun, s.completed = newest, [2]uint64{newest, newest}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, blockSegmentPrefix) {
			continue
		}
		path := filepath.Join(s.dir, name)
		seq, err := strconv.ParseUint(strings.TrimPrefix(name, blockSegmentPrefix), 10, 32)
		if newest == 0 || err != nil || seq == 0 {
			if err := os.Remove(path); err != nil {
				return fmt.Errorf("failed to remove an old block segment: %w", err)
			}
			continue
		}
		m, err := fileutil.OpenMmapFile(path)
		if err != nil {
			// A start that restores a block of it finds it missing, and
			// ignores that checkpoint.
			level.Warn(s.logger).Log("msg", "failed to map an old block segment, so it is removed", "segment", path, "err", err)
			_ = os.Remove(path)
			continue
		}
		seg := &blockSegment{seq: uint32(seq), path: path, m: m, data: m.Bytes(), sealed: true, diedAt: newest}
		seg.next = len(seg.data)
		s.segments[seg.seq] = seg
		s.size += int64(len(seg.data))
		s.lastSeq = max(s.lastSeq, seg.seq)
	}
	s.open = true
	s.updateMetrics()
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
	// The reservation holds the segment, so it outlives the writes.
	var header [blockHeaderSize]byte
	binary.LittleEndian.PutUint32(header[:4], uint32(n))
	binary.LittleEndian.PutUint32(header[4:], crc32.Checksum(b, blockCRCTable))
	_, err := seg.f.WriteAt(header[:], int64(off))
	if err == nil {
		_, err = seg.f.WriteAt(b, int64(off+blockHeaderSize))
	}
	if err != nil {
		level.Warn(s.logger).Log("msg", "failed to write a block to its segment, so it stays in memory", "segment", seg.path, "err", err)
		s.Release(blockRef(seg.seq, off), n)
		s.metrics.blockStoreFallbacks.WithLabelValues(blockFallbackError).Inc()
		return 0, b
	}
	// The full slice expression keeps an append from writing to the
	// mapping.
	start := off + blockHeaderSize
	return blockRef(seg.seq, off), seg.data[start : start+n : start+n]
}

// reserve reserves room for a block of n bytes in the active segment, which
// it creates if needed, or returns why the block stays on the heap. It must
// be called with the lock held.
func (s *blockStore) reserve(n int) (*blockSegment, int, string) {
	size := n + blockHeaderSize
	switch {
	case !s.open:
		return nil, 0, blockFallbackClosed
	case n == 0 || size > s.segmentSize:
		return nil, 0, blockFallbackTooLarge
	}
	if s.active != nil && s.active.next+size > len(s.active.data) {
		s.seal(s.active)
	}
	if s.active == nil {
		if reason := s.createSegment(); reason != "" {
			return nil, 0, reason
		}
	}
	seg := s.active
	off := seg.next
	seg.next += size
	seg.live += size
	seg.dirty = true
	s.live += int64(size)
	s.updateMetrics()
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
	s.updateMetrics()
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

// seal stops writing to seg. It must be called with the lock held.
func (s *blockStore) seal(seg *blockSegment) {
	seg.sealed = true
	if s.active == seg {
		s.active = nil
	}
	if seg.live == 0 {
		s.died(seg)
	}
}

// died records that seg's last live block is gone, and removes seg if no
// checkpoint that the directory keeps can reference it. It must be called
// with the lock held.
func (s *blockStore) died(seg *blockSegment) {
	seg.diedAt = max(seg.diedAt, s.begun)
	s.removeIfUnreferenced(seg)
}

// removeIfUnreferenced removes seg if it is dead and both kept checkpoints
// began after it died. A segment that died before any checkpoint began goes
// at once. It must be called with the lock held.
func (s *blockStore) removeIfUnreferenced(seg *blockSegment) {
	if seg.dead() && (seg.diedAt == 0 || s.completed[1] > seg.diedAt) {
		s.deleteSegment(seg)
	}
}

// deleteSegment unmaps and removes seg. Nothing may read its blocks any more.
// It must be called with the lock held.
func (s *blockStore) deleteSegment(seg *blockSegment) {
	err := s.closeSegment(seg)
	if rmErr := os.Remove(seg.path); rmErr != nil && !os.IsNotExist(rmErr) {
		err = errors.Join(err, rmErr)
	}
	if err != nil {
		level.Warn(s.logger).Log("msg", "failed to remove a block segment", "segment", seg.path, "err", err)
	}
	delete(s.segments, seg.seq)
	s.size -= int64(len(seg.data))
	s.updateMetrics()
}

// closeSegment unmaps seg and closes its file. It must be called with the
// lock held.
func (s *blockStore) closeSegment(seg *blockSegment) error {
	err := seg.m.Close()
	if seg.f != nil {
		err = errors.Join(err, seg.f.Close())
	}
	return err
}

// Release implements chunkenc.BlockStore.
func (s *blockStore) Release(ref chunkenc.BlockRef, n int) {
	seq, _ := splitBlockRef(ref)
	size := n + blockHeaderSize
	s.mtx.Lock()
	defer s.mtx.Unlock()
	seg, ok := s.segments[seq]
	if !ok || seg.live < size {
		// A release of a block that the store does not hold would remove a
		// segment that other blocks still read.
		level.Error(s.logger).Log("msg", "released a block that the block store does not hold, so it is ignored", "segment", seq, "bytes", n)
		s.metrics.blockStoreBadReleases.Inc()
		return
	}
	seg.live -= size
	s.live -= int64(size)
	s.updateMetrics()
	if seg.dead() {
		s.died(seg)
	}
}

// lookup returns the n bytes of the block at ref, which a checkpoint
// references, once it checked them against the block's header, or
// errBadBlock. The block stays dead until retain.
func (s *blockStore) lookup(ref chunkenc.BlockRef, n int) ([]byte, error) {
	seq, off := splitBlockRef(ref)
	s.mtx.Lock()
	seg, ok := s.segments[seq]
	s.mtx.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: no segment %d", errBadBlock, seq)
	}
	start := off + blockHeaderSize
	if off < 0 || start+n > len(seg.data) {
		return nil, fmt.Errorf("%w: a block past the end of segment %d", errBadBlock, seq)
	}
	header := seg.data[off:start]
	b := seg.data[start : start+n : start+n]
	if int(binary.LittleEndian.Uint32(header[:4])) != n || binary.LittleEndian.Uint32(header[4:]) != crc32.Checksum(b, blockCRCTable) {
		return nil, fmt.Errorf("%w: a block of segment %d", errBadBlock, seq)
	}
	return b, nil
}

// retain makes the n bytes of the block at ref, which lookup checked, live
// again, for a restored chunk, which releases it in turn.
func (s *blockStore) retain(ref chunkenc.BlockRef, n int) {
	seq, _ := splitBlockRef(ref)
	size := n + blockHeaderSize
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if seg, ok := s.segments[seq]; ok {
		seg.live += size
		s.live += int64(size)
		s.updateMetrics()
	}
}

// beginCheckpoint records that checkpoint seq begins, so a segment whose
// last block is released from now on stays until two later checkpoints
// completed.
func (s *blockStore) beginCheckpoint(seq uint64) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.begun = max(s.begun, seq)
}

// sync makes the blocks written since the last sync durable, so the
// checkpoint that references them is not renamed before them. Nothing
// removes a segment meanwhile: a segment that dies while a checkpoint is
// running stays until later checkpoints completed.
func (s *blockStore) sync() error {
	s.mtx.Lock()
	var dirty []*blockSegment
	for _, seg := range s.segments {
		if seg.dirty {
			seg.dirty = false
			dirty = append(dirty, seg)
		}
	}
	s.mtx.Unlock()
	var errs []error
	for _, seg := range dirty {
		if err := seg.f.Sync(); err != nil {
			s.mtx.Lock()
			seg.dirty = true
			s.mtx.Unlock()
			errs = append(errs, fmt.Errorf("failed to sync %s: %w", seg.path, err))
		}
	}
	return errors.Join(errs...)
}

// checkpointDone records that checkpoint seq completed, and removes the
// dead segments that no kept checkpoint can reference any more.
func (s *blockStore) checkpointDone(seq uint64) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if seq > s.completed[0] {
		s.completed = [2]uint64{seq, s.completed[0]}
	}
	for _, seg := range s.segments {
		s.removeIfUnreferenced(seg)
	}
}

// removeOnClose makes close remove every segment, as a prepared stop does once
// it removed the checkpoints that reference them.
func (s *blockStore) removeOnClose() {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.wipe = true
}

// close unmaps every segment, and keeps the files for the next start, unless
// removeOnClose was called. Nothing may read a block it holds any more, so it
// is called once every chunk was released.
func (s *blockStore) close() {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.live > 0 {
		level.Warn(s.logger).Log("msg", "closing the block store with live blocks", "bytes", s.live)
	}
	for _, seg := range s.segments {
		if s.wipe {
			s.deleteSegment(seg)
			continue
		}
		if err := s.closeSegment(seg); err != nil {
			level.Warn(s.logger).Log("msg", "failed to close a block segment", "segment", seg.path, "err", err)
		}
		delete(s.segments, seg.seq)
	}
	s.active, s.open, s.live, s.size = nil, false, 0, 0
	s.updateMetrics()
}

// cool tells the kernel that the pages of the segments are unlikely to be
// read soon, after a checkpoint read some of them, so they leave the working
// set first (see adviseCold).
func (s *blockStore) cool() {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	for _, seg := range s.segments {
		adviseCold(seg.data[:seg.next])
	}
}

// updateMetrics sets the store's gauges. It must be called with the lock
// held.
func (s *blockStore) updateMetrics() {
	s.metrics.blockStoreLiveBytes.Set(float64(s.live))
	s.metrics.blockStoreSegmentBytes.Set(float64(s.size))
	s.metrics.blockStoreSegments.Set(float64(len(s.segments)))
}

// blockRef returns the ref of the block whose header is at off in segment
// seq. Segments are numbered from 1, so no ref is zero.
func blockRef(seq uint32, off int) chunkenc.BlockRef {
	return chunkenc.BlockRef(uint64(seq)<<32 | uint64(off))
}

func splitBlockRef(ref chunkenc.BlockRef) (seq uint32, off int) {
	return uint32(ref >> 32), int(uint64(ref) & math.MaxUint32)
}
