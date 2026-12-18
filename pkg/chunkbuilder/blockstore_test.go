package chunkbuilder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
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
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/storage/chunk"

	"github.com/grafana/loki/pkg/push"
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
	s := newBlockStore(filepath.Join(t.TempDir(), blockStoreDir), chunkFileSizes{blocks: fileSize, head: headSize, symbols: 64 << 10}, maxFiles, m, log.NewNopLogger())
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
	require.Equal(t, int64(8<<20+64<<10+64<<10), info.Size(), "the blocks, the head and the symbols areas")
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

}

// The flags pick the areas of a chunk file, and a chunk's store is a
// chunkenc.HeadStore or a chunkenc.SymbolStore only with those areas, so the
// chunk keeps the rest on the heap.
func TestBlockStore_FlagsPickTheAreas(t *testing.T) {
	for _, tc := range []struct{ heads, symbols bool }{{true, true}, {true, false}, {false, true}, {false, false}} {
		t.Run(fmt.Sprintf("heads=%t/symbols=%t", tc.heads, tc.symbols), func(t *testing.T) {
			cfg := testBuilderConfig(t)
			cfg.BlockStoreHeads, cfg.BlockStoreSymbols = tc.heads, tc.symbols
			sizes := chunkFileSizesFor(cfg)
			require.Equal(t, blockFileSize(cfg.TargetChunkSize), sizes.blocks)
			require.Equal(t, tc.heads, sizes.head == headAreaBlocks*cfg.BlockSize)
			require.Equal(t, tc.symbols, sizes.symbols == 2*cfg.TargetChunkSize+blockFileSlack)
			require.Equal(t, !tc.heads, sizes.head == 0)
			require.Equal(t, !tc.symbols, sizes.symbols == 0)

			m := newMetrics(prometheus.NewRegistry())
			s := newBlockStore(filepath.Join(t.TempDir(), blockStoreDir), chunkFileSizes{blocks: 8192, head: sizes.head, symbols: sizes.symbols}, 10, m, log.NewNopLogger())
			require.NoError(t, s.start())
			t.Cleanup(s.close)
			store := s.forChunk(1)
			_, isHeadStore := store.(chunkenc.HeadStore)
			_, isSymbolStore := store.(chunkenc.SymbolStore)
			require.Equal(t, tc.heads, isHeadStore)
			require.Equal(t, tc.symbols, isSymbolStore)
		})
	}
}

// A chunk file holds its chunk's symbols in an area after its head area,
// which the store reserves on disk a step at a time and frees only with the
// file, since symbols live as long as their chunk.
func TestBlockStore_HoldsSymbols(t *testing.T) {
	m := newMetrics(prometheus.NewRegistry())
	s := newBlockStore(filepath.Join(t.TempDir(), blockStoreDir), chunkFileSizes{blocks: 8192, head: 4 * headStep, symbols: 4 * headStep}, 10, m, log.NewNopLogger())
	require.NoError(t, s.start())
	t.Cleanup(s.close)
	f := s.forChunk(1).(*chunkFile)
	area, err := f.GrowSymbols(100)
	require.NoError(t, err)
	require.Len(t, area, headStep)
	require.Equal(t, cap(area), len(area))
	require.Equal(t, float64(headStep), testutil.ToFloat64(m.blockStoreSymbolsBytes))
	copy(area, "symbols of the chunk")
	file, err := os.ReadFile(filepath.Join(s.dir, chunkFiles(t, s)[0]))
	require.NoError(t, err)
	start := 8192 + 4*headStep
	require.Equal(t, "symbols of the chunk", string(file[start:start+20]), "after the head area")

	// A head reset leaves the symbols.
	_, err = f.GrowHead(10)
	require.NoError(t, err)
	f.ResetHead()
	grown, err := f.GrowSymbols(headStep + 1)
	require.NoError(t, err)
	require.Same(t, &area[0], &grown[0], "the area keeps its place")
	require.Equal(t, "symbols of the chunk", string(grown[:20]))

	_, err = f.GrowSymbols(s.symbolsSize + 1)
	require.ErrorIs(t, err, errNoSymbolRoom)
	require.Equal(t, 1.0, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackSymbols, blockFallbackTooLarge)))
	f.close()
	require.Zero(t, testutil.ToFloat64(m.blockStoreSymbolsBytes))
	_, err = f.GrowSymbols(10)
	require.ErrorIs(t, err, errNoSymbolRoom)
}

