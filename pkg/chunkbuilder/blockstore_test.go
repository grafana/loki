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
	require.NoError(t, s.start())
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
	require.Equal(t, 1000.0, testutil.ToFloat64(m.blockStoreLiveBytes))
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
	require.Empty(t, segmentFiles(t, s))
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
	require.NoError(t, s.start())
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
