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
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
)

func newTestBlockStore(t *testing.T, segmentSize int, maxBytes int64) (*blockStore, *metrics) {
	t.Helper()
	m := newMetrics(prometheus.NewRegistry())
	s := newBlockStore(filepath.Join(t.TempDir(), "blocks"), segmentSize, maxBytes, m, log.NewNopLogger())
	require.NoError(t, s.start(0))
	t.Cleanup(s.close)
	return s, m
}

// segmentFiles returns the segment files in the store's directory.
func segmentFiles(t *testing.T, s *blockStore) []string {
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

// A stored block reads back the same from the mapping, and an append to it
// can never write to the mapping.
func TestBlockStore_StoresBlocks(t *testing.T) {
	s, m := newTestBlockStore(t, 4096, 0)
	rng := rand.New(rand.NewPCG(1, 2))
	b := testBlock(rng, 1000)
	ref, got := s.Store(b)
	require.NotZero(t, ref)
	require.Equal(t, b, got)
	require.Equal(t, len(got), cap(got))
	require.Equal(t, 1000.0+blockHeaderSize, testutil.ToFloat64(m.blockStoreLiveBytes), "with its header")
	require.Equal(t, []string{"blocks-0000000001"}, segmentFiles(t, s))

	s.Release(ref, len(got))
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
	require.Len(t, segmentFiles(t, s), 1, "the active segment stays")
}

// Blocks fill a segment, then the next one. A full segment is removed once
// all of its blocks are released, and not before.
func TestBlockStore_RemovesFullSegmentsWithoutLiveBlocks(t *testing.T) {
	s, m := newTestBlockStore(t, 4096, 0)
	rng := rand.New(rand.NewPCG(3, 4))
	type stored struct {
		ref chunkenc.BlockRef
		b   []byte
	}
	var first []stored
	for range 4 {
		ref, b := s.Store(testBlock(rng, 1000))
		first = append(first, stored{ref, b})
	}
	ref, b := s.Store(testBlock(rng, 1000))
	seq, _ := splitBlockRef(ref)
	require.Equal(t, uint32(2), seq, "the fifth block does not fit the first segment")
	require.Equal(t, []string{"blocks-0000000001", "blocks-0000000002"}, segmentFiles(t, s))
	require.Equal(t, 2.0, testutil.ToFloat64(m.blockStoreSegments))

	for _, st := range first[:3] {
		s.Release(st.ref, len(st.b))
	}
	require.Len(t, segmentFiles(t, s), 2, "a block of the first segment is live")
	require.Equal(t, first[3].b, first[3].b[:len(first[3].b):len(first[3].b)], "the live block still reads")
	s.Release(first[3].ref, len(first[3].b))
	require.Equal(t, []string{"blocks-0000000002"}, segmentFiles(t, s))
	require.Equal(t, 4096.0, testutil.ToFloat64(m.blockStoreSegmentBytes))

	s.Release(ref, len(b))
	s.close()
	require.Equal(t, []string{"blocks-0000000002"}, segmentFiles(t, s), "a close keeps the segments for the next start")
}

// A block stays on the heap when it does not fit a segment, when the
// segments would pass the max bytes, and for a while after a segment cannot
// be created.
func TestBlockStore_FallsBackToTheHeap(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	fallbacks := func(m *metrics, reason string) float64 {
		return testutil.ToFloat64(m.blockStoreFallbacks.WithLabelValues(reason))
	}

	t.Run("too large", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 0)
		b := testBlock(rng, 5000)
		ref, got := s.Store(b)
		require.Zero(t, ref)
		require.Same(t, &b[0], &got[0])
		require.Equal(t, 1.0, fallbacks(m, blockFallbackTooLarge))
	})

	t.Run("full", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 8192)
		for range 8 {
			ref, _ := s.Store(testBlock(rng, 1000))
			require.NotZero(t, ref)
		}
		ref, _ := s.Store(testBlock(rng, 1000))
		require.Zero(t, ref)
		require.Equal(t, 1.0, fallbacks(m, blockFallbackFull))
	})

	t.Run("a segment cannot be created", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 0)
		require.NoError(t, os.RemoveAll(s.dir))
		ref, _ := s.Store(testBlock(rng, 100))
		require.Zero(t, ref)
		require.Equal(t, 1.0, fallbacks(m, blockFallbackError))

		// It waits before it tries again, even once it could.
		require.NoError(t, os.MkdirAll(s.dir, 0o750))
		ref, _ = s.Store(testBlock(rng, 100))
		require.Zero(t, ref)
		s.mtx.Lock()
		s.retryAt = time.Now()
		s.mtx.Unlock()
		ref, _ = s.Store(testBlock(rng, 100))
		require.NotZero(t, ref)
	})

	t.Run("closed", func(t *testing.T) {
		s, m := newTestBlockStore(t, 4096, 0)
		s.close()
		ref, _ := s.Store(testBlock(rng, 100))
		require.Zero(t, ref)
		require.Equal(t, 1.0, fallbacks(m, blockFallbackClosed))
	})
}

