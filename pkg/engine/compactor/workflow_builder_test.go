package compactor

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/stretchr/testify/require"

	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	compactionv2pb "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2/proto"
	"github.com/grafana/loki/v3/pkg/engine/internal/executor"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
)

func TestReadCompactionResult(t *testing.T) {
	readErr := errors.New("worker failed after upload")
	mem := memory.NewCheckedAllocator(memory.DefaultAllocator)
	defer mem.AssertSize(t, 0)
	want := []v2.ResultArtifact{
		{Path: "indexes/result-a"},
		{Path: "indexes/result-b"},
	}
	resultRecord := func() arrow.RecordBatch {
		rec, err := v2.EncodeResultArtifacts(mem, want)
		require.NoError(t, err)
		return rec
	}
	emptyRecord := func() arrow.RecordBatch {
		builder := array.NewRecordBuilder(mem, v2.ResultRecordSchema)
		defer builder.Release()
		return builder.NewRecordBatch()
	}
	for _, tc := range []struct {
		name    string
		records []arrow.RecordBatch
		openErr error
		readErr error
		wantErr string
	}{
		{name: "success", records: []arrow.RecordBatch{resultRecord()}},
		{name: "missing", wantErr: "produced no result record"},
		{name: "nil record", records: []arrow.RecordBatch{nil}, wantErr: "missing record"},
		{name: "empty batch", records: []arrow.RecordBatch{emptyRecord()}, wantErr: "no rows"},
		{name: "multiple records", records: []arrow.RecordBatch{resultRecord(), resultRecord()}, wantErr: "more than one result record"},
		{name: "open failure", openErr: readErr, wantErr: "pipeline.Open"},
		{name: "read failure", readErr: readErr, wantErr: "pipeline.Read"},
		{name: "result then failure", records: []arrow.RecordBatch{resultRecord()}, readErr: readErr, wantErr: "pipeline.Read"},
		{name: "result then cancellation", records: []arrow.RecordBatch{resultRecord()}, readErr: context.Canceled, wantErr: "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pipeline := &resultTestPipeline{records: tc.records, openErr: tc.openErr, readErr: tc.readErr}
			got, err := readCompactionResult(context.Background(), pipeline)
			require.True(t, pipeline.closed)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, got, "failed tasks must not return a usable artifact")
				if tc.readErr != nil {
					require.ErrorIs(t, err, tc.readErr)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Equal(t, 2, pipeline.reads, "a result alone is not successful completion")
		})
	}
}

// resultTestPipeline transfers ownership of each returned record to the reader.
type resultTestPipeline struct {
	records []arrow.RecordBatch
	openErr error
	readErr error
	reads   int
	closed  bool
}

func (p *resultTestPipeline) Open(context.Context) error { return p.openErr }

func (p *resultTestPipeline) Read(context.Context) (arrow.RecordBatch, error) {
	p.reads++
	if len(p.records) > 0 {
		rec := p.records[0]
		p.records = p.records[1:]
		return rec, nil
	}
	if p.readErr != nil {
		return nil, p.readErr
	}
	return nil, executor.EOF
}

func (p *resultTestPipeline) Close() {
	p.closed = true
	for _, rec := range p.records {
		if rec != nil {
			rec.Release()
		}
	}
	p.records = nil
}

func TestReadCompactionResultCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pipeline := &resultTestPipeline{readErr: io.EOF}
	got, err := readCompactionResult(ctx, pipeline)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
	require.True(t, pipeline.closed)
}

func TestBuildIndexMergePlan_SingleRoot(t *testing.T) {
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC)
	task := &compactionv2pb.TaskSpec{
		Tenant: "t1",
		Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "i0", SectionIndex: 0}}},
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "i1", SectionIndex: 0}}},
		},
	}

	plan := buildIndexMergePlan("t1", window, indexMergeTask{spec: task})

	root, err := plan.Root()
	require.NoError(t, err, "plan must have exactly one root node")

	node, ok := root.(*physical.IndexMerge)
	require.True(t, ok, "root is %T, want *physical.IndexMerge", root)
	require.Equal(t, "t1", node.Tenant)
	require.Equal(t, window.UnixNano(), node.ToCWindowStart)
	require.Equal(t, task.Runs, node.Runs)
}

