package memory_test

import (
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/memory"
)

func TestBitmap_Append(t *testing.T) {
	var bmap memory.Bitmap

	require.Equal(t, 0, bmap.Len(), "empty bitmaps should have no length")
	require.Equal(t, 0, bmap.Cap(), "empty bitmaps should have no capacity")

	// Add 20 elements of varying values to bmap; using 20 will ensure that we
	// hit [memory.Bitmap.Grow], and writes beyond word boundaries.
	for i := range 20 {
		bmap.Append(i%2 == 0)
		require.Equal(t, i+1, bmap.Len(), "length should match number of appends")
		require.GreaterOrEqual(t, bmap.Cap(), bmap.Len(), "capacity should always be greater or equal to length")
	}

	// Read back all the values and make sure they're still correct.
	for i := range 20 {
		expect := i%2 == 0
		require.Equal(t, expect, bmap.Get(i))
	}
}

func TestBitmap_AppendCount(t *testing.T) {
	var bmap memory.Bitmap
	bmap.AppendCount(false, 3)
	bmap.AppendCount(true, 5)

	expect := []bool{false, false, false, true, true, true, true, true}
	for i := range expect {
		require.Equal(t, expect[i], bmap.Get(i), "unexpected value at index %d", i)
	}
}

func TestBitmap_AppendBitmap(t *testing.T) {
	t.Run("empty destination", func(t *testing.T) {
		var src, dst memory.Bitmap

		src.AppendValues(false, true, false, false)
		dst.AppendBitmap(src)

		expect := []bool{false, true, false, false}
		for i := range expect {
			require.Equal(t, expect[i], dst.Get(i), "unexpected value at index %d", i)
		}
	})

	t.Run("two non-empty bitmaps", func(t *testing.T) {
		var src, dst memory.Bitmap

		dst.AppendValues(false, true, false, false)
		src.AppendValues(true, true, false, true, true)
		dst.AppendBitmap(src)

		expect := []bool{false, true, false, false, true, true, false, true, true}
		for i := range expect {
			require.Equal(t, expect[i], dst.Get(i), "unexpected value at index %d", i)
		}
	})
}

func TestBitmap_Set(t *testing.T) {
	var bmap memory.Bitmap
	bmap.Resize(16) // Make room for at least 10 elements.

	bmap.Set(6, true)
	bmap.Set(8, true)
	bmap.Set(9, false)
	bmap.Set(13, true) // Set bit in another word boundary

	require.True(t, bmap.Get(6), "bit 6 should be true")
	require.True(t, bmap.Get(8), "bit 8 should be true")
	require.False(t, bmap.Get(9), "bit 9 should be false")
	require.True(t, bmap.Get(13), "bit 13 should be true")

	// Verify other bits remain false
	for i := range bmap.Len() {
		// Ignore bits we explicitly set.
		if i == 6 || i == 8 || i == 9 || i == 13 {
			continue
		}
		require.False(t, bmap.Get(i), "bit %d should be false", i)
	}
}

func TestBitmap_SetRange(t *testing.T) {
	bmap := memory.NewBitmap(nil, 64)
	bmap.Resize(64)
	bmap.SetRange(0, 5, true)
	bmap.SetRange(7, 10, true)

	for i := range bmap.Len() {
		value := bmap.Get(i)

		switch {
		case i >= 0 && i < 5:
			require.True(t, value, "bit %d should be true", i)
		case i >= 7 && i < 10:
			require.True(t, value, "bit %d should be true", i)
		default:
			require.False(t, value, "bit %d should be false", i)
		}
	}
}

func TestBitmap_IterValue_true(t *testing.T) {
	bmap := memory.NewBitmap(nil, 128)
	bmap.Resize(128) // 16 words, 8 bits each

	bitsToSet := []int{1, 3, 5, 65, 70, 127}
	for _, bit := range bitsToSet {
		bmap.Set(bit, true)
	}

	var indices []int
	for index := range bmap.IterValues(true) {
		indices = append(indices, index)
	}

	expected := []int{1, 3, 5, 65, 70, 127}
	require.Equal(t, expected, indices)
}

