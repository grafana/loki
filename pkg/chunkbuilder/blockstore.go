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

	"github.com/grafana/loki/v3/pkg/chunkenc"
)

const (
	// blockStoreDir is the block store's directory, in the checkpoint
	// directory.
	blockStoreDir = "chunks"
	// blockStoreRetryPeriod is how long a block store keeps blocks on the
	// heap after it failed to create a chunk file, before it tries again.
	blockStoreRetryPeriod = 30 * time.Second
	// blockHeaderSize is the size of the header before each block in a
	// chunk file: the block's length and its CRC32C, little-endian.
	blockHeaderSize = 8
	// blockFileSlack is the room in a chunk file for the headers of its
	// blocks, beyond the target chunk size, which bounds the blocks of a chunk.
	blockFileSlack = 64 << 10
)

// What a block store left on the heap: a cut block, or an encoded chunk.
const (
	blockFallbackBlock   = "block"
	blockFallbackEncoded = "encoded"
)

var blockFallbackKinds = []string{blockFallbackBlock, blockFallbackEncoded}

// Why a block store left a block or an encoded chunk on the heap.
const (
	blockFallbackFull     = "full"      // There are -chunk-builder.block-store-max-files files.
	blockFallbackError    = "error"     // Creating a file or writing to it failed.
	blockFallbackTooLarge = "too_large" // The block or the encoded chunk does not fit the rest of its file.
	blockFallbackClosed   = "closed"    // The store or the chunk's file is closed.
)

var blockFallbackReasons = []string{blockFallbackFull, blockFallbackError, blockFallbackTooLarge, blockFallbackClosed}

var blockCRCTable = crc32.MakeTable(crc32.Castagnoli)

// errBadBlock means a checkpoint references a block of a block store, which
// this version does not read: its checkpoints hold the blocks.
var errBadBlock = errors.New("the checkpoint references a block of a block store")

// blockFileSize returns the size of a chunk file for chunks of targetSize:
// room for the chunk's blocks, which the target size bounds, for the blocks
// that a reorder writes again when the chunk closes, for the encoded chunk,
// and for their headers. Files are sparse, so the room costs no disk until it
// is written.
func blockFileSize(targetSize int) int {
	return 3*targetSize + blockFileSlack
}

// blockStores gives each chunk the store of the blocks that it cuts. The
// block store and the test stores implement it.
type blockStores interface {
	// forChunk returns the store of a new chunk of the stream with key, or
	// nil to keep its blocks on the heap.
	forChunk(key uint64) chunkBlockStore
}

// A chunkBlockStore holds the cut blocks of one chunk, from its first block
// until it is flushed or discarded, and its encoded form while it uploads.
type chunkBlockStore interface {
	chunkenc.BlockStore
	// encodeArea returns n writable bytes for the chunk's encoded form, which
	// keep it until close, or nil to encode it on the heap.
	encodeArea(n int) []byte
	// encodedOnHeap counts an encoded chunk that outgrew its area, and so
	// moved to the heap.
	encodedOnHeap()
	// close frees the store once nothing reads the chunk any more: its
	// blocks were released, its encoded form uploaded, and it is never read
	// again.
	close()
}

// A blockStore keeps the compressed blocks that each chunk cuts in a file of
// the chunk's own, so the chunks that the chunk-builder holds, open or waiting
// to be flushed, keep only their heads and their blocks' metadata on the
// heap, and the chunk is encoded into the same file, so it uploads from
// there. A chunk's file, named after its stream's key and a generation, is
// sparse, sized to hold the largest chunk, and mapped once, read-write. A
// block is written with pwrite after a header with its length and checksum,
// so a full or failing disk is an error, which leaves the block on the heap,
// rather than a fault, and is read through the mapping. The encoded chunk is
// written through the mapping, to a range that is first reserved on disk. The
// file lives as long as its chunk: the stream's next chunk gets another one,
// and a flushed or discarded chunk's file is removed. Checkpoints copy the
// blocks, so the files are scratch.
type blockStore struct {
	dir      string
	fileSize int
	maxFiles int
	metrics  *metrics
	logger   log.Logger

	mtx  sync.Mutex
	open bool
	// gen numbers the chunks, so no two files ever share a name.
	gen uint64
	// chunks holds the store of every chunk that is not closed.
	chunks map[*chunkFile]struct{}
	// files is the number of files that exist, live the bytes of the live
	// blocks and their headers, and encoded those of the encoded chunks.
	files   int
	live    int64
	encoded int64
	// retryAt is when the store tries to create a file again after a
	// failure.
	retryAt time.Time
}

