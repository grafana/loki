package chunkbuilder

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/grafana/loki/v3/pkg/chunkenc"
)

const (
	// blockStoreDir is the block store's directory, in the checkpoint
	// directory. Its name is the store's own, so it never meets another
	// directory, such as the chunks directory of a filesystem object store
	// under the same path.
	blockStoreDir = "block-store"
	// dirLockName is the file of the checkpoint directory's lock (see
	// lockDirectory).
	dirLockName = "lock"
	// blockStoreRetryPeriod is how long a block store keeps blocks on the
	// heap after it failed to create a chunk file, before it tries again.
	blockStoreRetryPeriod = 30 * time.Second
	// blockHeaderSize is the size of the header before each block in a
	// chunk file: the block's length and its CRC32C, little-endian.
	blockHeaderSize = 8
	// blockFileSlack is the room in a chunk file for the headers of its
	// blocks, beyond the target chunk size, which bounds the blocks of a chunk.
	blockFileSlack = 64 << 10
	// headStep is how much of a chunk file's head area the store reserves on
	// disk at a time.
	headStep = 64 << 10
	// headAreaBlocks is the size of a chunk file's head area, in blocks: a
	// head holds a block's worth of entries, plus the bytes that encode them.
	headAreaBlocks = 4
)

// What a block store left on the heap: a cut block, an encoded chunk, a
// chunk's head, or its symbols.
const (
	blockFallbackBlock   = "block"
	blockFallbackEncoded = "encoded"
	blockFallbackHead    = "head"
	blockFallbackSymbols = "symbols"
)

var blockFallbackKinds = []string{blockFallbackBlock, blockFallbackEncoded, blockFallbackHead, blockFallbackSymbols}

// Why a block store left a block or an encoded chunk on the heap.
const (
	blockFallbackFull     = "full"      // There are -chunk-builder.block-store-max-files files.
	blockFallbackError    = "error"     // Creating a file or writing to it failed.
	blockFallbackTooLarge = "too_large" // The block, the encoded chunk or the head does not fit the rest of its file or area.
	blockFallbackClosed   = "closed"    // The store or the chunk's file is closed.
)

var blockFallbackReasons = []string{blockFallbackFull, blockFallbackError, blockFallbackTooLarge, blockFallbackClosed}

var blockCRCTable = crc32.MakeTable(crc32.Castagnoli)

// errBadBlock means a checkpoint references a block of a block store, which
// this version does not read: its checkpoints hold the blocks.
var errBadBlock = errors.New("the checkpoint references a block of a block store")

// errCorruptChunkFile means a chunk file does not hold what was written to it,
// as after a write that failed in the kernel's writeback: the chunk is lost
// here, and only consuming its records again, after a restart, rebuilds it.
var errCorruptChunkFile = errors.New("a chunk file does not hold what was written to it; restart the chunk-builder to build the chunk again from Kafka")

// errCorruptEncoded means an encoded chunk does not match its checksum, as
// after its bytes in its chunk file were lost. Encoding it again from its
// blocks, which verify checks, may succeed.
var errCorruptEncoded = errors.New("an encoded chunk does not match its checksum")

// errNoHeadRoom means a chunk file cannot hold more of its chunk's head, which
// then moves to the heap until its next cut.
var errNoHeadRoom = errors.New("the chunk file cannot hold more of the head")

// errNoSymbolRoom means a chunk file cannot hold more of its chunk's symbols,
// which then move to the heap.
var errNoSymbolRoom = errors.New("the chunk file cannot hold more of the symbols")

// blockFileSize returns the size of a chunk file for chunks of targetSize:
// room for the chunk's blocks, which the target size bounds, for the blocks
// that a reorder writes again when the chunk closes, for the encoded chunk,
// and for their headers. Files are sparse, so the room costs no disk until it
// is written.
func blockFileSize(targetSize int) int {
	return 3*targetSize + blockFileSlack
}

