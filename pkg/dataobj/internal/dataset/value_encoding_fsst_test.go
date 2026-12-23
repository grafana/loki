package dataset

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/axiomhq/fsst"
	"github.com/stretchr/testify/require"
)

func encodeFSST(t testing.TB, values []string) []byte {
	t.Helper()

	var buf bytes.Buffer
	enc := newFSSTEncoder(&buf)
	for _, v := range values {
		require.NoError(t, enc.Encode(BinaryValue([]byte(v))))
	}
	require.NoError(t, enc.Flush())
	return buf.Bytes()
}

// malformedFSSTPages returns FSST pages of three values, each with one kind
// of corruption, by the name of the corruption.
func malformedFSSTPages(t *testing.T) map[string][]byte {
	t.Helper()

	data := encodeFSST(t, []string{"hello world", "another log line", "last line"})
	var table fsst.Table
	page, err := parseFSSTPage(data, &table)
	require.NoError(t, err)
	require.Equal(t, 3, page.count)
	require.NotEmpty(t, page.codes)

	var (
		offsetsPos = len(data) - len(page.codes) - len(page.lengths) - len(page.offsets)
		lengthsPos = offsetsPos + len(page.offsets)
		offsetPos  = func(i int) int { return offsetsPos + fsstDirectoryEntrySize*i }
		lengthPos  = func(i int) int { return lengthsPos + fsstDirectoryEntrySize*i }
	)
	withUint32 := func(pos int, v uint32) []byte {
		require.GreaterOrEqual(t, pos, 0)
		require.LessOrEqual(t, pos+4, len(data))
		corrupt := bytes.Clone(data)
		binary.LittleEndian.PutUint32(corrupt[pos:], v)
		return corrupt
	}

	// The table header follows the value count. Its upper four bytes hold the
	// table format version.
	badTableVersion := bytes.Clone(data)
	_, header := binary.Uvarint(data)
	require.Positive(t, header)
	require.Greater(t, len(badTableVersion), header+4)
	badTableVersion[header+4] ^= 0xff
	require.LessOrEqual(t, lengthPos(1), len(data))

	return map[string][]byte{
		"an unknown symbol table version":                badTableVersion,
		"a malformed value count":                        {0x80},
		"a value count larger than the page":             binary.AppendUvarint(nil, 1<<20),
		"a truncated directory":                          data[:lengthPos(1)],
		"a first offset that is not 0":                   withUint32(offsetPos(0), 1),
		"a decreasing offset":                            withUint32(offsetPos(1), uint32(page.codeOffset(2)+1)),
		"an offset past the end of the codes":            withUint32(offsetPos(3), uint32(len(page.codes)+1)),
		"a last offset before the end of the codes":      withUint32(offsetPos(3), uint32(len(page.codes)-1)),
		"a decoded length beyond what its codes allow":   withUint32(lengthPos(0), 1<<30),
		"a decoded length larger than the codes decode":  withUint32(lengthPos(0), uint32(page.decodedLen(0)+1)),
		"a decoded length smaller than the codes decode": withUint32(lengthPos(0), uint32(page.decodedLen(0)-1)),
	}
}
