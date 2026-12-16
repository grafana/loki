package chunkbuilder

import (
	"bytes"
	"sync"
	"testing"

	"github.com/grafana/loki/v3/pkg/chunkenc"
)

// poisonBlockStore is a chunkenc.BlockStore for tests. It keeps blocks on the
// heap and overwrites a block when it is released, so a read after the
// release finds garbage instead of the block, which -race cannot see for a
// mapped block. A release of a block it does not hold fails the test.
type poisonBlockStore struct {
	t      testing.TB
	mtx    sync.Mutex
	next   chunkenc.BlockRef
	blocks map[chunkenc.BlockRef][]byte
}

func newPoisonBlockStore(t testing.TB) *poisonBlockStore {
	return &poisonBlockStore{t: t, blocks: map[chunkenc.BlockRef][]byte{}}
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

// lookup implements blockResolver, for a checkpoint of the same process.
func (s *poisonBlockStore) lookup(ref chunkenc.BlockRef, n int) ([]byte, error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	b, ok := s.blocks[ref]
	if !ok || len(b) != n {
		return nil, errBadBlock
	}
	return b[:n:n], nil
}

// retain implements blockResolver. The store holds a block until its release.
func (s *poisonBlockStore) retain(chunkenc.BlockRef, int) {}

// live returns the number of blocks the store holds.
func (s *poisonBlockStore) live() int {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return len(s.blocks)
}
