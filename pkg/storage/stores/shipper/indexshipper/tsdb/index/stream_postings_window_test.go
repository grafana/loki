package index

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"testing"

	"github.com/prometheus/prometheus/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index/streamenc"
)

// postingsListFileOffset is where writePostingsListFile puts the list, so
// that a reader which ignores the list's offset fails.
const postingsListFileOffset = 13

// encodePostingsList encodes refs as an on-disk postings list: the content
// length, then the count and the refs, then the CRC32 of the content.
func encodePostingsList(refs []uint32) []byte {
	b := make([]byte, 8, 8+4*len(refs)+crc32.Size)
	binary.BigEndian.PutUint32(b, uint32(4+4*len(refs)))
	binary.BigEndian.PutUint32(b[4:], uint32(len(refs)))
	for _, r := range refs {
		b = binary.BigEndian.AppendUint32(b, r)
	}
	return binary.BigEndian.AppendUint32(b, crc32.Checksum(b[4:], castagnoliTable))
}

// writePostingsListFile writes list to a file at postingsListFileOffset and
// returns a streamPostings reading that file.
func writePostingsListFile(t *testing.T, list []byte) *streamPostings {
	t.Helper()
	path := filepath.Join(t.TempDir(), "postings")
	b := append(make([]byte, postingsListFileOffset), list...)
	require.NoError(t, os.WriteFile(path, b, 0o600))
	factory, err := streamenc.NewFileDecbufFactory(path)
	require.NoError(t, err)
	p := &streamPostings{factory: factory}
	t.Cleanup(func() { _ = factory.Close() })
	return p
}

// readTestPostingsList reads the list that writePostingsListFile wrote.
func readTestPostingsList(t *testing.T, p *streamPostings) (Postings, error) {
	t.Helper()
	decbuf := p.factory.NewRawDecbuf(context.Background())
	require.NoError(t, decbuf.Err())
	defer func() { _ = decbuf.Close() }()
	return p.readPostingsList(&decbuf, postingsListFileOffset)
}

// requireFileReleased closes p's factory and checks that this closes its file
// handle, i.e. that no windowed list still holds it.
func requireFileReleased(t *testing.T, p *streamPostings) {
	t.Helper()
	f, release, err := p.factory.AcquireFile()
	require.NoError(t, err)
	release()
	require.NoError(t, p.factory.Close())
	_, err = f.Stat()
	require.ErrorIs(t, err, os.ErrClosed, "file handle still held by a windowed list")
}

// testFilePath returns the path of the file p reads.
func testFilePath(t *testing.T, p *streamPostings) string {
	t.Helper()
	f, release, err := p.factory.AcquireFile()
	require.NoError(t, err)
	defer release()
	return f.Name()
}