// testMetadataEntry returns the i-th entry of a stream whose structured
// metadata has a trace ID of its own and a pod out of a few.
func testMetadataEntry(rng *rand.Rand, i int) push.Entry {
	return entryWithMetadata(base.Add(time.Duration(i)*time.Millisecond), fmt.Sprintf("line %d %x", i, testBlock(rng, 40)), push.LabelsAdapter{
		{Name: "pod", Value: fmt.Sprintf("pod-%d", i%3)},
		{Name: "trace_id", Value: fmt.Sprintf("%032x", rng.Uint64())},
	})
}

// With structured metadata, the chunk-builder builds the same chunks, under
// the same keys, whether the chunk files hold the chunks' symbols and heads
// or the heap does.
func TestBlockStore_BuildsTheSameChunksWithStructuredMetadata(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 4<<10, 32<<10
	period := testSchemaConfig("2020-10-24:v13")
	var symbols float64
	build := func(b *testBuilder, m *metrics) []string {
		rng := rand.New(rand.NewPCG(40, 41))
		for st := range 4 {
			ls := labels.FromStrings("app", fmt.Sprint(st))
			for i := range 600 {
				pushEntries(t, b, "tenant", ls, base, testMetadataEntry(rng, i))
			}
		}
		symbols = max(symbols, testutil.ToFloat64(m.blockStoreSymbolsBytes))
		return chunkKeys(finalizeAll(t, b))
	}
	heap, hm := newTestBuilder(t, cfg, period)
	heap.blockStores = nil
	want := build(heap, hm)
	require.NotEmpty(t, want)

	b, m := newTestBuilder(t, cfg, period)
	store, _ := newTestBlockStoreWithHeads(t, blockFileSize(cfg.TargetChunkSize), headAreaBlocks*cfg.BlockSize, 100)
	store.symbolsSize = 2*cfg.TargetChunkSize + blockFileSlack
	store.metrics = m
	b.blockStores = store
	require.Equal(t, want, build(b, m))
	require.Positive(t, symbols, "the files held symbols")
	for _, kind := range blockFallbackKinds {
		for _, reason := range blockFallbackReasons {
			require.Zero(t, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(kind, reason)), "%s/%s", kind, reason)
		}
	}
	require.Zero(t, testutil.ToFloat64(m.blockStoreSymbolsBytes), "every chunk was flushed")
}

// A chunk with structured metadata restored from a checkpoint moves its
// symbols and head into its file, and continues as the chunk of a builder
// that never stopped.
func TestBlockStore_RestoredSymbolsContinueTheSame(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 4<<10, 64<<10
	period := testSchemaConfig("2020-10-24:v13")
	ls := labels.FromStrings("app", "a")
	rng := rand.New(rand.NewPCG(42, 43))
	entries := make([]push.Entry, 400)
	for i := range entries {
		entries[i] = testMetadataEntry(rng, i)
	}
	push := func(b *testBuilder, es []push.Entry) {
		for _, e := range es {
			pushEntries(t, b, "tenant", ls, base, e)
		}
	}

	whole, _ := newTestBuilder(t, cfg, period)
	whole.blockStores = nil
	push(whole, entries)
	want := chunkKeys(finalizeAll(t, whole))

	first, _ := newTestBuilder(t, cfg, period)
	first.blockStores = nil
	push(first, entries[:200])
	s := first.tenantList()[0].streamList()[0]
	require.Len(t, s.chunks, 1, "one open chunk, in the middle")
	cs := checkpointOf(t, s)

	restored, m := newTestBuilder(t, cfg, period)
	store, _ := newTestBlockStoreWithHeads(t, blockFileSize(cfg.TargetChunkSize), headAreaBlocks*cfg.BlockSize, 100)
	store.symbolsSize = 2*cfg.TargetChunkSize + blockFileSlack
	store.metrics = m
	restored.blockStores = store
	k := &restoredCheckpoint{}
	var buf []byte
	require.NoError(t, k.restoreStream(restored.builder, cs, &positionsRecord{}, testNow, &buf))
	k.install(restored.builder, nil)
	require.Positive(t, testutil.ToFloat64(m.blockStoreSymbolsBytes), "the restored symbols are in the file")
	// The records after the checkpoint, at the offsets the first builder
	// would have consumed next.
	restored.offset = first.offset
	push(restored, entries[200:])
	require.Equal(t, want, chunkKeys(finalizeAll(t, restored)))
}