// A chunkFile holds the cut blocks of one chunk. Its own lock guards it; the
// chunk's stream lock or its encodeMtx already serialize its callers.
type chunkFile struct {
	store *blockStore
	key   uint64
	gen   uint64

	mtx sync.Mutex
	// f writes the file, and data maps it, once the first block is stored.
	f    *os.File
	data []byte
	// next is where the next block or encoded chunk goes, live the bytes of
	// the live blocks and their headers, and encoded those of the encoded
	// chunk.
	next, live, encoded int
	closed              bool
}

var (
	_ blockStores     = (*blockStore)(nil)
	_ chunkBlockStore = (*chunkFile)(nil)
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
		chunks:   map[*chunkFile]struct{}{},
	}
}

// start creates the directory and removes the files of an earlier process.
func (s *blockStore) start() error {
	if err := mmapSupported(); err != nil {
		return err
	}
	if err := os.RemoveAll(s.dir); err != nil {
		return fmt.Errorf("failed to remove the old chunk files: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return fmt.Errorf("failed to create the block store directory: %w", err)
	}
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.open = true
	return nil
}

// forChunk implements blockStores. The file is created at the chunk's first
// block.
func (s *blockStore) forChunk(key uint64) chunkBlockStore {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if !s.open {
		return nil
	}
	s.gen++
	f := &chunkFile{store: s, key: key, gen: s.gen}
	s.chunks[f] = struct{}{}
	return f
}

// Store implements chunkenc.BlockStore.
func (f *chunkFile) Store(b []byte) (chunkenc.BlockRef, []byte) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	n := len(b)
	size := n + blockHeaderSize
	reason := ""
	switch {
	case f.closed:
		reason = blockFallbackClosed
	case f.data == nil:
		reason = f.store.create(f)
	}
	if reason == "" && f.next+size > len(f.data) {
		reason = blockFallbackTooLarge
	}
	if reason != "" {
		f.store.fallback(blockFallbackBlock, reason)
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
		level.Warn(f.store.logger).Log("msg", "failed to write a block to its chunk file, so it stays in memory", "stream", f.key, "err", err)
		f.store.fallback(blockFallbackBlock, blockFallbackError)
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

// encodeArea implements chunkBlockStore: it returns the n bytes after the
// chunk's blocks, reserved on disk, so the encoded chunk can be written
// through the mapping without a fault on a full disk. Blocks stored after it
// go after it.
func (f *chunkFile) encodeArea(n int) []byte {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	reason := ""
	switch {
	case f.closed:
		reason = blockFallbackClosed
	case f.data == nil:
		reason = f.store.create(f)
	}
	if reason == "" && f.next+n > len(f.data) {
		reason = blockFallbackTooLarge
	}
	if reason == "" {
		if err := reserve(f.f, int64(f.next), int64(n)); err != nil {
			level.Warn(f.store.logger).Log("msg", "failed to reserve the disk space of an encoded chunk, so it is encoded in memory", "stream", f.key, "err", err)
			reason = blockFallbackError
		}
	}
	if reason != "" {
		f.store.fallback(blockFallbackEncoded, reason)
		return nil
	}
	off := f.next
	f.next += n
	f.encoded += n
	f.store.addEncoded(n)
	return f.data[off : off+n : off+n]
}

// encodedOnHeap implements chunkBlockStore.
func (f *chunkFile) encodedOnHeap() {
	f.store.fallback(blockFallbackEncoded, blockFallbackTooLarge)
}

func (s *blockStore) fallback(kind, reason string) {
	s.metrics.blockStoreFallbacks.WithLabelValues(kind, reason).Inc()
}

// create creates and maps f's file, or returns why it cannot.
func (s *blockStore) create(f *chunkFile) string {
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
	path := filepath.Join(s.dir, fmt.Sprintf("%016x-%d", f.key, f.gen))
	file, data, err := createChunkFile(path, s.fileSize)
	if err != nil {
		level.Warn(s.logger).Log("msg", "failed to create a chunk file, so blocks stay in memory for a while", "retry_in", blockStoreRetryPeriod, "err", err)
		s.retryAt = now.Add(blockStoreRetryPeriod)
		return blockFallbackError
	}
	f.f, f.data = file, data
	s.files++
	s.metrics.blockStoreFiles.Set(float64(s.files))
	return ""
}

// createChunkFile creates the sparse file at path, of size bytes, and maps
// it. Reads only touch the parts that were written, so its holes are never
// read.
func createChunkFile(path string, size int) (_ *os.File, _ []byte, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o640)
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
		return nil, nil, fmt.Errorf("failed to size the chunk file: %w", err)
	}
	data, err := mapFile(f, size)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to map the chunk file: %w", err)
	}
	return f, data, nil
}

