// Package decodelimit bounds codec decompression without adding public API.
//
// Stream codecs share the limited reader loop here. Each built-in codec
// registers an unexported decodeLimit method so page and bloom-filter readers
// can stop decompression at a declared size. Codecs that do not register keep
// the grow-on-demand Decode path and are rejected afterwards if the result is
// too large.
package decodelimit

import (
	"bytes"
	"fmt"
	"io"

	"github.com/parquet-go/parquet-go/compress"
	"github.com/parquet-go/parquet-go/internal/memory"
)

// Decoder pools stream readers the same way compress.Decompressor does.
type Decoder struct {
	readers memory.Pool[reader]
}

type reader struct {
	input  bytes.Reader
	reader compress.Reader
	probe  [1]byte
}

// Decode writes the uncompressed version of src to dst and returns it.
func (d *Decoder) Decode(dst, src []byte, newReader func(io.Reader) (compress.Reader, error)) ([]byte, error) {
	r, err := d.acquire(src, newReader)
	if err != nil {
		return dst, err
	}
	defer d.release(r)

	if cap(dst) == 0 {
		dst = make([]byte, 0, 2*len(src))
	} else {
		dst = dst[:0]
	}

	for {
		n, err := r.reader.Read(dst[len(dst):cap(dst)])
		dst = dst[:len(dst)+n]

		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return dst, err
		}

		if len(dst) == cap(dst) {
			tmp := make([]byte, len(dst), 2*len(dst))
			copy(tmp, dst)
			dst = tmp
		}
	}
}

// DecodeLimit decompresses src into dst and rejects output larger than
// maxDecodedSize. A negative maxDecodedSize leaves Decode's grow-on-demand
// behavior unchanged.
func (d *Decoder) DecodeLimit(dst, src []byte, maxDecodedSize int, newReader func(io.Reader) (compress.Reader, error)) ([]byte, error) {
	if maxDecodedSize < 0 {
		return d.Decode(dst, src, newReader)
	}

	r, err := d.acquire(src, newReader)
	if err != nil {
		return dst, err
	}
	defer d.release(r)

	if cap(dst) == 0 {
		guess := 2 * len(src)
		if guess > maxDecodedSize || guess < 0 {
			guess = maxDecodedSize
		}
		dst = make([]byte, 0, guess)
	} else {
		dst = dst[:0]
		if cap(dst) > maxDecodedSize {
			dst = dst[:0:maxDecodedSize]
		}
	}

	for {
		if len(dst) == maxDecodedSize {
			n, err := r.reader.Read(r.probe[:])
			if n > 0 {
				return dst, fmt.Errorf("decompressed size exceeds limit of %d bytes", maxDecodedSize)
			}
			if err != nil {
				if err == io.EOF {
					err = nil
				}
				return dst, err
			}
			continue
		}

		if len(dst) == cap(dst) {
			next := 2 * len(dst)
			if next <= len(dst) || next > maxDecodedSize {
				next = maxDecodedSize
			}
			tmp := make([]byte, len(dst), next)
			copy(tmp, dst)
			dst = tmp
		}

		remain := maxDecodedSize - len(dst)
		space := dst[len(dst):cap(dst)]
		if len(space) > remain {
			space = space[:remain]
		}
		n, err := r.reader.Read(space)
		dst = dst[:len(dst)+n]

		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return dst, err
		}
	}
}

func (d *Decoder) acquire(src []byte, newReader func(io.Reader) (compress.Reader, error)) (*reader, error) {
	r := d.readers.Get(
		func() *reader { return new(reader) },
		func(*reader) {},
	)
	r.input.Reset(src)
	var err error
	if r.reader == nil {
		r.reader, err = newReader(&r.input)
	} else {
		err = r.reader.Reset(&r.input)
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

func (d *Decoder) release(r *reader) {
	r.input.Reset(nil)
	if err := r.reader.Reset(nil); err == nil {
		d.readers.Put(r)
	}
}
