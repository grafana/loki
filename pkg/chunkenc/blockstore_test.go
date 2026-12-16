package chunkenc

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"

	"github.com/grafana/loki/pkg/push"
)

// testBlockStore keeps copies of the blocks it stores on the heap. Each copy
// is followed by spare capacity filled with guard bytes, so a write past a
// block shows. Release poisons the copy, so a read after it shows too.
type testBlockStore struct {
	t      *testing.T
	next   BlockRef
	blocks map[BlockRef][]byte
	// failing makes Store fail.
	failing bool
}

const blockGuard = 0xee

func newTestBlockStore(t *testing.T) *testBlockStore {
	return &testBlockStore{t: t, blocks: map[BlockRef][]byte{}}
}

func (s *testBlockStore) Store(b []byte) (BlockRef, []byte) {
	if s.failing {
		return 0, b
	}
	s.next++
	buf := bytes.Repeat([]byte{blockGuard}, len(b)+8)
	copy(buf, b)
	s.blocks[s.next] = buf
	return s.next, buf[:len(b)]
}

func (s *testBlockStore) Release(ref BlockRef, n int) {
	buf, ok := s.blocks[ref]
	require.True(s.t, ok, "release of an unknown or released block %d", ref)
	require.Equal(s.t, len(buf)-8, n)
	for i := range buf {
		buf[i] = 0x5a
	}
	delete(s.blocks, ref)
}

// requireGuardsIntact checks that nothing wrote past a stored block.
func (s *testBlockStore) requireGuardsIntact() {
	for ref, buf := range s.blocks {
		for _, g := range buf[len(buf)-8:] {
			require.Equal(s.t, byte(blockGuard), g, "a write past block %d", ref)
		}
	}
}

// fillStoreTestChunk appends n entries with structured metadata to c, at timestamps
// that ts returns.
func fillStoreTestChunk(t *testing.T, c *MemChunk, n int, ts func(i int) int64) {
	t.Helper()
	for i := range n {
		_, err := c.Append(&logproto.Entry{
			Timestamp:          time.Unix(0, ts(i)),
			Line:               fmt.Sprintf("entry %d of a test chunk, with some padding to fill blocks %08d", i, i*7919),
			StructuredMetadata: push.LabelsAdapter{{Name: "trace_id", Value: fmt.Sprintf("t%d", i%13)}},
		})
		require.NoError(t, err)
	}
}

func newBlockStoreTestChunk() *MemChunk {
	return NewMemChunk(ChunkFormatV4, compression.Snappy, UnorderedWithStructuredMetadataHeadBlockFmt, 1<<10, 1<<20)
}

// checkpointBytes returns c's checkpoint form and its bytes.
func checkpointBytes(t *testing.T, c *MemChunk) (chk, head, all []byte) {
	t.Helper()
	var chkBuf, headBuf bytes.Buffer
	require.NoError(t, c.SerializeForCheckpointTo(&chkBuf, &headBuf))
	all, err := c.Bytes()
	require.NoError(t, err)
	return chkBuf.Bytes(), headBuf.Bytes(), all
}