// A chunk file that exists already is another process's, so the store never
// truncates it, and keeps the chunk's blocks on the heap.
func TestBlockStore_NeverReusesAFileThatExists(t *testing.T) {
	s, m := newTestBlockStore(t, 4096, 10)
	theirs := filepath.Join(s.dir, "0000000000000001-1")
	require.NoError(t, os.WriteFile(theirs, []byte("theirs"), 0o600))
	ref, _ := s.forChunk(1).Store(testBlock(rand.New(rand.NewPCG(12, 13)), 100))
	require.Zero(t, ref)
	require.Equal(t, 1.0, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackBlock, blockFallbackError)))
	b, err := os.ReadFile(theirs)
	require.NoError(t, err)
	require.Equal(t, "theirs", string(b))
}

// newStoreWithReserve returns a started store whose reservations reserve
// does.
func newStoreWithReserve(t *testing.T, reserve func(*os.File, int64, int64) error) (*blockStore, *metrics) {
	t.Helper()
	m := newMetrics(prometheus.NewRegistry())
	s := newBlockStore(filepath.Join(t.TempDir(), blockStoreDir), chunkFileSizes{blocks: 8192, head: 4 * headStep, symbols: 4 * headStep}, 100, m, log.NewNopLogger())
	s.reserve = reserve
	require.NoError(t, s.start())
	t.Cleanup(s.close)
	return s, m
}

// On a filesystem that cannot reserve disk space, as NFS, the store finds out
// at start, and chunks keep their heads, symbols and encoded form on the
// heap, which writing through the mapping would need, while their blocks
// still go to their files.
func TestBlockStore_WithoutReservationsKeepsBlocksOnDisk(t *testing.T) {
	s, m := newStoreWithReserve(t, func(*os.File, int64, int64) error {
		return fmt.Errorf("fallocate: %w", errors.ErrUnsupported)
	})
	require.True(t, s.noReserve)
	f := s.forChunk(1)
	_, isHeadStore := f.(chunkenc.HeadStore)
	_, isSymbolStore := f.(chunkenc.SymbolStore)
	require.False(t, isHeadStore)
	require.False(t, isSymbolStore)
	ref, _ := f.Store(testBlock(rand.New(rand.NewPCG(14, 15)), 100))
	require.NotZero(t, ref, "the blocks still go to the file")
	require.Nil(t, f.encodeArea(100))
	require.Zero(t, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackBlock, blockFallbackError)))
}

// On a copy-on-write filesystem, such as btrfs, a reservation does not cover a
// page written again, so the store keeps on the heap what it would write
// through the mapping, as without reservations, and probes nothing.
func TestBlockStore_OnACopyOnWriteFilesystemKeepsBlocksOnDisk(t *testing.T) {
	m := newMetrics(prometheus.NewRegistry())
	s := newBlockStore(filepath.Join(t.TempDir(), blockStoreDir), chunkFileSizes{blocks: 8192, head: 4 * headStep, symbols: 4 * headStep}, 100, m, log.NewNopLogger())
	s.copyOnWrite = func(string) (string, bool) { return "btrfs", true }
	s.reserve = func(*os.File, int64, int64) error {
		t.Error("the store reserves nothing")
		return nil
	}
	require.NoError(t, s.start())
	t.Cleanup(s.close)
	require.True(t, s.noReserve)
	f := s.forChunk(1)
	_, isHeadStore := f.(chunkenc.HeadStore)
	require.False(t, isHeadStore)
	ref, _ := f.Store(testBlock(rand.New(rand.NewPCG(14, 15)), 100))
	require.NotZero(t, ref, "the blocks still go to the file")
	require.Nil(t, f.encodeArea(100))
}

// A reservation that fails, as on a full disk, keeps that head on the heap
// and waits before the store reserves again, but leaves the creation of
// files alone, so other chunks still store their blocks.
func TestBlockStore_AFailedReservationLeavesFileCreationAlone(t *testing.T) {
	calls := 0
	s, m := newStoreWithReserve(t, func(*os.File, int64, int64) error {
		calls++
		return errors.New("no space left on device")
	})
	require.False(t, s.noReserve, "a full disk is not a filesystem without reservations")
	calls = 0
	_, err := s.forChunk(1).(*chunkFile).GrowHead(10)
	require.ErrorIs(t, err, errNoHeadRoom)
	_, err = s.forChunk(2).(*chunkFile).GrowHead(10)
	require.ErrorIs(t, err, errNoHeadRoom)
	require.Equal(t, 1, calls, "the store waits before it reserves again")
	require.Equal(t, 2.0, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackHead, blockFallbackError)))

	rng := rand.New(rand.NewPCG(16, 17))
	for key := range uint64(5) {
		ref, _ := s.forChunk(key + 3).Store(testBlock(rng, 100))
		require.NotZero(t, ref, "new chunks still create their files")
	}
	require.Zero(t, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackBlock, blockFallbackError)))
}

