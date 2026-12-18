package chunkenc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"

	"github.com/grafana/loki/pkg/push"
)

// testHeadStore is a HeadStore and a SymbolStore on the heap: a
// testBlockStore for the blocks, an area of up to its size for the head, and
// one of 1MB for the symbols. ResetHead poisons the head's area, so a head
// that reads it after a reset shows.
type testHeadStore struct {
	*testBlockStore
	area    []byte
	symbols []byte
	// grows and resets count the calls, and full and symbolsFull the grows
	// it refused.
	grows, resets, full, symbolsFull int
}

func newTestHeadStore(t *testing.T, size int) *testHeadStore {
	return &testHeadStore{testBlockStore: newTestBlockStore(t), area: make([]byte, size), symbols: make([]byte, 1<<20)}
}

func (s *testHeadStore) GrowSymbols(n int) ([]byte, error) {
	if n > len(s.symbols) {
		s.symbolsFull++
		return nil, errTestHeadFull
	}
	return s.symbols[:min(len(s.symbols), (n+4095)/4096*4096)], nil
}

var errTestHeadFull = errors.New("the test head store is full")

func (s *testHeadStore) GrowHead(n int) ([]byte, error) {
	s.grows++
	if n > len(s.area) {
		s.full++
		return nil, errTestHeadFull
	}
	// Grow in steps, as a store that reserves disk space ahead does.
	return s.area[:min(len(s.area), (n+4095)/4096*4096)], nil
}

func (s *testHeadStore) ResetHead() {
	s.resets++
	for i := range s.area {
		s.area[i] = 0x5a
	}
}

// headOps turns data into appends, checks and resets, four bytes each, so a
// fuzzer explores them: the timestamp, the line, the structured metadata and
// what follows. Few lines and labels make duplicates and shared symbols
// frequent.
type headOp struct {
	ts       int64
	line     string
	metadata labels.Labels
	check    bool
	reset    bool
}

var (
	testHeadLines  = []string{"", "a", "line b", "a longer line c with some words in it", "d", strings.Repeat("e", 150)}
	testHeadLabels = []labels.Labels{
		labels.EmptyLabels(),
		labels.FromStrings("trace_id", "t1"),
		labels.FromStrings("trace_id", "t2"),
		labels.FromStrings("pod", "p", "trace_id", "t1"),
		labels.FromStrings("a", "1", "b", "2", "c", "3"),
	}
)

func headOps(data []byte) []headOp {
	var ops []headOp
	var last int64 = 1000
	for len(data) >= 4 {
		op := headOp{}
		switch k := data[0]; {
		case k < 150: // In order.
			last += int64(k % 7)
			op.ts = last
		case k < 200: // Out of order, by a little or a lot.
			op.ts = last - int64(k-150)*int64(k-150)
		case k < 230: // The same as a recent one.
			op.ts = last - int64(k%3)
		case k < 240:
			op.ts = -int64(k)
		case k < 245:
			op.ts = math.MaxInt64
		case k < 250:
			op.ts = math.MaxInt64 - 1
		default:
			op.ts = 0
		}
		op.line = testHeadLines[int(data[1])%len(testHeadLines)]
		if data[1] >= 250 {
			op.line = fmt.Sprintf("a line of its own %d", data[1])
		}
		op.metadata = testHeadLabels[int(data[2])%len(testHeadLabels)]
		op.check = data[3]%8 == 0
		op.reset = data[3] == 255
		ops = append(ops, op)
		data = data[4:]
	}
	return ops
}

// requireSameHeads checks that a and b, an unorderedHeadBlock and a
// diskHeadBlock, are the same to everything that reads them.
func requireSameHeads(t *testing.T, a, b HeadBlock) {
	t.Helper()
	require.Equal(t, a.IsEmpty(), b.IsEmpty())
	require.Equal(t, a.Entries(), b.Entries())
	require.Equal(t, a.UncompressedSize(), b.UncompressedSize())
	amin, amax := a.Bounds()
	bmin, bmax := b.Bounds()
	require.Equal(t, [2]int64{amin, amax}, [2]int64{bmin, bmax})
	require.Equal(t, a.CheckpointSize(), b.CheckpointSize())
	var ac, bc bytes.Buffer
	require.NoError(t, a.CheckpointTo(&ac))
	require.NoError(t, b.CheckpointTo(&bc))
	require.Equal(t, ac.Bytes(), bc.Bytes(), "checkpoints")
	for _, codec := range []compression.Codec{compression.GZIP, compression.Snappy, compression.Zstd, compression.None} {
		as, err := a.Serialise(compression.GetWriterPool(codec))
		require.NoError(t, err)
		bs, err := b.Serialise(compression.GetWriterPool(codec))
		require.NoError(t, err)
		require.Equal(t, as, bs, "blocks of %s", codec)
	}
}