func TestBitmap_IterValue_false(t *testing.T) {
	bmap := memory.NewBitmap(nil, 128)
	bmap.Resize(128) // 16 words, 8 bits each

	// Set all bits first
	bmap.SetRange(0, 128, true)

	bitsToClear := []int{0, 2, 4, 64, 69, 126}
	for _, bit := range bitsToClear {
		bmap.Set(bit, false)
	}

	var indices []int
	for index := range bmap.IterValues(false) {
		indices = append(indices, index)
	}

	expected := []int{0, 2, 4, 64, 69, 126}
	require.Equal(t, expected, indices)
}

func TestBitmap_BytesSize(t *testing.T) {
	t.Run("returns zero for an empty bitmap", func(t *testing.T) {
		var bmap memory.Bitmap

		require.Equal(t, 0, bmap.BytesSize())
	})

	t.Run("returns the size of the data of a bitmap that wraps a byte slice", func(t *testing.T) {
		bmap := memory.BitmapFrom(make([]uint8, 5), 40, 0)

		require.Equal(t, 5, bmap.BytesSize())
	})

	t.Run("counts the capacity of the bitmap, not its length", func(t *testing.T) {
		bmap := memory.NewBitmap(nil, 1000)
		data, _ := bmap.Bytes()

		require.Zero(t, bmap.Len())
		require.GreaterOrEqual(t, bmap.BytesSize(), 125, "1000 bits need 125 bytes")
		require.Equal(t, len(data), bmap.BytesSize())
	})

	t.Run("counts only the bytes that a slice covers", func(t *testing.T) {
		bmap := memory.NewBitmap(nil, 1000)
		bmap.AppendCount(true, 1000)

		slice := bmap.Slice(10, 20)

		require.Equal(t, 2, slice.BytesSize(), "the bits 10 to 19 are in the bytes 1 and 2")
		require.Greater(t, bmap.BytesSize(), slice.BytesSize())
	})
}

