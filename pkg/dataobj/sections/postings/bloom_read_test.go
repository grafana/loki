package postings

import (
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/bits-and-blooms/bloom/v3"
	"github.com/stretchr/testify/require"
)

func TestBloomFilterContains(t *testing.T) {
	t.Run("agrees with the library on every value", func(t *testing.T) {
		for _, distinct := range []uint{1, 10, 1000, 100_000} {
			filter := bloom.NewWithEstimates(distinct, 1.0/128.0)
			for i := range distinct {
				filter.AddString(fmt.Sprintf("member-%d", i))
			}
			data := marshalFilter(t, filter)

			for i := range 2 * int(distinct) {
				value := []byte(fmt.Sprintf("member-%d", i))
				require.Equal(t, filter.Test(value), bloomFilterContains(data, value), "value %d of a filter for %d values", i, distinct)
			}
		}
	})

	t.Run("matches every value when the filter is the pass-all filter", func(t *testing.T) {
		for i := range 100 {
			require.True(t, bloomFilterContains(PassAllBloomFilter(), []byte(fmt.Sprintf("value-%d", i))))
		}
	})

	t.Run("rejects a value that the filter does not hold", func(t *testing.T) {
		filter := bloom.NewWithEstimates(1000, 1.0/128.0)
		filter.AddString("present")

		require.True(t, bloomFilterContains(marshalFilter(t, filter), []byte("present")))
		require.False(t, bloomFilterContains(marshalFilter(t, filter), []byte("absent")))
	})

	t.Run("rejects every value when the filter is damaged", func(t *testing.T) {
		filter := bloom.NewWithEstimates(1000, 1.0/128.0)
		filter.AddString("present")
		valid := marshalFilter(t, filter)

		withHeader := func(m, k uint64) []byte {
			damaged := append([]byte(nil), valid...)
			binary.BigEndian.PutUint64(damaged[0:8], m)
			binary.BigEndian.PutUint64(damaged[8:16], k)
			return damaged
		}

		damaged := map[string][]byte{
			"no data":                       nil,
			"a header cut short":            valid[:10],
			"words cut short":               valid[:len(valid)/2],
			"an m of zero and seven hashes": withHeader(0, 7),
			"more hashes than allowed":      withHeader(1000, maxBloomHashes+1),
			"an m of zero and one hash":     withHeader(0, 1),
		}
		for name, data := range damaged {
			require.False(t, bloomFilterContains(data, []byte("present")), name)
		}
	})

	t.Run("rejects every value when the filter is cut inside its words, like the eager read", func(t *testing.T) {
		const values = 1000
		filter := bloom.NewWithEstimates(values, 1.0/128.0)
		for i := range values {
			filter.AddString(fmt.Sprintf("member-%d", i))
		}
		whole := marshalFilter(t, filter)

		require.NotZero(t, binary.BigEndian.Uint64(whole[16:24])%64, "the last word holds a partial number of bits")

		cuts := map[string][]byte{
			"1 percent of the bytes":  whole[:len(whole)*99/100],
			"10 percent of the bytes": whole[:len(whole)*9/10],
			"half of the bytes":       whole[:len(whole)/2],
			"the last byte":           whole[:len(whole)-1],
			"the last 7 bytes":        whole[:len(whole)-7],
			"the last word":           whole[:len(whole)-8],
			"the last 9 bytes":        whole[:len(whole)-9],
		}
		for name, cut := range cuts {
			var parsed bloom.BloomFilter
			require.Error(t, parsed.UnmarshalBinary(cut), "the library rejects a filter that loses %s", name)
			for i := range values {
				require.False(t, bloomFilterContains(cut, []byte(fmt.Sprintf("member-%d", i))), "a filter that loses %s, value %d", name, i)
			}
		}
	})

	t.Run("agrees with the library when the bit length is shorter than m", func(t *testing.T) {
		const values = 1000
		filter := bloom.NewWithEstimates(values, 1.0/128.0)
		for i := range values {
			filter.AddString(fmt.Sprintf("member-%d", i))
		}
		data := marshalFilter(t, filter)
		binary.BigEndian.PutUint64(data[16:24], 64)

		var parsed bloom.BloomFilter
		require.NoError(t, parsed.UnmarshalBinary(data))

		rejected := 0
		for i := range values {
			value := []byte(fmt.Sprintf("member-%d", i))
			require.Equal(t, parsed.Test(value), bloomFilterContains(data, value), "value %d", i)
			if !parsed.Test(value) {
				rejected++
			}
		}
		require.Greater(t, rejected, values/2, "a bit set of 64 bits rejects most members")
	})

	t.Run("tests the locations of a filter with every bit set up to the bound on the number of hashes", func(t *testing.T) {
		const bits = 1024
		withHashes := func(k uint64) []byte {
			data := make([]byte, bloomFilterHeaderBytes+bits/8)
			binary.BigEndian.PutUint64(data[0:8], bits)
			binary.BigEndian.PutUint64(data[8:16], k)
			binary.BigEndian.PutUint64(data[16:24], bits)
			for i := bloomFilterHeaderBytes; i < len(data); i++ {
				data[i] = 0xff
			}
			return data
		}

		require.True(t, bloomFilterContains(withHashes(maxBloomHashes), []byte("value")), "every location of a full filter is set")
		require.False(t, bloomFilterContains(withHashes(maxBloomHashes+1), []byte("value")), "one hash above the bound")
		require.False(t, bloomFilterContains(withHashes(1<<40), []byte("value")), "a huge k must not allocate k locations")
	})

	t.Run("matches every value for an m of zero and a k of zero, like the library", func(t *testing.T) {
		filter := bloom.NewWithEstimates(1000, 1.0/128.0)
		data := marshalFilter(t, filter)
		binary.BigEndian.PutUint64(data[0:8], 0)
		binary.BigEndian.PutUint64(data[8:16], 0)

		var parsed bloom.BloomFilter
		require.NoError(t, parsed.UnmarshalBinary(data))
		require.True(t, parsed.Test([]byte("absent")))
		require.True(t, bloomFilterContains(data, []byte("absent")))
	})

	t.Run("matches every value when the filter has no hash, like the library", func(t *testing.T) {
		filter := bloom.NewWithEstimates(1000, 1.0/128.0)
		data := marshalFilter(t, filter)
		binary.BigEndian.PutUint64(data[8:16], 0)

		var parsed bloom.BloomFilter
		require.NoError(t, parsed.UnmarshalBinary(data))
		require.True(t, parsed.Test([]byte("absent")))
		require.True(t, bloomFilterContains(data, []byte("absent")))
	})
}

