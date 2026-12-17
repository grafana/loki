package chunkbuilder

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
)

// newTestBlockStore returns a started store of files with fileSize bytes for
// blocks and a head area of 64KB.
func newTestBlockStore(t *testing.T, fileSize, maxFiles int) (*blockStore, *metrics) {
	t.Helper()
	return newTestBlockStoreWithHeads(t, fileSize, 64<<10, maxFiles)
}

func newTestBlockStoreWithHeads(t *testing.T, fileSize, headSize, maxFiles int) (*blockStore, *metrics) {
	t.Helper()
	m := newMetrics(prometheus.NewRegistry())
	s := newBlockStore(filepath.Join(t.TempDir(), blockStoreDir), fileSize, headSize, maxFiles, m, log.NewNopLogger())
	require.NoError(t, s.start())
	t.Cleanup(s.close)
	return s, m
}

// chunkFiles returns the files in the store's directory.
func chunkFiles(t *testing.T, s *blockStore) []string {
	t.Helper()
	entries, err := os.ReadDir(s.dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func testBlock(rng *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return b
}

// A chunk's file holds its blocks, which read back the same through the
// mapping, and an append to one can never write to the mapping. The file
// stays until the chunk closes it, and another chunk of the same stream gets
// a file of its own.
func TestBlockStore_StoresAChunksBlocks(t *testing.T) {
	s, m := newTestBlockStore(t, 8192, 10)
	rng := rand.New(rand.NewPCG(1, 2))
	f := s.forChunk(0xabc)
	require.NotNil(t, f)
	require.Empty(t, chunkFiles(t, s), "the file is created at the first block")

	want := [][]byte{testBlock(rng, 1000), testBlock(rng, 2000)}
	var refs []chunkenc.BlockRef
	var got [][]byte
	for _, b := range want {
		ref, stored := f.Store(b)
		require.NotZero(t, ref)
		require.Equal(t, len(stored), cap(stored))
		refs, got = append(refs, ref), append(got, stored)
	}
	require.Equal(t, want, got)
	require.Equal(t, []string{"0000000000000abc-1"}, chunkFiles(t, s))
	require.Equal(t, 1.0, testutil.ToFloat64(m.blockStoreFiles))
	require.Equal(t, 3000.0+2*blockHeaderSize, testutil.ToFloat64(m.blockStoreLiveBytes), "with their headers")

	// The stream's next chunk writes another file, while the first one
	// still holds its blocks.
	next := s.forChunk(0xabc)
	nextRef, nextBlock := next.Store(testBlock(rng, 500))
	require.Equal(t, chunkenc.BlockRef(1), nextRef, "the first block of its own file")
	require.Equal(t, []string{"0000000000000abc-1", "0000000000000abc-2"}, chunkFiles(t, s))
	require.Equal(t, want, got, "the first chunk's blocks are untouched")

	// As when the chunk is flushed: every block is released, and the file
	// removed.
	for i, ref := range refs {
		f.Release(ref, len(got[i]))
	}
	require.Len(t, chunkFiles(t, s), 2, "a file stays until its chunk closes it")
	f.close()
	require.Equal(t, []string{"0000000000000abc-2"}, chunkFiles(t, s))
	next.Release(nextRef, len(nextBlock))
	next.close()
	next.close() // Again, which does nothing.
	require.Empty(t, chunkFiles(t, s))
	require.Zero(t, testutil.ToFloat64(m.blockStoreFiles))
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
}

// The file is sized to the largest chunk without taking the disk space.
func TestBlockStore_FilesAreSparse(t *testing.T) {
	s, _ := newTestBlockStore(t, 8<<20, 10)
	f := s.forChunk(1)
	f.Store(testBlock(rand.New(rand.NewPCG(3, 4)), 100))
	info, err := os.Stat(filepath.Join(s.dir, chunkFiles(t, s)[0]))
	require.NoError(t, err)
	require.Equal(t, int64(8<<20+64<<10), info.Size(), "the blocks and the head area")
}

// A block stays on the heap when it does not fit the rest of its file, when
// there are as many files as allowed, and for a while after a file cannot be
// created.
func TestBlockStore_FallsBackToTheHeap(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	fallbacks := func(m *metrics, reason string) float64 {
		return testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackBlock, reason))
	}

	t.Run("too large", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 10)
		f := s.forChunk(1)
		ref, _ := f.Store(testBlock(rng, 3000))
		require.NotZero(t, ref)
		b := testBlock(rng, 3000)
		ref, got := f.Store(b)
		require.Zero(t, ref)
		require.Same(t, &b[0], &got[0])
		require.Equal(t, 1.0, fallbacks(m, blockFallbackTooLarge))
	})

	t.Run("full", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 1)
		ref, _ := s.forChunk(1).Store(testBlock(rng, 100))
		require.NotZero(t, ref)
		// Another chunk of the same stream counts too.
		ref, _ = s.forChunk(1).Store(testBlock(rng, 100))
		require.Zero(t, ref)
		require.Equal(t, 1.0, fallbacks(m, blockFallbackFull))
	})

	t.Run("a file cannot be created", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 10)
		require.NoError(t, os.RemoveAll(s.dir))
		f := s.forChunk(1)
		ref, _ := f.Store(testBlock(rng, 100))
		require.Zero(t, ref)
		require.Equal(t, 1.0, fallbacks(m, blockFallbackError))

		// It waits before it tries again, even once it could.
		require.NoError(t, os.MkdirAll(s.dir, 0o750))
		ref, _ = f.Store(testBlock(rng, 100))
		require.Zero(t, ref)
		s.mtx.Lock()
		s.retryAt = time.Now()
		s.mtx.Unlock()
		ref, _ = f.Store(testBlock(rng, 100))
		require.NotZero(t, ref)
	})

	t.Run("closed", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 10)
		f := s.forChunk(1)
		s.close()
		require.Nil(t, s.forChunk(2))
		ref, _ := f.Store(testBlock(rng, 100))
		require.Zero(t, ref)
		require.Equal(t, 1.0, fallbacks(m, blockFallbackClosed))
	})
}