func TestBitmap_Slice(t *testing.T) {
	t.Run("Get", func(t *testing.T) {
		var bmap memory.Bitmap
		bmap.AppendValues(false, false, false, true, true, false, true, true, false, false, true, true, false, false, false, false)

		slice := bmap.Slice(3, 11)
		require.Equal(t, 8, slice.Len(), "slice length should be 8")

		for i := range slice.Len() {
			require.Equal(t, bmap.Get(i+3), slice.Get(i), "unexpected value at index %d", i)
		}
	})

	t.Run("Set", func(t *testing.T) {
		var bmap memory.Bitmap
		bmap.AppendCount(false, 20)
		bmap.Set(5, true)
		bmap.Set(8, true)
		bmap.Set(12, true)

		off := 3
		slice := bmap.Slice(off, 15)

		// Modify the slice
		slice.Set(4, true)
		require.True(t, slice.Get(4), "set should update bitmap")
		require.Equal(t, bmap.Get(off+4), slice.Get(4), "updating slice should update original bitmap")
	})

	t.Run("SetRange", func(t *testing.T) {
		var bmap memory.Bitmap
		bmap.AppendCount(false, 24)

		slice := bmap.Slice(3, 19)
		slice.SetRange(2, 8, true)

		for i := range slice.Len() {
			if i >= 2 && i < 8 {
				require.True(t, slice.Get(i), "slice bit %d should be true", i)
			} else {
				require.False(t, slice.Get(i), "slice bit %d should be false", i)
			}
		}

		// Ensure consistency with unsliced bitmap
		for i := range slice.Len() {
			require.Equal(t, bmap.Get(i+3), slice.Get(i), "unexpected value at index %d", i)
		}
	})

	t.Run("SetCount", func(t *testing.T) {
		var bmap memory.Bitmap
		bmap.AppendCount(false, 24)
		bmap.SetRange(5, 15, true)

		slice := bmap.Slice(3, 19)

		var (
			count      = slice.SetCount()
			clearCount = slice.ClearCount()
		)

		require.Equal(t, 10, count, "slice should have 10 set bits")
		require.Equal(t, 6, clearCount, "slice should have 6 clear bits")
	})

	t.Run("IterValues/value=true", func(t *testing.T) {
		var bmap memory.Bitmap
		bmap.AppendCount(false, 24)
		bmap.Set(5, true)
		bmap.Set(8, true)
		bmap.Set(12, true)
		bmap.Set(15, true)

		off := 3
		slice := bmap.Slice(off, bmap.Len())

		var indices []int
		for index := range slice.IterValues(true) {
			indices = append(indices, off+index)
		}

		expected := []int{5, 8, 12, 15} // These are all adjusted for off for easier reading
		require.Equal(t, expected, indices)
	})

	t.Run("IterValues/value=false", func(t *testing.T) {
		var bmap memory.Bitmap
		bmap.AppendCount(true, 24)
		bmap.Set(5, false)
		bmap.Set(8, false)
		bmap.Set(12, false)
		bmap.Set(15, false)

		off := 3
		slice := bmap.Slice(off, bmap.Len())

		var indices []int
		for index := range slice.IterValues(false) {
			indices = append(indices, off+index)
		}

		expected := []int{5, 8, 12, 15} // These are all adjusted for off for easier reading
		require.Equal(t, expected, indices)
	})

	t.Run("AppendBitmap", func(t *testing.T) {
		var bmap memory.Bitmap
		bmap.AppendValues(false, false, false, true, true, false, true, true, false, false, true, true, false, false, false, false)

		off := 3
		slice := bmap.Slice(off, bmap.Len())

		var dst memory.Bitmap
		dst.AppendBitmap(*slice)

		require.Equal(t, bmap.Len()-off, dst.Len(), "mismatch in lengths")

		// Verify the appended values match the slice
		for i := range dst.Len() {
			require.Equal(t, slice.Get(i), dst.Get(i), "bit %d should match", i)
		}
	})

	t.Run("Sub-slice", func(t *testing.T) {
		var bmap memory.Bitmap
		bmap.AppendCount(false, 32)
		bmap.Set(7, true)
		bmap.Set(12, true)
		bmap.Set(18, true)

		slice1 := bmap.Slice(3, 23)
		slice2 := slice1.Slice(2, 14)

		totalOff := 3 + 2
		require.True(t, slice2.Get(7-totalOff))
		require.True(t, slice2.Get(12-totalOff))
		require.False(t, slice2.Get(15-totalOff))
	})

	t.Run("ByteAligned", func(t *testing.T) {
		// Regression test: Slice where the end is exactly byte-aligned should
		// not panic. The old formula (off+j)/8+1 would overshoot by 1 byte
		// when (off+j) is a multiple of 8, causing an out-of-bounds slice.
		var bmap memory.Bitmap
		n := 65536 // exactly 8192 bytes
		bmap.AppendCount(true, n)

		require.NotPanics(t, func() {
			slice := bmap.Slice(0, n)
			require.Equal(t, n, slice.Len())
		})

		// Also test a smaller byte-aligned boundary with an offset.
		bmap2 := memory.Bitmap{}
		bmap2.AppendCount(false, 24) // 3 bytes
		require.NotPanics(t, func() {
			slice := bmap2.Slice(0, 16) // end at byte 2, exactly aligned
			require.Equal(t, 16, slice.Len())
		})
	})

	t.Run("Clone", func(t *testing.T) {
		var bmap memory.Bitmap
		bmap.AppendValues(false, false, false, true, true, false, true, true, false, false, true, true, false, false, false, false)

		slice := bmap.Slice(3, 11)
		cloned := slice.Clone(nil)

		require.Equal(t, slice.Len(), cloned.Len(), "cloned bitmap should have same length")

		// Verify all values match
		for i := range slice.Len() {
			require.Equal(t, slice.Get(i), cloned.Get(i), "bit %d should match", i)
		}

		// Flip index 2 in the clone, and make sure it doesn't affect the original slice.
		before := bmap.Get(2 + 3 /* slice offset */)
		require.Equal(t, before, slice.Get(2), "slice bit 2 should match original bmap")
		require.Equal(t, before, cloned.Get(2), "slice bit 2 should match original bmap")

		cloned.Set(2, !before)
		require.Equal(t, before, slice.Get(2), "original slice bit 2 should remain unchanged")
		require.Equal(t, !before, cloned.Get(2), "cloned bit 2 should be flipped")
	})
}

