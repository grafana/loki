//go:build !amd64 || (purego && (!goexperiment.simd || go1.27))

package delta

import "math"

func encodeByteArrayLengths(lengths []int32, offsets []uint32) {
	for i := range lengths {
		lengths[i] = int32(offsets[i+1] - offsets[i])
	}
}

func decodeByteArrayLengths(offsets []uint32, lengths []int32) (uint32, int32, bool) {
	lastOffset := uint32(0)
	seen := uint32(0)

	for i, n := range lengths {
		if n < 0 {
			return lastOffset, n, false
		}
		offsets[i] = lastOffset
		lastOffset += uint32(n)
		seen |= lastOffset
	}

	offsets[len(lengths)] = lastOffset
	return lastOffset, 0, seen > math.MaxInt32
}