// runHeadOps applies ops to an unorderedHeadBlock and a diskHeadBlock of
// format, and checks that they stay the same.
func runHeadOps(t *testing.T, format HeadBlockFmt, ops []headOp) {
	mem := newUnorderedHeadBlock(format, newSymbolizer())
	store := newTestHeadStore(t, 1<<20)
	disk := newDiskHeadBlock(format, newSymbolizer(), store)
	for i, op := range ops {
		memDup, memErr := mem.Append(op.ts, op.line, op.metadata)
		diskDup, diskErr := disk.Append(op.ts, op.line, op.metadata)
		require.NoError(t, memErr)
		require.NoError(t, diskErr)
		require.Equal(t, memDup, diskDup, "the duplicate result of append %d", i)
		if op.check {
			requireSameHeads(t, mem, disk)
		}
		if op.reset {
			mem.Reset()
			disk.Reset()
		}
	}
	requireSameHeads(t, mem, disk)
	// The disk head reads the same through the heap, as queries do.
	requireSameHeads(t, mem, disk.toHeap())
	// And continues the same after a reset.
	mem.Reset()
	disk.Reset()
	for _, op := range ops[:len(ops)/2] {
		_, _ = mem.Append(op.ts, op.line, op.metadata)
		_, _ = disk.Append(op.ts, op.line, op.metadata)
	}
	requireSameHeads(t, mem, disk)
}

// A diskHeadBlock is the same as an unorderedHeadBlock of its format to
// everything that reads it: the duplicates it drops, its counters and bounds,
// its checkpoints and the blocks it serializes to, with every codec.
func TestDiskHead_BehavesAsTheUnorderedHead(t *testing.T) {
	for _, format := range []HeadBlockFmt{UnorderedHeadBlockFmt, UnorderedWithStructuredMetadataHeadBlockFmt} {
		t.Run(format.String(), func(t *testing.T) {
			for seed := range uint64(200) {
				rng := rand.New(rand.NewPCG(seed, 7))
				data := make([]byte, 4*(1+rng.IntN(400)))
				for i := range data {
					data[i] = byte(rng.Uint32())
				}
				// Mostly in order, as most streams are.
				if seed%2 == 0 {
					for i := 0; i < len(data); i += 4 {
						data[i] %= 150
					}
				}
				runHeadOps(t, format, headOps(data))
			}
		})
	}
}

func FuzzDiskHead(f *testing.F) {
	f.Add([]byte{1, 2, 3, 0, 160, 2, 3, 8, 1, 2, 3, 0, 220, 3, 4, 0})
	f.Add([]byte{240, 0, 1, 0, 245, 1, 2, 0, 250, 2, 3, 255, 0, 3, 4, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		runHeadOps(t, UnorderedWithStructuredMetadataHeadBlockFmt, headOps(data))
	})
}

// The head keeps its entries in the store's area, in the encoding of a block,
// and in memory only 16 bytes for each.
func TestDiskHead_KeepsItsEntriesInTheStore(t *testing.T) {
	store := newTestHeadStore(t, 1<<20)
	disk := newDiskHeadBlock(UnorderedWithStructuredMetadataHeadBlockFmt, newSymbolizer(), store)
	for i := range 100 {
		_, err := disk.Append(int64(i), fmt.Sprintf("line %d", i), labels.EmptyLabels())
		require.NoError(t, err)
	}
	require.Len(t, disk.idx, 100)
	require.Positive(t, store.grows)
	require.Contains(t, string(store.area[:disk.used]), "line 99")
	disk.Reset()
	require.Equal(t, 1, store.resets)
	require.Nil(t, disk.area, "a reset head asks the store again before it writes")
}

// A store that cannot hold an entry fails the append without changing the
// head or its symbols.
func TestDiskHead_AFullStoreChangesNothing(t *testing.T) {
	store := newTestHeadStore(t, 64)
	sym := newSymbolizer()
	disk := newDiskHeadBlock(UnorderedWithStructuredMetadataHeadBlockFmt, sym, store)
	_, err := disk.Append(1, "fits", labels.EmptyLabels())
	require.NoError(t, err)
	_, err = disk.Append(2, string(make([]byte, 100)), labels.FromStrings("new", "label"))
	require.ErrorIs(t, err, errHeadFull)
	require.Equal(t, 1, disk.Entries())
	require.Zero(t, sym.UncompressedSize(), "no new symbols")
}