// The encoded chunk goes after the chunk's blocks, in a range of the file that
// the store reserved, and writes to it through the mapping reach the file.
// Blocks stored after it go after it.
func TestBlockStore_EncodesIntoTheChunksFile(t *testing.T) {
	s, m := newTestBlockStore(t, 8192, 10)
	rng := rand.New(rand.NewPCG(11, 12))
	f := s.forChunk(1)
	ref, block := f.Store(testBlock(rng, 1000))
	require.NotZero(t, ref)
	area := f.encodeArea(3000)
	require.Len(t, area, 3000)
	require.Equal(t, 3000, cap(area), "an append never writes past the area")
	encoded := testBlock(rng, 3000)
	copy(area, encoded)
	require.Equal(t, 3000.0, testutil.ToFloat64(m.blockStoreEncodedBytes))

	file, err := os.ReadFile(filepath.Join(s.dir, chunkFiles(t, s)[0]))
	require.NoError(t, err)
	off := 1000 + blockHeaderSize
	require.Equal(t, encoded, file[off:off+3000], "the mapping writes to the file")
	next, _ := f.Store(testBlock(rng, 100))
	require.Equal(t, chunkenc.BlockRef(off+3000+1), next, "a later block goes after the area")

	require.Nil(t, f.encodeArea(8192), "an area that does not fit")
	require.Equal(t, 1.0, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackEncoded, blockFallbackTooLarge)))
	f.Release(ref, len(block))
	f.Release(next, 100)
	f.close()
	require.Nil(t, f.encodeArea(10), "a closed file")
	require.Zero(t, testutil.ToFloat64(m.blockStoreEncodedBytes))
}

