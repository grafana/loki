package partition

import (
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// TestGroupByStream checks that a stream's records stay together, in batch order, that the tenant
// is part of the group key, and that the largest groups come first.
func TestGroupByStream(t *testing.T) {
	// newRecord returns a record of the given tenant and stream, holding the given number of entries.
	newRecord := func(tenant, stream string, entries int) Record {
		s := logproto.Stream{Labels: labels.FromStrings("stream", stream).String()}
		for i := 0; i < entries; i++ {
			s.Entries = append(s.Entries, logproto.Entry{Timestamp: time.Unix(int64(i), 0), Line: "line"})
		}
		return Record{TenantID: tenant, Content: encode(t, tenant, s)}
	}

	for _, tc := range []struct {
		name    string
		records []Record
		want    [][]int // the batch index of the records of each group, in group order.
	}{
		{
			name: "interleaved streams keep batch order within a group",
			records: []Record{
				newRecord("tenant", "a", 1),
				newRecord("tenant", "b", 1),
				newRecord("tenant", "a", 1),
				newRecord("tenant", "c", 1),
				newRecord("tenant", "b", 1),
				newRecord("tenant", "a", 1),
			},
			want: [][]int{{0, 2, 5}, {1, 4}, {3}},
		},
		{
			name: "same labels under different tenants are separate groups",
			records: []Record{
				newRecord("tenant-1", "a", 1),
				newRecord("tenant-2", "a", 1),
				newRecord("tenant-1", "a", 1),
			},
			want: [][]int{{0, 2}, {1}},
		},
		{
			name: "the largest group comes first, whatever its position in the batch",
			records: []Record{
				newRecord("tenant", "small", 1),
				newRecord("tenant", "big", 20),
			},
			want: [][]int{{1}, {0}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got [][]int
			for _, g := range GroupByStream(tc.records) {
				got = append(got, g.Indexes)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// encode returns the value of the record that holds stream for tenant.
func encode(t *testing.T, tenant string, stream logproto.Stream) []byte {
	t.Helper()
	records, err := kafka.Encode(0, tenant, stream, 10000)
	require.NoError(t, err)
	require.Len(t, records, 1)
	return records[0].Value
}