// testDiskHeadEntries returns n entries for a chunk: lines of every length up
// to a few hundred bytes, structured metadata, every few entries a step back
// in time, and some duplicates.
func testDiskHeadEntries(n int) []logproto.Entry {
	rng := rand.New(rand.NewPCG(3, 9))
	var out []logproto.Entry
	ts := time.Unix(0, 0).Add(time.Hour)
	for i := range n {
		ts = ts.Add(time.Duration(rng.IntN(5)) * time.Millisecond)
		at := ts
		if i%17 == 0 {
			at = ts.Add(-time.Duration(rng.IntN(2000)) * time.Millisecond)
		}
		e := logproto.Entry{Timestamp: at, Line: randString(rng, rng.IntN(300))}
		if i%3 == 0 {
			e.StructuredMetadata = push.LabelsAdapter{{Name: "trace_id", Value: fmt.Sprintf("t%d", rng.IntN(20))}}
		}
		out = append(out, e)
		if i%29 == 0 {
			out = append(out, e)
		}
	}
	return out
}

func randString(rng *rand.Rand, n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789 "
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[rng.IntN(len(alphabet))]
	}
	return string(b)
}

// requireSameChunks appends entries to plain and stored, which a HeadStore
// holds, and checks that they say the same at each append, checkpoint to the
// same bytes along the way, and encode to the same bytes once closed.
func requireSameChunks(t *testing.T, plain, stored *MemChunk, entries []logproto.Entry) {
	t.Helper()
	for i := range entries {
		a, b := entries[i], entries[i]
		pdup, perr := plain.Append(&a)
		sdup, serr := stored.Append(&b)
		require.Equal(t, perr, serr)
		require.Equal(t, pdup, sdup, "append %d", i)
		if i%500 == 0 {
			pchk, phead := checkpointForms(t, plain)
			schk, shead := checkpointForms(t, stored)
			require.Equal(t, pchk, schk)
			require.Equal(t, phead, shead)
		}
	}
	require.NoError(t, plain.Close())
	require.NoError(t, stored.Close())
	want, err := plain.Bytes()
	require.NoError(t, err)
	got, err := stored.Bytes()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// checkpointForms returns the checkpoint form of c and of its head.
func checkpointForms(t *testing.T, c *MemChunk) (chk, head []byte) {
	t.Helper()
	var chkBuf, headBuf bytes.Buffer
	require.NoError(t, c.SerializeForCheckpointTo(&chkBuf, &headBuf))
	return chkBuf.Bytes(), headBuf.Bytes()
}

// A chunk whose head a HeadStore holds builds the same chunk as one without,
// with every codec, including when the store runs out of room in the middle
// of a head, which then moves to the heap until the next cut.
func TestDiskHead_MemChunkBuildsTheSameChunk(t *testing.T) {
	entries := testDiskHeadEntries(5000)
	for _, codec := range []compression.Codec{compression.GZIP, compression.Snappy, compression.Zstd, compression.None} {
		for name, area := range map[string]int{"room": 1 << 20, "short": 6 << 10} {
			t.Run(fmt.Sprintf("%s/%s", codec, name), func(t *testing.T) {
				plain := NewMemChunk(ChunkFormatV4, codec, UnorderedWithStructuredMetadataHeadBlockFmt, 16<<10, 0)
				stored := NewMemChunk(ChunkFormatV4, codec, UnorderedWithStructuredMetadataHeadBlockFmt, 16<<10, 0)
				store := newTestHeadStore(t, area)
				stored.SetBlockStore(store)
				_, onDisk := stored.head.(*diskHeadBlock)
				require.True(t, onDisk)
				requireSameChunks(t, plain, stored, entries)
				store.requireGuardsIntact()
				if name == "room" {
					require.Positive(t, store.resets, "every cut resets the head")
					require.Zero(t, store.full)
				} else {
					require.Positive(t, store.full, "heads moved to the heap")
				}
			})
		}
	}
}

// A head that moved to the heap because its store was full goes back to the
// store at the next cut.
func TestDiskHead_AHeadOnTheHeapGoesBackAtTheNextCut(t *testing.T) {
	c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 4<<10, 0)
	store := newTestHeadStore(t, 2<<10)
	c.SetBlockStore(store)
	onDisk := func() bool { _, ok := c.head.(*diskHeadBlock); return ok }
	for i := 0; onDisk(); i++ {
		_, err := c.Append(&logproto.Entry{Timestamp: time.Unix(0, int64(i)), Line: fmt.Sprintf("line %d of the head %0100d", i, i)})
		require.NoError(t, err)
	}
	require.Equal(t, 1, store.full)
	require.Equal(t, 1, store.resets, "the store freed the area of the head that moved")
	require.Empty(t, c.blocks, "the head moved before it filled a block")
	for i := 1000; len(c.blocks) == 0; i++ {
		_, err := c.Append(&logproto.Entry{Timestamp: time.Unix(0, int64(i)), Line: fmt.Sprintf("line %d of the head %0100d", i, i)})
		require.NoError(t, err)
	}
	require.True(t, onDisk(), "the cut put the head back in the store")
}