// A chunk file holds its chunk's head in an area after its blocks and its
// encoded chunk, which the store reserves on disk ahead, a step at a time, and
// frees when the head is cut. Without a head area, the chunk's store is not a
// HeadStore, so its head stays on the heap.
func TestBlockStore_HoldsHeads(t *testing.T) {
	s, m := newTestBlockStoreWithHeads(t, 8192, 4*headStep, 10)
	f := s.forChunk(1).(*chunkFile)
	area, err := f.GrowHead(100)
	require.NoError(t, err)
	require.Len(t, area, headStep, "a step at a time")
	require.Equal(t, cap(area), len(area))
	require.Equal(t, float64(headStep), testutil.ToFloat64(m.blockStoreHeadBytes))
	copy(area, "entries of the head")
	file, err := os.ReadFile(filepath.Join(s.dir, chunkFiles(t, s)[0]))
	require.NoError(t, err)
	require.Equal(t, "entries of the head", string(file[8192:8192+19]), "after the blocks area")

	grown, err := f.GrowHead(headStep + 1)
	require.NoError(t, err)
	require.Len(t, grown, 2*headStep)
	require.Same(t, &area[0], &grown[0], "the area keeps its place")
	require.Equal(t, "entries of the head", string(grown[:19]))

	_, err = f.GrowHead(4*headStep + 1)
	require.ErrorIs(t, err, errNoHeadRoom)
	require.Equal(t, 1.0, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackHead, blockFallbackTooLarge)))

	f.ResetHead()
	require.Zero(t, testutil.ToFloat64(m.blockStoreHeadBytes))
	area, err = f.GrowHead(10)
	require.NoError(t, err)
	require.Len(t, area, headStep)
	f.close()
	require.Zero(t, testutil.ToFloat64(m.blockStoreHeadBytes))
	_, err = f.GrowHead(10)
	require.ErrorIs(t, err, errNoHeadRoom)

	noHeads, _ := newTestBlockStoreWithHeads(t, 8192, 0, 10)
	_, isHeadStore := noHeads.forChunk(1).(chunkenc.HeadStore)
	require.False(t, isHeadStore)
	cfg := testBuilderConfig(t)
	require.Equal(t, headAreaBlocks*cfg.BlockSize, blockHeadSize(cfg))
	cfg.BlockStoreHeads = false
	require.Zero(t, blockHeadSize(cfg))
}

// A release of a block that a file does not hold is counted and ignored.
func TestBlockStore_IgnoresBadReleases(t *testing.T) {
	s, m := newTestBlockStore(t, 4096, 10)
	f := s.forChunk(1)
	ref, b := f.Store(testBlock(rand.New(rand.NewPCG(7, 8)), 100))
	f.Release(0, 100)
	f.Release(ref, len(b))
	f.Release(ref, len(b))
	require.Equal(t, 2.0, testutil.ToFloat64(m.blockStoreBadReleases))
}

// The files are scratch: a start removes those of an earlier process, and a
// close removes every file.
func TestBlockStore_FilesAreScratch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), blockStoreDir)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "0000000000000001-1"), []byte("old"), 0o600))
	s := newBlockStore(dir, 4096, 0, 10, newMetrics(prometheus.NewRegistry()), log.NewNopLogger())
	require.NoError(t, s.start())
	require.Empty(t, chunkFiles(t, s))
	s.forChunk(2).Store(testBlock(rand.New(rand.NewPCG(9, 10)), 100))
	s.forChunk(2).Store(testBlock(rand.New(rand.NewPCG(9, 10)), 100))
	require.Len(t, chunkFiles(t, s), 2)
	s.close()
	require.Empty(t, chunkFiles(t, s))
}

