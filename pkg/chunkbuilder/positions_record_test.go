package chunkbuilder

import (
	"encoding/binary"
	"hash/crc32"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/stretchr/testify/require"
)

func testPositionsRecord() *positionsRecord {
	return &positionsRecord{
		topic:     testTopic,
		topicID:   [16]byte{1, 2, 3},
		partition: 3,
		run:       "01JDZ8M4V3X5Q2W9K7B6N4R1TC",
		group:     "chunk-builder",
		low:       100,
		next:      250,
		lowTime:   time.Date(2026, 1, 1, 0, 0, 0, 42, time.UTC),
		created:   time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC),
		positions: map[uint64]position{
			7:        {offset: 100, index: 3},
			1 << 63:  {offset: 240, index: 0},
			12345678: {offset: 101, index: 9},
		},
	}
}

func TestPositionsRecord_RoundTrips(t *testing.T) {
	rec := testPositionsRecord()
	data, dropped, err := rec.encode(defaultPositionsMaxBytes)
	require.NoError(t, err)
	require.Zero(t, dropped)
	got, err := decodePositionsRecord(data)
	require.NoError(t, err)
	require.Equal(t, rec, got)

	// A record without a pin and without positions.
	rec = &positionsRecord{topic: testTopic, low: 5, next: 5, positions: map[uint64]position{}}
	data, _, err = rec.encode(defaultPositionsMaxBytes)
	require.NoError(t, err)
	got, err = decodePositionsRecord(data)
	require.NoError(t, err)
	require.Equal(t, rec, got)
}

// A start ignores a record of version 1, which has no consumer group, so any
// group would take it as its own.
func TestPositionsRecord_IgnoresVersion1(t *testing.T) {
	data, _, err := testPositionsRecord().encodeVersion(defaultPositionsMaxBytes, positionsRecordVersionFirst)
	require.NoError(t, err)
	_, err = decodePositionsRecord(data)
	require.ErrorIs(t, err, errPositionsRecordVersion)
}

func TestPositionsRecord_DropsThePositionsNearestWToFit(t *testing.T) {
	rec := &positionsRecord{topic: testTopic, low: 1000, next: 5000, positions: map[uint64]position{}}
	for i := range 1000 {
		rec.positions[uint64(i)] = position{offset: 1000 + int64(i), index: 1}
	}
	full, dropped, err := rec.encode(defaultPositionsMaxBytes)
	require.NoError(t, err)
	require.Zero(t, dropped)

	header := len(rec.encodeHeader(positionsRecordVersion))
	maxBytes := header + 400*11 // About 400 positions of 11 bytes each.
	data, dropped, err := rec.encode(maxBytes)
	require.NoError(t, err)
	require.Positive(t, dropped)
	require.Less(t, len(data), len(full))
	got, err := decodePositionsRecord(data)
	require.NoError(t, err)
	require.Len(t, got.positions, 1000-dropped)
	for key, p := range got.positions {
		require.GreaterOrEqual(t, int(key), dropped, "the positions nearest W go first, since their streams build the least again from W")
		require.Equal(t, rec.positions[key], p)
	}
	raw, err := snappy.Decode(nil, data)
	require.NoError(t, err)
	require.LessOrEqual(t, len(raw), maxBytes)

	_, _, err = rec.encode(header - 1)
	require.Error(t, err, "a max below the header cannot hold a record")
}

func TestDecodePositionsRecord_RejectsWhatItCannotTrust(t *testing.T) {
	data, _, err := testPositionsRecord().encode(defaultPositionsMaxBytes)
	require.NoError(t, err)
	raw, err := snappy.Decode(nil, data)
	require.NoError(t, err)

	// reseal returns body with a valid checksum, compressed.
	reseal := func(body []byte) []byte {
		body = binary.LittleEndian.AppendUint32(append([]byte(nil), body...), crc32.ChecksumIEEE(body))
		return snappy.Encode(nil, body)
	}
	body := raw[:len(raw)-crc32.Size]
	otherVersion := append([]byte(nil), body...)
	otherVersion[len(positionsRecordMagic)] = positionsRecordVersion + 1
	flipped := append([]byte(nil), raw...)
	flipped[len(flipped)/2] ^= 0xff

	for _, tc := range []struct {
		name string
		data []byte
		err  string
	}{
		{name: "not snappy", data: []byte("not a record"), err: "failed to decompress"},
		{name: "a flipped bit", data: snappy.Encode(nil, flipped), err: "fails its checksum"},
		{name: "another version", data: reseal(otherVersion), err: errPositionsRecordVersion.Error()},
		{name: "no magic", data: reseal(append([]byte("XXXX"), body[4:]...)), err: "has no magic"},
		{name: "truncated", data: reseal(body[:len(body)-3]), err: "truncated"},
		{name: "trailing bytes", data: reseal(append(append([]byte(nil), body...), 0)), err: "after its positions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodePositionsRecord(tc.data)
			require.ErrorContains(t, err, tc.err)
		})
	}
}
