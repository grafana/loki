package chunkbuilder

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
)

func newTestBlockStore(t *testing.T, fileSize, maxFiles int) (*blockStore, *metrics) {
	t.Helper()
	m := newMetrics(prometheus.NewRegistry())
	s := newBlockStore(filepath.Join(t.TempDir(), blockStoreDir), fileSize, maxFiles, m, log.NewNopLogger())
	require.NoError(t, s.start())
	t.Cleanup(s.close)
	return s, m
}

// streamFiles returns the files in the store's directory.
func streamFiles(t *testing.T, s *blockStore) []string {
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

// A stream's file holds its blocks, which read back the same through the
// mapping, and an append to one can never write to the mapping. Once every
// block is released, the file starts again from zero.
func TestBlockStore_StoresAStreamsBlocks(t *testing.T) {
	s, m := newTestBlockStore(t, 8192, 10)
	rng := rand.New(rand.NewPCG(1, 2))
	f := s.forStream(0xabc)
	require.NotNil(t, f)
	require.Empty(t, streamFiles(t, s), "the file is created at the first block")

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
	require.Equal(t, []string{"0000000000000abc"}, streamFiles(t, s))
	require.Equal(t, 1.0, testutil.ToFloat64(m.blockStoreFiles))
	require.Equal(t, 3000.0+2*blockHeaderSize, testutil.ToFloat64(m.blockStoreLiveBytes), "with their headers")

	// As when the chunk is finalized: every block is released, and the next
	// chunk's first block goes at the start of the file again.
	for i, ref := range refs {
		f.Release(ref, len(got[i]))
	}
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
	ref, _ := f.Store(testBlock(rng, 500))
	require.Equal(t, chunkenc.BlockRef(1), ref, "the first block of the file")

	f.Release(ref, 500)
	f.remove()
	require.Empty(t, streamFiles(t, s))
	require.Zero(t, testutil.ToFloat64(m.blockStoreFiles))
}

// The file is sized to the largest chunk without taking the disk space.
func TestBlockStore_FilesAreSparse(t *testing.T) {
	s, _ := newTestBlockStore(t, 8<<20, 10)
	f := s.forStream(1)
	f.Store(testBlock(rand.New(rand.NewPCG(3, 4)), 100))
	info, err := os.Stat(filepath.Join(s.dir, streamFiles(t, s)[0]))
	require.NoError(t, err)
	require.Equal(t, int64(8<<20), info.Size())
}

// A block stays on the heap when it does not fit the rest of its file, when
// there are as many files as allowed, when two live streams share a key, and
// for a while after a file cannot be created.
func TestBlockStore_FallsBackToTheHeap(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	fallbacks := func(m *metrics, reason string) float64 {
		return testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(reason))
	}

	t.Run("too large", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 10)
		f := s.forStream(1)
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
		ref, _ := s.forStream(1).Store(testBlock(rng, 100))
		require.NotZero(t, ref)
		ref, _ = s.forStream(2).Store(testBlock(rng, 100))
		require.Zero(t, ref)
		require.Equal(t, 1.0, fallbacks(m, blockFallbackFull))
	})

	t.Run("collision", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 10)
		require.NotNil(t, s.forStream(1))
		require.Nil(t, s.forStream(1))
		require.Equal(t, 1.0, fallbacks(m, blockFallbackCollision))
	})

	t.Run("a file cannot be created", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 10)
		require.NoError(t, os.RemoveAll(s.dir))
		f := s.forStream(1)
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
		f := s.forStream(1)
		s.close()
		require.Nil(t, s.forStream(2))
		ref, _ := f.Store(testBlock(rng, 100))
		require.Zero(t, ref)
		require.Equal(t, 1.0, fallbacks(m, blockFallbackClosed))
	})
}

// A release of a block that a file does not hold is counted and ignored, so
// the next chunk never overwrites blocks that are still read.
func TestBlockStore_IgnoresBadReleases(t *testing.T) {
	s, m := newTestBlockStore(t, 4096, 10)
	f := s.forStream(1)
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
	require.NoError(t, os.WriteFile(filepath.Join(dir, "0000000000000001"), []byte("old"), 0o600))
	s := newBlockStore(dir, 4096, 10, newMetrics(prometheus.NewRegistry()), log.NewNopLogger())
	require.NoError(t, s.start())
	require.Empty(t, streamFiles(t, s))
	s.forStream(2).Store(testBlock(rand.New(rand.NewPCG(9, 10)), 100))
	require.Len(t, streamFiles(t, s), 1)
	s.close()
	require.Empty(t, streamFiles(t, s))
}