// A release of a block the store does not hold is counted and ignored, so it
// cannot remove a segment that other blocks read.
func TestBlockStore_IgnoresBadReleases(t *testing.T) {
	s, m := newTestBlockStore(t, 4096, 0)
	rng := rand.New(rand.NewPCG(7, 8))
	ref, b := s.Store(testBlock(rng, 100))
	s.Release(blockRef(9, 0), 100)
	s.Release(ref, len(b))
	s.Release(ref, len(b))
	require.Equal(t, 2.0, testutil.ToFloat64(m.blockStoreBadReleases))
}

// A start removes the segments of an earlier process.
func TestBlockStore_StartRemovesOldSegments(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "blocks")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blocks-0000000001"), []byte("old"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated"), nil, 0o600))
	s := newBlockStore(dir, 4096, 0, newMetrics(prometheus.NewRegistry()), log.NewNopLogger())
	require.NoError(t, s.start(0))
	defer s.close()
	require.Equal(t, []string{"unrelated"}, segmentFiles(t, s))
}

// Concurrent stores and releases keep the accounting exact, and every block
// reads back what was stored until it is released.
func TestBlockStore_StoresAndReleasesConcurrently(t *testing.T) {
	s, m := newTestBlockStore(t, 16<<10, 0)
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
			var live []stored
			for range 500 {
				if len(live) > 0 && rng.IntN(2) == 0 {
					i := rng.IntN(len(live))
					st := live[i]
					if !bytes.Equal(st.want, st.got) {
						panic("a stored block changed")
					}
					s.Release(st.ref, len(st.got))
					live = append(live[:i], live[i+1:]...)
					continue
				}
				want := testBlock(rng, 1+rng.IntN(3000))
				ref, got := s.Store(want)
				if ref == 0 {
					panic("a block stayed on the heap")
				}
				live = append(live, stored{ref, want, got})
			}
			for _, st := range live {
				s.Release(st.ref, len(st.got))
			}
		}()
	}
	wg.Wait()
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
	require.Zero(t, testutil.ToFloat64(m.blockStoreBadReleases))
	require.LessOrEqual(t, len(segmentFiles(t, s)), 1, "only the active segment is left")
}

// The chunk-builder builds the same chunks, under the same keys, whether a
// block store holds their blocks or the heap does.
func TestBlockStore_BuildsTheSameChunksAsTheHeap(t *testing.T) {
	build := func(store chunkenc.BlockStore) []string {
		h := newCrashHarness(t, 11, 120, false, false)
		h.start()
		h.builder.blockStore = store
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
	store, m := newTestBlockStore(t, 8<<10, 0)
	heap := build(nil)
	require.NotEmpty(t, heap)
	require.Equal(t, heap, build(store))
	require.Positive(t, testutil.ToFloat64(m.blockStoreSegments), "the store held blocks")
	require.Zero(t, testutil.ToFloat64(m.blockStoreLiveBytes))
}

// A discard, as at a stop, releases the blocks of every open and unflushed
// chunk.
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

// A start adopts the segments of the last process, whose blocks the
// checkpoints reference, and new blocks go to new segments.
func TestBlockStore_AdoptsTheSegmentsOfTheLastProcess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "blocks")
	m := newMetrics(prometheus.NewRegistry())
	first := newBlockStore(dir, 4096, 0, m, log.NewNopLogger())
	require.NoError(t, first.start(0))
	rng := rand.New(rand.NewPCG(10, 11))
	want := testBlock(rng, 500)
	ref, _ := first.Store(want)
	first.close()

	second := newBlockStore(dir, 4096, 0, m, log.NewNopLogger())
	require.NoError(t, second.start(5))
	defer second.close()
	got, err := second.lookup(ref, len(want))
	require.NoError(t, err)
	require.Equal(t, want, got)
	second.retain(ref, len(want))

	newRef, _ := second.Store(testBlock(rng, 100))
	seq, _ := splitBlockRef(newRef)
	require.Equal(t, uint32(2), seq, "the adopted segment is only read")

	// Released, the adopted segment stays until two checkpoints that began
	// after the newest one of the last process completed.
	second.Release(ref, len(want))
	for _, seq := range []uint64{6, 7} {
		require.Contains(t, segmentFiles(t, second), "blocks-0000000001")
		second.beginCheckpoint(seq)
		require.NoError(t, second.sync())
		second.checkpointDone(seq)
	}
	require.Equal(t, []string{"blocks-0000000002"}, segmentFiles(t, second))
}

