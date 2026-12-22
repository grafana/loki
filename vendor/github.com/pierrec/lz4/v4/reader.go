package lz4

import (
	"bytes"
	"fmt"
	"io"

	"github.com/pierrec/lz4/v4/internal/lz4block"
	"github.com/pierrec/lz4/v4/internal/lz4errors"
	"github.com/pierrec/lz4/v4/internal/lz4stream"
)

var readerStates = []aState{
	noState:     newState,
	errorState:  newState,
	newState:    readState,
	readState:   closedState,
	closedState: newState,
}

// NewReader returns a new LZ4 frame decoder.
func NewReader(r io.Reader) *Reader {
	return newReader(r, false)
}

func newReader(r io.Reader, legacy bool) *Reader {
	zr := &Reader{frame: lz4stream.NewFrame()}
	zr.state.init(readerStates)
	_ = zr.Apply(DefaultConcurrency, defaultOnBlockDone)
	zr.Reset(r)
	return zr
}

// Reader allows reading an LZ4 stream.
type Reader struct {
	state      _State
	src        io.Reader        // source reader
	num        int              // concurrency level
	frame      *lz4stream.Frame // frame being read
	data       []byte           // block buffer allocated in non-concurrent mode
	reads      chan []byte      // pending data
	idx        int              // size of pending data
	handler    func(int)
	cum        uint32
	dict       []byte // what the next block can refer to; see slideWindow
	presetDict []byte
	dictID     uint32 // from DictionaryIDOption, or 0
}

func (*Reader) private() {}

func (r *Reader) Apply(options ...Option) (err error) {
	defer r.state.check(&err)
	switch r.state.state {
	case newState:
	case errorState:
		return r.state.err
	default:
		return lz4errors.ErrOptionClosedOrError
	}
	for _, o := range options {
		if err = o(r); err != nil {
			return
		}
	}
	return
}

// Size returns the size of the current frame's uncompressed data, if set in the stream.
func (r *Reader) Size() int {
	switch r.state.state {
	case readState, closedState:
		if r.frame.Descriptor.Flags.Size() {
			return int(r.frame.Descriptor.ContentSize)
		}
	}
	return 0
}

func (r *Reader) isNotConcurrent() bool {
	return r.num == 1
}

func (r *Reader) init() error {
	err := r.frame.ParseHeaders(r.src)
	if err != nil {
		return err
	}
	if fd := &r.frame.Descriptor; fd.Flags.DictID() {
		// Decoding without the right dictionary would produce garbage.
		if len(r.presetDict) == 0 {
			return fmt.Errorf("%w: dictionary ID %#x without a dictionary", lz4errors.ErrInvalidFrameDescriptor, fd.DictID)
		}
		if r.dictID != 0 && fd.DictID != r.dictID {
			return fmt.Errorf("%w: dictionary ID %#x; expected %#x", lz4errors.ErrInvalidFrameDescriptor, fd.DictID, r.dictID)
		}
	}
	if !r.frame.Descriptor.Flags.BlockIndependence() {
		// We can't decompress dependent blocks concurrently.
		// Instead of throwing an error to the user, silently drop concurrency
		r.num = 1
	}
	data, err := r.frame.InitR(r.src, r.num, r.presetDict)
	if err != nil {
		return err
	}
	r.reads = data
	r.idx = 0
	size := r.frame.BlockSizeIndex()
	r.data = size.Get()
	r.cum = 0
	return nil
}

func (r *Reader) Read(buf []byte) (n int, err error) {
	switch r.state.state {
	case readState:
	case closedState:
		return 0, io.EOF
	case errorState:
		return 0, r.state.err
	case newState:
		// First initialization.
		if err = r.init(); r.state.next(err) {
			return
		}
	default:
		return 0, r.state.fail()
	}
	defer r.state.check(&err)
	for len(buf) > 0 {
		var bn int
		if r.idx == 0 {
		read:
			if r.isNotConcurrent() {
				bn, err = r.read(buf)
			} else {
				lz4block.Put(r.data)
				var ok bool
				r.data, ok = <-r.reads
				if !ok {
					// The read loop has exited: something went wrong or we are done.
					// An empty block is not a signal, as it may precede an error.
					err = r.frame.Blocks.ErrorR()
				}
			}
			switch err {
			case nil:
			case lz4errors.ErrEndOfStream:

				// Read Checksum.
				err = r.frame.CloseR(r.src)
				if err != nil {
					return
				}

				// Check for a new stream, keeping its magic number if a
				// legacy frame read it.
				next := r.frame.Next
				r.Reset(r.src)
				r.frame.Next = next
				if err = r.init(); r.state.next(err) {
					return
				}

				goto read
			case io.EOF:
				if er := r.frame.CloseR(r.src); er != nil {
					err = er
				}
				lz4block.Put(r.data)
				r.data = nil
				// reset frame to release the buffer held by Block
				r.frame.Reset(r.num)
				return
			default:
				return
			}
		}
		if bn == 0 {
			// Fill buf with buffered data.
			bn = copy(buf, r.data[r.idx:])
			r.idx += bn
			if r.idx == len(r.data) {
				// All data read, get ready for the next Read.
				r.idx = 0
			}
		}
		buf = buf[bn:]
		n += bn
		r.handler(bn)
	}
	return
}