// chunkFileSizes are the sizes of the areas of a chunk file: its blocks and
// its encoded chunk, its head, and its structured metadata symbols, each
// after the one before. A head or symbols area of 0 keeps those on the heap.
type chunkFileSizes struct {
	blocks, head, symbols int
}

// chunkFileSizesFor returns the sizes of the chunk files with cfg. The target
// size bounds a chunk's symbols, as it bounds its blocks, and their length
// prefixes double them at most, for labels of a byte.
func chunkFileSizesFor(cfg Config) chunkFileSizes {
	sizes := chunkFileSizes{blocks: blockFileSize(cfg.TargetChunkSize)}
	if cfg.BlockStoreHeads {
		sizes.head = headAreaBlocks * cfg.BlockSize
	}
	if cfg.BlockStoreSymbols {
		sizes.symbols = 2*cfg.TargetChunkSize + blockFileSlack
	}
	return sizes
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
	// verify checks that the store holds the chunk's blocks as they were
	// stored, first syncing them to disk if sync, which reports any write
	// that failed since, and returns errCorruptChunkFile if not.
	verify(sync bool) error
	// close frees the store once nothing reads the chunk any more: its
	// blocks were released, its encoded form uploaded, and it is never read
	// again.
	close()
}

// A blockStore keeps the compressed blocks that each chunk cuts in a file of
// the chunk's own, so the chunks that the chunk-builder holds, open or waiting
// to be flushed, keep only their heads and their blocks' metadata on the
// heap, and the chunk is encoded into the same file, so it uploads from
// there. With a head area, the file holds the chunk's head too, so the heap
// keeps only 16 bytes for each of its entries (see chunkenc.HeadStore). A
// chunk's file, named after its stream's key and a generation, is sparse,
// sized to hold the largest chunk, and mapped once, read-write. A block is
// written with pwrite after a header with its length and checksum, so a full
// or failing disk is an error, which leaves the block on the heap, rather
// than a fault, and is read through the mapping. The encoded chunk and the
// head are written through the mapping, to ranges that are first reserved on
// disk. The file lives as long as its chunk: the stream's next chunk gets another one,
// and a flushed or discarded chunk's file is removed. Checkpoints copy the
// blocks, so the files are scratch.
type blockStore struct {
	dir string
	// fileSize is the size of a file's blocks and encoded chunk, headSize
	// that of its head area, which follows them, or 0 to keep heads on the
	// heap, and symbolsSize that of its symbols area, which follows the
	// head's, or 0 to keep symbols on the heap.
	fileSize    int
	headSize    int
	symbolsSize int
	maxFiles    int
	metrics     *metrics
	logger      log.Logger

	mtx  sync.Mutex
	open bool
	// gen numbers the chunks, so no two files ever share a name.
	gen uint64
	// chunks holds the store of every chunk that is not closed.
	chunks map[*chunkFile]struct{}
	// files is the number of files that exist, live the bytes of the live
	// blocks and their headers, encoded those of the encoded chunks, and head
	// and symbols those reserved for heads and symbols.
	files   int
	live    int64
	encoded int64
	head    int64
	symbols int64
	// retryAt is when the store tries to create a file again after a
	// failure, and reserveRetryAt when it tries to reserve an area again.
	retryAt        time.Time
	reserveRetryAt time.Time
	// reserve reserves disk space (see reserveArea), and noReserve means the
	// filesystem cannot, so chunks keep their heads, symbols and encoded
	// form on the heap.
	reserve   func(f *os.File, off, n int64) error
	noReserve bool
	// copyOnWrite names the filesystem of dir if it writes a page again to
	// a new place (see probeReserve).
	copyOnWrite func(dir string) (string, bool)
	// syncFile syncs a chunk file, and syncFS the store's whole filesystem,
	// through dir, its directory, open from start to close. Each reports a
	// write that failed since, only once.
	syncFile func(f *os.File) error
	syncFS   func(dir *os.File) error
	dirFile  *os.File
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
	// the live blocks and their headers, encoded those of the encoded chunk,
	// and head and symbols those of the head and symbols areas that are
	// reserved on disk.
	next, live, encoded, head, symbols int
	closed                             bool
	// sums holds the CRC32C of every live block when it was stored, by the
	// offset of its header, so verify can tell a block that the file lost.
	sums map[int]blockSum
	// lost is set once a sync of the file failed or a block failed its
	// checksum, for good: the kernel reports a failed write only once, and
	// what the file lost may be in its head or symbols, which hold no
	// checksums.
	lost bool
}

