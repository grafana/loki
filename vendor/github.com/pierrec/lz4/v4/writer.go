package lz4

import (
	"fmt"
	"io"

	"github.com/pierrec/lz4/v4/internal/lz4block"
	"github.com/pierrec/lz4/v4/internal/lz4errors"
	"github.com/pierrec/lz4/v4/internal/lz4stream"
)

var writerStates = []aState{
	noState:     newState,
	newState:    writeState,
	writeState:  closedState,
	closedState: newState,
	errorState:  newState,
}

// NewWriter returns a new LZ4 frame encoder.
func NewWriter(w io.Writer) *Writer {
	zw := &Writer{frame: lz4stream.NewFrame()}
	zw.state.init(writerStates)
	_ = zw.Apply(DefaultBlockSizeOption, DefaultChecksumOption, DefaultConcurrency, defaultOnBlockDone)
	zw.Reset(w)
	return zw
}

// Writer allows writing an LZ4 stream.
type Writer struct {
	state      _State
	src        io.Writer                 // destination writer
	level      lz4block.CompressionLevel // how hard to try
	num        int                       // concurrency level
	frame      *lz4stream.Frame          // frame being built
	data       []byte                    // pending data
	idx        int                       // size of pending data
	handler    func(int)
	legacy     bool
	dict       []byte
	compressor *lz4block.DictCompressor // with dict, without concurrency
	// With dict and concurrency, compressors keeps up to num Compressors
	// that have indexed dict, for the compressing goroutines.
	compressors chan *lz4block.DictCompressor
}

func (*Writer) private() {}

func (w *Writer) Apply(options ...Option) (err error) {
	defer w.state.check(&err)
	switch w.state.state {
	case newState:
	case errorState:
		return w.state.err
	default:
		return lz4errors.ErrOptionClosedOrError
	}
	w.Reset(w.src)
	for _, o := range options {
		if err = o(w); err != nil {
			return
		}
	}
	return
}

func (w *Writer) isNotConcurrent() bool {
	return w.num == 1
}

// init sets up the Writer when in newState. It does not change the Writer state.
func (w *Writer) init() error {
	if len(w.dict) > 0 {
		if w.isNotConcurrent() {
			if w.compressor == nil {
				w.compressor = new(lz4block.DictCompressor)
			}
		} else if cap(w.compressors) != w.num {
			w.compressors = make(chan *lz4block.DictCompressor, w.num)
		}
	}
	if !w.legacy && !w.frame.Descriptor.Flags.BlockSizeIndex().IsValid() {
		// Block8Mb is only valid in legacy frames, and LegacyOption may be
		// applied after BlockSizeOption.
		return fmt.Errorf("%w: %d is only valid for legacy frames", lz4errors.ErrOptionInvalidBlockSize, lz4block.Block8Mb)
	}
	if w.frame.Descriptor.Flags.DictID() && len(w.dict) == 0 {
		// Also catches LegacyOption, which excludes a dictionary.
		return errDictIDWithoutDict
	}
	w.frame.InitW(w.src, w.num, w.legacy)
	size := w.frame.BlockSizeIndex()
	w.data = size.Get()
	w.idx = 0
	return w.frame.Descriptor.Write(w.frame, w.src)
}

func (w *Writer) Write(buf []byte) (n int, err error) {
	if w.state.state == closedState {
		return 0, lz4errors.ErrWriterClosed
	}
	defer w.state.check(&err)
	switch w.state.state {
	case writeState:
	case errorState:
		return 0, w.state.err
	case newState:
		if err = w.init(); w.state.next(err) {
			return
		}
	default:
		return 0, w.state.fail()
	}

	zn := len(w.data)
	for len(buf) > 0 {
		if w.isNotConcurrent() && w.idx == 0 && len(buf) >= zn {
			// Avoid a copy as there is enough data for a block.
			if err = w.write(buf[:zn], false); err != nil {
				return
			}
			n += zn
			buf = buf[zn:]
			continue
		}
		// Accumulate the data to be compressed.
		m := copy(w.data[w.idx:], buf)
		n += m
		w.idx += m
		buf = buf[m:]

		if w.idx < len(w.data) {
			// Buffer not filled.
			return
		}

		// Buffer full.
		if err = w.write(w.data, true); err != nil {
			return
		}
		if !w.isNotConcurrent() {
			size := w.frame.BlockSizeIndex()
			w.data = size.Get()
		}
		w.idx = 0
	}
	return
}

