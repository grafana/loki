// SPDX-License-Identifier: AGPL-3.0-only
// Provenance-includes-location: https://github.com/grafana/mimir/blob/main/pkg/storage/indexheader/encoding/file_factory.go
// Provenance-includes-license: AGPL-3.0-only
// Provenance-includes-copyright: The Grafana Mimir Authors.

package streamenc

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sync"
	"sync/atomic"

	"github.com/pkg/errors"
)

var ErrFileDecbufFactoryClosed = errors.New("file decbuf factory is closed")

const fileDecbufFactoryClosedFlag = int64(1) << 62

// FileDecbufFactory creates Decbufs for an index file on local disk.
// All Decbufs read through one file handle with positioned reads.
type FileDecbufFactory struct {
	file *os.File
	// fileSize is the size of the file at path in bytes, cached here
	// to avoid repeated stat calls.
	// Index files are immutable once written, so this cannot go stale.
	fileSize int64

	// refs is the number of open Decbufs, with fileDecbufFactoryClosedFlag
	// set once Close is called.
	refs      atomic.Int64
	closeOnce sync.Once
	closeErr  error
	releaseFn func()
}

func NewFileDecbufFactory(path string) (*FileDecbufFactory, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.Wrap(err, "open file for decbuf factory")
	}

	stat, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, errors.Wrap(err, "stat file for decbuf factory")
	}

	df := &FileDecbufFactory{
		file:     f,
		fileSize: stat.Size(),
	}
	// Bind once: passing df.release to each FileReader would allocate a new
	// func value per Decbuf.
	df.releaseFn = df.release
	return df, nil
}

func (df *FileDecbufFactory) FileSize() int64 {
	return df.fileSize
}

func (df *FileDecbufFactory) acquire() error {
	if df.refs.Add(1)&fileDecbufFactoryClosedFlag != 0 {
		df.release()
		return ErrFileDecbufFactoryClosed
	}
	return nil
}

func (df *FileDecbufFactory) release() {
	if df.refs.Add(-1) == fileDecbufFactoryClosedFlag {
		df.closeFile()
	}
}

func (df *FileDecbufFactory) closeFile() {
	df.closeOnce.Do(func() {
		df.closeErr = df.file.Close()
	})
}

func (df *FileDecbufFactory) NewDecbufAtChecked(_ context.Context, offset int, table *crc32.Table) Decbuf {
	if err := df.acquire(); err != nil {
		return Decbuf{E: err}
	}

	// TODO: A particular index-header only has symbols and posting offsets. We should only need to read
	//  the length of each of those a single time per index-header (DecbufFactory). Should the factory
	//  cache the length? Should the table of contents be passed to the factory?
	var lenBuf [numLenBytes]byte
	n, err := df.file.ReadAt(lenBuf[:], int64(offset))
	if n != numLenBytes {
		df.release()
		if err == nil || errors.Is(err, io.EOF) {
			err = errors.Wrapf(ErrInvalidSize, "insufficient bytes read for size (got %d, wanted %d)", n, numLenBytes)
		}
		return Decbuf{E: err}
	}

	contentLength := int(binary.BigEndian.Uint32(lenBuf[:]))
	r, err := newFileReader(df.file, offset, numLenBytes+contentLength+crc32.Size, df.releaseFn)
	if err != nil {
		df.release()
		return Decbuf{E: errors.Wrap(err, "create file reader")}
	}

	d := Decbuf{r: r}

	if d.ResetAt(numLenBytes); d.Err() != nil {
		return d
	}

	if table != nil {
		if d.CheckCrc32(table); d.Err() != nil {
			return d
		}

		// reset to the beginning of the content after reading it all for the CRC.
		d.ResetAt(numLenBytes)
	}

	return d
}

func (df *FileDecbufFactory) NewDecbufAtUnchecked(ctx context.Context, offset int) Decbuf {
	return df.NewDecbufAtChecked(ctx, offset, nil)
}

func (df *FileDecbufFactory) NewDecbufInSection(_ context.Context, _, _, _ int) Decbuf {
	return Decbuf{E: fmt.Errorf("NewDecbufInSection not implemented for FileDecbufFactory")}
}

func (df *FileDecbufFactory) NewRawDecbuf(_ context.Context) Decbuf {
	if err := df.acquire(); err != nil {
		return Decbuf{E: err}
	}

	r, err := newFileReader(df.file, 0, int(df.fileSize), df.releaseFn)
	if err != nil {
		df.release()
		return Decbuf{E: errors.Wrap(err, "create file reader")}
	}

	return Decbuf{r: r}
}

// AcquireFile returns the factory's file handle, for callers that read it
// directly with positioned reads rather than through a Decbuf.
// The caller must not close the file handle, and must call the returned
// release func once it is done with it.
func (df *FileDecbufFactory) AcquireFile() (*os.File, func(), error) {
	if err := df.acquire(); err != nil {
		return nil, nil, err
	}
	return df.file, df.releaseFn, nil
}

// Close prevents new Decbufs from being created. The file handle is closed
// immediately if no Decbufs (or AcquireFile handles) are open, or otherwise
// when the last one is closed.
func (df *FileDecbufFactory) Close() error {
	if df.refs.Or(fileDecbufFactoryClosedFlag) == 0 {
		df.closeFile()
		return df.closeErr
	}
	return nil
}
