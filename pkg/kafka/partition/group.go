package partition

import (
	"cmp"
	"slices"

	"github.com/cespare/xxhash/v2"

	"github.com/grafana/loki/v3/pkg/kafka"
)

// StreamGroup is the records of a batch that belong to one stream.
type StreamGroup struct {
	Indexes []int // Indexes of the records in the batch, in offset order.
	Size    int   // Size is the total size of the records.
}

// GroupByStream groups the records of a batch by their tenant and stream
// labels, largest group first so that workers start on the longest streams. A
// worker that applies a group's records in order keeps each stream's records in
// offset order, while different streams are applied in parallel. A record whose
// labels can't be read still joins a group, and fails to decode when it is
// applied.
//
// Groups are keyed on a hash of the tenant and labels. Two streams that collide
// share a group, which only means they are applied one after the other.
func GroupByStream(records []Record) []StreamGroup {
	var (
		digest = xxhash.New()
		byKey  = make(map[uint64]int, len(records))
		groups []StreamGroup
	)
	for i, record := range records {
		labels, _ := kafka.StreamLabels(record.Content)
		digest.Reset()
		_, _ = digest.WriteString(record.TenantID)
		_, _ = digest.Write([]byte{0})
		_, _ = digest.Write(labels)
		key := digest.Sum64()

		g, ok := byKey[key]
		if !ok {
			g = len(groups)
			byKey[key] = g
			groups = append(groups, StreamGroup{})
		}
		groups[g].Indexes = append(groups[g].Indexes, i)
		groups[g].Size += len(record.Content)
	}
	slices.SortStableFunc(groups, func(a, b StreamGroup) int {
		return cmp.Compare(b.Size, a.Size)
	})
	return groups
}