func TestBitmap_Or(t *testing.T) {
	t.Run("sets the bits that are set in the other bitmap", func(t *testing.T) {
		bmap := bitmapOf(true, false, false, true)

		bmap.Or(*bitmapOf(false, true, false, true))

		require.Equal(t, []bool{true, true, false, true}, bitsOf(bmap))
	})

	t.Run("grows to the length of a longer other bitmap and keeps its own bits", func(t *testing.T) {
		bmap := bitmapOf(true, false)

		bmap.Or(*bitmapOf(false, false, true, false, true))

		require.Equal(t, []bool{true, false, true, false, true}, bitsOf(bmap))
	})

	t.Run("keeps the bits beyond a shorter other bitmap", func(t *testing.T) {
		bmap := bitmapOf(false, false, true, false)

		bmap.Or(*bitmapOf(false, true))

		require.Equal(t, []bool{false, true, true, false}, bitsOf(bmap))
	})

	t.Run("copies the other bitmap into an empty bitmap", func(t *testing.T) {
		var bmap memory.Bitmap

		bmap.Or(*bitmapOf(true, false, true))

		require.Equal(t, []bool{true, false, true}, bitsOf(&bmap))
	})

	t.Run("changes nothing when the other bitmap is empty", func(t *testing.T) {
		bmap := bitmapOf(true, false)

		bmap.Or(memory.Bitmap{})

		require.Equal(t, []bool{true, false}, bitsOf(bmap))
	})

	t.Run("does not modify the other bitmap", func(t *testing.T) {
		bmap, other := bitmapOf(false, false, false), bitmapOf(true, false, true, true)

		bmap.Or(*other)

		require.Equal(t, []bool{true, false, true, true}, bitsOf(other))
	})

	t.Run("matches a bit by bit evaluation for random bitmaps with any length and offset", func(t *testing.T) {
		checkRandomBitmapOperation(t, func(bmap *memory.Bitmap, other memory.Bitmap) { bmap.Or(other) },
			func(i int, bit func(bits []bool, i int) bool, a, b []bool) bool { return bit(a, i) || bit(b, i) },
			func(a, b []bool) int { return max(len(a), len(b)) })
	})
}

func TestBitmap_And(t *testing.T) {
	t.Run("unsets the bits that are unset in the other bitmap", func(t *testing.T) {
		bmap := bitmapOf(true, true, false, true)

		bmap.And(*bitmapOf(true, false, false, true))

		require.Equal(t, []bool{true, false, false, true}, bitsOf(bmap))
	})

	t.Run("unsets the bits beyond a shorter other bitmap and keeps the length", func(t *testing.T) {
		bmap := bitmapOf(true, true, true, true, true)

		bmap.And(*bitmapOf(true, false))

		require.Equal(t, []bool{true, false, false, false, false}, bitsOf(bmap))
	})

	t.Run("keeps the length when the other bitmap is longer", func(t *testing.T) {
		bmap := bitmapOf(true, true)

		bmap.And(*bitmapOf(true, false, true, true))

		require.Equal(t, []bool{true, false}, bitsOf(bmap))
	})

	t.Run("unsets every bit when the other bitmap is empty", func(t *testing.T) {
		bmap := bitmapOf(true, true, true)

		bmap.And(memory.Bitmap{})

		require.Equal(t, []bool{false, false, false}, bitsOf(bmap))
	})

	t.Run("does not modify the other bitmap", func(t *testing.T) {
		bmap, other := bitmapOf(true, true, true), bitmapOf(true, false, true)

		bmap.And(*other)

		require.Equal(t, []bool{true, false, true}, bitsOf(other))
	})

	t.Run("does not change the bits of the source outside the slice", func(t *testing.T) {
		source := bitmapOf(true, true, true, true, true)

		source.Slice(1, 3).And(*bitmapOf(false))

		require.Equal(t, []bool{true, false, false, true, true}, bitsOf(source))
	})

	t.Run("matches a bit by bit evaluation for random bitmaps with any length and offset", func(t *testing.T) {
		checkRandomBitmapOperation(t, func(bmap *memory.Bitmap, other memory.Bitmap) { bmap.And(other) },
			func(i int, bit func(bits []bool, i int) bool, a, b []bool) bool { return bit(a, i) && bit(b, i) },
			func(a, _ []bool) int { return len(a) })
	})
}

