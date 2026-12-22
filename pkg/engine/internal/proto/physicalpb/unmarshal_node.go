package physicalpb

import (
	fmt "fmt"
	"slices"

	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/engine/internal/proto/ulid"
)

type unmarshaler interface {
	UnmarshalPhysical(node physical.Node) error
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
func (n *Node) UnmarshalPhysical(from physical.Node) error {
	switch from.(type) {
	case *physical.IndexMerge:
		n.Kind = &Node_IndexMerge{}
	case *physical.LogMerge:
		n.Kind = &Node_LogMerge{}
	case *physical.IndexFilter:
		n.Kind = &Node_IndexFilter{}
	case *physical.DeletionSweep:
		n.Kind = &Node_DeletionSweep{}
	case *physical.Retention:
		n.Kind = &Node_Retention{}
	default:
		return fmt.Errorf("unsupported physical node type: %T", from)
	}

	n.Id = NodeID{Value: ulid.ULID(from.ID())}

	u, ok := n.Kind.(unmarshaler)
	if !ok {
		return fmt.Errorf("unsupported physical node type: %T", from)
	}
	return u.UnmarshalPhysical(from)
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
func (n *Node_IndexMerge) UnmarshalPhysical(from physical.Node) error {
	n.IndexMerge = new(IndexMerge)
	return n.IndexMerge.UnmarshalPhysical(from)
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
func (n *IndexMerge) UnmarshalPhysical(from physical.Node) error {
	indexMerge, ok := from.(*physical.IndexMerge)
	if !ok {
		return fmt.Errorf("unsupported physical node type: %T", from)
	}

	start, end := indexMerge.KeySpan.Encode()
	*n = IndexMerge{
		Tenant:                  indexMerge.Tenant,
		TocWindowStartUnixNanos: indexMerge.ToCWindowStart,
		StartPostingKey:         start,
		EndPostingKey:           end,
		StatsSourcePaths:        slices.Clone(indexMerge.StatsSources),
	}
	if indexMerge.KeySpan.IsAll() {
		n.Runs = copyRunRefs(indexMerge.Runs)
	} else {
		n.BoundedRuns = copyRunRefs(indexMerge.Runs)
	}
	return nil
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
func (n *Node_LogMerge) UnmarshalPhysical(from physical.Node) error {
	n.LogMerge = new(LogMerge)
	return n.LogMerge.UnmarshalPhysical(from)
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
func (n *LogMerge) UnmarshalPhysical(from physical.Node) error {
	logMerge, ok := from.(*physical.LogMerge)
	if !ok {
		return fmt.Errorf("unsupported physical node type: %T", from)
	}

	*n = LogMerge{
		Tenant:                  logMerge.Tenant,
		TocWindowStartUnixNanos: logMerge.ToCWindowStart,
		Runs:                    copyRunRefs(logMerge.Runs),
		KeyRange:                copyKeyRange(logMerge.KeyRange),
		InputBytes:              logMerge.InputBytes,
		OutputLevel:             logMerge.OutputLevel,
	}
	return nil
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
func (n *Node_IndexFilter) UnmarshalPhysical(from physical.Node) error {
	n.IndexFilter = new(IndexFilter)
	return n.IndexFilter.UnmarshalPhysical(from)
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
func (n *IndexFilter) UnmarshalPhysical(from physical.Node) error {
	indexFilter, ok := from.(*physical.IndexFilter)
	if !ok {
		return fmt.Errorf("unsupported physical node type: %T", from)
	}

	*n = IndexFilter{
		Tenant:                     indexFilter.Tenant,
		SourceIndexPaths:           slices.Clone(indexFilter.SourceIndexPaths),
		SourceIndexPathsInKeyOrder: indexFilter.SourcesInKeyOrder,
		ObjectPaths:                slices.Clone(indexFilter.ObjectPaths),
	}
	return nil
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
func (n *Node_DeletionSweep) UnmarshalPhysical(from physical.Node) error {
	n.DeletionSweep = new(DeletionSweep)
	return n.DeletionSweep.UnmarshalPhysical(from)
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
func (n *DeletionSweep) UnmarshalPhysical(from physical.Node) error {
	deletionSweep, ok := from.(*physical.DeletionSweep)
	if !ok {
		return fmt.Errorf("unsupported physical node type: %T", from)
	}

	*n = DeletionSweep{Tenant: deletionSweep.Tenant, Delete: deletionSweep.Delete}
	return nil
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
func (n *Node_Retention) UnmarshalPhysical(from physical.Node) error {
	n.Retention = new(Retention)
	return n.Retention.UnmarshalPhysical(from)
}

// UnmarshalPhysical reads from into n. Returns an error if the conversion fails
// or is unsupported.
//
// The zero time has no defined Unix nanosecond value, so it encodes the zero
// cutoff as 0. MarshalPhysical turns 0 back into the zero time, and the
// worker rejects the plan.
func (n *Retention) UnmarshalPhysical(from physical.Node) error {
	retention, ok := from.(*physical.Retention)
	if !ok {
		return fmt.Errorf("unsupported physical node type: %T", from)
	}

	var cutoff int64
	if !retention.Cutoff.IsZero() {
		cutoff = retention.Cutoff.UnixNano()
	}
	*n = Retention{Tenant: retention.Tenant, CutoffUnixNanos: cutoff, Delete: retention.Delete}
	return nil
}