// A start without checkpoints removes the segments, which nothing references.
func TestBlockStore_RemovesSegmentsWithoutCheckpoints(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "blocks")
	m := newMetrics(prometheus.NewRegistry())
	first := newBlockStore(dir, 4096, 0, m, log.NewNopLogger())
	require.NoError(t, first.start(0))
	first.Store(testBlock(rand.New(rand.NewPCG(12, 13)), 100))
	first.close()
	second := newBlockStore(dir, 4096, 0, m, log.NewNopLogger())
	require.NoError(t, second.start(0))
	defer second.close()
	require.Empty(t, segmentFiles(t, second))
}

// A lookup checks a block against its header, so a start never restores a
// block that the disk damaged.
func TestBlockStore_LookupChecksBlocks(t *testing.T) {
	s, _ := newTestBlockStore(t, 4096, 0)
	rng := rand.New(rand.NewPCG(14, 15))
	ref, b := s.Store(testBlock(rng, 300))
	_, err := s.lookup(ref, len(b))
	require.NoError(t, err)

	_, err = s.lookup(ref, len(b)-1)
	require.ErrorIs(t, err, errBadBlock, "another length")
	_, err = s.lookup(blockRef(9, 0), len(b))
	require.ErrorIs(t, err, errBadBlock, "no such segment")
	_, err = s.lookup(blockRef(1, 4090), len(b))
	require.ErrorIs(t, err, errBadBlock, "past the end")

	// The mapping is shared, so a write to the file shows through it.
	seq, off := splitBlockRef(ref)
	f, err := os.OpenFile(filepath.Join(s.dir, segmentFiles(t, s)[0]), os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{b[10] + 1}, int64(off+blockHeaderSize+10))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, uint32(1), seq)
	_, err = s.lookup(ref, len(b))
	require.ErrorIs(t, err, errBadBlock, "a damaged block")
}

// A segment that dies while checkpoints may reference it stays until two
// checkpoints that began after its death completed.
func TestBlockStore_KeepsDeadSegmentsForTheKeptCheckpoints(t *testing.T) {
	s, _ := newTestBlockStore(t, 4096, 0)
	rng := rand.New(rand.NewPCG(16, 17))
	var refs []chunkenc.BlockRef
	for range 4 {
		ref, _ := s.Store(testBlock(rng, 1000))
		refs = append(refs, ref)
	}
	s.Store(testBlock(rng, 1000)) // Seals the first segment.

	s.beginCheckpoint(1) // It may reference the first segment's blocks.
	for _, ref := range refs {
		s.Release(ref, 1000)
	}
	require.Len(t, segmentFiles(t, s), 2)
	s.checkpointDone(1)
	for _, seq := range []uint64{2, 3} {
		require.Len(t, segmentFiles(t, s), 2, "checkpoint 1 is kept, and references it")
		s.beginCheckpoint(seq)
		s.checkpointDone(seq)
	}
	require.Equal(t, []string{"blocks-0000000002"}, segmentFiles(t, s))
}

// A prepared stop removes the segments with the checkpoints.
func TestBlockStore_RemoveOnClose(t *testing.T) {
	s, _ := newTestBlockStore(t, 4096, 0)
	s.Store(testBlock(rand.New(rand.NewPCG(18, 19)), 100))
	s.removeOnClose()
	s.close()
	require.Empty(t, segmentFiles(t, s))
}
