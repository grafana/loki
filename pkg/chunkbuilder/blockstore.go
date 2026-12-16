package chunkbuilder

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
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
	blockStoreDir = "streams"
	// blockStoreRetryPeriod is how long a block store keeps blocks on the
	// heap after it failed to create a stream file, before it tries again.
	blockStoreRetryPeriod = 30 * time.Second
	// blockHeaderSize is the size of the header before each block in a
	// stream file: the block's length and its CRC32C, little-endian.
	blockHeaderSize = 8
	// blockFileSlack is the room in a stream file for the headers of its
	// blocks, beyond the target chunk size, which bounds the blocks of a chunk.
	blockFileSlack = 64 << 10
)

// Why a block store left a block on the heap.
const (
	blockFallbackFull      = "full"      // There are -chunk-builder.block-store-max-files files.
	blockFallbackError     = "error"     // Creating a file or writing to it failed.
	blockFallbackTooLarge  = "too_large" // The block does not fit the rest of its file.
	blockFallbackClosed    = "closed"    // The store or the stream's file is closed.
	blockFallbackCollision = "collision" // Another live stream has the same key.
)

var blockFallbackReasons = []string{blockFallbackFull, blockFallbackError, blockFallbackTooLarge, blockFallbackClosed, blockFallbackCollision}

var blockCRCTable = crc32.MakeTable(crc32.Castagnoli)

// errBadBlock means a checkpoint references a block of a block store, which
// this version does not read: its checkpoints hold the blocks.
var errBadBlock = errors.New("the checkpoint references a block of a block store")

// blockStores gives each stream the store of the blocks that its open chunk
// cuts. The block store and the test stores implement it.
type blockStores interface {
	// forStream returns the store of the stream with key, or nil to keep
	// its blocks on the heap.
	forStream(key uint64) streamBlockStore
}

// A streamBlockStore holds the cut blocks of a stream's open chunk.
type streamBlockStore interface {
	chunkenc.BlockStore
	// remove frees the store, once the stream has no chunks.
	remove()
}

// A blockStore keeps the compressed blocks that each stream's open chunk
// cuts in a file of the stream's own, so the chunks that the chunk-builder
// builds keep only their heads and their blocks' metadata on the heap. A
// stream's file, named after its key, is sparse, sized to the largest chunk,
// and mapped once, read-only. A block is written with pwrite after a header
// with its length and checksum, so a full or failing disk is an error, which
// leaves the block on the heap, rather than a fault, and is read through the
// mapping. When the chunk is finalized, its blocks move to the heap, as the
// chunk waits to be flushed, and the file starts again from zero for the next
// chunk. Checkpoints copy the blocks, so the files are scratch.
type blockStore struct {
	dir      string
	fileSize int
	maxFiles int
	metrics  *metrics
	logger   log.Logger

	mtx  sync.Mutex
	open bool
	// streams holds the store of every live stream, by key.
	streams map[uint64]*streamFile
	// files is the number of files that exist, and live the bytes of the
	// live blocks and their headers.
	files int
	live  int64
	// retryAt is when the store tries to create a file again after a
	// failure.
	retryAt time.Time
}

// A streamFile holds the cut blocks of one stream's open chunk. Its own lock
// guards it; the stream's lock already serializes its callers.
type streamFile struct {
	store *blockStore
	key   uint64

	mtx sync.Mutex
	// f writes the file, and m maps it, once the first block is stored.
	f    *os.File
	m    *fileutil.MmapFile
	data []byte
	// next is where the next block goes, and live the bytes of the live
	// blocks and their headers.
	next, live int
	removed    bool
}

var (
	_ blockStores      = (*blockStore)(nil)
	_ streamBlockStore = (*streamFile)(nil)
)

// newBlockStore returns a store of files in dir, each of fileSize bytes, and
// at most maxFiles of them.
func newBlockStore(dir string, fileSize, maxFiles int, m *metrics, logger log.Logger) *blockStore {
	return &blockStore{
		dir:      dir,
		fileSize: fileSize,
		maxFiles: maxFiles,
		metrics:  m,
		logger:   logger,
		streams:  map[uint64]*streamFile{},
	}
}

// start creates the directory and removes the files of an earlier process.
func (s *blockStore) start() error {
	if err := os.RemoveAll(s.dir); err != nil {
		return fmt.Errorf("failed to remove the old stream files: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return fmt.Errorf("failed to create the block store directory: %w", err)
	}
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.open = true
	return nil
}

// forStream implements blockStores. The file is created on the stream's
// first block.
func (s *blockStore) forStream(key uint64) streamBlockStore {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if !s.open {
		return nil
	}
	if _, ok := s.streams[key]; ok {
		// Two live streams with one key would share a file.
		s.metrics.blockStoreFallbacks.WithLabelValues(blockFallbackCollision).Inc()
		return nil
	}
	f := &streamFile{store: s, key: key}
	s.streams[key] = f
	return f
}

// Store implements chunkenc.BlockStore.
func (f *streamFile) Store(b []byte) (chunkenc.BlockRef, []byte) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	n := len(b)
	size := n + blockHeaderSize
	reason := ""
	switch {
	case f.removed:
		reason = blockFallbackClosed
	case f.data == nil:
		reason = f.store.create(f)
	}
	if reason == "" && f.next+size > len(f.data) {
		reason = blockFallbackTooLarge
	}
	if reason != "" {
		f.store.metrics.blockStoreFallbacks.WithLabelValues(reason).Inc()
		return 0, b
	}
	var header [blockHeaderSize]byte
	binary.LittleEndian.PutUint32(header[:4], uint32(n))
	binary.LittleEndian.PutUint32(header[4:], crc32.Checksum(b, blockCRCTable))
	off := f.next
	_, err := f.f.WriteAt(header[:], int64(off))
	if err == nil {
		_, err = f.f.WriteAt(b, int64(off+blockHeaderSize))
	}
	if err != nil {
		level.Warn(f.store.logger).Log("msg", "failed to write a block to its stream file, so it stays in memory", "stream", f.key, "err", err)
		f.store.metrics.blockStoreFallbacks.WithLabelValues(blockFallbackError).Inc()
		return 0, b
	}
	f.next += size
	f.live += size
	f.store.addLive(size)
	start := off + blockHeaderSize
	// The full slice expression keeps an append from writing to the
	// mapping. Offsets start at 0, and a zero ref means the heap.
	return chunkenc.BlockRef(off + 1), f.data[start : start+n : start+n]
}