func TestLazyBloomColumns(t *testing.T) {
	columnsOf := func(types ...ColumnType) *Section {
		columns := make([]*Column, 0, len(types))
		for _, columnType := range types {
			columns = append(columns, &Column{Type: columnType})
		}
		return &Section{columns: columns}
	}

	t.Run("returns the columns of the lazy read in a fixed order", func(t *testing.T) {
		section := columnsOf(ColumnTypeKind, ColumnTypeBloomFilter, ColumnTypeColumnName, ColumnTypeSectionIndex, ColumnTypeObjectPath)

		columns, err := lazyBloomColumns(section)
		require.NoError(t, err)

		var got []ColumnType
		for _, column := range columns {
			got = append(got, column.Type)
		}
		require.Equal(t, []ColumnType{ColumnTypeObjectPath, ColumnTypeSectionIndex, ColumnTypeColumnName, ColumnTypeBloomFilter}, got)
	})

	for _, missing := range []ColumnType{ColumnTypeObjectPath, ColumnTypeSectionIndex, ColumnTypeColumnName, ColumnTypeBloomFilter} {
		t.Run("returns an error that names the "+missing.String()+" column when the section lacks it", func(t *testing.T) {
			var types []ColumnType
			for _, columnType := range []ColumnType{ColumnTypeKind, ColumnTypeObjectPath, ColumnTypeSectionIndex, ColumnTypeColumnName, ColumnTypeBloomFilter} {
				if columnType != missing {
					types = append(types, columnType)
				}
			}

			_, err := lazyBloomColumns(columnsOf(types...))
			require.EqualError(t, err, "postings section has no "+missing.String()+" column, which the lazy bloom read needs")
		})
	}
}

func marshalFilter(t *testing.T, filter *bloom.BloomFilter) []byte {
	t.Helper()

	data, err := filter.MarshalBinary()
	require.NoError(t, err)
	return data
}
