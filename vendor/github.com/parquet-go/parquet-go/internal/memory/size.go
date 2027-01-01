package memory

import (
	"errors"
	"math"
)

// ErrOverflow is returned when a buffer length, or the byte length of that
// many elements, does not fit in an int.
//
// On a 32-bit platform (n+1)*4 for a byte-array offset buffer overflows int
// once n reaches math.MaxInt/4. Multiplying first and slicing with the
// wrapped length panics.
var ErrOverflow = errors.New("buffer size overflows")

// AddSize returns a+b when both are non-negative and the sum fits in an int.
func AddSize(a, b int) (int, bool) {
	if a < 0 || b < 0 || a > math.MaxInt-b {
		return 0, false
	}
	return a + b, true
}

// MulSize returns n*elemSize when n is non-negative, elemSize is positive,
// and the product fits in an int. A count of zero occupies zero bytes.
func MulSize(n, elemSize int) (int, bool) {
	if n < 0 || elemSize <= 0 {
		return 0, false
	}
	if n == 0 {
		return 0, true
	}
	if n > math.MaxInt/elemSize {
		return 0, false
	}
	return n * elemSize, true
}
