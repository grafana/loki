package chunkbuilder

import (
	"bytes"
	"sync"
	"testing"

	"github.com/grafana/loki/v3/pkg/chunkenc"
)

// poisonBlockStore is a block store for tests. It keeps blocks on the heap and
// overwrites a block when it is released, so a read after the release finds
// garbage instead of the block, which -race cannot see for a mapped block. A
// release of a block it does not hold fails the test, and so does closing a
// chunk's store twice. Every chunk shares its blocks.
type poisonBlockStore struct {
	t      testing.TB
	mtx    sync.Mutex
	next   chunkenc.BlockRef
	blocks map[chunkenc.BlockRef][]byte
	// stores is the number of chunk stores that are not closed.
	stores int
	// areaShort makes every encode area that many bytes shorter than asked,
	// and onHeap counts the encoded chunks that outgrew theirs.
	areaShort int
	onHeap    int
}

func newPoisonBlockStore(t testing.TB) *poisonBlockStore {
	return &poisonBlockStore{t: t, blocks: map[chunkenc.BlockRef][]byte{}}
}

// forChunk implements blockStores.
func (s *poisonBlockStore) forChunk(uint64) chunkBlockStore {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.stores++
	return &poisonChunk{poisonBlockStore: s}
}

func (s *poisonBlockStore) Store(b []byte) (chunkenc.BlockRef, []byte) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.next++
	c := bytes.Clone(b)
	s.blocks[s.next] = c
	return s.next, c[:len(c):len(c)]
}

func (s *poisonBlockStore) Release(ref chunkenc.BlockRef, n int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	b, ok := s.blocks[ref]
	if !ok || len(b) != n {
		s.t.Errorf("released block %d of %d bytes, which the store does not hold", ref, n)
		return
	}
	for i := range b {
		b[i] = 0x5a
	}
	delete(s.blocks, ref)
}

// live returns the number of blocks the store holds.
func (s *poisonBlockStore) live() int {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return len(s.blocks)
}

// open returns the number of chunk stores that are not closed.
func (s *poisonBlockStore) open() int {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.stores
}

// poisonHeadSize is the head area of a poisonChunk. Heads that outgrow it
// move to the heap until their next cut, so tests with large blocks cover
// that too.
const poisonHeadSize = 64 << 10

// poisonSymbolsSize is the symbols area of a poisonChunk. Chunks with more
// symbols move them to the heap, so tests with many cover that too.
const poisonSymbolsSize = 256 << 10

// poisonChunk is a chunk's view of a poisonBlockStore. Its encoded chunk, its
// head and its symbols go to areas on the heap, which close poisons, and so
// does a reset of the head.
type poisonChunk struct {
	*poisonBlockStore
	closed  bool
	area    []byte
	head    []byte
	symbols []byte
}

func (c *poisonChunk) GrowSymbols(n int) ([]byte, error) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	if c.closed || n > poisonSymbolsSize {
		return nil, errNoSymbolRoom
	}
	if c.symbols == nil {
		c.symbols = make([]byte, poisonSymbolsSize)
	}
	return c.symbols, nil
}

func (c *poisonChunk) GrowHead(n int) ([]byte, error) {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	if c.closed || n > poisonHeadSize {
		return nil, errNoHeadRoom
	}
	if c.head == nil {
		c.head = make([]byte, poisonHeadSize)
	}
	return c.head, nil
}

func (c *poisonChunk) ResetHead() {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	for i := range c.head {
		c.head[i] = 0x5a
	}
	// The next head gets another area, so a read of this one shows.
	c.head = nil
}

func (c *poisonChunk) encodeArea(n int) []byte {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	n = max(n-c.areaShort, 1)
	c.area = make([]byte, n)
	return c.area[:n:n]
}

func (c *poisonChunk) verify(bool) error { return nil }

func (c *poisonChunk) encodedOnHeap() {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	c.onHeap++
}

func (c *poisonChunk) close() {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	if c.closed {
		c.t.Errorf("closed a chunk's block store twice")
		return
	}
	c.closed = true
	c.stores--
	for i := range c.area {
		c.area[i] = 0x5a
	}
	for i := range c.head {
		c.head[i] = 0x5a
	}
	for i := range c.symbols {
		c.symbols[i] = 0x5a
	}
}