// A chunk file that lost a block, as after a write that failed in the
// kernel's writeback, fails verify, for good: what else it lost may be in its
// head or symbols, which hold no checksums.
func TestBlockStore_VerifyFindsALostBlock(t *testing.T) {
	s, m := newTestBlockStore(t, 8192, 10)
	f := s.forChunk(1).(*chunkFile)
	require.NoError(t, f.verify(true), "a file without blocks")
	ref, b := f.Store(testBlock(rand.New(rand.NewPCG(18, 19)), 1000))
	require.NotZero(t, ref)
	require.NoError(t, f.verify(true))
	loseByte(f, ref)
	require.ErrorIs(t, f.verify(false), errCorruptChunkFile)
	require.Equal(t, 1.0, testutil.ToFloat64(m.blockStoreCorruptChunks))
	f.Release(ref, len(b))
	require.ErrorIs(t, f.verify(true), errCorruptChunkFile, "a file that lost a write stays lost")
}

// The kernel reports a failed write back only to the first sync of the file
// after it, so a failed sync marks the file lost for good, and a later
// verify, whose sync succeeds, still fails.
func TestBlockStore_AFailedSyncIsForGood(t *testing.T) {
	s, m := newTestBlockStore(t, 8192, 10)
	fails := 1
	s.syncFile = func(f *os.File) error {
		if fails > 0 {
			fails--
			return errors.New("input/output error")
		}
		return f.Sync()
	}
	f := s.forChunk(1).(*chunkFile)
	ref, _ := f.Store(testBlock(rand.New(rand.NewPCG(36, 37)), 100))
	require.NotZero(t, ref)
	require.ErrorIs(t, f.verify(true), errCorruptChunkFile)
	require.ErrorIs(t, f.verify(true), errCorruptChunkFile)
	require.ErrorIs(t, f.verify(false), errCorruptChunkFile, "nor does a checkpoint copy it")
	require.Equal(t, 1.0, testutil.ToFloat64(m.blockStoreCorruptChunks))
}

// Before a checkpoint, the store syncs its filesystem, which reports a failed
// write of any file once, and then each file, to find the ones that lost
// writes, which the checkpoint never copies.
func TestBlockStore_CheckpointsFindLostWrites(t *testing.T) {
	_, _, s, f := newLosingBuilder(t)
	store := f.store
	store.syncFS = func(*os.File) error { return errors.New("input/output error") }
	store.syncFile = func(file *os.File) error {
		if file == f.f {
			return errors.New("input/output error")
		}
		return file.Sync()
	}
	store.checkWriteback()
	require.True(t, f.lost)
	w, err := createCheckpoint(t.TempDir(), 1, testCheckpointHeader())
	require.NoError(t, err)
	defer w.abort()
	require.ErrorIs(t, s.writeCheckpoint(w, 0), errCorruptChunkFile)

	// A filesystem sync that reports nothing leaves the files alone.
	_, _, _, other := newLosingBuilder(t)
	other.store.syncFile = func(*os.File) error { return errors.New("never called") }
	other.store.checkWriteback()
	require.False(t, other.lost)
}

// A flush of a chunk whose file lost what was written to it is not retried
// and, even on shutdown, not queued again, since nothing recovers it: drain
// returns, and the flusher reports it.
func TestFlusher_DropsTheFlushOfALostChunk(t *testing.T) {
	b, m, s, f := newLosingBuilder(t)
	loseByte(f, chunkenc.BlockRef(firstOffset(f)+1))
	var lost []error
	b.flusher.onLost = func(err error) { lost = append(lost, err) }
	b.flusher.start()
	b.flusher.enqueueImmediate("tenant", s.fp, s.oldestFrom())
	done := make(chan struct{})
	go func() {
		b.flusher.drain()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("drain keeps retrying a chunk that its file lost")
	}
	require.Len(t, lost, 1)
	require.ErrorIs(t, lost[0], errCorruptChunkFile)
	require.Zero(t, testutil.ToFloat64(m.flushRetries), "no retry recovers it")
	require.False(t, s.chunks[0].flushed)
}

