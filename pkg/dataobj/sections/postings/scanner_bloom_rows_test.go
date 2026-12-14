package postings

import (
	"testing"

	"github.com/bits-and-blooms/bloom/v3"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func TestScanner_SeveralBloomRowsForOneName(t *testing.T) {
	filterOfSize := func(estimate uint, value string) []byte {
		filter := bloom.NewWithEstimates(estimate, 1.0/128.0)
		filter.AddString(value)
		return marshalFilter(t, filter)
	}
	filterOf := func(value string) []byte { return filterOfSize(1000, value) }

	cases := []struct {
		name    string
		filters [][]byte
		wantHit bool
	}{
		{name: "keeps the section when one of two rows of the name holds the value", filters: [][]byte{filterOf("other"), filterOf("value")}, wantHit: true},
		{name: "rejects the section when no row of the name holds the value", filters: [][]byte{filterOf("other"), filterOf("another")}, wantHit: false},
		{name: "keeps the section when the small row after a large row holds the value", filters: [][]byte{filterOfSize(100_000, "other"), filterOfSize(10, "value")}, wantHit: true},
		{name: "keeps the section when the large row after a small row holds the value", filters: [][]byte{filterOfSize(10, "other"), filterOfSize(100_000, "value")}, wantHit: true},
	}

	for _, tc := range cases {
		for _, mode := range []BloomReadMode{BloomReadEager, BloomReadLazy} {
			t.Run(tc.name+" in mode "+modeName(mode), func(t *testing.T) {
				b := NewMergeBuilder(nil, 0, 0, 1<<20)
				for i, filter := range tc.filters {
					require.NoError(t, b.AppendBloomEntry(BloomEntry{
						ObjectPath:     "/multi",
						ColumnName:     "level",
						BloomFilter:    filter,
						StreamIDBitmap: []byte{0x01},
						MinTimestamp:   int64(i + 1),
						MaxTimestamp:   int64(i + 1),
					}))
				}
				sections := flushMergeBuilderAndOpenSections(t, b)
				require.Len(t, sections, 1)

				predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "level", "value")}
				readers, err := NewScannerReaders(sections[0], nil, nil, predicates, nil, nil, nil, false, WithBloomReadMode(mode))
				require.NoError(t, err)
				require.NoError(t, readers.Open(t.Context()))
				t.Cleanup(func() { require.NoError(t, readers.Close()) })

				result, err := NewScanner(sections[0], readers).ScanBloomHits(t.Context())
				require.NoError(t, err)

				ref := SectionRef{ObjectPath: "/multi"}
				if tc.wantHit {
					require.Equal(t, map[SectionRef]map[PredicateValue]struct{}{ref: {{Name: "level", Value: "value"}: {}}}, result.Hits)
				} else {
					require.Empty(t, result.Hits)
				}

				if mode == BloomReadLazy {
					require.Equal(t, int64(2), result.RowsRead, "both rows of the name")

					var total, largest int64
					for _, filter := range tc.filters {
						total += int64(len(filter))
						largest = max(largest, int64(len(filter)))
					}
					require.Equal(t, total, result.FilterBytes)
					require.Equal(t, largest, result.MaxFilterBytes)
					require.Equal(t, map[SectionRef]map[string]struct{}{ref: {"level": {}}}, result.RowNames, "one name for the section")
				}
			})
		}
	}
}

func modeName(mode BloomReadMode) string {
	if mode == BloomReadLazy {
		return "lazy"
	}
	return "eager"
}