// read uncompresses the next block as follows:
//   - if buf has enough room, the block is uncompressed into it directly
//     and the length of used space is returned
//   - else, the uncompressed data is stored in r.data and 0 is returned
func (r *Reader) read(buf []byte) (int, error) {
	block := r.frame.Blocks.Block
	_, err := block.Read(r.frame, r.src, r.cum)
	if err != nil {
		return 0, err
	}
	var direct bool
	dst := r.data[:cap(r.data)]
	if len(buf) >= len(dst) {
		// Decompress directly into buf.
		// trim r.data as it is not needed now
		r.data = r.data[:0]
		direct = true
		// No more than a block, so that a block that decompresses to
		// more than the frame's block size is rejected as it is otherwise.
		dst = buf[:len(dst)]
	}
	dst, err = block.Uncompress(r.frame, dst, r.dict, true)
	if err != nil {
		return 0, err
	}
	if !r.frame.Descriptor.Flags.BlockIndependence() {
		r.dict = slideWindow(r.dict, dst)
	}
	r.cum += uint32(len(dst))
	if direct {
		r.data = r.data[:0]
		return len(dst), nil
	}
	r.data = dst
	return 0, nil
}

// winSize is how far back a match can reach, so how much of the output a
// linked block can refer to.
const winSize = 64 << 10

// slideWindow appends block to window, keeping at least its last winSize
// bytes. It moves them to the front once window holds 2*winSize, so that
// window stops growing and a block copies at most winSize bytes.
func slideWindow(window, block []byte) []byte {
	if len(block) >= winSize {
		return append(window[:0], block[len(block)-winSize:]...)
	}
	if len(window)+len(block) > 2*winSize {
		keep := winSize - len(block)
		window = window[:copy(window, window[len(window)-keep:])]
	}
	return append(window, block...)
}

// Reset clears the state of the Reader r such that it is equivalent to its
// initial state from NewReader, but instead reading from reader.
// No access to reader is performed.
// With concurrency, Reset waits for a read of the previous source that is in
// progress to return; the previous source is then no longer used.
func (r *Reader) Reset(reader io.Reader) {
	lz4block.Put(r.data)
	r.data = nil
	r.frame.Reset(r.num)
	r.state.reset()
	r.src = reader
	r.reads = nil
	r.resetDict()
}

// resetDict starts the window as a copy of the preset dictionary: reading
// linked blocks overwrites r.dict, and reuses its buffer.
func (r *Reader) resetDict() {
	r.dict = append(r.dict[:0], r.presetDict...)
}

// WriteTo efficiently uncompresses the data from the Reader underlying source to w.
func (r *Reader) WriteTo(w io.Writer) (n int64, err error) {
	switch r.state.state {
	case readState:
	case closedState, errorState:
		return 0, r.state.err
	case newState:
		if err = r.init(); r.state.next(err) {
			if err == io.EOF {
				// An empty source is an empty stream; WriteTo reports
				// success rather than io.EOF.
				err = nil
			}
			return
		}
	default:
		return 0, r.state.fail()
	}
	defer r.state.nextd(&err)
	defer func() {
		if err != nil {
			// Don't leave a concurrent read-ahead using the source, as
			// after a failed write to w.
			r.frame.Blocks.StopR()
		}
	}()

	if r.idx > 0 {
		// A previous Read left part of the current block unconsumed.
		var bn int
		bn, err = lz4stream.WriteAll(w, r.data[r.idx:])
		n += int64(bn)
		r.idx = 0
		if err != nil {
			return
		}
		r.handler(bn)
	}

	for {
		var bn int
		var dst []byte
	read:
		if r.isNotConcurrent() {
			// Uncompress into r.data, which init sizes for every frame.
			_, err = r.read(nil)
			dst = r.data
			bn = len(dst)
		} else {
			var ok bool
			dst, ok = <-r.reads
			bn = len(dst)
			if !ok {
				// The read loop has exited: something went wrong or we are done.
				err = r.frame.Blocks.ErrorR()
			}
		}
		switch err {
		case nil:
		case lz4errors.ErrEndOfStream:
			// Read Checksum.
			err = r.frame.CloseR(r.src)
			if err != nil {
				return
			}
			// Check for a new stream, as in Read.
			next := r.frame.Next
			r.Reset(r.src)
			r.frame.Next = next
			if err = r.init(); r.state.next(err) {
				if err == io.EOF {
					err = nil
				}
				return
			}
			goto read
		case io.EOF:
			err = r.frame.CloseR(r.src)
			return
		default:
			return
		}
		r.handler(bn)
		bn, err = lz4stream.WriteAll(w, dst)
		if !r.isNotConcurrent() {
			lz4block.Put(dst)
		}
		n += int64(bn)
		if err != nil {
			return
		}
	}
}

// ValidFrameHeader returns a bool indicating if the given bytes slice matches a LZ4 header.
func ValidFrameHeader(in []byte) (bool, error) {
	f := lz4stream.NewFrame()
	err := f.ParseHeaders(bytes.NewReader(in))
	if err == nil {
		return true, nil
	}
	if err == lz4errors.ErrInvalidFrame {
		return false, nil
	}
	return false, err
}
