package physicalpb

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/oklog/ulid/v2"

	compactionv2pb "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2/proto"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
)

type marshaler interface {
	MarshalPhysical(nodeID ulid.ULID) (physical.Node, error)
}

// MarshalPhysical converts a protobuf node into a physical plan node. Returns
// an error if the conversion fails or is unsupported.
func (n *Node) MarshalPhysical() (physical.Node, error) {
	m, ok := n.Kind.(marshaler)
	if !ok {
		return nil, fmt.Errorf("unsupported node type: %T", n.Kind)
	}
	return m.MarshalPhysical(ulid.ULID(n.Id.Value))
}

// MarshalPhysical converts a protobuf IndexMerge into a physical plan node. Returns
// an error if the conversion fails or is unsupported.
func (n *Node_IndexMerge) MarshalPhysical(nodeID ulid.ULID) (physical.Node, error) {
	return n.IndexMerge.MarshalPhysical(nodeID)
}

// MarshalPhysical converts a protobuf IndexMerge into a physical plan node. Returns
// an error if the conversion fails or is unsupported.
func (n *IndexMerge) MarshalPhysical(nodeID ulid.ULID) (physical.Node, error) {
	keySpan, err := postings.DecodeKeySpan(n.StartPostingKey, n.EndPostingKey)
	if err != nil {
		return nil, fmt.Errorf("IndexMerge key span: %w", err)
	}
	runs := n.Runs
	if !keySpan.IsAll() {
		if len(n.Runs) > 0 {
			return nil, errors.New("IndexMerge with a key span holds runs in runs instead of bounded_runs")
		}
		runs = n.BoundedRuns
	} else if len(n.BoundedRuns) > 0 {
		return nil, errors.New("IndexMerge without a key span holds runs in bounded_runs")
	}
	return &physical.IndexMerge{
		NodeID:         nodeID,
		Tenant:         n.Tenant,
		ToCWindowStart: n.TocWindowStartUnixNanos,
		Runs:           copyRunRefs(runs),
		KeySpan:        keySpan,
		StatsSources:   slices.Clone(n.StatsSourcePaths),
	}, nil
}

// copyRunRefs deep-copies a RunRef slice and its nested SectionRefs
func copyRunRefs(in []*compactionv2pb.RunRef) []*compactionv2pb.RunRef {
	runs := make([]*compactionv2pb.RunRef, len(in))
	for i, r := range in {
		if r == nil {
			continue
		}
		sections := make([]*compactionv2pb.SectionRef, len(r.Sections))
		for j, s := range r.Sections {
			if s == nil {
				continue
			}
			sections[j] = &compactionv2pb.SectionRef{
				ObjectPath:       s.ObjectPath,
				SectionIndex:     s.SectionIndex,
				MinKey:           slices.Clone(s.MinKey),
				MaxKey:           slices.Clone(s.MaxKey),
				MinTimestamp:     s.MinTimestamp,
				MaxTimestamp:     s.MaxTimestamp,
				UncompressedSize: s.UncompressedSize,
			}
		}
		runs[i] = &compactionv2pb.RunRef{Sections: sections}
	}
	return runs
}

func copyKeyRange(in *compactionv2pb.KeyRange) *compactionv2pb.KeyRange {
	if in == nil {
		return nil
	}
	return &compactionv2pb.KeyRange{Start: copyKeyRangePrefix(in.Start), End: copyKeyRangePrefix(in.End)}
}

func copyKeyRangePrefix(in *compactionv2pb.KeyRangePrefix) *compactionv2pb.KeyRangePrefix {
	if in == nil {
		return nil
	}
	return &compactionv2pb.KeyRangePrefix{ShardBucket: in.ShardBucket, SchemaValues: slices.Clone(in.SchemaValues)}
}

// MarshalPhysical converts a protobuf LogMerge into a physical plan node.
func (n *Node_LogMerge) MarshalPhysical(nodeID ulid.ULID) (physical.Node, error) {
	return n.LogMerge.MarshalPhysical(nodeID)
}

// MarshalPhysical converts a protobuf LogMerge into a physical plan node.
func (n *LogMerge) MarshalPhysical(nodeID ulid.ULID) (physical.Node, error) {
	return &physical.LogMerge{
		NodeID:         nodeID,
		Tenant:         n.Tenant,
		ToCWindowStart: n.TocWindowStartUnixNanos,
		Runs:           copyRunRefs(n.Runs),
		KeyRange:       copyKeyRange(n.KeyRange),
		InputBytes:     n.InputBytes,
		OutputLevel:    n.OutputLevel,
	}, nil
}

// MarshalPhysical converts a protobuf IndexFilter into a physical plan node.
func (n *Node_IndexFilter) MarshalPhysical(nodeID ulid.ULID) (physical.Node, error) {
	return n.IndexFilter.MarshalPhysical(nodeID)
}

// MarshalPhysical converts a protobuf IndexFilter into a physical plan node.
func (n *IndexFilter) MarshalPhysical(nodeID ulid.ULID) (physical.Node, error) {
	return &physical.IndexFilter{
		NodeID:            nodeID,
		Tenant:            n.Tenant,
		SourceIndexPaths:  slices.Clone(n.SourceIndexPaths),
		SourcesInKeyOrder: n.SourceIndexPathsInKeyOrder,
		ObjectPaths:       slices.Clone(n.ObjectPaths),
	}, nil
}

// MarshalPhysical converts a protobuf DeletionSweep into a physical plan node.
func (n *Node_DeletionSweep) MarshalPhysical(nodeID ulid.ULID) (physical.Node, error) {
	return n.DeletionSweep.MarshalPhysical(nodeID)
}

// MarshalPhysical converts a protobuf DeletionSweep into a physical plan node.
func (n *DeletionSweep) MarshalPhysical(nodeID ulid.ULID) (physical.Node, error) {
	return &physical.DeletionSweep{
		NodeID: nodeID,
		Tenant: n.Tenant,
		Delete: n.Delete,
	}, nil
}

// MarshalPhysical converts a protobuf Retention into a physical plan node.
func (n *Node_Retention) MarshalPhysical(nodeID ulid.ULID) (physical.Node, error) {
	return n.Retention.MarshalPhysical(nodeID)
}

// MarshalPhysical converts a protobuf Retention into a physical plan node. A
// cutoff of 0 becomes the zero time, so that the worker rejects a plan
// without a cutoff.
func (n *Retention) MarshalPhysical(nodeID ulid.ULID) (physical.Node, error) {
	var cutoff time.Time
	if n.CutoffUnixNanos != 0 {
		cutoff = time.Unix(0, n.CutoffUnixNanos).UTC()
	}
	return &physical.Retention{
		NodeID: nodeID,
		Tenant: n.Tenant,
		Cutoff: cutoff,
		Delete: n.Delete,
	}, nil
}