// Streams store and release blocks concurrently, each in its own file, and
// every block reads back what was stored until it is released.
func TestBlockStore_StoresAndReleasesConcurrently(t *testing.T) {
	s, m := newTestBlockStore(t, 64<<10, 100)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(w), 9))
			f := s.forStream(uint64(w))
			type stored struct {
				ref       chunkenc.BlockRef
				want, got []byte
			}
			var live []stored
			for range 300 {
				want := testBlock(rng, 1+rng.IntN(3000))
				ref, got := f.Store(want)
				if ref == 0 {
					// The chunk is full: it is finalized, and its blocks
					// released.
					for _, st := range live {
						if !bytes.Equal(st.want, st.got) {
							panic("a stored block changed")
						}
						f.Release(st.ref, len(st.got))
					}
					live = live[:0]
					continue
				}
				live = append(live, stored{ref, want, got})
			}
			for _, st := range live {
				f.Release(st.ref, len(st.got))
			}
			f.remove()
		}()
	}
	wg.Wait()
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
	require.Zero(t, testutil.ToFloat64(m.blockStoreBadReleases))
	require.Empty(t, streamFiles(t, s))
}

// The chunk-builder builds the same chunks, under the same keys, whether a
// block store holds the blocks of the open chunks or the heap does.
func TestBlockStore_BuildsTheSameChunksAsTheHeap(t *testing.T) {
	build := func(stores blockStores) []string {
		h := newCrashHarness(t, 11, 120, false, false)
		h.start()
		h.builder.blockStores = stores
		h.consume(60)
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
	store, m := newTestBlockStore(t, 4<<10+blockFileSlack, 100)
	heap := build(nil)
	require.NotEmpty(t, heap)
	require.Equal(t, heap, build(store))
	require.Positive(t, testutil.ToFloat64(m.blockStoreFiles), "the store held blocks")
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
	require.Zero(t, testutil.ToFloat64(m.blockStoreBadReleases))
}

// A finalized chunk moves its blocks to the heap before the stream's next
// chunk reuses the stream's file from its start, so the finalized chunk still
// uploads its own blocks.
func TestBlockStore_ANewChunkReusesTheStreamsFile(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 1<<10, 4<<10
	b, _ := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	store, _ := newTestBlockStore(t, cfg.TargetChunkSize+blockFileSlack, 100)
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
	// The entry that did not fit opened the next chunk, and the file starts
	// again for it.
	s := b.tenantList()[0].streamList()[0]
	f := store.streams[s.key]
	require.NotNil(t, f)
	require.Less(t, f.next, 2<<10, "the next chunk writes from the start of the file")
	// More appends overwrite the finalized chunk's old place in the file.
	for i := range 40 {
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Hour+time.Duration(i)*time.Millisecond), fmt.Sprintf("next %d %x", i, testBlock(rng, 60))))
	}
	uploaded := b.takeFinalized(t)
	require.NotEmpty(t, uploaded)
	var got []string
	for _, e := range chunkEntries(t, uploaded[0]) {
		got = append(got, e.Line)
	}
	require.Equal(t, lines[:len(lines)-1], got)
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
	h.builder.discard()
	require.Zero(t, h.poison.live())
}

// A checkpoint copies the stored blocks of a stream while it holds the
// stream's lock: once the chunk is finalized, the stream's next chunk
// overwrites the file before the checkpoint writes what it copied.
func TestBlockStore_ASnapshotCopiesStoredBlocks(t *testing.T) {
	cfg := testBuilderConfig(t)
	cfg.BlockSize, cfg.TargetChunkSize = 1<<10, 4<<10
	b, _ := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
	store, _ := newTestBlockStore(t, cfg.TargetChunkSize+blockFileSlack, 100)
	b.blockStores = store
	ls := labels.FromStrings("app", "a")
	rng := rand.New(rand.NewPCG(22, 23))
	var lines []string
	for i := range 20 {
		line := fmt.Sprintf("line %d %x", i, testBlock(rng, 60))
		lines = append(lines, line)
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Duration(i)*time.Millisecond), line))
	}
	s := b.tenantList()[0].streamList()[0]
	cs, err := s.snapshot(0)
	require.NoError(t, err)
	require.Len(t, cs.chunks, 1)
	require.NotEmpty(t, cs.chunks[0].blocks, "the chunk cut blocks into its file")

	// The chunk is finalized, and the next one overwrites the file.
	b.finalizeAll(func(string, model.Fingerprint, model.Time) {})
	for i := range 20 {
		pushEntries(t, b, "tenant", ls, base, entry(base.Add(time.Hour+time.Duration(i)*time.Millisecond), fmt.Sprintf("next %d %x", i, testBlock(rng, 60))))
	}
	require.Equal(t, lines, chunkLines(t, cs.chunks[0], cfg))
}