// A chunk whose blocks a BlockStore holds encodes and checkpoints to the same
// bytes as one without, and never writes into the bytes of its blocks.
func TestBlockStore_BuildsTheSameBytes(t *testing.T) {
	inOrder := func(i int) int64 { return int64(i) * int64(time.Millisecond) }
	// Every 40 entries go back in time, so blocks overlap and Close reorders
	// the chunk.
	outOfOrder := func(i int) int64 { return int64(i%40)*int64(time.Second) - int64(i/40)*int64(time.Millisecond) }
	for name, ts := range map[string]func(int) int64{"in order": inOrder, "reordered on close": outOfOrder} {
		t.Run(name, func(t *testing.T) {
			plain := newBlockStoreTestChunk()
			stored := newBlockStoreTestChunk()
			store := newTestBlockStore(t)
			stored.SetBlockStore(store)
			fillStoreTestChunk(t, plain, 400, ts)
			fillStoreTestChunk(t, stored, 400, ts)
			require.Greater(t, stored.BlockCount(), 1)
			require.Len(t, store.blocks, stored.BlockCount(), "the store holds every cut block")

			wantChk, wantHead, wantAll := checkpointBytes(t, plain)
			gotChk, gotHead, gotAll := checkpointBytes(t, stored)
			require.Equal(t, wantChk, gotChk)
			require.Equal(t, wantHead, gotHead)
			require.Equal(t, wantAll, gotAll)
			store.requireGuardsIntact()

			require.NoError(t, plain.Close())
			require.NoError(t, stored.Close())
			require.Len(t, store.blocks, stored.BlockCount(), "a reorder releases the old blocks and stores the new ones")
			_, _, wantAll = checkpointBytes(t, plain)
			_, _, gotAll = checkpointBytes(t, stored)
			require.Equal(t, wantAll, gotAll)
			store.requireGuardsIntact()

			stored.Release()
			require.Empty(t, store.blocks)
			stored.Release() // Again, which does nothing.
		})
	}
}

// A store that fails leaves the blocks on the heap, which release ignores.
func TestBlockStore_KeepsTheBlocksOnTheHeapWhenItFails(t *testing.T) {
	plain := newBlockStoreTestChunk()
	stored := newBlockStoreTestChunk()
	store := newTestBlockStore(t)
	store.failing = true
	stored.SetBlockStore(store)
	fillStoreTestChunk(t, plain, 200, func(i int) int64 { return int64(i) })
	fillStoreTestChunk(t, stored, 200, func(i int) int64 { return int64(i) })
	require.Empty(t, store.blocks)
	_, _, want := checkpointBytes(t, plain)
	_, _, got := checkpointBytes(t, stored)
	require.Equal(t, want, got)
	stored.Release()
}

// A chunk restored from a checkpoint moves its blocks into the store, so it
// no longer holds the checkpoint's bytes.
func TestBlockStore_StoresTheBlocksOfARestoredChunk(t *testing.T) {
	c := newBlockStoreTestChunk()
	fillStoreTestChunk(t, c, 300, func(i int) int64 { return int64(i) })
	chk, head, want := checkpointBytes(t, c)

	restored, err := MemchunkFromCheckpoint(bytes.Clone(chk), bytes.Clone(head), UnorderedWithStructuredMetadataHeadBlockFmt, 1<<10, 1<<20)
	require.NoError(t, err)
	store := newTestBlockStore(t)
	restored.SetBlockStore(store)
	require.Len(t, store.blocks, restored.BlockCount())
	_, _, got := checkpointBytes(t, restored)
	require.Equal(t, want, got)
	restored.Release()
	require.Empty(t, store.blocks)
}