// A head in a store copies each line it appends, so a caller may append lines
// that it reuses, as views of a record it decoded. So does the append that
// moves the head to the heap, whose head keeps the line, while a head on the
// heap from the start keeps the caller's line, as for ingesters.
func TestDiskHead_KeepsNoLineItWasGiven(t *testing.T) {
	c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 4<<10, 0)
	store := newTestHeadStore(t, 2<<10)
	c.SetBlockStore(store)
	require.True(t, c.HeadInStore())
	var want []string
	buf := make([]byte, 0, 256)
	for i := 0; store.full == 0; i++ {
		buf = fmt.Appendf(buf[:0], "line %d of the head %0100d", i, i)
		want = append(want, string(buf))
		_, err := c.Append(&logproto.Entry{Timestamp: time.Unix(0, int64(i)), Line: unsafe.String(&buf[0], len(buf))})
		require.NoError(t, err)
		// What the caller reuses next.
		for j := range buf {
			buf[j] = 'x'
		}
	}
	require.False(t, c.HeadInStore(), "the last append moved the head to the heap")

	var got []string
	it, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, math.MaxInt64), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
	require.NoError(t, err)
	for it.Next() {
		got = append(got, it.At().Line)
	}
	require.NoError(t, it.Close())
	require.Equal(t, want, got)

	require.False(t, NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 4<<10, 0).HeadInStore())
}

// A restored head that its store cannot hold stays on the heap, and the store
// frees what it reserved for it.
func TestDiskHead_ARestoredHeadThatDoesNotFitStaysOnTheHeap(t *testing.T) {
	entries := testDiskHeadEntries(200)
	plain := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 1<<20, 0)
	for i := range entries {
		e := entries[i]
		_, err := plain.Append(&e)
		require.NoError(t, err)
	}
	chk, head := checkpointForms(t, plain)
	restored, err := MemchunkFromCheckpoint(chk, head, UnorderedWithStructuredMetadataHeadBlockFmt, 1<<20, 0)
	require.NoError(t, err)
	store := newTestHeadStore(t, 4<<10)
	restored.SetBlockStore(store)
	_, onDisk := restored.head.(*diskHeadBlock)
	require.False(t, onDisk)
	require.Equal(t, 1, store.resets)
	pb, err := plain.Bytes()
	require.NoError(t, err)
	rb, err := restored.Bytes()
	require.NoError(t, err)
	require.Equal(t, pb, rb)
}

// Entries with an empty line and no structured metadata are entries: a chunk
// whose head holds only them cuts them into a block, and the head's checkpoint
// restores them, whether the head is on the heap or in a HeadStore.
func TestMemChunk_KeepsEntriesWithEmptyLines(t *testing.T) {
	for _, onDisk := range []bool{false, true} {
		t.Run(fmt.Sprintf("disk=%t", onDisk), func(t *testing.T) {
			newChunk := func() *MemChunk {
				// Three lines of 35 bytes cut a block of 100.
				c := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 100, 0)
				if onDisk {
					c.SetBlockStore(newTestHeadStore(t, 1<<20))
				}
				return c
			}
			c := newChunk()
			for i := range 3 {
				_, err := c.Append(&logproto.Entry{Timestamp: time.Unix(0, int64(i+1)), Line: fmt.Sprintf("a line long enough to cut a block %d", i)})
				require.NoError(t, err)
			}
			require.Len(t, c.blocks, 1)
			require.True(t, c.head.IsEmpty())
			for i := range 3 {
				_, err := c.Append(&logproto.Entry{Timestamp: time.Unix(0, int64(10+i))})
				require.NoError(t, err)
			}
			require.False(t, c.head.IsEmpty(), "the head holds entries")
			mint, _ := c.head.Bounds()
			require.Equal(t, int64(10), mint)

			// The head's checkpoint restores its entries.
			chk, head := checkpointForms(t, c)
			restored, err := MemchunkFromCheckpoint(chk, head, UnorderedWithStructuredMetadataHeadBlockFmt, 100, 0)
			require.NoError(t, err)
			require.Equal(t, 3, restored.head.Entries())

			require.NoError(t, c.Close())
			require.Equal(t, 6, c.Size())
			it, err := c.Iterator(context.Background(), time.Unix(0, 0), time.Unix(0, 100), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
			require.NoError(t, err)
			n := 0
			for it.Next() {
				n++
			}
			require.NoError(t, it.Close())
			require.Equal(t, 6, n, "every entry is in a block")
		})
	}
}