// firstOffset returns the offset of a block in f.
func firstOffset(f *chunkFile) int {
	for off := range f.sums {
		return off
	}
	return -1
}

// loseByte changes a byte of the block at ref in f, as a page that the kernel
// failed to write back and reclaimed reads back other bytes.
func loseByte(f *chunkFile, ref chunkenc.BlockRef) {
	f.data[int(ref)-1+blockHeaderSize] ^= 0xff
}

// newLosingBuilder returns a builder with a real block store whose stream has
// a finalized chunk with blocks in its file, waiting for its flush, and the
// chunk's file.
func newLosingBuilder(t *testing.T) (*testBuilder, *metrics, *stream, *chunkFile) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 1<<10, 4<<10
	b, m := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	store, _ := newTestBlockStore(t, blockFileSize(cfg.TargetChunkSize), 100)
	store.metrics = m
	b.blockStores = store
	ls := labels.FromStrings("app", "a")
	rng := rand.New(rand.NewPCG(28, 29))
	for i := 0; ; i++ {
		b.mtx.Lock()
		finalized := len(b.ops) > 0
		b.mtx.Unlock()
		if finalized {
			break
		}
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*time.Millisecond), fmt.Sprintf("line %d %x", i, testBlock(rng, 60))))
	}
	s := b.tenantList()[0].streamList()[0]
	f := s.chunks[0].store.(*chunkFile)
	require.NotEmpty(t, f.sums)
	return b, m, s, f
}

// A finalized chunk whose file lost a block is never uploaded: its flush
// fails, so the chunk holds back the low watermark until a restart builds it
// again.
func TestBlockStore_AChunkThatLostABlockIsNotUploaded(t *testing.T) {
	b, m, s, f := newLosingBuilder(t)
	for off := range f.sums {
		loseByte(f, chunkenc.BlockRef(off+1))
		break
	}
	b.mtx.Lock()
	op := b.ops[0]
	b.mtx.Unlock()
	require.ErrorIs(t, b.flusher.flushStream(context.Background(), op), errCorruptChunkFile)
	require.Empty(t, b.writer.uploaded())
	require.Positive(t, testutil.ToFloat64(m.blockStoreCorruptChunks))
	require.False(t, s.chunks[0].flushed)
}

// An encoded chunk that lost bytes while it waited for its upload is encoded
// again from its blocks, and the next attempt uploads the chunk it should.
func TestBlockStore_ALostEncodedChunkIsEncodedAgain(t *testing.T) {
	b, m, s, _ := newLosingBuilder(t)
	c := s.chunks[0]
	encoded, err := b.flusher.encodeOnce("tenant", s, c)
	require.NoError(t, err)
	want, err := encoded.Encoded()
	require.NoError(t, err)
	want = bytes.Clone(want)
	bs, err := encoded.Encoded()
	require.NoError(t, err)
	bs[len(bs)/2] ^= 0xff

	b.mtx.Lock()
	op := b.ops[0]
	b.mtx.Unlock()
	require.ErrorIs(t, b.flusher.flushStream(context.Background(), op), errCorruptEncoded)
	require.Nil(t, c.encoded, "the next attempt encodes it again")
	require.Equal(t, 1.0, testutil.ToFloat64(m.blockStoreCorruptChunks))

	var sent []byte
	b.writer.onPut = func(ch chunk.Chunk) {
		got, err := ch.Encoded()
		require.NoError(t, err)
		sent = bytes.Clone(got)
	}
	require.NoError(t, b.flusher.flushStream(context.Background(), op))
	require.Equal(t, want, sent)
}