func TestBitmap_AndNot(t *testing.T) {
	t.Run("unsets the bits that are set in the other bitmap", func(t *testing.T) {
		bmap := bitmapOf(true, true, false, true)

		bmap.AndNot(*bitmapOf(true, false, true, false))

		require.Equal(t, []bool{false, true, false, true}, bitsOf(bmap))
	})

	t.Run("keeps the bits beyond a shorter other bitmap", func(t *testing.T) {
		bmap := bitmapOf(true, true, true, true)

		bmap.AndNot(*bitmapOf(true, false))

		require.Equal(t, []bool{false, true, true, true}, bitsOf(bmap))
	})

	t.Run("keeps the length when the other bitmap is longer", func(t *testing.T) {
		bmap := bitmapOf(true, true)

		bmap.AndNot(*bitmapOf(false, true, true, true))

		require.Equal(t, []bool{true, false}, bitsOf(bmap))
	})

	t.Run("changes nothing when the other bitmap is empty", func(t *testing.T) {
		bmap := bitmapOf(true, false, true)

		bmap.AndNot(memory.Bitmap{})

		require.Equal(t, []bool{true, false, true}, bitsOf(bmap))
	})

	t.Run("does not modify the other bitmap", func(t *testing.T) {
		bmap, other := bitmapOf(true, true, true), bitmapOf(true, false, true)

		bmap.AndNot(*other)

		require.Equal(t, []bool{true, false, true}, bitsOf(other))
	})

	t.Run("does not change the bits of the source outside the slice", func(t *testing.T) {
		source := bitmapOf(true, true, true, true, true)

		source.Slice(1, 3).AndNot(*bitmapOf(true, true, true, true))

		require.Equal(t, []bool{true, false, false, true, true}, bitsOf(source))
	})

	t.Run("matches a bit by bit evaluation for random bitmaps with any length and offset", func(t *testing.T) {
		checkRandomBitmapOperation(t, func(bmap *memory.Bitmap, other memory.Bitmap) { bmap.AndNot(other) },
			func(i int, bit func(bits []bool, i int) bool, a, b []bool) bool { return bit(a, i) && !bit(b, i) },
			func(a, _ []bool) int { return len(a) })
	})
}

// checkRandomBitmapOperation runs operation on many random pairs of bitmaps. Each bitmap is a slice
// of a larger one, so it has any bit offset. The test compares the result with a bit by bit
// evaluation of combine, which reads an unset bit beyond the end of a bitmap. wantLen is the length
// that the result must have. The test also checks that the operation does not modify the other
// bitmap.
func checkRandomBitmapOperation(
	t *testing.T,
	operation func(bmap *memory.Bitmap, other memory.Bitmap),
	combine func(i int, bit func(bits []bool, i int) bool, a, b []bool) bool,
	wantLen func(a, b []bool) int,
) {
	t.Helper()

	bit := func(bits []bool, i int) bool { return i < len(bits) && bits[i] }
	rng := rand.New(rand.NewPCG(1, 2))

	for range 2000 {
		aValues, bValues := randomValues(rng, rng.IntN(200)), randomValues(rng, rng.IntN(200))
		a, b := bitmapWithOffset(rng, aValues), bitmapWithOffset(rng, bValues)

		operation(a, *b)

		want := make([]bool, wantLen(aValues, bValues))
		for i := range want {
			want[i] = combine(i, bit, aValues, bValues)
		}
		require.Equal(t, want, bitsOf(a), "a=%v b=%v", aValues, bValues)
		require.Equal(t, bValues, bitsOf(b), "the other bitmap changed")
	}
}

func bitmapOf(values ...bool) *memory.Bitmap {
	var bmap memory.Bitmap
	bmap.AppendValues(values...)
	return &bmap
}

func bitsOf(bmap *memory.Bitmap) []bool {
	bits := make([]bool, bmap.Len())
	for i := range bits {
		bits[i] = bmap.Get(i)
	}
	return bits
}

func randomValues(rng *rand.Rand, n int) []bool {
	values := make([]bool, n)
	for i := range values {
		values[i] = rng.IntN(2) == 0
	}
	return values
}

// bitmapWithOffset returns a bitmap that holds values. It is a slice of a larger bitmap, which has
// random bits before and after the values, so its bits start at a random offset.
func bitmapWithOffset(rng *rand.Rand, values []bool) *memory.Bitmap {
	before, after := rng.IntN(20), rng.IntN(20)
	all := append(randomValues(rng, before), values...)
	all = append(all, randomValues(rng, after)...)
	return bitmapOf(all...).Slice(before, before+len(values))
}
