package index

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"sort"
	"sync"

	"github.com/prometheus/prometheus/storage"

	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index/streamenc"
)

// postingsWindowBytes is the size of a windowedPostings window.
// Benchmarking has identified 16 KiB as a good trade-off - for smaller values, it's slower
// and costs more syscalls to read the same amount of data. For larger values, we stop
// getting significant throughput improvements, so any additional increase in the size of
// the buffer costs additional memory usage for minimal gain.
const postingsWindowBytes = 16 << 10

// postingsWindowRefs is the number of series refs a window holds.
const postingsWindowRefs = postingsWindowBytes / 4

var postingsWindowPool = sync.Pool{
	New: func() any {
		b := make([]byte, postingsWindowBytes)
		return &b
	},
}

// windowedPostings iterates a postings list on disk through a fixed-size
// window, in order to bound the amount of memory held.
//
// The list's refs are length contiguous 4-byte big-endian values, followed by
// the CRC32 of the count and the refs.
// The window is refilled with positioned reads. As in FileReader, but counting
// refs rather than bytes, buf[0:4*n] holds the refs [off-r, off-r+n).
//
// The CRC32 isn't checked while iterating: each postings list's CRC32 is checked
// before the first time a windowedPostings is created for it.
type windowedPostings struct {
	file   *os.File // the factory's file handle, held until closed
	closer func()   // releases file
	base   int64    // absolute file offset of the first ref
	length int      // number of refs in the list

	bufRef *[]byte
	buf    []byte // the window, or nil once closed
	r      int    // read cursor within buf, in refs
	n      int    // number of refs in buf
	off    int    // read cursor within the list, in refs
	cur    uint32
	err    error
}

func newWindowedPostings(factory *streamenc.FileDecbufFactory, base int64, length int) (*windowedPostings, error) {
	file, closer, err := factory.AcquireFile()
	if err != nil {
		return nil, err
	}
	bufRef := postingsWindowPool.Get().(*[]byte)
	return &windowedPostings{
		file:   file,
		closer: closer,
		base:   base,
		length: length,
		bufRef: bufRef,
		buf:    *bufRef,
	}, nil
}

// verify reads the whole list through the window and checks its CRC32.
// It must be called before iterating, and leaves the window empty.
func (it *windowedPostings) verify() error {
	var count [4]byte
	binary.BigEndian.PutUint32(count[:], uint32(it.length))
	crc := crc32.Update(0, castagnoliTable, count[:])
	for k := 0; k < it.length; k += postingsWindowRefs {
		n := min(postingsWindowRefs, it.length-k)
		size := 4 * n
		// Read the CRC that follows the refs with the last of them, if it fits.
		withCRC := k+n == it.length && size+crc32.Size <= len(it.buf)
		if withCRC {
			size += crc32.Size
		}
		if err := it.readAt(it.buf[:size], k); err != nil {
			return err
		}
		crc = crc32.Update(crc, castagnoliTable, it.buf[:4*n])
		if withCRC {
			return it.checkCRC(crc, it.buf[4*n:size])
		}
	}
	var want [crc32.Size]byte
	if err := it.readAt(want[:], it.length); err != nil {
		return err
	}
	return it.checkCRC(crc, want[:])
}

func (it *windowedPostings) checkCRC(crc uint32, want []byte) error {
	if crc != binary.BigEndian.Uint32(want) {
		return fmt.Errorf("postings list at %d: %w", it.base-8, streamenc.ErrInvalidChecksum)
	}
	return nil
}

// readAt fills b from the file, starting at ref k.
func (it *windowedPostings) readAt(b []byte, k int) error {
	read, err := it.file.ReadAt(b, it.base+4*int64(k))
	if read < len(b) {
		if err == nil || errors.Is(err, io.EOF) {
			err = fmt.Errorf("postings list at %d: %w", it.base-8, streamenc.ErrInvalidSize)
		}
		return err
	}
	return nil
}

// windowStart returns the index in the list of the window's first ref.
func (it *windowedPostings) windowStart() int { return it.off - it.r }

