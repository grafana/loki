package chunkenc

import (
	"fmt"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// BuildPagedChunk encodes ordered rows with one column page per supplied body
// block. Rewrites use the same encoder and page policy as ingestion and shadow
// conversion so no writer can reintroduce pages that divide a body frame.
func BuildPagedChunk(entries []logproto.Entry, bodyCounts []int, codec compression.Codec) (*PagedChunk, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("empty paged chunk")
	}
	builder, err := NewPagedBuilder(codec)
	if err != nil {
		return nil, err
	}
	n := 0
	for _, count := range bodyCounts {
		if count <= 0 {
			return nil, fmt.Errorf("invalid body count")
		}
		if count > len(entries)-n {
			return nil, fmt.Errorf("body counts exceed entries")
		}
		n += count
	}
	if n != len(entries) {
		return nil, fmt.Errorf("body counts do not match entries")
	}
	for i := 1; i < len(entries); i++ {
		if entries[i].Timestamp.Before(entries[i-1].Timestamp) {
			return nil, fmt.Errorf("paged entries must be ordered")
		}
	}
	start := 0
	for _, count := range bodyCounts {
		if err := builder.AddBlock(entries[start : start+count]); err != nil {
			return nil, err
		}
		start += count
	}
	snapshot, err := builder.Snapshot()
	if err != nil {
		return nil, err
	}
	wire, err := snapshot.Bytes()
	if err != nil {
		return nil, err
	}
	return OpenPagedChunk(wire)
}