// TestBuildIndexMergePlan_AssignsFreshNodeID guards against a stale-ID
// bug where two builds of the same task accidentally share a NodeID. The
// workflow framework keys task tracking off the NodeID; collisions would
// cause manifest registration to fail with "stream/task already registered".
func TestBuildIndexMergePlan_AssignsFreshNodeID(t *testing.T) {
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC)
	task := &compactionv2pb.TaskSpec{
		Tenant: "t1",
		Runs:   []*compactionv2pb.RunRef{{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "i0", SectionIndex: 0}}}},
	}

	p1 := buildIndexMergePlan("t1", window, indexMergeTask{spec: task})
	p2 := buildIndexMergePlan("t1", window, indexMergeTask{spec: task})

	n1, err := p1.Root()
	require.NoError(t, err)
	n2, err := p2.Root()
	require.NoError(t, err)

	require.NotEqual(t, n1.ID(), n2.ID(), "every build must mint a fresh NodeID")
}

func TestBuildLogMergePlan(t *testing.T) {
	window := time.Date(2026, 5, 14, 0, 0, 0, 0, time.UTC)
	task := &compactionv2pb.TaskSpec{
		Tenant: "t1",
		Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "logs/log-0", SectionIndex: 0, MinKey: []string{"auth"}}}},
		},
		OutputLevel: 2,
	}

	plan := buildLogMergePlan("t1", window, task)

	root, err := plan.Root()
	require.NoError(t, err, "plan must have exactly one root node")

	node, ok := root.(*physical.LogMerge)
	require.True(t, ok, "root is %T, want *physical.LogMerge", root)
	require.Equal(t, "t1", node.Tenant)
	require.Equal(t, window.UnixNano(), node.ToCWindowStart)
	require.Equal(t, task.Runs, node.Runs)
	require.Equal(t, uint32(2), node.OutputLevel)

	task2 := &compactionv2pb.TaskSpec{
		Tenant: "t1",
		Runs:   []*compactionv2pb.RunRef{{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "obj2"}}}},
	}
	p2 := buildLogMergePlan("t1", window, task2)
	p2Root, err := p2.Root()
	require.NoError(t, err, "plan must have exactly one root node")

	require.NotEqual(t, root.ID(), p2Root.ID(), "every build must mint a fresh NodeID")
}

func TestBuildRetentionPlan(t *testing.T) {
	t.Run("returns a plan with one Retention root for the tenant and cutoff that deletes only when deleteExpired is true", func(t *testing.T) {
		cutoff := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
		for _, deleteExpired := range []bool{false, true} {
			root, err := buildRetentionPlan("t1", cutoff, deleteExpired).Root()
			require.NoError(t, err)
			require.Equal(t, &physical.Retention{NodeID: root.ID(), Tenant: "t1", Cutoff: cutoff, Delete: deleteExpired}, root)
		}
	})
}

func TestBuildDeletionSweepPlan(t *testing.T) {
	t.Run("returns a plan with one DeletionSweep root for the tenant that deletes only when deleteCandidates is true", func(t *testing.T) {
		for _, deleteCandidates := range []bool{false, true} {
			root, err := buildDeletionSweepPlan("t1", deleteCandidates).Root()
			require.NoError(t, err)
			require.Equal(t, &physical.DeletionSweep{NodeID: root.ID(), Tenant: "t1", Delete: deleteCandidates}, root)
		}
	})

	t.Run("mints a fresh NodeID for every build", func(t *testing.T) {
		n1, err := buildDeletionSweepPlan("t1", false).Root()
		require.NoError(t, err)
		n2, err := buildDeletionSweepPlan("t1", false).Root()
		require.NoError(t, err)
		require.NotEqual(t, n1.ID(), n2.ID())
	})
}

func TestBuildIndexFilterPlan(t *testing.T) {
	t.Run("returns a plan with one IndexFilter root that says its source paths are in key order", func(t *testing.T) {
		root, err := buildIndexFilterPlan("t1", []string{"indexes/a", "indexes/b"}, []string{"logs/a"}).Root()
		require.NoError(t, err)
		node, ok := root.(*physical.IndexFilter)
		require.True(t, ok, "root is %T", root)
		require.Equal(t, "t1", node.Tenant)
		require.Equal(t, []string{"indexes/a", "indexes/b"}, node.SourceIndexPaths)
		require.Equal(t, []string{"logs/a"}, node.ObjectPaths)
		require.True(t, node.SourcesInKeyOrder)
	})
}