// blockSum is the size and CRC32C of a stored block.
type blockSum struct {
	n   int
	crc uint32
}

var (
	_ blockStores          = (*blockStore)(nil)
	_ chunkBlockStore      = (*chunkFile)(nil)
	_ chunkenc.HeadStore   = (*chunkFile)(nil)
	_ chunkenc.SymbolStore = (*chunkFile)(nil)
	_ chunkBlockStore      = blocksOnly{}
	_ chunkenc.HeadStore   = headsOnly{}
	_ chunkenc.SymbolStore = symbolsOnly{}
)

// newBlockStore returns a store of files in dir, with the areas of sizes, and
// at most maxFiles of them.
func newBlockStore(dir string, sizes chunkFileSizes, maxFiles int, m *metrics, logger log.Logger) *blockStore {
	return &blockStore{
		dir:         dir,
		fileSize:    sizes.blocks,
		headSize:    sizes.head,
		symbolsSize: sizes.symbols,
		maxFiles:    maxFiles,
		reserve:     reserve,
		copyOnWrite: copyOnWriteFS,
		syncFile:    (*os.File).Sync,
		syncFS:      syncFS,
		metrics:     m,
		logger:      logger,
		chunks:      map[*chunkFile]struct{}{},
	}
}

// chunkFileName matches the names of chunk files, the stream key in hex and
// the chunk's generation.
var chunkFileName = regexp.MustCompile(`^[0-9a-f]{16}-[0-9]+$`)

// start creates the directory and removes the chunk files of an earlier
// process. It leaves anything else in the directory alone.
func (s *blockStore) start() error {
	if err := mmapSupported(); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return fmt.Errorf("failed to create the block store directory: %w", err)
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return fmt.Errorf("failed to list the old chunk files: %w", err)
	}
	others := 0
	for _, e := range entries {
		if !e.Type().IsRegular() || !chunkFileName.MatchString(e.Name()) {
			others++
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, e.Name())); err != nil {
			return fmt.Errorf("failed to remove an old chunk file: %w", err)
		}
	}
	if others > 0 {
		level.Warn(s.logger).Log("msg", "the block store directory holds entries that are not chunk files, which it leaves alone", "dir", s.dir, "entries", others)
	}
	if err := s.probeReserve(); err != nil {
		return err
	}
	dir, err := os.Open(s.dir)
	if err != nil {
		return fmt.Errorf("failed to open the block store directory: %w", err)
	}
	s.dirFile = dir
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.open = true
	return nil
}

// forChunk implements blockStores. The file is created at the chunk's first
// block, its head's first entry or its first symbol. Without a head area, the
// store is not a chunkenc.HeadStore, so the chunk keeps its head on the heap,
// and without a symbols area, not a chunkenc.SymbolStore.
func (s *blockStore) forChunk(key uint64) chunkBlockStore {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if !s.open {
		return nil
	}
	s.gen++
	f := &chunkFile{store: s, key: key, gen: s.gen}
	s.chunks[f] = struct{}{}
	switch {
	case s.noReserve:
		// Heads and symbols are written through the mapping, which needs
		// the space reserved first.
		return blocksOnly{f}
	case s.headSize > 0 && s.symbolsSize > 0:
		return f
	case s.headSize > 0:
		return headsOnly{blocksOnly{f}}
	case s.symbolsSize > 0:
		return symbolsOnly{blocksOnly{f}}
	default:
		return blocksOnly{f}
	}
}