// overwriteFile writes b at off in the file p reads.
func overwriteFile(t *testing.T, p *streamPostings, off int64, b []byte) {
	t.Helper()
	f, err := os.OpenFile(testFilePath(t, p), os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt(b, off)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// forgetCheckedPostings makes r check each postings list again the next time
// it reads it, as it does the first time.
func forgetCheckedPostings(r *StreamReader) {
	r.postings.verifiedCRCs.Clear()
}

// gappedRefs returns n ascending refs with gaps of varying size between them.
func gappedRefs(n int) []uint32 {
	refs := make([]uint32, n)
	ref := uint32(0)
	for i := range refs {
		ref += 1 + uint32(i%3)
		refs[i] = ref
	}
	return refs
}

// refsPostings is a reference model of the Postings contract over refs, to
// check windowedPostings against. Unlike BigEndianPostings, Seek on a fresh
// iterator doesn't match the initial zero value of At, and Seek after the
// list is exhausted returns false.
type refsPostings struct {
	refs []uint32
	i    int // index of the next unread ref; At is refs[i-1]
	done bool
}

func (m *refsPostings) Next() bool {
	if m.done || m.i == len(m.refs) {
		m.done = true
		return false
	}
	m.i++
	return true
}

func (m *refsPostings) Seek(x storage.SeriesRef) bool {
	if m.done {
		return false
	}
	if m.i > 0 && storage.SeriesRef(m.refs[m.i-1]) >= x {
		return true
	}
	j := m.i + sort.Search(len(m.refs)-m.i, func(j int) bool { return storage.SeriesRef(m.refs[m.i+j]) >= x })
	if j == len(m.refs) {
		m.done = true
		return false
	}
	m.i = j + 1
	return true
}

func (m *refsPostings) At() storage.SeriesRef {
	if m.i == 0 {
		return 0
	}
	return storage.SeriesRef(m.refs[m.i-1])
}

// TestWindowedPostings_MatchesInMemory drives a windowed list and a reference
// model over the same refs with the same random mix of Next and Seek, for
// lists that end exactly on, just before and just after a window boundary.
func TestWindowedPostings_MatchesInMemory(t *testing.T) {
	const w = postingsWindowRefs
	for _, n := range []int{w + 1, 2*w - 1, 2 * w, 2*w + 1, 7*w + 13, 64 * w} {
		refs := gappedRefs(n)
		list := encodePostingsList(refs)
		p := writePostingsListFile(t, list)

		t.Run("next", func(t *testing.T) {
			got, err := readTestPostingsList(t, p)
			require.NoError(t, err)
			require.IsType(t, &windowedPostings{}, got)
			want := NewBigEndianPostings(list[8 : 8+4*n])
			require.Equal(t, drainPostings(t, want), drainPostings(t, got))
			require.Nil(t, got.(*windowedPostings).file, "file handle not released once the list was drained")
		})

		t.Run("seek from the start", func(t *testing.T) {
			targets := []storage.SeriesRef{0, 1, storage.SeriesRef(refs[n-1]), storage.SeriesRef(refs[n-1]) + 1, 1 << 32, 1<<32 + 1}
			for k := w - 1; k < n; k += w {
				// Either side of each window boundary, and the gap before it.
				for _, j := range []int{k - 1, k, k + 1} {
					if j < n {
						targets = append(targets, storage.SeriesRef(refs[j]), storage.SeriesRef(refs[j])-1)
					}
				}
			}
			for _, target := range targets {
				got, err := readTestPostingsList(t, p)
				require.NoError(t, err)
				want := &refsPostings{refs: refs}
				ok := want.Seek(target)
				require.Equal(t, ok, got.Seek(target), "seek %d", target)
				if ok {
					require.Equal(t, want.At(), got.At(), "seek %d", target)
				}
				wantNext := want.Next()
				require.Equal(t, wantNext, got.Next(), "next after seek %d", target)
				if wantNext {
					require.Equal(t, want.At(), got.At(), "next after seek %d", target)
				}
				require.NoError(t, got.Err(), "after seek %d", target)
				got.Close()
			}
		})

		t.Run("random next and seek", func(t *testing.T) {
			rng := rand.New(rand.NewSource(int64(n)))
			for range 20 {
				got, err := readTestPostingsList(t, p)
				require.NoError(t, err)
				want := &refsPostings{refs: refs}
				for step := 0; ; step++ {
					var wantOK, gotOK bool
					switch rng.Intn(4) {
					case 0:
						wantOK, gotOK = want.Next(), got.Next()
					case 1:
						// A short seek, often within the window.
						target := want.At() + storage.SeriesRef(rng.Intn(64))
						wantOK, gotOK = want.Seek(target), got.Seek(target)
					case 2:
						// A seek a few windows ahead.
						target := want.At() + storage.SeriesRef(rng.Intn(16*w))
						wantOK, gotOK = want.Seek(target), got.Seek(target)
					default:
						// A seek anywhere, including behind the current ref.
						target := storage.SeriesRef(rng.Intn(int(refs[n-1]) + 2))
						wantOK, gotOK = want.Seek(target), got.Seek(target)
					}
					require.Equal(t, wantOK, gotOK, "step %d", step)
					if !wantOK {
						require.False(t, got.Seek(0), "seek after the list was exhausted, step %d", step)
						break
					}
					require.Equal(t, want.At(), got.At(), "step %d", step)
				}
				require.NoError(t, got.Err())
				got.Close()
			}
		})
	}
}

// Lists that fit in a window are read whole and checked up front, as before.
func TestWindowedPostings_ShortListsReadWhole(t *testing.T) {
	for _, n := range []int{0, 1, postingsWindowRefs} {
		list := encodePostingsList(gappedRefs(n))
		p := writePostingsListFile(t, list)
		got, err := readTestPostingsList(t, p)
		require.NoError(t, err)
		require.NotEqual(t, "*index.windowedPostings", fmt.Sprintf("%T", got), "n=%d", n)
		require.Equal(t, drainPostings(t, NewBigEndianPostings(list[8:8+4*n])), drainPostings(t, got))
		requireFileReleased(t, p)
	}
}

func TestWindowedPostings_Corrupt(t *testing.T) {
	const n = 3*postingsWindowRefs + 5
	refs := gappedRefs(n)

	t.Run("corrupt ref fails up front", func(t *testing.T) {
		for _, k := range []int{0, postingsWindowRefs, n - 1} {
			list := encodePostingsList(refs)
			list[8+4*k+3] ^= 0x01
			p := writePostingsListFile(t, list)
			_, err := readTestPostingsList(t, p)
			require.ErrorIs(t, err, streamenc.ErrInvalidChecksum, "ref %d", k)
			// A list that failed the check isn't remembered as checked.
			_, err = readTestPostingsList(t, p)
			require.ErrorIs(t, err, streamenc.ErrInvalidChecksum, "ref %d, second read", k)
			requireFileReleased(t, p)
		}
	})

	t.Run("corrupt checksum fails up front", func(t *testing.T) {
		// The checksum is read with the last window's refs when it fits in
		// the window, and on its own when the last window is full.
		for _, refs := range [][]uint32{refs, gappedRefs(3 * postingsWindowRefs)} {
			list := encodePostingsList(refs)
			p := writePostingsListFile(t, list)
			got, err := readTestPostingsList(t, p)
			require.NoError(t, err, "n=%d", len(refs))
			got.Close()

			list[len(list)-1] ^= 0x01
			_, err = readTestPostingsList(t, writePostingsListFile(t, list))
			require.ErrorIs(t, err, streamenc.ErrInvalidChecksum, "n=%d", len(refs))
		}
	})

	t.Run("a checked list is not checked again", func(t *testing.T) {
		list := encodePostingsList(refs)
		p := writePostingsListFile(t, list)
		got, err := readTestPostingsList(t, p)
		require.NoError(t, err)
		got.Close()

		// Corrupt a ref on disk: the next lookup doesn't read the list
		// through to check it again, so only the ref it reads is wrong.
		k := 2 * postingsWindowRefs
		overwriteFile(t, p, postingsListFileOffset+8+4*int64(k), []byte{0xff, 0xff, 0xff, 0xff})
		got, err = readTestPostingsList(t, p)
		require.NoError(t, err)
		require.True(t, got.Seek(storage.SeriesRef(refs[k-1])))
		require.Equal(t, storage.SeriesRef(refs[k-1]), got.At())
		got.Close()
	})

	t.Run("list cut short after it was checked", func(t *testing.T) {
		list := encodePostingsList(refs)
		p := writePostingsListFile(t, list)
		got, err := readTestPostingsList(t, p)
		require.NoError(t, err)
		require.True(t, got.Next())
		require.NoError(t, os.Truncate(testFilePath(t, p), postingsListFileOffset+8+4*postingsWindowRefs+2))
		for got.Next() {
		}
		require.ErrorIs(t, got.Err(), streamenc.ErrInvalidSize)
		require.False(t, got.Seek(0), "seek after an error")
		requireFileReleased(t, p)
	})

	t.Run("count longer than the file", func(t *testing.T) {
		list := encodePostingsList(refs)
		list = list[:len(list)-8]
		_, err := readTestPostingsList(t, writePostingsListFile(t, list))
		require.ErrorIs(t, err, streamenc.ErrInvalidSize)
	})
}

// The windowed lists of a reader all read through its one file handle, which
// stays open after the reader is closed until the last list in flight is done
// with it.
func TestWindowedPostings_FileOutlivesReaderClose(t *testing.T) {
	const n = 2 * postingsWindowRefs
	list := encodePostingsList(gappedRefs(n))
	p := writePostingsListFile(t, list)

	a, err := readTestPostingsList(t, p)
	require.NoError(t, err)
	b, err := readTestPostingsList(t, p)
	require.NoError(t, err)
	f := a.(*windowedPostings).file
	require.Same(t, f, b.(*windowedPostings).file, "lists given different handles")

	require.True(t, a.Next())
	require.NoError(t, p.factory.Close())
	require.NoError(t, p.factory.Close()) // closing again does nothing
	_, err = p.readWindowedPostingsList(postingsListFileOffset, n)
	require.ErrorIs(t, err, streamenc.ErrFileDecbufFactoryClosed, "lookup after the reader was closed")

	want := drainPostings(t, NewBigEndianPostings(list[8:8+4*n]))
	require.Equal(t, want, drainPostings(t, b))
	_, err = f.Stat()
	require.NoError(t, err, "closed while a was still open")
	require.Equal(t, want[1:], drainPostings(t, a))
	_, err = f.Stat()
	require.ErrorIs(t, err, os.ErrClosed, "not closed once the last list was released")

	// Closing again, or iterating after Close, does nothing.
	a.Close()
	b.Close()
	require.False(t, a.Next())
	require.False(t, a.Seek(1<<30))
}

// Seek only reports refs that are in the list.
func TestWindowedPostings_SeekEdges(t *testing.T) {
	const n = postingsWindowRefs + 1
	refs := gappedRefs(n) // starts at 1
	p := writePostingsListFile(t, encodePostingsList(refs))
	open := func() Postings {
		got, err := readTestPostingsList(t, p)
		require.NoError(t, err)
		require.IsType(t, &windowedPostings{}, got)
		return got
	}

	t.Run("seek 0 on a fresh list finds the first ref", func(t *testing.T) {
		got := open()
		defer got.Close()
		require.True(t, got.Seek(0))
		require.Equal(t, storage.SeriesRef(refs[0]), got.At())
	})

	t.Run("seek after close", func(t *testing.T) {
		got := open()
		require.True(t, got.Next())
		got.Close()
		require.False(t, got.Seek(1))
	})

	t.Run("seek after the list is drained", func(t *testing.T) {
		got := open()
		for got.Next() {
		}
		require.False(t, got.Seek(1))
	})

	t.Run("seek above the largest possible ref", func(t *testing.T) {
		got := open()
		require.True(t, got.Next())
		require.False(t, got.Seek(1<<32))
		require.Nil(t, got.(*windowedPostings).file, "file handle not released")
	})

	requireFileReleased(t, p)
}

// Concurrent lookups read their lists through the shared file handle.
// Run with -race.
func TestWindowedPostings_ConcurrentLookups(t *testing.T) {
	const n = 5*postingsWindowRefs + 7
	refs := gappedRefs(n)
	list := encodePostingsList(refs)
	p := writePostingsListFile(t, list)
	want := drainPostings(t, NewBigEndianPostings(list[8:8+4*n]))

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				got, err := readTestPostingsList(t, p)
				if !assert.NoError(t, err) {
					return
				}
				if g%2 == 0 {
					assert.Equal(t, want, drainPostings(t, got))
				} else {
					assert.True(t, got.Seek(storage.SeriesRef(refs[n/2])))
					assert.Equal(t, storage.SeriesRef(refs[n/2]), got.At())
					got.Close()
				}
			}
		}()
	}
	wg.Wait()
	requireFileReleased(t, p)
}

