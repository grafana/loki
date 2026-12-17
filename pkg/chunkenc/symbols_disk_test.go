package chunkenc

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"

	"github.com/grafana/loki/pkg/push"
)

// testSymbolStore is a SymbolStore on the heap, with an area of up to its
// size.
type testSymbolStore struct {
	*testBlockStore
	area []byte
	full int
}

func newTestSymbolStore(t *testing.T, size int) *testSymbolStore {
	return &testSymbolStore{testBlockStore: newTestBlockStore(t), area: make([]byte, size)}
}

func (s *testSymbolStore) GrowSymbols(n int) ([]byte, error) {
	if n > len(s.area) {
		s.full++
		return nil, errTestHeadFull
	}
	return s.area[:min(len(s.area), (n+1023)/1024*1024)], nil
}

// symbolOps turns data into label sets, three bytes each: how many labels,
// which names and which values. Few names and many repeated values make
// shared symbols frequent; some values are new every time, as trace IDs are.
func symbolOps(data []byte) []labels.Labels {
	names := []string{"trace_id", "pod", "", "a", "ünïcode", strings.Repeat("n", 200)}
	values := []string{"", "v1", "v2", "a", "ünïcode value", strings.Repeat("v", 300)}
	var out []labels.Labels
	for i := 0; len(data) >= 3; i++ {
		b := labels.NewScratchBuilder(4)
		for j := range int(data[0] % 4) {
			name := names[(int(data[1])+j)%len(names)]
			value := values[int(data[2])%len(values)]
			if data[2] >= 128 {
				value = fmt.Sprintf("trace-%d-%d", i, j)
			}
			b.Add(name, value)
		}
		b.Sort()
		out = append(out, b.Labels())
		data = data[3:]
	}
	return out
}

// requireSameSymbolizers checks that a, on the heap, and b, in a store, are
// the same to everything that reads them.
func requireSameSymbolizers(t *testing.T, a, b *symbolizer) {
	t.Helper()
	require.Equal(t, a.UncompressedSize(), b.UncompressedSize())
	require.Equal(t, a.CheckpointSize(), b.CheckpointSize())
	var ac, bc bytes.Buffer
	an, acrc, err := a.CheckpointTo(&ac)
	require.NoError(t, err)
	bn, bcrc, err := b.CheckpointTo(&bc)
	require.NoError(t, err)
	require.Equal(t, ac.Bytes(), bc.Bytes(), "checkpoints")
	require.Equal(t, an, bn)
	require.Equal(t, acrc, bcrc)
	for _, codec := range []compression.Codec{compression.GZIP, compression.Snappy, compression.Zstd, compression.None} {
		var as, bs bytes.Buffer
		an, acrc, err := a.SerializeTo(&as, compression.GetWriterPool(codec))
		require.NoError(t, err)
		bn, bcrc, err := b.SerializeTo(&bs, compression.GetWriterPool(codec))
		require.NoError(t, err)
		require.Equal(t, as.Bytes(), bs.Bytes(), "serialized with %s", codec)
		require.Equal(t, an, bn)
		require.Equal(t, acrc, bcrc)
	}
	// Decoded, the store's labels are the heap's.
	decoded := symbolizerFromCheckpoint(bc.Bytes())
	require.True(t, slices.Equal(a.labels, decoded.labels), "the decoded labels")
}

// runSymbolOps adds ops to a symbolizer on the heap and one moved to a store
// of size bytes, and checks that they stay the same, through a fallback to
// the heap if the store fills up.
func runSymbolOps(t *testing.T, ops []labels.Labels, size int) {
	mem := newSymbolizer()
	disk := newSymbolizer()
	store := newTestSymbolStore(t, size)
	require.NoError(t, disk.moveToDisk(store))
	for i, ls := range ops {
		msyms, err := mem.Add(ls)
		require.NoError(t, err)
		dsyms, err := disk.Add(ls)
		require.NoError(t, err)
		require.Equal(t, msyms, dsyms, "the symbols of add %d", i)
		mls, err := mem.Lookup(msyms, nil)
		require.NoError(t, err)
		dls, err := disk.Lookup(dsyms, nil)
		require.NoError(t, err)
		require.Equal(t, mls, dls)
		if i%50 == 0 {
			requireSameSymbolizers(t, mem, disk)
		}
	}
	requireSameSymbolizers(t, mem, disk)
	// Moved back to the heap, it goes on the same.
	disk.materialize()
	require.Nil(t, disk.disk)
	for _, ls := range ops[:len(ops)/2] {
		msyms, _ := mem.Add(ls)
		dsyms, _ := disk.Add(ls)
		require.Equal(t, msyms, dsyms)
	}
	requireSameSymbolizers(t, mem, disk)
}