// Chunks store and release blocks concurrently, each in its own file, and
// every block reads back what was stored until its chunk closes.
func TestBlockStore_StoresAndReleasesConcurrently(t *testing.T) {
	s, m := newTestBlockStore(t, 64<<10, 100)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(w), 9))
			type stored struct {
				ref       chunkenc.BlockRef
				want, got []byte
			}
			// Each stream keeps a finalized chunk, which waits to be flushed
			// while the next one stores its blocks.
			var finalized chunkBlockStore
			var waiting []stored
			flush := func() {
				for _, st := range waiting {
					if !bytes.Equal(st.want, st.got) {
						panic("a stored block changed")
					}
					finalized.Release(st.ref, len(st.got))
				}
				finalized.close()
			}
			f := s.forChunk(uint64(w))
			var live []stored
			for range 300 {
				want := testBlock(rng, 1+rng.IntN(3000))
				ref, got := f.Store(want)
				if ref == 0 {
					// The chunk is full: it is finalized, and the one before
					// it flushed.
					if finalized != nil {
						flush()
					}
					finalized, waiting = f, live
					f, live = s.forChunk(uint64(w)), nil
					continue
				}
				live = append(live, stored{ref, want, got})
			}
			if finalized != nil {
				flush()
			}
			finalized, waiting = f, live
			flush()
		}()
	}
	wg.Wait()
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
	require.Zero(t, testutil.ToFloat64(m.blockStoreBadReleases))
	require.Empty(t, chunkFiles(t, s))
}

// The chunk-builder builds the same chunks, under the same keys, whether a
// block store holds the blocks of the open chunks or the heap does.
func TestBlockStore_BuildsTheSameChunksAsTheHeap(t *testing.T) {
	store, m := newTestBlockStoreWithHeads(t, blockFileSize(4<<10), headAreaBlocks<<10, 100)
	var held, heads float64
	build := func(stores blockStores) []string {
		h := newCrashHarness(t, 11, 120, false, false)
		h.start()
		h.builder.blockStores = stores
		h.consume(60)
		held = max(held, testutil.ToFloat64(m.blockStoreFiles))
		heads = max(heads, testutil.ToFloat64(m.blockStoreHeadBytes))
		h.flush()
		h.consume(60)
		h.drain()
		var keys []string
		for _, ch := range h.writer.uploaded() {
			keys = append(keys, fmt.Sprintf("%d/%d/%d/%d", ch.Fingerprint, ch.From, ch.Through, ch.Checksum))
		}
		slices.Sort(keys)
		return keys
	}
	heap := build(nil)
	require.NotEmpty(t, heap)
	require.Equal(t, heap, build(store))
	require.Positive(t, held, "the store held blocks")
	require.Positive(t, heads, "the store held heads")
	require.Zero(t, testutil.ToFloat64(m.blockStoreFiles), "every chunk was flushed, and its file removed")
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
	require.Zero(t, testutil.ToFloat64(m.blockStoreBadReleases))
}

// A finalized chunk keeps its blocks in its file while it waits to be flushed,
// and the stream's next chunk writes a file of its own, so the finalized
// chunk uploads its own blocks. Its file goes once it is flushed.
func TestBlockStore_AFinalizedChunkKeepsItsFile(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 1<<10, 4<<10
	b, m := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	store, _ := newTestBlockStore(t, blockFileSize(cfg.TargetChunkSize), 100)
	store.metrics = m
	b.blockStores = store
	ls := labels.FromStrings("app", "a")
	rng := rand.New(rand.NewPCG(20, 21))
	finalized := func() bool {
		b.mtx.Lock()
		defer b.mtx.Unlock()
		return len(b.ops) > 0
	}
	var lines []string
	for i := 0; !finalized(); i++ {
		line := fmt.Sprintf("line %d %x", i, testBlock(rng, 60))
		lines = append(lines, line)
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*time.Millisecond), line))
	}
	s := b.tenantList()[0].streamList()[0]
	require.Len(t, s.chunks, 2, "the entry that did not fit opened the next chunk")
	first, next := s.chunks[0].store.(*chunkFile), s.chunks[1].store.(*chunkFile)
	require.NotSame(t, first, next)
	// The next chunk cuts blocks into its own file.
	for i := range 40 {
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Hour+time.Duration(i)*time.Millisecond), fmt.Sprintf("next %d %x", i, testBlock(rng, 60))))
	}
	require.Len(t, chunkFiles(t, store), 2)
	require.Positive(t, testutil.ToFloat64(m.blockStoreLiveBytes))

	uploaded := b.takeFinalized(t)
	require.NotEmpty(t, uploaded)
	var got []string
	for _, e := range chunkEntries(t, uploaded[0]) {
		got = append(got, e.Line)
	}
	require.Equal(t, lines[:len(lines)-1], got)
	require.True(t, first.closed, "the flushed chunk closed its file")
	require.Len(t, chunkFiles(t, store), 1, "only the open chunk's file is left")
}

