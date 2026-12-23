package dataset

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/memory"
)

func encodeOnPair(t testing.TB, values []string) []byte {
	t.Helper()

	var buf bytes.Buffer
	enc := newOnPairEncoder(&buf)
	for _, v := range values {
		require.NoError(t, enc.Encode(BinaryValue([]byte(v))))
	}
	require.NoError(t, enc.Flush())
	return buf.Bytes()
}

// malformedOnPairPages returns OnPair pages of three values, each with one
// kind of corruption, by the name of the corruption.
func malformedOnPairPages(t *testing.T) map[string][]byte {
	t.Helper()

	data := encodeOnPair(t, []string{"hello world", "another log line", "last line"})

	// Find the sections of the page: the token lengths, the tokens, the
	// counts and the codes. Each value has a code count and a decoded length.
	_, n := binary.Uvarint(data)
	require.Positive(t, n)
	require.Less(t, n, len(data))
	off := n
	tokens, n := binary.Uvarint(data[off:])
	require.Positive(t, n)
	off += n
	lengthsPos := off
	var dictSize int
	for range tokens {
		require.Less(t, off, len(data))
		length, n := binary.Uvarint(data[off:])
		require.Positive(t, n)
		off += n
		dictSize += int(length)
	}
	countsPos := off + dictSize
	off = countsPos
	for range 2 * 3 {
		require.Less(t, off, len(data))
		_, n := binary.Uvarint(data[off:])
		require.Positive(t, n)
		off += n
	}
	codesPos := off
	require.Less(t, countsPos, len(data))
	_, n = binary.Uvarint(data[countsPos:])
	require.Positive(t, n)
	lengthPos := countsPos + n // Decoded length of the first value.
	require.Less(t, lengthPos, len(data))

	withByte := func(pos int, v byte) []byte {
		require.GreaterOrEqual(t, pos, 0)
		require.Less(t, pos, len(data))
		corrupt := bytes.Clone(data)
		corrupt[pos] = v
		return corrupt
	}
	withCode := func(pos int, v uint16) []byte {
		require.GreaterOrEqual(t, pos, 0)
		require.LessOrEqual(t, pos+2, len(data))
		corrupt := bytes.Clone(data)
		binary.LittleEndian.PutUint16(corrupt[pos:], v)
		return corrupt
	}

	return map[string][]byte{
		"a malformed value count":              {0x80},
		"a value count larger than the page":   binary.AppendUvarint(nil, 1<<20),
		"no tokens":                            append(binary.AppendUvarint(nil, 3), 0),
		"a token longer than the length limit": withByte(lengthsPos, onPairMaxTokenLength+1),
		"truncated code counts":                data[:countsPos+1],
		"a malformed code count":               withByte(countsPos, 0x80),
		"code counts beyond the codes":         withByte(countsPos, data[countsPos]+1),
		"code counts short of the codes":       withByte(countsPos, data[countsPos]-1),
		"a decoded length beyond the codes":    withByte(lengthPos, data[lengthPos]+1),
		"a decoded length short of the codes":  withByte(lengthPos, data[lengthPos]-1),
		"a code outside the dictionary":        withCode(codesPos, 0xffff),
		"half a code":                          data[:len(data)-1],
	}
}

func Test_onPairDecoder_prepareFilter(t *testing.T) {
	values := []string{"GET /api/v1/push 200", "POST /api/v1/query 500", "GET /metrics 200", "GET /api/v1/push 204"}
	presenceBits := []bool{true, false, true, true, false, true}

	matchRows := func(t *testing.T, dec *onPairDecoder, pattern string, presence, selected memory.Bitmap) ([]bool, error) {
		t.Helper()
		predicate := &compiledFuncPredicate{contains: []ContainsFilter{{Pattern: []byte(pattern)}}}
		filter, err := dec.prepareFilter(predicate)
		require.NoError(t, err)
		prepared, ok := filter.(*onPairFilter)
		require.True(t, ok)
		defer prepared.release()
		var alloc memory.Allocator
		defer alloc.Free()
		out := memory.NewBitmap(&alloc, presence.Len())
		_, err = filter.eval(presence, dec.row, filterRows{selected: selection{bits: selected, n: presence.Len()}}, &out)
		var result []bool
		for i := range out.Len() {
			result = append(result, out.Get(i))
		}
		return result, err
	}

	for _, pattern := range []string{"api/v1", "push 20", " 200", "500", "GET", "absent", ""} {
		t.Run(fmt.Sprintf("marks the rows that contain %q, and null rows as an empty value", pattern), func(t *testing.T) {
			var presence memory.Bitmap
			presence.AppendValues(presenceBits...)
			got, err := matchRows(t, newOnPairDecoder(encodeOnPair(t, values)), pattern, presence, memory.Bitmap{})
			require.NoError(t, err)

			want := make([]bool, 0, len(presenceBits))
			next := 0
			for _, present := range presenceBits {
				if !present {
					want = append(want, pattern == "")
					continue
				}
				require.Less(t, next, len(values))
				want = append(want, strings.Contains(values[next], pattern))
				next++
			}
			require.Equal(t, want, got)
		})
	}

	t.Run("marks unselected rows as failing, and matches the selected rows after them", func(t *testing.T) {
		var alloc memory.Allocator
		defer alloc.Free()
		presence := memory.NewBitmap(&alloc, len(presenceBits))
		presence.AppendValues(presenceBits...)
		selected := memory.NewBitmap(&alloc, len(presenceBits))
		selected.AppendValues(false, false, false, true, true, true)
		dec := newOnPairDecoder(encodeOnPair(t, values))
		got, err := matchRows(t, dec, "GET", presence, selected)
		require.NoError(t, err)
		require.Equal(t, []bool{false, false, false, true, false, true}, got)
		require.Zero(t, dec.row)
	})

	t.Run("continues after the values that an earlier Skip moved past", func(t *testing.T) {
		dec := newOnPairDecoder(encodeOnPair(t, values))
		_, err := dec.Skip(3)
		require.NoError(t, err)

		var alloc memory.Allocator
		defer alloc.Free()
		presence := memory.NewBitmap(&alloc, 1)
		presence.Append(true)
		got, err := matchRows(t, dec, "204", presence, memory.Bitmap{})
		require.NoError(t, err)
		require.Equal(t, []bool{true}, got)
	})

	t.Run("falls back to decoding for unsupported predicates and oversized literals", func(t *testing.T) {
		dec := newOnPairDecoder(encodeOnPair(t, values))
		for _, predicate := range []valuePredicate{&compiledEqualPredicate{}, &compiledFuncPredicate{contains: []ContainsFilter{{Pattern: make([]byte, 65536)}}}} {
			filter, err := dec.prepareFilter(predicate)
			require.NoError(t, err)
			require.Nil(t, filter)
		}
	})

	t.Run("returns an error when fewer values remain than present rows", func(t *testing.T) {
		var presence memory.Bitmap
		presence.AppendValues(presenceBits...)
		require.Len(t, values, 4)
		_, err := matchRows(t, newOnPairDecoder(encodeOnPair(t, values[:3])), "GET", presence, memory.Bitmap{})
		require.ErrorContains(t, err, "present rows")
	})
}