// A lookup holds only a window of each long list in memory, not the list.
func TestWindowedPostings_BoundedHeap(t *testing.T) {
	const (
		n     = 64 * postingsWindowRefs // 256 KiB of refs
		lists = 8
	)
	p := writePostingsListFile(t, encodePostingsList(gappedRefs(n)))

	// The first lookup checks the list's CRC32 through the window too, so it
	// allocates no more than the window, even temporarily. Empty the buffer
	// pools first, so that a buffer taken from them is counted.
	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := readTestPostingsList(t, p)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	got.Close()
	// The list takes 4 bytes per ref: allow a quarter of that.
	allocated := after.TotalAlloc - before.TotalAlloc
	require.Less(t, allocated, uint64(n), "checking a list of %d refs allocated %d bytes", n, allocated)

	// Empty the buffer pools again, so that a buffer taken from them shows up
	// in the heap.
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)
	open := make([]Postings, lists)
	for i := range open {
		open[i], err = readTestPostingsList(t, p)
		require.NoError(t, err)
		require.True(t, open[i].Next())
	}
	runtime.ReadMemStats(&after)
	for _, it := range open {
		it.Close()
	}

	// The lists themselves take 4 bytes per ref: allow a quarter of that.
	held := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	require.Less(t, held, int64(lists*n), "%d lists of %d refs held %d bytes", lists, n, held)
}