// Rewrite copies the blocks it keeps to the heap, so the new chunk does not
// read them after the old one releases them.
func TestBlockStore_RewriteCopiesStoredBlocks(t *testing.T) {
	c := newBlockStoreTestChunk()
	store := newTestBlockStore(t)
	c.SetBlockStore(store)
	fillStoreTestChunk(t, c, 300, func(i int) int64 { return int64(i) })
	require.NoError(t, c.Close())
	want, err := c.Bytes()
	require.NoError(t, err)

	rewritten, err := c.Rewrite(nil)
	require.NoError(t, err)
	c.Release()
	got, err := rewritten.Bytes()
	require.NoError(t, err)
	require.Equal(t, want, got)

	it, err := rewritten.Iterator(t.Context(), time.Unix(0, 0), time.Unix(0, 1000), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
	require.NoError(t, err)
	n := 0
	for it.Next() {
		n++
	}
	require.NoError(t, it.Close())
	require.Equal(t, 300, n)
}

// A chunk rebuilt from its checkpoint without blocks, and its blocks, is the
// same chunk: the same bytes, and the same bytes after more appends.
func TestBlockStore_CheckpointWithoutBlocksRoundTrips(t *testing.T) {
	for name, withStore := range map[string]bool{"stored blocks": true, "heap blocks": false} {
		t.Run(name, func(t *testing.T) {
			orig := newBlockStoreTestChunk()
			var store BlockStore
			if withStore {
				s := newTestBlockStore(t)
				orig.SetBlockStore(s)
				store = s
			}
			fillStoreTestChunk(t, orig, 300, func(i int) int64 { return int64(i) })
			require.Greater(t, orig.BlockCount(), 1)

			var chk, head bytes.Buffer
			blocks, err := orig.SerializeForCheckpointWithoutBlocksTo(&chk, &head)
			require.NoError(t, err)
			require.Len(t, blocks, orig.BlockCount())
			for _, b := range blocks {
				require.Equal(t, withStore, b.Ref != 0)
			}
			full, _, _ := checkpointBytes(t, orig)
			require.Less(t, chk.Len(), len(full), "the chunk's form holds no blocks")

			rebuilt, err := MemchunkFromCheckpointWithoutBlocks(chk.Bytes(), head.Bytes(), blocks, UnorderedWithStructuredMetadataHeadBlockFmt, 1<<10, 1<<20, store)
			require.NoError(t, err)
			_, _, want := checkpointBytes(t, orig)
			_, _, got := checkpointBytes(t, rebuilt)
			require.Equal(t, want, got)

			// Both continue, so the rebuilt chunk cuts the same blocks.
			more := func(i int) int64 { return int64(300 + i) }
			fillStoreTestChunk(t, orig, 200, more)
			fillStoreTestChunk(t, rebuilt, 200, more)
			_, _, want = checkpointBytes(t, orig)
			_, _, got = checkpointBytes(t, rebuilt)
			require.Equal(t, want, got)
		})
	}

	t.Run("a stored block needs a store", func(t *testing.T) {
		c := newBlockStoreTestChunk()
		c.SetBlockStore(newTestBlockStore(t))
		fillStoreTestChunk(t, c, 300, func(i int) int64 { return int64(i) })
		var chk, head bytes.Buffer
		blocks, err := c.SerializeForCheckpointWithoutBlocksTo(&chk, &head)
		require.NoError(t, err)
		_, err = MemchunkFromCheckpointWithoutBlocks(chk.Bytes(), head.Bytes(), blocks, UnorderedWithStructuredMetadataHeadBlockFmt, 1<<10, 1<<20, nil)
		require.Error(t, err)
	})
}

// Moving the blocks to the heap keeps the chunk the same, releases the stored
// blocks, and keeps the blocks it cuts afterwards on the heap.
func TestBlockStore_MoveBlocksToHeap(t *testing.T) {
	plain := newBlockStoreTestChunk()
	stored := newBlockStoreTestChunk()
	store := newTestBlockStore(t)
	stored.SetBlockStore(store)
	ts := func(i int) int64 { return int64(i) }
	fillStoreTestChunk(t, plain, 300, ts)
	fillStoreTestChunk(t, stored, 300, ts)
	require.NotEmpty(t, store.blocks)

	stored.MoveBlocksToHeap()
	require.Empty(t, store.blocks, "every stored block is released, and poisoned")
	_, _, want := checkpointBytes(t, plain)
	_, _, got := checkpointBytes(t, stored)
	require.Equal(t, want, got, "the chunk reads its heap copies, not the poisoned blocks")

	more := func(i int) int64 { return int64(300 + i) }
	fillStoreTestChunk(t, plain, 200, more)
	fillStoreTestChunk(t, stored, 200, more)
	require.Empty(t, store.blocks, "new blocks stay on the heap")
	require.NoError(t, plain.Close())
	require.NoError(t, stored.Close())
	want, err := plain.Bytes()
	require.NoError(t, err)
	got, err = stored.Bytes()
	require.NoError(t, err)
	require.Equal(t, want, got)
	stored.MoveBlocksToHeap() // Again, without a store, which does nothing.
}