// A symbolizer whose labels a SymbolStore holds is the same as one on the
// heap to everything that reads it: the symbols it gives, its sizes, its
// checkpoints and what it serializes, with every codec, also once its store
// is full and it moves to the heap.
func TestDiskSymbols_BehavesAsTheHeap(t *testing.T) {
	for seed := range uint64(100) {
		rng := rand.New(rand.NewPCG(seed, 11))
		data := make([]byte, 3*(1+rng.IntN(800)))
		for i := range data {
			data[i] = byte(rng.Uint32())
		}
		size := 1 << 20
		if seed%4 == 0 {
			size = 1 + rng.IntN(4<<10)
		}
		runSymbolOps(t, symbolOps(data), size)
	}
}

func FuzzDiskSymbols(f *testing.F) {
	f.Add([]byte{3, 0, 0, 2, 1, 200, 3, 0, 0, 1, 5, 5})
	f.Add([]byte{0, 0, 0, 3, 2, 255, 3, 2, 255})
	f.Fuzz(func(t *testing.T, data []byte) {
		runSymbolOps(t, symbolOps(data), 1<<20)
	})
}

// The hash table grows as symbols are added, and every symbol still resolves
// to itself afterwards.
func TestDiskSymbols_GrowsItsTable(t *testing.T) {
	s := newSymbolizer()
	require.NoError(t, s.moveToDisk(newTestSymbolStore(t, 4<<20)))
	for i := range 100_000 {
		require.Equal(t, uint32(i), s.add(fmt.Sprintf("value %d", i)))
	}
	require.Greater(t, len(s.disk.slots), 100_000)
	for i := range 100_000 {
		require.Equal(t, uint32(i), s.add(fmt.Sprintf("value %d", i)))
	}
	require.Len(t, s.disk.offs, 100_000)
}

// A symbolizer moved to a store keeps its symbols, including one whose table
// holds a label twice, as one that a rewrite blanked does: each label resolves
// to the symbol it did on the heap.
func TestDiskSymbols_MovesASymbolizerAsItIs(t *testing.T) {
	mem := newSymbolizer()
	for _, l := range []string{"a", "b", "c", "d"} {
		mem.add(l)
	}
	blanked := mem.clone()
	require.NoError(t, blanked.retainOnly([]bool{true, false, true, false}))
	require.Equal(t, []string{"a", "", "c", ""}, blanked.labels)

	for name, s := range map[string]*symbolizer{"plain": mem, "blanked": blanked} {
		t.Run(name, func(t *testing.T) {
			want := s.clone()
			disk := s.clone()
			require.NoError(t, disk.moveToDisk(newTestSymbolStore(t, 1<<20)))
			for _, l := range []string{"a", "b", "c", "d", "", "e"} {
				require.Equal(t, want.add(l), disk.add(l), "label %q", l)
			}
			requireSameSymbolizers(t, want, disk)
		})
	}
}

// testSymbolEntries returns n entries whose structured metadata has a trace ID
// of its own and a pod out of a few, as high-cardinality metadata does. Out of
// order, every few go back in time, so the chunk reorders when it closes,
// which moves its symbols to the heap; in order, the chunk encodes with its
// symbols in the store.
func testSymbolEntries(n int, inOrder bool) []logproto.Entry {
	rng := rand.New(rand.NewPCG(13, 17))
	var out []logproto.Entry
	ts := time.Unix(0, 0).Add(time.Hour)
	for i := range n {
		ts = ts.Add(time.Duration(rng.IntN(5)) * time.Millisecond)
		at := ts
		if !inOrder && i%23 == 0 {
			at = ts.Add(-time.Second)
		}
		out = append(out, logproto.Entry{
			Timestamp: at,
			Line:      randString(rng, 20+rng.IntN(100)),
			StructuredMetadata: push.LabelsAdapter{
				{Name: "pod", Value: fmt.Sprintf("pod-%d", rng.IntN(5))},
				{Name: "trace_id", Value: fmt.Sprintf("%016x%016x", rng.Uint64(), rng.Uint64())},
			},
		})
	}
	return out
}

// A chunk whose symbols a SymbolStore holds builds the same chunk as one
// without, with every codec, including when the store fills up midway and the
// symbols move to the heap.
func TestDiskSymbols_MemChunkBuildsTheSameChunk(t *testing.T) {
	for _, codec := range []compression.Codec{compression.GZIP, compression.Snappy, compression.Zstd, compression.None} {
		for name, size := range map[string]int{"room": 1 << 20, "short": 32 << 10, "room/in_order": 1 << 20} {
			entries := testSymbolEntries(4000, name == "room/in_order")
			t.Run(fmt.Sprintf("%s/%s", codec, name), func(t *testing.T) {
				plain := NewMemChunk(ChunkFormatV4, codec, UnorderedWithStructuredMetadataHeadBlockFmt, 16<<10, 0)
				stored := NewMemChunk(ChunkFormatV4, codec, UnorderedWithStructuredMetadataHeadBlockFmt, 16<<10, 0)
				store := newTestHeadStore(t, 1<<20)
				store.symbols = make([]byte, size)
				stored.SetBlockStore(store)
				require.NotNil(t, stored.symbolizer.disk)
				requireSameChunks(t, plain, stored, entries)
				switch name {
				case "short":
					require.Positive(t, store.symbolsFull, "the symbols moved to the heap")
				case "room/in_order":
					require.NotNil(t, stored.symbolizer.disk, "the chunk encoded with its symbols in the store")
				}
			})
		}
	}
}