func (w *Writer) write(data []byte, safe bool) error {
	if w.isNotConcurrent() {
		block := w.frame.Blocks.Block
		err := block.CompressWithDict(w.frame, data, w.level, w.compressor, w.dict).Write(w.frame, w.src)
		w.handler(len(block.Data))
		return err
	}
	c := make(chan *lz4stream.FrameDataBlock)
	w.frame.Blocks.Blocks <- c
	dict, compressors := w.dict, w.compressors
	go func(c chan *lz4stream.FrameDataBlock, data []byte, safe bool) {
		b := lz4stream.NewFrameDataBlock(w.frame)
		if len(dict) > 0 {
			// Every block refers to dict alone, so each goroutine can use
			// its own Compressor.
			var zc *lz4block.DictCompressor
			select {
			case zc = <-compressors:
			default:
				zc = new(lz4block.DictCompressor)
			}
			b.CompressWithDict(w.frame, data, w.level, zc, dict)
			select {
			case compressors <- zc:
			default:
			}
		} else {
			b.Compress(w.frame, data, w.level)
		}
		// Report the block before handing it over, so that Close, which waits
		// for every block to be written, returns after all the reports.
		w.handler(len(b.Data))
		c <- b
		<-c
		b.Close(w.frame)
		if safe {
			// safe to put it back as the last usage of it was FrameDataBlock.Write() called before c is closed
			lz4block.Put(data)
		}
	}(c, data, safe)

	return nil
}

// Flush any buffered data to the underlying writer immediately.
func (w *Writer) Flush() (err error) {
	switch w.state.state {
	case writeState:
	case closedState:
		return nil
	case errorState:
		return w.state.err
	case newState:
		if err = w.init(); w.state.next(err) {
			return
		}
	default:
		return w.state.fail()
	}
	defer w.state.check(&err)

	if w.idx > 0 {
		if err = w.write(w.data[:w.idx], true); err != nil {
			return err
		}
		if !w.isNotConcurrent() {
			size := w.frame.Descriptor.Flags.BlockSizeIndex()
			w.data = size.Get()
		}
		w.idx = 0
	}
	return nil
}

// Close closes the Writer, flushing any unwritten data to the underlying writer
// without closing it.
func (w *Writer) Close() error {
	if w.state.state == closedState {
		return nil
	}
	if err := w.Flush(); err != nil {
		return err
	}
	err := w.frame.CloseW(w.src, w.num)
	// It is now safe to free the buffer.
	lz4block.Put(w.data)
	w.data = nil
	w.state.next(err)
	return err
}

// Reset clears the state of the Writer w such that it is equivalent to its
// initial state from NewWriter, but instead writing to writer.
// Reset keeps the previous options unless overwritten by the supplied ones.
// No access to writer is performed.
//
// w.Close must be called before Reset or pending data may be dropped.
func (w *Writer) Reset(writer io.Writer) {
	lz4block.Put(w.data)
	w.data = nil
	w.frame.Reset(w.num)
	w.state.reset()
	w.src = writer
}

// ReadFrom reads from r until EOF or an error and compresses the data into the
// Writer destination. As with Write, data that does not fill a block stays
// buffered until the next Write, ReadFrom, Flush or Close.
func (w *Writer) ReadFrom(r io.Reader) (n int64, err error) {
	switch w.state.state {
	case writeState:
	case closedState:
		return 0, lz4errors.ErrWriterClosed
	case errorState:
		return 0, w.state.err
	case newState:
		if err = w.init(); w.state.next(err) {
			return
		}
	default:
		return 0, w.state.fail()
	}
	defer w.state.check(&err)

	size := w.frame.BlockSizeIndex()
	for {
		var rn int
		rn, err = readSourceBlock(r, w.data[w.idx:])
		n += int64(rn)
		w.idx += rn
		switch err {
		case nil:
		case io.EOF:
			return n, nil
		default:
			return
		}
		if err = w.write(w.data, true); err != nil {
			return
		}
		if !w.isNotConcurrent() {
			w.data = size.Get()
		}
		w.idx = 0
	}
}

// readSourceBlock fills dst without confusing a short final block with a source error.
func readSourceBlock(r io.Reader, dst []byte) (n int, err error) {
	for n < len(dst) {
		var rn int
		rn, err = r.Read(dst[n:])
		n += rn
		if err != nil {
			if err == io.EOF && n == len(dst) {
				// Emit a complete block even if its last read also reports EOF.
				err = nil
			}
			return n, err
		}
	}
	return n, nil
}