// A finalized chunk is encoded into its file, so its upload, and every retry
// of it, sends the same bytes from there, and encoding it allocates nothing
// of its size on the heap.
func TestBlockStore_ChunksUploadFromTheirFiles(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 256<<10, 4<<20
	period := testSchemaConfig("2020-10-24:v13")
	// fill pushes about 6MB of random lines, which compress to about half,
	// and finalizes the chunk. Encoding has fixed costs of a few hundred KB,
	// such as its decoders, so the chunk is large next to them.
	fill := func(b *testBuilder) *stream {
		rng := rand.New(rand.NewPCG(30, 31))
		ls := labels.FromStrings("app", "a")
		for i := range 12000 {
			pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*time.Millisecond), fmt.Sprintf("line %d %x", i, testBlock(rng, 250))))
		}
		b.finalizeAll(func(string, model.Fingerprint, model.Time) {})
		s := b.tenantList()[0].streamList()[0]
		require.Len(t, s.chunks, 1)
		return s
	}
	// encodeAlloc returns the bytes that encoding the stream's chunk
	// allocates, and the size of the encoded chunk. A GC would empty the
	// pools of compressors, whose new ones would count, so it measures the
	// store after the heap, which filled them.
	encodeAlloc := func(b *testBuilder, s *stream) (allocated uint64, size int) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		ch, err := b.flusher.encodeOnce("tenant", s, s.chunks[0])
		require.NoError(t, err)
		runtime.ReadMemStats(&after)
		encoded, err := ch.Encoded()
		require.NoError(t, err)
		return after.TotalAlloc - before.TotalAlloc, len(encoded)
	}

	heap, _ := newTestBuilder(t, cfg, period)
	heap.blockStores = nil
	heapAlloc, size := encodeAlloc(heap, fill(heap))
	require.Greater(t, size, 2<<20)
	require.Greater(t, heapAlloc, uint64(size), "on the heap, the encoded chunk is allocated")
	want := finalizeAll(t, heap)

	b, m := newTestBuilder(t, cfg, period)
	store, _ := newTestBlockStore(t, blockFileSize(cfg.TargetChunkSize), 100)
	store.metrics = m
	b.blockStores = store
	s := fill(b)
	f := s.chunks[0].store.(*chunkFile)
	allocated, _ := encodeAlloc(b, s)
	if !raceEnabled {
		require.Less(t, allocated, uint64(size/4), "the encoded chunk is in its file")
	}

	var sent [][]byte
	b.writer.onPut = func(ch chunk.Chunk) {
		encoded, err := ch.Encoded()
		require.NoError(t, err)
		require.True(t, inMapping(encoded, f.data), "the upload reads the chunk's file")
		sent = append(sent, bytes.Clone(encoded))
	}
	b.writer.failNext(2)
	b.enqueue("tenant", s.fp, s.oldestFrom())
	for range 2 {
		b.mtx.Lock()
		op := b.ops[0]
		b.mtx.Unlock()
		require.Error(t, b.flusher.flushStream(context.Background(), op))
		require.False(t, f.closed, "a failed upload keeps the file")
	}
	got := b.takeFinalized(t)
	require.Len(t, sent, 3)
	require.Equal(t, sent[0], sent[1], "a retry sends the same bytes")
	require.Equal(t, sent[0], sent[2])
	require.Equal(t, chunkKeys(want), chunkKeys(got), "the same chunk as on the heap")
	require.True(t, f.closed, "the flush closes the file")
	require.Zero(t, testutil.ToFloat64(m.blockStoreEncodedBytes))
}