// A chunk restored from a checkpoint and given a SymbolStore moves its
// symbols there and continues as the chunk it was restored from.
func TestDiskSymbols_RestoredChunkContinuesTheSame(t *testing.T) {
	entries := testSymbolEntries(3000, false)
	plain := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 16<<10, 0)
	for i := range entries[:1000] {
		e := entries[i]
		_, err := plain.Append(&e)
		require.NoError(t, err)
	}
	chk, head := checkpointForms(t, plain)
	restored, err := MemchunkFromCheckpoint(chk, head, UnorderedWithStructuredMetadataHeadBlockFmt, 16<<10, 0)
	require.NoError(t, err)
	restored.SetBlockStore(newTestHeadStore(t, 1<<20))
	require.NotNil(t, restored.symbolizer.disk)
	requireSameChunks(t, plain, restored, entries[1000:])
}

// A rewrite of a chunk whose symbols are in a store is the rewrite of the same
// chunk on the heap.
func TestDiskSymbols_Rewrite(t *testing.T) {
	// In order, so closing the chunk does not reorder it, which would move its
	// symbols to the heap.
	entries := testSymbolEntries(2000, true)
	build := func(store BlockStore) *MemChunk {
		c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 16<<10, 0)
		if store != nil {
			c.SetBlockStore(store)
		}
		for i := range entries {
			e := entries[i]
			_, err := c.Append(&e)
			require.NoError(t, err)
		}
		require.NoError(t, c.Close())
		return c
	}
	dropPod1 := func(_ time.Time, _ string, md labels.Labels) bool { return md.Get("pod") == "pod-1" }
	rewrite := func(c *MemChunk) []byte {
		out, err := c.Rewrite(dropPod1)
		require.NoError(t, err)
		b, err := out.Bytes()
		require.NoError(t, err)
		return b
	}
	stored := build(newTestSymbolStore(t, 1<<20))
	require.NotNil(t, stored.symbolizer.disk)
	require.Equal(t, rewrite(build(nil)), rewrite(stored))
}

// BenchmarkSymbolizerAdd adds structured metadata to symbolizers on the heap
// and in a SymbolStore: a pod out of a few, and a trace ID that is new every
// time (high cardinality) or out of a thousand (low cardinality). Like a
// chunk, each symbolizer takes 20000 entries. It reports the heap that each
// symbol takes.
func BenchmarkSymbolizerAdd(b *testing.B) {
	for _, card := range []string{"low", "high"} {
		ids := make([]string, 20000)
		for i := range ids {
			n := i
			if card == "low" {
				n = i % 1000
			}
			ids[i] = fmt.Sprintf("%032x", n)
		}
		for _, kind := range []string{"memory", "disk"} {
			b.Run(kind+"/"+card+"_cardinality", func(b *testing.B) {
				store := &benchSymbolStore{area: make([]byte, 4<<20)}
				fresh := func() *symbolizer {
					s := newSymbolizer()
					if kind == "disk" {
						if err := s.moveToDisk(store); err != nil {
							b.Fatal(err)
						}
					}
					return s
				}
				// The heap of one full symbolizer.
				var before, after runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&before)
				full := fresh()
				for _, id := range ids {
					_, _ = full.Add(labels.FromStrings("pod", "pod-1", "trace_id", id))
				}
				runtime.GC()
				runtime.ReadMemStats(&after)
				heapPerSymbol := float64(after.HeapAlloc-before.HeapAlloc) / float64(full.count())
				runtime.KeepAlive(full)

				s := fresh()
				lsets := make([]labels.Labels, len(ids))
				for i, id := range ids {
					lsets[i] = labels.FromStrings("pod", "pod-1", "trace_id", id)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					if i%len(ids) == 0 {
						s = fresh()
					}
					if _, err := s.Add(lsets[i%len(ids)]); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(heapPerSymbol, "heapB/symbol")
			})
		}
	}
}

// benchSymbolStore is a SymbolStore on the heap that does no checks, for
// benchmarks.
type benchSymbolStore struct{ area []byte }

func (s *benchSymbolStore) Store(b []byte) (BlockRef, []byte) { return 0, b }
func (s *benchSymbolStore) Release(BlockRef, int)             {}
func (s *benchSymbolStore) GrowSymbols(n int) ([]byte, error) {
	if n > len(s.area) {
		return nil, errTestHeadFull
	}
	return s.area, nil
}
