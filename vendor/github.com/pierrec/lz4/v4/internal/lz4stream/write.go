package lz4stream

import (
	"errors"
	"io"
)

// errInvalidWrite reports a Write that returned an impossible byte count.
var errInvalidWrite = errors.New("invalid write result")

// WriteAll writes p to dst and returns the number of bytes dst accepted. It
// reports io.ErrShortWrite when dst accepts fewer bytes than p without
// returning an error, and counts no bytes when dst reports an impossible
// count, as io.Copy does.
func WriteAll(dst io.Writer, p []byte) (int, error) {
	n, err := dst.Write(p)
	if n < 0 || n > len(p) {
		if err == nil {
			err = errInvalidWrite
		}
		return 0, err
	}
	if err == nil && n < len(p) {
		return n, io.ErrShortWrite
	}
	return n, err
}