// A chunk whose encoded form does not fit its area is encoded on the heap, as
// without a store, whether the store has no room for it or it outgrows the
// area it got.
func TestBlockStore_EncodesOnTheHeapWithoutRoom(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 1<<10, 8<<10
	period := testSchemaConfig("2020-10-24:v13")
	fill := func(b *testBuilder) []chunk.Chunk {
		rng := rand.New(rand.NewPCG(32, 33))
		ls := labels.FromStrings("app", "a")
		for i := range 60 {
			pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*time.Millisecond), fmt.Sprintf("line %d %x", i, testBlock(rng, 60))))
		}
		return finalizeAll(t, b)
	}
	heap, _ := newTestBuilder(t, cfg, period)
	heap.blockStores = nil
	want := chunkKeys(fill(heap))

	t.Run("no room", func(t *testing.T) {
		b, m := newTestBuilder(t, cfg, period)
		// Room for the blocks only.
		store, _ := newTestBlockStore(t, cfg.TargetChunkSize*3/2, 100)
		store.metrics = m
		b.blockStores = store
		require.Equal(t, want, chunkKeys(fill(b)))
		require.Positive(t, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackEncoded, blockFallbackTooLarge)))
	})

	t.Run("outgrown", func(t *testing.T) {
		b, _ := newTestBuilder(t, cfg, period)
		poison := newPoisonBlockStore(t)
		poison.areaShort = 1 << 20
		b.blockStores = poison
		require.Equal(t, want, chunkKeys(fill(b)))
		require.Positive(t, poison.onHeap)
	})
}

// A head that outgrows its file's head area moves to the heap until its next
// cut, and the chunks are the same.
func TestBlockStore_HeadMovesToTheHeapWhenItsAreaIsFull(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 4<<10, 16<<10
	period := testSchemaConfig("2020-10-24:v13")
	fill := func(b *testBuilder) []chunk.Chunk {
		rng := rand.New(rand.NewPCG(34, 35))
		ls := labels.FromStrings("app", "a")
		for i := range 300 {
			pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*time.Millisecond), fmt.Sprintf("line %d %x", i, testBlock(rng, 60))))
		}
		return finalizeAll(t, b)
	}
	heap, _ := newTestBuilder(t, cfg, period)
	heap.blockStores = nil
	want := chunkKeys(fill(heap))

	b, m := newTestBuilder(t, cfg, period)
	// Room for half a block of entries.
	store, _ := newTestBlockStoreWithHeads(t, blockFileSize(cfg.TargetChunkSize), 2<<10, 100)
	store.metrics = m
	b.blockStores = store
	require.Equal(t, want, chunkKeys(fill(b)))
	require.Positive(t, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackHead, blockFallbackTooLarge)))
	require.Zero(t, testutil.ToFloat64(m.blockStoreHeadBytes), "every chunk was flushed")
}

// chunkKeys returns the keys of chunks, sorted.
func chunkKeys(chunks []chunk.Chunk) []string {
	var keys []string
	for _, ch := range chunks {
		keys = append(keys, fmt.Sprintf("%d/%d/%d/%d", ch.Fingerprint, ch.From, ch.Through, ch.Checksum))
	}
	slices.Sort(keys)
	return keys
}

// inMapping reports whether b lies within data.
func inMapping(b, data []byte) bool {
	start := uintptr(unsafe.Pointer(unsafe.SliceData(data)))
	p := uintptr(unsafe.Pointer(unsafe.SliceData(b)))
	return len(b) > 0 && p >= start && p+uintptr(len(b)) <= start+uintptr(len(data))
}

// A start gives every chunk that it restores, open or finalized, a file of its
// own, so the blocks leave the checkpoint record they were read from.
func TestBlockStore_RestoredChunksMoveToFiles(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 1<<10, 4<<10
	b, _ := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	ls := labels.FromStrings("app", "a")
	rng := rand.New(rand.NewPCG(24, 25))
	for i := range 120 {
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*time.Millisecond), fmt.Sprintf("line %d %x", i, testBlock(rng, 60))))
	}
	s := b.tenantList()[0].streamList()[0]
	require.GreaterOrEqual(t, len(s.chunks), 2, "finalized chunks wait for their flush")
	cs := checkpointOf(t, s)

	restored, m := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	store, _ := newTestBlockStore(t, blockFileSize(cfg.TargetChunkSize), 100)
	store.metrics = m
	restored.blockStores = store
	k := &restoredCheckpoint{}
	var buf []byte
	require.NoError(t, k.restoreStream(restored.builder, cs, &positionsRecord{}, testNow, &buf))
	// Nothing was flushed, so no pending ref needs a head.
	require.Empty(t, cs.pending)
	k.install(restored.builder, nil)
	rsStream := restored.tenantList()[0].streamList()[0]
	require.Len(t, rsStream.chunks, len(cs.chunks))
	for _, c := range rsStream.chunks {
		require.NotNil(t, c.store, "every restored chunk has a store")
	}
	require.Len(t, chunkFiles(t, store), len(cs.chunks), "every restored chunk with blocks has a file")
}

