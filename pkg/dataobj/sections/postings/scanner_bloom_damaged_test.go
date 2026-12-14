package postings

import (
	"fmt"
	"testing"

	"github.com/bits-and-blooms/bloom/v3"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func TestScanner_DamagedBloomFilter(t *testing.T) {
	filter := bloom.NewWithEstimates(1000, 1.0/128.0)
	filter.AddString("value")
	for i := range 999 {
		filter.AddString(fmt.Sprintf("other-%d", i))
	}
	valid := marshalFilter(t, filter)

	cases := []struct {
		name   string
		filter []byte
	}{
		{name: "a filter cut inside its header", filter: valid[:10]},
		{name: "a filter with half of its words", filter: valid[:len(valid)/2]},
		{name: "a filter with 90 percent of its words", filter: valid[:len(valid)*9/10]},
		{name: "a filter of no bytes", filter: nil},
	}

	modes := []struct {
		name string
		mode BloomReadMode
	}{
		{name: "eager", mode: BloomReadEager},
		{name: "lazy", mode: BloomReadLazy},
	}

	for _, tc := range cases {
		t.Run("rejects "+tc.name+" in the eager and in the lazy mode", func(t *testing.T) {
			b := NewMergeBuilder(nil, 0, 0, 1<<20)
			for _, entry := range []BloomEntry{
				bloomEntryWithFilter("/damaged", tc.filter),
				bloomEntryWithFilter("/valid", valid),
			} {
				require.NoError(t, b.AppendBloomEntry(entry))
			}
			sections := flushMergeBuilderAndOpenSections(t, b)

			predicates := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "level", "value")}
			want := map[SectionRef]map[PredicateValue]struct{}{
				{ObjectPath: "/valid"}: {{Name: "level", Value: "value"}: {}},
			}

			for _, mode := range modes {
				got := make(map[SectionRef]map[PredicateValue]struct{})
				for _, section := range sections {
					readers, err := NewScannerReaders(section, nil, nil, predicates, nil, nil, nil, false, WithBloomReadMode(mode.mode))
					require.NoError(t, err)
					require.NoError(t, readers.Open(t.Context()))
					t.Cleanup(func() { require.NoError(t, readers.Close()) })

					hits, err := NewScanner(section, readers).PredicateBloomHits(t.Context())
					require.NoError(t, err)
					for ref, values := range hits {
						got[ref] = values
					}
				}
				require.Equal(t, want, got, "%s mode", mode.name)
			}
		})
	}
}

// bloomEntryWithFilter returns a bloom entry for the column level of section 0 of objectPath.
func bloomEntryWithFilter(objectPath string, filter []byte) BloomEntry {
	return BloomEntry{
		ObjectPath:     objectPath,
		ColumnName:     "level",
		BloomFilter:    filter,
		StreamIDBitmap: []byte{0x01},
	}
}
