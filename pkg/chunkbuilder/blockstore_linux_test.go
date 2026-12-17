package chunkbuilder

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// On Linux, the store reserves the head area on disk before the head writes to
// it, and frees it when the head is cut.
func TestBlockStore_ReservesAndFreesHeadsOnDisk(t *testing.T) {
	s, _ := newTestBlockStoreWithHeads(t, 8192, 4*headStep, 10)
	f := s.forChunk(1).(*chunkFile)
	allocated := func() int64 {
		var st syscall.Stat_t
		require.NoError(t, syscall.Stat(filepath.Join(s.dir, chunkFiles(t, s)[0]), &st))
		return st.Blocks * 512
	}
	_, err := f.GrowHead(2 * headStep)
	require.NoError(t, err)
	require.GreaterOrEqual(t, allocated(), int64(2*headStep), "fallocate reserved the area")
	f.ResetHead()
	require.Less(t, allocated(), int64(headStep), "the punch freed it")
	info, err := os.Stat(filepath.Join(s.dir, chunkFiles(t, s)[0]))
	require.NoError(t, err)
	require.Equal(t, int64(8192+4*headStep+64<<10), info.Size(), "the file keeps its size")
}