// A discard, as at a stop, releases the blocks of every open and unflushed
// chunk, and every stream's store.
func TestBuilder_DiscardReleasesEveryBlock(t *testing.T) {
	h := newCrashHarness(t, 12, 80, false, false)
	h.start()
	h.consume(40)
	h.builder.finalizeAll(func(string, model.Fingerprint, model.Time) {})
	h.consume(40)
	require.Positive(t, h.poison.live())
	require.Positive(t, h.poison.open())
	h.builder.discard()
	require.Zero(t, h.poison.live())
	require.Zero(t, h.poison.open(), "every chunk closed its store")
}

// checkpointOf returns s as a checkpoint holds it: it checkpoints s alone and
// reads the checkpoint back.
func checkpointOf(t *testing.T, s *stream) checkpointStream {
	t.Helper()
	dir := t.TempDir()
	w, err := createCheckpoint(dir, 1, testCheckpointHeader())
	require.NoError(t, err)
	require.NoError(t, s.writeCheckpoint(w, 0))
	_, err = w.finish()
	require.NoError(t, err)
	_, streams := readTestCheckpoint(t, dir)
	require.Len(t, streams, 1)
	return streams[s.labels.String()]
}

// A checkpoint writes the stored blocks of each stream from the block store's
// mappings while it holds the stream's lock, so it copies nothing of them to
// the heap, and holds what the chunks hold.
func TestBlockStore_CheckpointsWriteStoredBlocksWithoutCopying(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 64<<10, 1<<20
	b, m := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	store, _ := newTestBlockStore(t, blockFileSize(cfg.TargetChunkSize), 100)
	store.metrics = m
	b.blockStores = store
	rng := rand.New(rand.NewPCG(26, 27))
	want := map[string][]string{}
	// About 12MB of random lines over 20 streams, which compress to about
	// half, so the open chunks cut about 6MB of blocks into their files.
	for st := range 20 {
		ls := labels.FromStrings("app", fmt.Sprint(st))
		for i := range 1200 {
			line := fmt.Sprintf("line %d %x", i, testBlock(rng, 250))
			want[ls.String()] = append(want[ls.String()], line)
			pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*time.Millisecond), line))
		}
	}
	stored := testutil.ToFloat64(m.blockStoreLiveBytes)
	require.Greater(t, stored, float64(4<<20))

	dir := t.TempDir()
	write := func() (allocated uint64) {
		w, err := createCheckpoint(dir, 1, testCheckpointHeader())
		require.NoError(t, err)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		require.NoError(t, b.writeCheckpoint(w, 0))
		runtime.ReadMemStats(&after)
		_, err = w.finish()
		require.NoError(t, err)
		return after.TotalAlloc - before.TotalAlloc
	}
	allocated := write()
	if !raceEnabled {
		// The buffers of the chunks' forms and heads, which the writer
		// reuses, grow to the largest head once.
		require.Less(t, allocated, uint64(1<<20), "nothing of the %.0f stored bytes is copied", stored)
	}
	_, streams := readTestCheckpoint(t, dir)
	require.Len(t, streams, 20)
	for ls, cs := range streams {
		var got []string
		for _, c := range cs.chunks {
			got = append(got, chunkLines(t, c, cfg)...)
		}
		require.Equal(t, want[ls], got)
	}
}