// A chunk restored from a checkpoint and given a HeadStore moves its head
// there and continues as the chunk it was restored from.
func TestDiskHead_RestoredChunkContinuesTheSame(t *testing.T) {
	entries := testDiskHeadEntries(3000)
	plain := NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 16<<10, 0)
	for i := range entries[:1000] {
		e := entries[i]
		_, err := plain.Append(&e)
		require.NoError(t, err)
	}
	chk, head := checkpointForms(t, plain)
	restored, err := MemchunkFromCheckpoint(chk, head, UnorderedWithStructuredMetadataHeadBlockFmt, 16<<10, 0)
	require.NoError(t, err)
	require.False(t, restored.head.IsEmpty(), "the checkpoint holds a head")
	store := newTestHeadStore(t, 1<<20)
	restored.SetBlockStore(store)
	_, onDisk := restored.head.(*diskHeadBlock)
	require.True(t, onDisk)
	requireSameChunks(t, plain, restored, entries[1000:])
}

// benchHeadStore is a HeadStore on the heap that does no checks, for
// benchmarks.
type benchHeadStore struct{ area []byte }

func (s *benchHeadStore) Store(b []byte) (BlockRef, []byte) { return 0, b }
func (s *benchHeadStore) Release(BlockRef, int)             {}
func (s *benchHeadStore) GrowHead(n int) ([]byte, error) {
	if n > len(s.area) {
		return nil, errTestHeadFull
	}
	return s.area, nil
}
func (s *benchHeadStore) ResetHead() {}

func benchmarkHeadEntries() ([]string, []labels.Labels) {
	rng := rand.New(rand.NewPCG(5, 5))
	lines := make([]string, 1024)
	for i := range lines {
		lines[i] = randString(rng, 100+rng.IntN(200))
	}
	metadata := []labels.Labels{labels.FromStrings("trace_id", "abc", "pod", "p1"), labels.FromStrings("trace_id", "def", "pod", "p2")}
	return lines, metadata
}

// BenchmarkHeadAppend appends entries to heads in memory and in a HeadStore,
// in order and with one in ten out of order, cutting them at 256KB as chunks
// do, without serializing them.
func BenchmarkHeadAppend(b *testing.B) {
	lines, metadata := benchmarkHeadEntries()
	for _, order := range []string{"in_order", "out_of_order_10pct"} {
		for _, kind := range []string{"memory", "disk"} {
			b.Run(kind+"/"+order, func(b *testing.B) {
				var h HeadBlock = newUnorderedHeadBlock(UnorderedWithStructuredMetadataHeadBlockFmt, newSymbolizer())
				if kind == "disk" {
					h = newDiskHeadBlock(UnorderedWithStructuredMetadataHeadBlockFmt, newSymbolizer(), &benchHeadStore{area: make([]byte, 1<<20)})
				}
				var ts int64
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					ts += 1000
					at := ts
					if order != "in_order" && i%10 == 0 {
						at -= 500_000
					}
					if _, err := h.Append(at, lines[i%len(lines)], metadata[i%2]); err != nil {
						b.Fatal(err)
					}
					if h.UncompressedSize() >= 256<<10 {
						h.Reset()
					}
				}
			})
		}
	}
}

// BenchmarkHeadCut fills heads of 256KB in memory and in a HeadStore and
// serializes them into blocks.
func BenchmarkHeadCut(b *testing.B) {
	lines, metadata := benchmarkHeadEntries()
	for _, kind := range []string{"memory", "disk"} {
		b.Run(kind, func(b *testing.B) {
			var h HeadBlock = newUnorderedHeadBlock(UnorderedWithStructuredMetadataHeadBlockFmt, newSymbolizer())
			if kind == "disk" {
				h = newDiskHeadBlock(UnorderedWithStructuredMetadataHeadBlockFmt, newSymbolizer(), &benchHeadStore{area: make([]byte, 1<<20)})
			}
			pool := compression.GetWriterPool(compression.Snappy)
			var ts int64
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				for i := 0; h.UncompressedSize() < 256<<10; i++ {
					ts += 1000
					if _, err := h.Append(ts, lines[i%len(lines)], metadata[i%2]); err != nil {
						b.Fatal(err)
					}
				}
				if _, err := h.Serialise(pool); err != nil {
					b.Fatal(err)
				}
				h.Reset()
			}
		})
	}
}