// create creates and maps f's file, or returns why it cannot.
func (s *blockStore) create(f *streamFile) string {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	now := time.Now()
	switch {
	case !s.open:
		return blockFallbackClosed
	case s.files >= s.maxFiles:
		return blockFallbackFull
	case now.Before(s.retryAt):
		return blockFallbackError
	}
	path := filepath.Join(s.dir, fmt.Sprintf("%016x", f.key))
	file, m, err := createStreamFile(path, s.fileSize)
	if err != nil {
		level.Warn(s.logger).Log("msg", "failed to create a stream file, so blocks stay in memory for a while", "retry_in", blockStoreRetryPeriod, "err", err)
		s.retryAt = now.Add(blockStoreRetryPeriod)
		return blockFallbackError
	}
	f.f, f.m, f.data = file, m, m.Bytes()
	s.files++
	s.metrics.blockStoreFiles.Set(float64(s.files))
	return ""
}

// createStreamFile creates the sparse file at path, of size bytes, and maps
// it. Reads only touch the parts that pwrite wrote, so its holes are never
// read.
func createStreamFile(path string, size int) (_ *os.File, _ *fileutil.MmapFile, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()
	if err := f.Truncate(int64(size)); err != nil {
		return nil, nil, fmt.Errorf("failed to size the stream file: %w", err)
	}
	m, err := fileutil.OpenMmapFileWithSize(path, size)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to map the stream file: %w", err)
	}
	return f, m, nil
}

// Release implements chunkenc.BlockStore. Once no block is live, the file
// starts again from zero for the stream's next chunk.
func (f *streamFile) Release(ref chunkenc.BlockRef, n int) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	size := n + blockHeaderSize
	if ref == 0 || f.live < size {
		// A release of a block that the file does not hold would let the
		// next chunk overwrite blocks that are still read.
		level.Error(f.store.logger).Log("msg", "released a block that its stream file does not hold, so it is ignored", "stream", f.key, "bytes", n)
		f.store.metrics.blockStoreBadReleases.Inc()
		return
	}
	f.live -= size
	f.store.addLive(-size)
	if f.live == 0 {
		f.next = 0
	}
}

// remove implements streamBlockStore: it unmaps and removes the file.
// Nothing may read its blocks any more.
func (f *streamFile) remove() {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	if f.removed {
		return
	}
	f.removed = true
	f.store.dropStream(f)
}

// dropStream forgets f, unmaps it and removes its file. It must be called
// with f's lock held.
func (s *blockStore) dropStream(f *streamFile) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.streams[f.key] == f {
		delete(s.streams, f.key)
	}
	if f.live > 0 {
		level.Warn(s.logger).Log("msg", "removing a stream file with live blocks", "stream", f.key, "bytes", f.live)
		s.live -= int64(f.live)
		f.live = 0
		s.metrics.blockStoreLiveBytes.Set(float64(s.live))
	}
	if f.data == nil {
		return
	}
	err := errors.Join(f.m.Close(), f.f.Close(), os.Remove(f.f.Name()))
	if err != nil {
		level.Warn(s.logger).Log("msg", "failed to remove a stream file", "stream", f.key, "err", err)
	}
	f.f, f.m, f.data = nil, nil, nil
	s.files--
	s.metrics.blockStoreFiles.Set(float64(s.files))
}

func (s *blockStore) addLive(n int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.live += int64(n)
	s.metrics.blockStoreLiveBytes.Set(float64(s.live))
}

// close removes every stream file. Nothing may read a block it holds any
// more, so it is called once every chunk was released.
func (s *blockStore) close() {
	s.mtx.Lock()
	if s.live > 0 {
		level.Warn(s.logger).Log("msg", "closing the block store with live blocks", "bytes", s.live)
	}
	s.open = false
	streams := make([]*streamFile, 0, len(s.streams))
	for _, f := range s.streams {
		streams = append(streams, f)
	}
	s.mtx.Unlock()
	for _, f := range streams {
		f.remove()
	}
}

// cool tells the kernel that the pages of the stream files are unlikely to be
// read soon, after a checkpoint read them, so they leave the working set
// first (see adviseCold).
func (s *blockStore) cool() {
	s.mtx.Lock()
	streams := make([]*streamFile, 0, len(s.streams))
	for _, f := range s.streams {
		streams = append(streams, f)
	}
	s.mtx.Unlock()
	for _, f := range streams {
		f.mtx.Lock()
		if f.data != nil {
			adviseCold(f.data[:f.next])
		}
		f.mtx.Unlock()
	}
}