// ref returns the list's k-th ref, which must be in the window.
func (it *windowedPostings) ref(k int) uint32 {
	return binary.BigEndian.Uint32(it.buf[4*(k-it.windowStart()):])
}

// load fills the window with the refs from k on, and moves the cursor to k.
func (it *windowedPostings) load(k int) bool {
	n := min(postingsWindowRefs, it.length-k)
	if err := it.readAt(it.buf[:4*n], k); err != nil {
		it.err = err
		it.Close()
		return false
	}
	it.off, it.r, it.n = k, 0, n
	return true
}

// moveTo moves the cursor to just after the list's k-th ref, which must be in
// the window, and makes it the current ref.
func (it *windowedPostings) moveTo(k int) {
	it.cur = it.ref(k)
	it.r = k - it.windowStart() + 1
	it.off = k + 1
}

func (it *windowedPostings) At() storage.SeriesRef { return storage.SeriesRef(it.cur) }

func (it *windowedPostings) Err() error { return it.err }

func (it *windowedPostings) Next() bool {
	if it.buf == nil {
		return false
	}
	if it.r == it.n {
		if it.off == it.length {
			it.Close()
			return false
		}
		if !it.load(it.off) {
			return false
		}
	}
	it.cur = binary.BigEndian.Uint32(it.buf[4*it.r:])
	it.r++
	it.off++
	return true
}

// Seek advances to the first ref at or after x.
//
// It looks in the current window first, then gallops forward a window at a
// time, doubling the distance at each step, and finally bisects.
// Every probe loads a whole window, which costs about the same as reading a
// single ref, and may land on the target.
func (it *windowedPostings) Seek(x storage.SeriesRef) bool {
	// The buffer is released once the list is exhausted, closed or failed.
	if it.buf == nil {
		return false
	}
	// off is 0 until the first ref is read, and cur isn't in the list then.
	if it.off > 0 && storage.SeriesRef(it.cur) >= x {
		return true
	}
	// Refs are uint32 on disk, so no ref can be at or above a larger target.
	if x > math.MaxUint32 {
		it.Close()
		return false
	}
	target := uint32(x)

	// lo is the first ref not known to be below the target, and hi the first
	// one known to be at or above it.
	lo, hi := it.off, it.length
	if it.r < it.n {
		end := it.windowStart() + it.n
		if it.ref(end-1) >= target {
			return it.seekInWindow(lo, target)
		}
		lo = end
	}

	step := 0
	galloping := true
	for lo < hi {
		p := lo + (hi-lo)/2
		if hi-lo <= postingsWindowRefs {
			p = lo
		} else if galloping {
			p = lo + step
			if p >= hi {
				galloping = false
				continue
			}
		}
		if !it.load(p) {
			return false
		}
		if it.ref(p) >= target {
			hi = p
			galloping = false
			continue
		}
		if it.ref(p+it.n-1) >= target {
			return it.seekInWindow(p, target)
		}
		lo = p + it.n
		step = max(2*step, postingsWindowRefs)
	}

	if lo == it.length {
		it.Close()
		return false
	}
	if start := it.windowStart(); lo < start || lo >= start+it.n {
		if !it.load(lo) {
			return false
		}
	}
	it.moveTo(lo)
	return true
}

// seekInWindow moves to the first ref at or above target, among the window's
// refs from k on.
// The window's last ref must be at or above target.
func (it *windowedPostings) seekInWindow(k int, target uint32) bool {
	end := it.windowStart() + it.n
	it.moveTo(k + sort.Search(end-k, func(j int) bool { return it.ref(k+j) >= target }))
	return true
}

// Close returns the window to the pool and releases the file handle.
// It is called once the list is exhausted or fails, and can be called again.
func (it *windowedPostings) Close() {
	if it.buf == nil {
		return
	}
	it.buf = nil
	postingsWindowPool.Put(it.bufRef)
	it.bufRef = nil
	it.file = nil
	it.closer()
	it.closer = nil
}
