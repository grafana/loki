package chunkenc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPagedVarintDecoders(t *testing.T) {
	for _, value := range []uint64{0, 1, 63, 64, 127, 128, 255, 16383, 16384, uint64(^uint(0) >> 1)} {
		t.Run(fmt.Sprintf("unsigned/%d", value), func(t *testing.T) {
			// Start after a prefix and leave a following value to catch incorrect
			// cursor movement across the single-byte/multi-byte boundary.
			wire := binary.AppendUvarint([]byte{42}, value)
			d := pcDecoder{b: append(wire, 7), pos: 1}
			require.Equal(t, int(value), d.u())
			require.NoError(t, d.err)
			require.Equal(t, len(wire), d.pos)
			require.Equal(t, 7, d.u())
			require.Equal(t, len(d.b), d.pos)
			require.NoError(t, d.err)
			require.Zero(t, d.u())
			require.Error(t, d.err)
		})
	}
	for _, value := range []int64{math.MinInt64, -8193, -8192, -65, -64, -1, 0, 1, 63, 64, 8191, 8192, math.MaxInt64} {
		t.Run(fmt.Sprintf("signed/%d", value), func(t *testing.T) {
			wire := binary.AppendVarint([]byte{42}, value)
			d := pcDecoder{b: append(wire, 2), pos: 1}
			require.Equal(t, value, d.v())
			require.NoError(t, d.err)
			require.Equal(t, len(wire), d.pos)
			require.EqualValues(t, 1, d.v())
			require.Equal(t, len(d.b), d.pos)
			require.NoError(t, d.err)
			require.Zero(t, d.v())
			require.Error(t, d.err)
		})
	}
}

// Check arbitrary encodings against encoding/binary, including truncated,
// overflowing and noncanonical varints. Readers must retain acceptance of old
// valid encodings and reject malformed inputs on both fast and slow paths.
func FuzzPagedVarintDecoders(f *testing.F) {
	for _, seed := range [][]byte{{}, {0}, {1}, {127}, {128}, {128, 0}, {255, 1}, {255, 255, 255, 255, 255, 255, 255, 255, 255, 2}} {
		f.Add(seed)
	}
	f.Add(binary.AppendUvarint(nil, uint64(^uint(0)>>1)+1))
	f.Add(binary.AppendUvarint(nil, math.MaxUint64))
	f.Add(binary.AppendVarint(nil, math.MinInt64))
	f.Fuzz(func(t *testing.T, wire []byte) {
		u, un := binary.Uvarint(wire)
		d := pcDecoder{b: wire}
		got := d.u()
		if un <= 0 || u > uint64(^uint(0)>>1) {
			require.Error(t, d.err)
			require.Zero(t, d.pos)
		} else {
			require.NoError(t, d.err)
			require.Equal(t, int(u), got)
			require.Equal(t, un, d.pos)
		}
		v, vn := binary.Varint(wire)
		d = pcDecoder{b: wire}
		gotSigned := d.v()
		if vn <= 0 {
			require.Error(t, d.err)
			require.Zero(t, d.pos)
		} else {
			require.NoError(t, d.err)
			require.Equal(t, v, gotSigned)
			require.Equal(t, vn, d.pos)
		}
	})
}

func TestPagedVarintErrorIsSticky(t *testing.T) {
	original := errors.New("previous decoder error")
	d := pcDecoder{b: []byte{1, 2}, err: original}
	require.Zero(t, d.u())
	require.Zero(t, d.v())
	require.Zero(t, d.pos)
	require.ErrorIs(t, d.err, original)
}