// blocksOnly is a chunk file without its head and symbols methods, so the
// chunk keeps its head and symbols on the heap.
type blocksOnly struct{ f *chunkFile }

func (b blocksOnly) Store(blk []byte) (chunkenc.BlockRef, []byte) { return b.f.Store(blk) }
func (b blocksOnly) Release(ref chunkenc.BlockRef, n int)         { b.f.Release(ref, n) }
func (b blocksOnly) encodeArea(n int) []byte                      { return b.f.encodeArea(n) }
func (b blocksOnly) encodedOnHeap()                               { b.f.encodedOnHeap() }
func (b blocksOnly) verify(sync bool) error                       { return b.f.verify(sync) }
func (b blocksOnly) close()                                       { b.f.close() }

// headsOnly is a chunk file that holds its chunk's head but not its symbols.
type headsOnly struct{ blocksOnly }

func (h headsOnly) GrowHead(n int) ([]byte, error) { return h.f.GrowHead(n) }
func (h headsOnly) ResetHead()                     { h.f.ResetHead() }

// symbolsOnly is a chunk file that holds its chunk's symbols but not its
// head.
type symbolsOnly struct{ blocksOnly }

func (s symbolsOnly) GrowSymbols(n int) ([]byte, error) { return s.f.GrowSymbols(n) }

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
	// The blocks and the encoded chunk never reach the head area.
	if reason == "" && f.next+size > f.store.fileSize {
		reason = blockFallbackTooLarge
	}
	if reason != "" {
		f.store.fallback(blockFallbackBlock, reason)
		return 0, b
	}
	var header [blockHeaderSize]byte
	sum := crc32.Checksum(b, blockCRCTable)
	binary.LittleEndian.PutUint32(header[:4], uint32(n))
	binary.LittleEndian.PutUint32(header[4:], sum)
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
	if f.sums == nil {
		f.sums = map[int]blockSum{}
	}
	f.sums[off] = blockSum{n: n, crc: sum}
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
	if reason == "" && f.next+n > f.store.fileSize {
		reason = blockFallbackTooLarge
	}
	if reason == "" {
		reason = f.store.reserveArea(f.f, int64(f.next), int64(n), "an encoded chunk")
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

// GrowHead implements chunkenc.HeadStore: it returns the head area, which
// follows the blocks and the encoded chunk, with at least n bytes reserved on
// disk, which it reserves headStep bytes at a time, so a write to them
// through the mapping never faults on a full disk.
func (f *chunkFile) GrowHead(n int) ([]byte, error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	s := f.store
	reason := ""
	switch {
	case f.closed:
		reason = blockFallbackClosed
	case n > s.headSize:
		reason = blockFallbackTooLarge
	case f.data == nil:
		reason = s.create(f)
	}
	if reason == "" && n > f.head {
		want := min((n+headStep-1)/headStep*headStep, s.headSize)
		if reason = s.reserveArea(f.f, int64(s.fileSize+f.head), int64(want-f.head), "a head"); reason == "" {
			s.addHead(want - f.head)
			f.head = want
		}
	}
	if reason != "" {
		s.fallback(blockFallbackHead, reason)
		return nil, errNoHeadRoom
	}
	start := s.fileSize
	return f.data[start : start+f.head : start+f.head], nil
}

// GrowSymbols implements chunkenc.SymbolStore: it returns the symbols area,
// which follows the head area, with at least n bytes reserved on disk, which
// it reserves headStep bytes at a time, as GrowHead does. Symbols live as long
// as their chunk, so the area is freed only with the file.
func (f *chunkFile) GrowSymbols(n int) ([]byte, error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	s := f.store
	reason := ""
	switch {
	case f.closed:
		reason = blockFallbackClosed
	case n > s.symbolsSize:
		reason = blockFallbackTooLarge
	case f.data == nil:
		reason = s.create(f)
	}
	start := s.fileSize + s.headSize
	if reason == "" && n > f.symbols {
		want := min((n+headStep-1)/headStep*headStep, s.symbolsSize)
		if reason = s.reserveArea(f.f, int64(start+f.symbols), int64(want-f.symbols), "symbols"); reason == "" {
			s.addSymbols(want - f.symbols)
			f.symbols = want
		}
	}
	if reason != "" {
		s.fallback(blockFallbackSymbols, reason)
		return nil, errNoSymbolRoom
	}
	return f.data[start : start+f.symbols : start+f.symbols], nil
}

// ResetHead implements chunkenc.HeadStore: once the head is cut, it frees the
// disk space of the head area and drops its pages from the page cache, so a
// head costs them only for the entries it holds.
func (f *chunkFile) ResetHead() {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	if f.data == nil || f.head == 0 {
		return
	}
	if err := punch(f.f, int64(f.store.fileSize), int64(f.head)); err != nil {
		level.Warn(f.store.logger).Log("msg", "failed to free the disk space of a cut head", "stream", f.key, "err", err)
		return
	}
	f.store.addHead(-f.head)
	f.head = 0
}

func (s *blockStore) fallback(kind, reason string) {
	s.metrics.blockStoreFallbacks.WithLabelValues(kind, reason).Inc()
}

// reserveArea reserves the n bytes of f at off on disk for what, so writes to
// them through the mapping cannot fault on a full disk, or returns why it
// cannot. After a failure, the store tries to reserve again only after
// blockStoreRetryPeriod, which leaves the creation of files alone, and a
// filesystem that cannot reserve space turns reservations off for good. It
// must be called with f's lock held, not the store's.
func (s *blockStore) reserveArea(f *os.File, off, n int64, what string) string {
	now := time.Now()
	s.mtx.Lock()
	if s.noReserve || now.Before(s.reserveRetryAt) {
		s.mtx.Unlock()
		return blockFallbackError
	}
	s.mtx.Unlock()
	err := s.reserve(f, off, n)
	if err == nil {
		return ""
	}
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if errors.Is(err, errors.ErrUnsupported) {
		if !s.noReserve {
			level.Warn(s.logger).Log("msg", "the filesystem of the block store cannot reserve disk space, so chunks keep their heads, symbols and encoded form in memory, and only their blocks go to disk", "dir", s.dir, "err", err)
		}
		s.noReserve = true
		return blockFallbackError
	}
	level.Warn(s.logger).Log("msg", "failed to reserve disk space, so heads, symbols and encoded chunks stay in memory for a while", "for", what, "retry_in", blockStoreRetryPeriod, "err", err)
	s.reserveRetryAt = now.Add(blockStoreRetryPeriod)
	return blockFallbackError
}

// probeReserve finds out whether the store's filesystem can reserve disk
// space, as NFS and some others cannot, so chunks keep on the heap what they
// would write through the mapping. Other failures, such as a full disk, are
// left to each reservation.
//
// A copy-on-write filesystem, such as btrfs, writes a page that was written
// back before to a new place, whose space it allocates when the page is
// written again: a reservation does not cover it, so on a full disk, a write
// through the mapping faults (SIGBUS), which crashes the process. So the store
// treats such a filesystem as one without reservations.
func (s *blockStore) probeReserve() error {
	if fs, ok := s.copyOnWrite(s.dir); ok {
		s.mtx.Lock()
		s.noReserve = true
		s.mtx.Unlock()
		level.Warn(s.logger).Log("msg", "the block store is on a copy-on-write filesystem, where reserving disk space does not cover a page written again, so chunks keep their heads, symbols and encoded form in memory, and only their blocks go to disk", "dir", s.dir, "filesystem", fs)
		return nil
	}
	f, err := os.CreateTemp(s.dir, ".probe-")
	if err != nil {
		return fmt.Errorf("failed to create the block store's probe file: %w", err)
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}()
	if err := f.Truncate(headStep); err != nil {
		return fmt.Errorf("failed to size the block store's probe file: %w", err)
	}
	if err := s.reserve(f, 0, headStep); err != nil && errors.Is(err, errors.ErrUnsupported) {
		s.mtx.Lock()
		s.noReserve = true
		s.mtx.Unlock()
		level.Warn(s.logger).Log("msg", "the filesystem of the block store cannot reserve disk space, so chunks keep their heads, symbols and encoded form in memory, and only their blocks go to disk", "dir", s.dir, "err", err)
	}
	return nil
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
	file, data, err := createChunkFile(path, s.fileSize+s.headSize+s.symbolsSize)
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
	// A file that exists is another chunk's, which only another process
	// would have created.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o640)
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
	delete(f.sums, int(ref)-1)
}

// verify implements chunkBlockStore. A kernel that fails to write a page back
// marks it clean, so once it is reclaimed, the mapping reads zeros or stale
// bytes, which checksums computed from the mapping would not show.
func (f *chunkFile) verify(sync bool) error {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	if f.lost {
		return errCorruptChunkFile
	}
	if f.data == nil {
		return nil
	}
	if sync {
		if err := f.store.syncFile(f.f); err != nil {
			f.markLost("a chunk file failed to sync", err)
			return fmt.Errorf("%w: %v", errCorruptChunkFile, err)
		}
	}
	for off, b := range f.sums {
		start := off + blockHeaderSize
		if crc32.Checksum(f.data[start:start+b.n], blockCRCTable) != b.crc {
			f.markLost("a block of a chunk file does not match its checksum", nil)
			return errCorruptChunkFile
		}
	}
	return nil
}

// markLost marks f as having lost what was written to it, for good. It must
// be called with f's lock held.
func (f *chunkFile) markLost(msg string, err error) {
	f.lost = true
	f.store.metrics.blockStoreCorruptChunks.Inc()
	level.Error(f.store.logger).Log("msg", msg+", so its chunk is neither uploaded nor checkpointed", "stream", f.key, "err", err)
}

// checkWriteback finds the chunk files that lost a write, before a checkpoint
// reads them: the kernel reports a failed write back only to the first sync
// of the file after it, and a file that lost its pages reads zeros. It syncs
// the whole filesystem, which reports a failed write of any file once, and
// only then syncs each file to tell which.
func (s *blockStore) checkWriteback() {
	if s.dirFile == nil {
		return
	}
	if err := s.syncFS(s.dirFile); err == nil {
		return
	}
	for _, f := range s.chunkFiles() {
		f.mtx.Lock()
		if f.f != nil && !f.lost {
			if err := s.syncFile(f.f); err != nil {
				f.markLost("a chunk file failed to sync", err)
			}
		}
		f.mtx.Unlock()
	}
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
	if f.head > 0 {
		s.head -= int64(f.head)
		f.head = 0
		s.metrics.blockStoreHeadBytes.Set(float64(s.head))
	}
	if f.symbols > 0 {
		s.symbols -= int64(f.symbols)
		f.symbols = 0
		s.metrics.blockStoreSymbolsBytes.Set(float64(s.symbols))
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

func (s *blockStore) addSymbols(n int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.symbols += int64(n)
	s.metrics.blockStoreSymbolsBytes.Set(float64(s.symbols))
}

func (s *blockStore) addHead(n int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.head += int64(n)
	s.metrics.blockStoreHeadBytes.Set(float64(s.head))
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
	dir := s.dirFile
	s.dirFile = nil
	s.mtx.Unlock()
	for _, f := range s.chunkFiles() {
		f.close()
	}
	if dir != nil {
		_ = dir.Close()
	}
}

// cool tells the kernel that the pages of the chunk files' blocks are unlikely
// to be read soon, after a checkpoint read them, so they leave the working
// set first (see adviseCold). The heads are being written, so it leaves them.
func (s *blockStore) cool() {
	for _, f := range s.chunkFiles() {
		f.mtx.Lock()
		if f.data != nil {
			adviseCold(f.data[:f.next])
		}
		f.mtx.Unlock()
	}
}