// Release implements chunkenc.BlockStore. The file keeps its space until
// the chunk closes it.
func (f *chunkFile) Release(ref chunkenc.BlockRef, n int) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	size := n + blockHeaderSize
	if ref == 0 || f.live < size {
		// A release of a block that the file does not hold means that
		// something reads blocks that it does not account for.
		level.Error(f.store.logger).Log("msg", "released a block that its chunk file does not hold, so it is ignored", "stream", f.key, "bytes", n)
		f.store.metrics.blockStoreBadReleases.Inc()
		return
	}
	f.live -= size
	f.store.addLive(-size)
}

// close implements chunkBlockStore: it unmaps and removes the file. Nothing
// may read its blocks any more.
func (f *chunkFile) close() {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	if f.closed {
		return
	}
	f.closed = true
	f.store.drop(f)
}

// drop forgets f, unmaps it and removes its file. It must be called with f's
// lock held.
func (s *blockStore) drop(f *chunkFile) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	delete(s.chunks, f)
	if f.live > 0 {
		level.Warn(s.logger).Log("msg", "removing a chunk file with live blocks", "stream", f.key, "bytes", f.live)
		s.live -= int64(f.live)
		f.live = 0
		s.metrics.blockStoreLiveBytes.Set(float64(s.live))
	}
	if f.encoded > 0 {
		s.encoded -= int64(f.encoded)
		f.encoded = 0
		s.metrics.blockStoreEncodedBytes.Set(float64(s.encoded))
	}
	if f.data == nil {
		return
	}
	err := errors.Join(unmapFile(f.data), f.f.Close(), os.Remove(f.f.Name()))
	if err != nil {
		level.Warn(s.logger).Log("msg", "failed to remove a chunk file", "stream", f.key, "err", err)
	}
	f.f, f.data = nil, nil
	s.files--
	s.metrics.blockStoreFiles.Set(float64(s.files))
}

func (s *blockStore) addLive(n int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.live += int64(n)
	s.metrics.blockStoreLiveBytes.Set(float64(s.live))
}

func (s *blockStore) addEncoded(n int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.encoded += int64(n)
	s.metrics.blockStoreEncodedBytes.Set(float64(s.encoded))
}

// chunkFiles returns the store of every chunk that is not closed.
func (s *blockStore) chunkFiles() []*chunkFile {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	out := make([]*chunkFile, 0, len(s.chunks))
	for f := range s.chunks {
		out = append(out, f)
	}
	return out
}

// close removes every chunk file. Nothing may read a block it holds any more,
// so it is called once every chunk was released.
func (s *blockStore) close() {
	s.mtx.Lock()
	if s.live > 0 {
		level.Warn(s.logger).Log("msg", "closing the block store with live blocks", "bytes", s.live)
	}
	s.open = false
	s.mtx.Unlock()
	for _, f := range s.chunkFiles() {
		f.close()
	}
}

// cool tells the kernel that the pages of the chunk files are unlikely to be
// read soon, after a checkpoint read them, so they leave the working set
// first (see adviseCold).
func (s *blockStore) cool() {
	for _, f := range s.chunkFiles() {
		f.mtx.Lock()
		if f.data != nil {
			adviseCold(f.data[:f.next])
		}
		f.mtx.Unlock()
	}
}