// A checkpoint never holds a block that its chunk file lost, which a restore
// would build into a chunk.
func TestBlockStore_ACheckpointRefusesALostBlock(t *testing.T) {
	_, _, s, f := newLosingBuilder(t)
	for off := range f.sums {
		loseByte(f, chunkenc.BlockRef(off+1))
		break
	}
	w, err := createCheckpoint(t.TempDir(), 1, testCheckpointHeader())
	require.NoError(t, err)
	defer w.abort()
	require.ErrorIs(t, s.writeCheckpoint(w, 0), errCorruptChunkFile)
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

// The files are scratch: a start removes the chunk files of an earlier
// process, and a close removes every file. A start leaves anything else in the
// directory alone.
func TestBlockStore_FilesAreScratch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), blockStoreDir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "a-directory"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "0000000000000001-1"), []byte("old"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "not-a-chunk-file"), []byte("keep"), 0o600))
	s := newBlockStore(dir, chunkFileSizes{blocks: 4096}, 10, newMetrics(prometheus.NewRegistry()), log.NewNopLogger())
	require.NoError(t, s.start())
	require.Equal(t, []string{"a-directory", "not-a-chunk-file"}, chunkFiles(t, s))
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "a-directory")))
	require.NoError(t, os.Remove(filepath.Join(dir, "not-a-chunk-file")))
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
	// allocates, and the size of the encoded chunk. A compressor allocates
	// more than a MB of state at its first write, and a GC empties their
	// pool, so it stops the GC and fills the pool with a few that wrote
	// already: the first stays private to the processor that puts it, and
	// the others are shared with every processor, which the encode may run
	// on.
	encodeAlloc := func(b *testBuilder, s *stream) (allocated uint64, size int) {
		defer debug.SetGCPercent(debug.SetGCPercent(-1))
		pool := compression.GetWriterPool(cfg.codec)
		writers := make([]io.WriteCloser, 4)
		for i := range writers {
			writers[i] = pool.GetWriter(io.Discard)
			_, err := writers[i].Write(testBlock(rand.New(rand.NewPCG(uint64(i), 1)), 256<<10))
			require.NoError(t, err)
			require.NoError(t, writers[i].Close())
		}
		for _, w := range writers {
			pool.PutWriter(w)
		}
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
	for _, reason := range blockFallbackReasons {
		require.Zero(t, testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(blockFallbackEncoded, reason)), "the chunk was encoded on the heap: %s", reason)
	}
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

// A restore moves each chunk to its file as it reads the checkpoint, rather
// than once the start installs it, so the heap never holds the whole
// checkpoint. A checkpoint that turns out corrupt after some of its streams
// were restored closes their files.
func TestBlockStore_RestoreMovesChunksToFilesAsItReads(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 1<<10, 4<<10
	period := testSchemaConfig("2020-10-24:v13")
	b, _ := newTestBuilder(t, cfg, period)
	rng := rand.New(rand.NewPCG(28, 29))
	for st := range 3 {
		ls := labels.FromStrings("app", fmt.Sprint(st))
		for i := range 120 {
			pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*time.Millisecond), fmt.Sprintf("line %d %x", i, testBlock(rng, 60))))
		}
	}
	header := testCheckpointHeader()
	dir := t.TempDir()
	w, err := createCheckpoint(dir, 1, header)
	require.NoError(t, err)
	chunks := 0
	for _, s := range b.tenantList()[0].streamList() {
		require.NoError(t, s.writeCheckpoint(w, 0))
		chunks += len(s.chunks)
	}
	_, err = w.finish()
	require.NoError(t, err)
	require.Greater(t, chunks, 3, "streams with finalized chunks")

	restored, m := newTestBuilder(t, cfg, period)
	store, _ := newTestBlockStore(t, blockFileSize(cfg.TargetChunkSize), 100)
	store.metrics = m
	restored.blockStores = store
	loader := &checkpointLoader{dir: dir, want: header, now: func() time.Time { return testNow }}
	rec := &positionsRecord{run: header.run}

	k, reason, err := loader.read(1, restored.builder, rec, -1, header.next)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.Len(t, chunkFiles(t, store), chunks, "every chunk is in its file before the start installs it")
	for _, rs := range k.streams {
		for _, c := range rs.s.chunks {
			require.NotNil(t, c.store)
		}
	}
	k.release()
	require.Empty(t, chunkFiles(t, store))

	// Without its trailer, the checkpoint is corrupt only once every stream
	// was restored.
	path := filepath.Join(dir, checkpointName(1))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(path, info.Size()-1))
	k, reason, err = loader.read(1, restored.builder, rec, -1, header.next)
	require.ErrorIs(t, err, errCorruptCheckpoint)
	require.Equal(t, checkpointIgnoredCorrupt, reason)
	require.Nil(t, k)
	require.Empty(t, chunkFiles(t, store), "the corrupt checkpoint's chunks closed their files")
	require.Zero(t, testutil.ToFloat64(m.blockStoreFiles))
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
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
