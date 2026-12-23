package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/bits-and-blooms/bloom/v3"
	"github.com/go-kit/log"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	compactionv2pb "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2/proto"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/labelencoding"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	iter "github.com/grafana/loki/v3/pkg/iter/v2"
	"github.com/grafana/loki/v3/pkg/scratch"
	"github.com/grafana/loki/v3/pkg/util/loser"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// intRecord is a simple test record for the merge heap tests.
type intRecord struct {
	Key int
	Val string
}

// testSequence is a simple sequence[intRecord] for testing.
type testSequence struct {
	idx       int
	records   []intRecord
	index     int
	cur       intRecord
	err       error
	exhausted bool
}

func newTestSequence(records ...intRecord) *testSequence {
	return &testSequence{
		idx:     0,
		records: records,
		index:   0,
	}
}

func newTestSequenceWithIndex(idx int, records ...intRecord) *testSequence {
	return &testSequence{
		idx:     idx,
		records: records,
		index:   0,
	}
}

func (p *testSequence) Next() bool {
	if p.exhausted {
		return false
	}
	if p.index >= len(p.records) {
		p.exhausted = true
		return false
	}
	p.cur = p.records[p.index]
	p.index++
	return true
}

func (p *testSequence) At() intRecord {
	return p.cur
}

func (p *testSequence) Err() error {
	return p.err
}

func (p *testSequence) Index() int {
	return p.idx
}

func (p *testSequence) Close() error {
	return nil
}

var _ sequence[intRecord] = (*testSequence)(nil)

// trackingSequence wraps a sequence and tracks whether Close() was called.
type trackingSequence[R any] struct {
	underlying sequence[R]
	closed     bool
}

func newTrackingSequence[R any](underlying sequence[R]) *trackingSequence[R] {
	return &trackingSequence[R]{underlying: underlying, closed: false}
}

func (p *trackingSequence[R]) Next() bool {
	return p.underlying.Next()
}

func (p *trackingSequence[R]) At() R {
	return p.underlying.At()
}

func (p *trackingSequence[R]) Err() error {
	return p.underlying.Err()
}

func (p *trackingSequence[R]) Index() int {
	return p.underlying.Index()
}

func (p *trackingSequence[R]) Close() error {
	p.closed = true
	return p.underlying.Close()
}

func (p *trackingSequence[R]) wasClosed() bool {
	return p.closed
}

var _ sequence[intRecord] = (*trackingSequence[intRecord])(nil)

// drainMerge drives a K-way merge over the given sequences using the same
// loser-tree helpers as the production merge sites (heapAt, heapLess,
// closeSeq). It yields every record in sorted order to fn; iteration stops
// early when fn returns false. It mirrors the inlined loop in
// mergePostingsInto / mergeStatsInto so those helpers stay tested
// without a dedicated merge function.
func drainMerge[R any](ctx context.Context, groups []sequence[R], cmp func(a, b R) int, fn func(R) bool) error {
	tree := loser.New(groups, heapVal[R]{isMax: true}, heapAt[R], heapLess(cmp), closeSeq[R])
	defer tree.Close()

	for tree.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !fn(tree.Winner().At()) {
			return nil
		}
	}

	for _, g := range groups {
		if err := g.Err(); err != nil {
			return err
		}
	}
	return nil
}

// TestMerge_DistinctKeys tests merging two sequences with distinct keys.
func TestMerge_DistinctKeys(t *testing.T) {
	ctx := context.Background()

	// Two sequences: {1,3,5} and {2,4,6}
	seq1 := newTestSequence(
		intRecord{Key: 1, Val: "a"},
		intRecord{Key: 3, Val: "c"},
		intRecord{Key: 5, Val: "e"},
	)
	seq2 := newTestSequence(
		intRecord{Key: 2, Val: "b"},
		intRecord{Key: 4, Val: "d"},
		intRecord{Key: 6, Val: "f"},
	)

	cmp := func(a, b intRecord) int {
		if a.Key < b.Key {
			return -1
		} else if a.Key > b.Key {
			return 1
		}
		return 0
	}

	expected := []intRecord{
		{Key: 1, Val: "a"},
		{Key: 2, Val: "b"},
		{Key: 3, Val: "c"},
		{Key: 4, Val: "d"},
		{Key: 5, Val: "e"},
		{Key: 6, Val: "f"},
	}

	var actual []intRecord
	err := drainMerge(ctx, []sequence[intRecord]{seq1, seq2}, cmp, func(rec intRecord) bool {
		actual = append(actual, rec)
		return true
	})
	require.NoError(t, err)
	require.Equal(t, expected, actual)
}

// TestMerge_EqualKeysStableOrder verifies that equal-key records are emitted
// in stable group-index order (the merge no longer reduces; collision handling
// lives in the consumers).
func TestMerge_EqualKeysStableOrder(t *testing.T) {
	ctx := context.Background()

	// Two sequences, each with {1, 3}
	seq1 := newTestSequenceWithIndex(0,
		intRecord{Key: 1, Val: "a1"},
		intRecord{Key: 3, Val: "a3"},
	)
	seq2 := newTestSequenceWithIndex(1,
		intRecord{Key: 1, Val: "b1"},
		intRecord{Key: 3, Val: "b3"},
	)

	cmp := func(a, b intRecord) int {
		if a.Key < b.Key {
			return -1
		} else if a.Key > b.Key {
			return 1
		}
		return 0
	}

	// Every record is yielded; equal keys come out lower-group-index first.
	expected := []intRecord{
		{Key: 1, Val: "a1"},
		{Key: 1, Val: "b1"},
		{Key: 3, Val: "a3"},
		{Key: 3, Val: "b3"},
	}

	var actual []intRecord
	err := drainMerge(ctx, []sequence[intRecord]{seq1, seq2}, cmp, func(rec intRecord) bool {
		actual = append(actual, rec)
		return true
	})
	require.NoError(t, err)
	require.Equal(t, expected, actual)
}

// TestMerge_EmptySequences tests merging empty sequences.
func TestMerge_EmptySequences(t *testing.T) {
	ctx := context.Background()

	seq1 := newTestSequence()
	seq2 := newTestSequence()

	cmp := func(a, b intRecord) int {
		if a.Key < b.Key {
			return -1
		} else if a.Key > b.Key {
			return 1
		}
		return 0
	}

	var actual []intRecord
	err := drainMerge(ctx, []sequence[intRecord]{seq1, seq2}, cmp, func(rec intRecord) bool {
		actual = append(actual, rec)
		return true
	})
	require.NoError(t, err)
	require.Len(t, actual, 0)
}

// TestMerge_ContextCancelled tests that context cancellation is honored.
func TestMerge_ContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	seq1 := newTestSequence(intRecord{Key: 1, Val: "a"})
	seq2 := newTestSequence(intRecord{Key: 2, Val: "b"})

	cmp := func(a, b intRecord) int {
		if a.Key < b.Key {
			return -1
		} else if a.Key > b.Key {
			return 1
		}
		return 0
	}

	err := drainMerge(ctx, []sequence[intRecord]{seq1, seq2}, cmp, func(_ intRecord) bool {
		return true
	})
	require.Equal(t, context.Canceled, err)
}

// TestMerge_ClosesAllSequencesOnEarlyStop tests that merge closes all sequences when the caller stops iteration early.
func TestMerge_ClosesAllSequencesOnEarlyStop(t *testing.T) {
	ctx := context.Background()

	// Create tracking sequences
	seq1 := newTrackingSequence[intRecord](newTestSequence(
		intRecord{Key: 1, Val: "a"},
		intRecord{Key: 3, Val: "c"},
		intRecord{Key: 5, Val: "e"},
	))
	seq2 := newTrackingSequence[intRecord](newTestSequence(
		intRecord{Key: 2, Val: "b"},
		intRecord{Key: 4, Val: "d"},
		intRecord{Key: 6, Val: "f"},
	))

	cmp := func(a, b intRecord) int {
		if a.Key < b.Key {
			return -1
		} else if a.Key > b.Key {
			return 1
		}
		return 0
	}

	// Iterate and stop after the 2nd record
	var count int
	err := drainMerge(ctx, []sequence[intRecord]{seq1, seq2}, cmp, func(_ intRecord) bool {
		count++
		return count < 2 // Stop after 2 records
	})
	require.NoError(t, err)
	require.Equal(t, 2, count)

	// Both sequences should be closed
	require.True(t, seq1.wasClosed(), "seq1 should be closed")
	require.True(t, seq2.wasClosed(), "seq2 should be closed")
}

// TestMerge_ClosesAllSequencesOnReadError tests that merge closes all sequences when a read error occurs.
func TestMerge_ClosesAllSequencesOnReadError(t *testing.T) {
	ctx := context.Background()

	// Create a sequence that returns an error
	errorSeq := &errorSequence[intRecord]{}
	trackingErrorSeq := newTrackingSequence[intRecord](errorSeq)

	// Create a normal tracking sequence
	trackingNormalSeq := newTrackingSequence[intRecord](newTestSequence(
		intRecord{Key: 1, Val: "a"},
	))

	cmp := func(a, b intRecord) int {
		if a.Key < b.Key {
			return -1
		} else if a.Key > b.Key {
			return 1
		}
		return 0
	}

	// Try to iterate; should get an error
	err := drainMerge(ctx, []sequence[intRecord]{trackingErrorSeq, trackingNormalSeq}, cmp, func(_ intRecord) bool {
		return true
	})
	require.Error(t, err)

	// Both sequences should be closed
	require.True(t, trackingErrorSeq.wasClosed(), "error sequence should be closed")
	require.True(t, trackingNormalSeq.wasClosed(), "normal sequence should be closed")
}

// TestMerge_ClosesAllSequencesOnContextCancel tests that merge closes all sequences when context is cancelled.
func TestMerge_ClosesAllSequencesOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	// Create tracking sequences
	seq1 := newTrackingSequence[intRecord](newTestSequence(
		intRecord{Key: 1, Val: "a"},
		intRecord{Key: 3, Val: "c"},
	))
	seq2 := newTrackingSequence[intRecord](newTestSequence(
		intRecord{Key: 2, Val: "b"},
		intRecord{Key: 4, Val: "d"},
	))

	cmp := func(a, b intRecord) int {
		if a.Key < b.Key {
			return -1
		} else if a.Key > b.Key {
			return 1
		}
		return 0
	}

	// Start iteration and cancel after first record
	var count int
	err := drainMerge(ctx, []sequence[intRecord]{seq1, seq2}, cmp, func(_ intRecord) bool {
		count++
		if count == 1 {
			cancel()
		}
		return true
	})
	require.Equal(t, context.Canceled, err)

	// Both sequences should be closed
	require.True(t, seq1.wasClosed(), "seq1 should be closed")
	require.True(t, seq2.wasClosed(), "seq2 should be closed")
}

// errorSequence is a test sequence that always returns an error.
type errorSequence[R any] struct {
	exhausted bool
}

func (p *errorSequence[R]) Next() bool {
	if !p.exhausted {
		p.exhausted = true
	}
	return false
}

func (p *errorSequence[R]) At() R {
	var zero R
	return zero
}

func (p *errorSequence[R]) Err() error {
	return io.ErrUnexpectedEOF
}

func (p *errorSequence[R]) Index() int {
	return 0
}

func (p *errorSequence[R]) Close() error {
	return nil
}

func (p *errorSequence[R]) Exhausted() bool {
	return p.exhausted
}

// TestExecuteIndexMerge_Smoke_BothKinds smoke tests the full merge path: builds
// a source index object with both postings and stats sections, runs the merge
// executor, and verifies the output contains both section types with merged data.
func TestExecuteIndexMerge_Smoke_BothKinds(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()

	// 1. Build and upload a source index object containing both postings and stats sections.
	srcPath := "source/index-0.dat"
	buildSourceIndexWithBothKinds(t, bucket, "tenant-1", srcPath)

	// 2. Construct an IndexMerge node with a single RunRef referencing the source object.
	//    The SectionIndex is a placeholder; the executor scans all sections.
	node := &physical.IndexMerge{
		NodeID:         ulid.Make(),
		Tenant:         "tenant-1",
		ToCWindowStart: 0,
		Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{
				{ObjectPath: srcPath, SectionIndex: 0}, // SectionIndex is a placeholder; executor scans all
			}},
		},
	}

	// 3. Create executor context and run the merger.
	execCtx := newTestExecutorContext(t, bucket)
	artifacts, err := oneArtifact(t)(execCtx.doIndexMerge(ctx, node))
	require.NoError(t, err)

	// 4. Verify an artifact was produced and contains both section kinds.
	require.NoError(t, artifacts.Validate())
	outputPath := artifacts.Path

	exists, err := bucket.Exists(ctx, outputPath)
	require.NoError(t, err)
	require.True(t, exists, "output object must exist")

	outObj := openObjectFromBucket(ctx, t, bucket, outputPath)
	var sawPostings, sawStats bool
	for _, sec := range outObj.Sections() {
		if postings.CheckSection(sec) {
			sawPostings = true
		}
		if stats.CheckSection(sec) {
			sawStats = true
		}
	}
	require.True(t, sawPostings, "output must contain a postings section")
	require.True(t, sawStats, "output must contain a stats section")
}

func TestDoIndexMerge_CompactedIndexCloseErrorPropagates(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()

	srcPath := "source/index-0.dat"
	buildSourceIndexWithBothKinds(t, bucket, "tenant-1", srcPath)

	node := &physical.IndexMerge{
		NodeID:         ulid.Make(),
		Tenant:         "tenant-1",
		ToCWindowStart: 0,
		Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: srcPath, SectionIndex: 0}}},
		},
	}

	execCtx := newTestExecutorContext(t, bucket)
	execCtx.scratchStore = removeFailingStore{execCtx.scratchStore}

	_, err := execCtx.doIndexMerge(ctx, node)
	require.Error(t, err, "a failing closer must surface as an error, not be dropped")
	require.ErrorContains(t, err, "scratch remove failed")
}

func TestDoIndexMerge(t *testing.T) {
	const tenant = "tenant-1"
	srcPath := "source/index-0.dat"
	bucket := objstore.NewInMemBucket()
	buildSourceIndexWithBothKinds(t, bucket, tenant, srcPath)
	node := &physical.IndexMerge{
		NodeID: ulid.Make(),
		Tenant: tenant,
		Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: srcPath, SectionIndex: 0}}},
		},
	}

	twoSources := func(pathA, pathB string) *physical.IndexMerge {
		return &physical.IndexMerge{
			NodeID: ulid.Make(),
			Tenant: tenant,
			Runs: []*compactionv2pb.RunRef{
				{Sections: []*compactionv2pb.SectionRef{{ObjectPath: pathA, SectionIndex: 0}}},
				{Sections: []*compactionv2pb.SectionRef{{ObjectPath: pathB, SectionIndex: 0}}},
			},
		}
	}
	statRow := func(schema string, labels map[string]string) stats.Stat {
		return stats.Stat{
			ObjectPath: "log-X", SortSchema: schema, Labels: labels,
			MinTimestamp: 100, MaxTimestamp: 200, RowCount: 10, UncompressedSize: 1000,
		}
	}

	t.Run("returns an error when the source indexes record different layouts", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildSourceStatsObject(t, bucket, tenant, "source/index-a.dat", streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service", "label:job"}),
			[]stats.Stat{statRow("label:service,label:job", map[string]string{"service": "api", "job": "j1"})})
		buildSourceStatsObject(t, bucket, tenant, "source/index-b.dat", streams.NewLayout(streams.DefaultShardLayout(), []string{"label:job", "label:service"}),
			[]stats.Stat{statRow("label:job,label:service", map[string]string{"job": "j1", "service": "api"})})

		_, err := newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat"))
		require.ErrorContains(t, err, "has stream layout")
	})

	t.Run("returns an error when only some source indexes record a layout", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildSourceStatsObject(t, bucket, tenant, "source/index-a.dat", streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"}),
			[]stats.Stat{statRow("label:service", map[string]string{"service": "api"})})
		buildSourcePostingsObject(t, bucket, tenant, "source/index-b.dat", []postings.LabelObservation{{
			ObjectPath: "log-Y", ColumnName: "service", LabelValue: "api", StreamID: 1,
			Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
		}})

		_, err := newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat"))
		require.ErrorContains(t, err, "records no stream layout")
	})

	atLevel := func(level uint32) []dataobj.BuilderOption {
		return []dataobj.BuilderOption{dataobj.WithSizeLeveledCompaction(dataobj.SizeLeveledCompaction{Level: level})}
	}
	statsLayout := streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"})

	t.Run("records the level of its source indexes in the file metadata of its output", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		for _, path := range []string{"source/index-a.dat", "source/index-b.dat"} {
			buildSourceStatsObjectWithOptions(t, bucket, tenant, path, statsLayout, []stats.Stat{statRow("label:service", map[string]string{"service": path})}, atLevel(3))
		}

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat")))
		require.NoError(t, err)

		obj, err := dataobj.FromBucket(t.Context(), bucket, artifact.Path, 0)
		require.NoError(t, err)
		got, ok := obj.SizeLeveledCompaction()
		require.True(t, ok)
		require.Equal(t, dataobj.SizeLeveledCompaction{Level: 3}, got)
	})

	t.Run("records the level of the source indexes that record one when others record none", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildSourceStatsObjectWithOptions(t, bucket, tenant, "source/index-a.dat", statsLayout, []stats.Stat{statRow("label:service", map[string]string{"service": "a"})}, atLevel(3))
		buildSourceStatsObject(t, bucket, tenant, "source/index-b.dat", statsLayout, []stats.Stat{statRow("label:service", map[string]string{"service": "b"})})

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat")))
		require.NoError(t, err)

		obj, err := dataobj.FromBucket(t.Context(), bucket, artifact.Path, 0)
		require.NoError(t, err)
		got, ok := obj.SizeLeveledCompaction()
		require.True(t, ok)
		require.Equal(t, dataobj.SizeLeveledCompaction{Level: 3}, got)
	})

	t.Run("records level 1 when the source indexes record level 0", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildSourceStatsObjectWithOptions(t, bucket, tenant, "source/index-a.dat", statsLayout, []stats.Stat{statRow("label:service", map[string]string{"service": "a"})}, atLevel(0))
		buildSourceStatsObjectWithOptions(t, bucket, tenant, "source/index-b.dat", statsLayout, []stats.Stat{statRow("label:service", map[string]string{"service": "b"})}, atLevel(0))

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat")))
		require.NoError(t, err)

		obj, err := dataobj.FromBucket(t.Context(), bucket, artifact.Path, 0)
		require.NoError(t, err)
		got, ok := obj.SizeLeveledCompaction()
		require.True(t, ok)
		require.Equal(t, dataobj.SizeLeveledCompaction{Level: 1}, got)
	})

	t.Run("returns an error when the source indexes record different levels", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildSourceStatsObjectWithOptions(t, bucket, tenant, "source/index-a.dat", statsLayout, []stats.Stat{statRow("label:service", map[string]string{"service": "a"})}, atLevel(2))
		buildSourceStatsObjectWithOptions(t, bucket, tenant, "source/index-b.dat", statsLayout, []stats.Stat{statRow("label:service", map[string]string{"service": "b"})}, atLevel(3))

		_, err := newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat"))
		require.ErrorContains(t, err, "has size level")
	})

	t.Run("records level 1 when no source index records a level", func(t *testing.T) {
		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), node))
		require.NoError(t, err)

		obj, err := dataobj.FromBucket(t.Context(), bucket, artifact.Path, 0)
		require.NoError(t, err)
		got, ok := obj.SizeLeveledCompaction()
		require.True(t, ok)
		require.Equal(t, dataobj.SizeLeveledCompaction{Level: 1}, got)
	})

	t.Run("reports the posting key bounds of the postings rows of its output", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		observe := func(column string, ts int64) postings.LabelObservation {
			return postings.LabelObservation{
				ObjectPath: "log-X", ColumnName: column, LabelValue: "v", StreamID: 1,
				Time: postings.At(time.Unix(0, ts)), UncompressedSize: 100,
			}
		}
		buildSourcePostingsObject(t, bucket, tenant, "source/index-a.dat", []postings.LabelObservation{observe("env", 300), observe("app", 200)})
		buildSourcePostingsObject(t, bucket, tenant, "source/index-b.dat", []postings.LabelObservation{observe("zone", 100)})

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat")))
		require.NoError(t, err)
		require.Equal(t, postings.Key{Kind: postings.KindLabel, ColumnName: "app", LabelValue: "v"}, artifact.PostingKeys.Min())
		require.Equal(t, postings.Key{Kind: postings.KindLabel, ColumnName: "zone", LabelValue: "v"}, artifact.PostingKeys.Max())
	})

	t.Run("returns an error when two source indexes give one logs section different time ranges for a posting", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		observe := func(logObject string, ts int64) postings.LabelObservation {
			return postings.LabelObservation{
				ObjectPath: logObject, ColumnName: "service", LabelValue: "api", StreamID: 1,
				Time: postings.At(time.Unix(0, ts)), UncompressedSize: 100,
			}
		}
		buildSourcePostingsObject(t, bucket, tenant, "source/index-a.dat", []postings.LabelObservation{observe("log-A", 100)})
		buildSourcePostingsObject(t, bucket, tenant, "source/index-b.dat", []postings.LabelObservation{observe("log-B", 200), observe("log-A", 300)})

		_, err := newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat"))
		require.ErrorContains(t, err, `object "log-A", section 0 have different time ranges`)
	})

	t.Run("reports no posting key bounds when its output has no postings rows", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		buildSourceStatsObject(t, bucket, tenant, "source/index-a.dat", streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"}),
			[]stats.Stat{statRow("label:service", map[string]string{"service": "api"})})
		buildSourceStatsObject(t, bucket, tenant, "source/index-b.dat", streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"}),
			[]stats.Stat{statRow("label:service", map[string]string{"service": "web"})})

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat")))
		require.NoError(t, err)
		require.True(t, artifact.PostingKeys.IsZero())
	})

	t.Run("merges the stats rows of a source with those of a source that has an empty stats section that records the same layout", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		layout := streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"})
		buildSourceStatsObject(t, bucket, tenant, "source/index-a.dat", layout,
			[]stats.Stat{statRow("label:service", map[string]string{"service": "api"})})
		postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
		postingsBuilder.SetTenant(tenant)
		postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
			ObjectPath: "log-X", ColumnName: "service", LabelValue: "api", StreamID: 1,
			Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
		})
		uploadSections(t, bucket, "source/index-b.dat", stats.NewLayoutSectionBuilder(tenant, layout), postingsBuilder)

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat")))
		require.NoError(t, err)
		require.Len(t, readStatsRowsFromBucket(t.Context(), t, bucket, artifact.Path), 1)
		got, ok, err := indexobj.TenantLayout(t.Context(), openObjectFromBucket(t.Context(), t, bucket, artifact.Path), tenant)
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, got.Equal(layout))
	})

	t.Run("records the layout of sources that have only empty stats sections", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		layout := streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"})
		for _, path := range []string{"source/index-a.dat", "source/index-b.dat"} {
			postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
			postingsBuilder.SetTenant(tenant)
			postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
				ObjectPath: path + "/log", ColumnName: "service", LabelValue: "api", StreamID: 1,
				Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
			})
			uploadSections(t, bucket, path, stats.NewLayoutSectionBuilder(tenant, layout), postingsBuilder)
		}

		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), twoSources("source/index-a.dat", "source/index-b.dat")))
		require.NoError(t, err)
		require.Empty(t, readStatsRowsFromBucket(t.Context(), t, bucket, artifact.Path))
		got, ok, err := indexobj.TenantLayout(t.Context(), openObjectFromBucket(t.Context(), t, bucket, artifact.Path), tenant)
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, got.Equal(layout))
	})

	t.Run("writes a run of several index objects that together hold the rows of an output of one index object", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		layout := streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"})
		for i, path := range []string{"source/index-a.dat", "source/index-b.dat"} {
			postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
			postingsBuilder.SetTenant(tenant)
			for j := range 150 {
				postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
					ObjectPath: fmt.Sprintf("log-%d", i), ColumnName: fmt.Sprintf("c%04d", 2*j+i), LabelValue: "v", StreamID: 1,
					Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
				})
			}
			statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), layout)
			statsBuilder.SetTenant(tenant)
			statsBuilder.Append(stats.Stat{
				ObjectPath: fmt.Sprintf("log-%d", i), SortSchema: "label:service", Labels: map[string]string{"service": "api"},
				MinTimestamp: 100, MaxTimestamp: 200, RowCount: 1, UncompressedSize: 100,
			})
			uploadSections(t, bucket, path, postingsBuilder, statsBuilder)
		}
		node := twoSources("source/index-a.dat", "source/index-b.dat")

		single, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), node))
		require.NoError(t, err)
		artifacts, err := newSplittingContext(t, bucket).doIndexMerge(t.Context(), node)
		require.NoError(t, err)
		require.Greater(t, len(artifacts), 1)

		var gotPostings []postings.Row
		var gotStats []stats.Stat
		for i, artifact := range artifacts {
			if i > 0 {
				require.Negative(t, artifacts[i-1].PostingKeys.Max().Compare(artifact.PostingKeys.Min()))
			}
			gotPostings = append(gotPostings, readAllPostingsRowsFromBucket(t.Context(), t, bucket, artifact.Path)...)
			gotStats = append(gotStats, readAllStatsRowsFromBucket(t, bucket, artifact.Path)...)
		}
		require.Equal(t, readAllPostingsRowsFromBucket(t.Context(), t, bucket, single.Path), gotPostings)
		require.Equal(t, readAllStatsRowsFromBucket(t, bucket, single.Path), gotStats)
	})

	keySpanSources := func(t *testing.T, bucket objstore.Bucket, layout streams.Layout) *physical.IndexMerge {
		t.Helper()
		for i, path := range []string{"source/index-a.dat", "source/index-b.dat"} {
			postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
			postingsBuilder.SetTenant(tenant)
			for _, column := range []string{"app", "env", "zone"} {
				postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
					ObjectPath: fmt.Sprintf("log-%d", i), ColumnName: column, LabelValue: fmt.Sprintf("v%d", i), StreamID: 1,
					Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
				})
			}
			statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), layout)
			statsBuilder.SetTenant(tenant)
			statsBuilder.Append(stats.Stat{
				ObjectPath: fmt.Sprintf("log-%d", i), SortSchema: "label:service", Labels: map[string]string{"service": "api"},
				MinTimestamp: 100, MaxTimestamp: 200, RowCount: 1, UncompressedSize: 100,
			})
			uploadSections(t, bucket, path, postingsBuilder, statsBuilder)
		}
		return twoSources("source/index-a.dat", "source/index-b.dat")
	}
	keySpan := func(t *testing.T, start, end *postings.Key) postings.KeySpan {
		t.Helper()
		span, err := postings.NewKeySpan(start, end)
		require.NoError(t, err)
		return span
	}
	envKey := postings.Key{Kind: postings.KindLabel, ColumnName: "env"}
	zoneKey := postings.Key{Kind: postings.KindLabel, ColumnName: "zone"}

	layout := streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"})
	readRows := func(t *testing.T, bucket objstore.Bucket, node *physical.IndexMerge) (v2.ResultArtifact, []postings.Row, []stats.Stat) {
		t.Helper()
		artifact, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), node))
		require.NoError(t, err)
		return artifact, readAllPostingsRowsFromBucket(t.Context(), t, bucket, artifact.Path), readAllStatsRowsFromBucket(t, bucket, artifact.Path)
	}
	postingKeys := func(rows []postings.Row) []postings.Key {
		keys := make([]postings.Key, len(rows))
		for i, row := range rows {
			keys[i] = row.Key()
		}
		return keys
	}
	labelKey := func(column, value string) postings.Key {
		return postings.Key{Kind: postings.KindLabel, ColumnName: column, LabelValue: value}
	}

	t.Run("merges only the postings rows in its key span and writes no stats rows but records the layout when it has no stats sources", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		node := keySpanSources(t, bucket, layout)
		node.KeySpan = keySpan(t, &envKey, &zoneKey)

		artifact, rows, statRows := readRows(t, bucket, node)
		require.Equal(t, []postings.Key{labelKey("env", "v0"), labelKey("env", "v1")}, postingKeys(rows))
		require.Equal(t, labelKey("env", "v0"), artifact.PostingKeys.Min())
		require.Equal(t, labelKey("env", "v1"), artifact.PostingKeys.Max())
		require.Empty(t, statRows)
		got, ok, err := indexobj.TenantLayout(t.Context(), openObjectFromBucket(t.Context(), t, bucket, artifact.Path), tenant)
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, got.Equal(layout))
	})

	t.Run("writes only the stats rows of its stats sources when its key span has bounds", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		node := keySpanSources(t, bucket, layout)
		node.KeySpan = keySpan(t, &zoneKey, nil)
		node.StatsSources = []string{"source/index-b.dat"}

		_, rows, statRows := readRows(t, bucket, node)
		require.Equal(t, []postings.Key{labelKey("zone", "v0"), labelKey("zone", "v1")}, postingKeys(rows))
		require.Len(t, statRows, 1)
		require.Equal(t, "log-1", statRows[0].ObjectPath)
	})

	twoPostingsSections := func(t *testing.T, bucket objstore.Bucket) string {
		t.Helper()
		var observations []postings.LabelObservation
		for _, column := range []string{"app", "zone"} {
			observations = append(observations, postings.LabelObservation{
				ObjectPath: "log-" + column, ColumnName: column, LabelValue: "v", StreamID: 1,
				Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
			})
		}
		buildSourcePostingsObjectSized(t, bucket, tenant, "source/index-a.dat", 1, observations)
		sections := openObjectFromBucket(t.Context(), t, bucket, "source/index-a.dat").Sections()
		require.Len(t, sections, 2, "a section size of 1 puts each posting key in a section of its own")
		return "source/index-a.dat"
	}
	refsTo := func(path string, sectionIndexes ...int64) []*compactionv2pb.RunRef {
		run := &compactionv2pb.RunRef{}
		for _, index := range sectionIndexes {
			run.Sections = append(run.Sections, &compactionv2pb.SectionRef{ObjectPath: path, SectionIndex: index})
		}
		return []*compactionv2pb.RunRef{run}
	}

	t.Run("reads only the referenced postings sections when its key span has bounds", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		path := twoPostingsSections(t, bucket)
		node := &physical.IndexMerge{NodeID: ulid.Make(), Tenant: tenant, Runs: refsTo(path, 1), KeySpan: keySpan(t, nil, &zoneKey)}

		_, err := newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), node)
		require.ErrorIs(t, err, indexobj.ErrBuilderEmpty, "the referenced section holds only zone, which is outside the span")

		node.Runs = refsTo(path, 0)
		_, rows, _ := readRows(t, bucket, node)
		require.Equal(t, []postings.Key{labelKey("app", "v")}, postingKeys(rows))
	})

	t.Run("reads every postings section of a referenced object when it merges every key", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		path := twoPostingsSections(t, bucket)
		node := &physical.IndexMerge{NodeID: ulid.Make(), Tenant: tenant, Runs: refsTo(path, 0)}

		_, rows, _ := readRows(t, bucket, node)
		require.Equal(t, []postings.Key{labelKey("app", "v"), labelKey("zone", "v")}, postingKeys(rows))
	})

	t.Run("returns an error when its key span has bounds and a referenced section is not a postings section", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		path := twoPostingsSections(t, bucket)
		node := &physical.IndexMerge{NodeID: ulid.Make(), Tenant: tenant, Runs: refsTo(path, 0, 7), KeySpan: keySpan(t, nil, &zoneKey)}

		_, err := newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), node)
		require.ErrorContains(t, err, "1 of the 2 referenced sections are not postings sections")
	})

	disjointRun := func(t *testing.T, bucket objstore.Bucket) []*compactionv2pb.SectionRef {
		t.Helper()
		for path, column := range map[string]string{"source/run-a.dat": "app", "source/run-z.dat": "zone"} {
			buildSourcePostingsObject(t, bucket, tenant, path, []postings.LabelObservation{{
				ObjectPath: "log-" + column, ColumnName: column, LabelValue: "v", StreamID: 1,
				Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
			}})
		}
		return []*compactionv2pb.SectionRef{{ObjectPath: "source/run-a.dat"}, {ObjectPath: "source/run-z.dat"}}
	}

	t.Run("reads the index objects of one run as one sequence and merges it with the other runs", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		run := disjointRun(t, bucket)
		buildSourcePostingsObject(t, bucket, tenant, "source/other.dat", []postings.LabelObservation{{
			ObjectPath: "log-other", ColumnName: "env", LabelValue: "v", StreamID: 1,
			Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
		}})
		node := &physical.IndexMerge{NodeID: ulid.Make(), Tenant: tenant, Runs: []*compactionv2pb.RunRef{
			{Sections: run},
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "source/other.dat"}}},
		}}

		_, runs, _, err := newTestExecutorContext(t, bucket).classifyRuns(t.Context(), node)
		require.NoError(t, err)
		require.Len(t, postingsSequences(t.Context(), runs, postings.KeySpan{}, nil), 2, "one sequence for each run, not for each index object")

		_, rows, _ := readRows(t, bucket, node)
		require.Equal(t, []postings.Key{labelKey("app", "v"), labelKey("env", "v"), labelKey("zone", "v")}, postingKeys(rows))
	})

	t.Run("returns an error when the index objects of one run overlap in key order", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		for _, path := range []string{"source/wide-a.dat", "source/wide-b.dat"} {
			var observations []postings.LabelObservation
			for _, column := range []string{"app", "zone"} {
				observations = append(observations, postings.LabelObservation{
					ObjectPath: path + "/log", ColumnName: column, LabelValue: "v", StreamID: 1,
					Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
				})
			}
			buildSourcePostingsObject(t, bucket, tenant, path, observations)
		}
		node := &physical.IndexMerge{NodeID: ulid.Make(), Tenant: tenant, Runs: []*compactionv2pb.RunRef{{Sections: []*compactionv2pb.SectionRef{
			{ObjectPath: "source/wide-a.dat"}, {ObjectPath: "source/wide-b.dat"},
		}}}}

		_, err := newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), node)
		require.ErrorContains(t, err, `a row of section 1/2 of the sequence, of object "source/wide-b.dat", sorts below the row before it, of object "source/wide-a.dat"`)
	})

	t.Run("returns an error when an index object is in two runs", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		run := disjointRun(t, bucket)
		require.Len(t, run, 2)
		node := &physical.IndexMerge{NodeID: ulid.Make(), Tenant: tenant, Runs: []*compactionv2pb.RunRef{
			{Sections: run[:1]},
			{Sections: run},
		}}

		_, err := newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), node)
		require.ErrorContains(t, err, `object "source/run-a.dat" of run 1 appears in more than one place of the runs of the merge, also in run 0`)
	})

	t.Run("returns an error when the sections of an index object are not next to each other in its run", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		run := disjointRun(t, bucket)
		node := &physical.IndexMerge{NodeID: ulid.Make(), Tenant: tenant, Runs: []*compactionv2pb.RunRef{
			{Sections: append(slices.Clone(run), &compactionv2pb.SectionRef{ObjectPath: "source/run-a.dat", SectionIndex: 1})},
		}}

		_, err := newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), node)
		require.ErrorContains(t, err, `object "source/run-a.dat" of run 0 appears in more than one place of the runs of the merge, also in run 0`)
	})

	t.Run("returns an error when a stats source is not a source of the merge", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		node := keySpanSources(t, bucket, layout)
		node.KeySpan = keySpan(t, &zoneKey, nil)
		node.StatsSources = []string{"source/other.dat"}

		_, err := newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), node)
		require.ErrorContains(t, err, `stats source "source/other.dat" is not a source of the merge`)
	})

	t.Run("writes the rows of a merge over every key when key spans split the merge and share the stats sources", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		node := keySpanSources(t, bucket, layout)
		_, wantPostings, wantStats := readRows(t, bucket, node)

		var gotPostings []postings.Row
		var gotStats []stats.Stat
		for _, part := range []struct {
			span         postings.KeySpan
			statsSources []string
		}{
			{span: keySpan(t, nil, &envKey), statsSources: []string{"source/index-b.dat"}},
			{span: keySpan(t, &envKey, &zoneKey)},
			{span: keySpan(t, &zoneKey, nil), statsSources: []string{"source/index-a.dat"}},
		} {
			task := *node
			task.NodeID = ulid.Make()
			task.KeySpan = part.span
			task.StatsSources = part.statsSources
			_, rows, statRows := readRows(t, bucket, &task)
			gotPostings = append(gotPostings, rows...)
			gotStats = append(gotStats, statRows...)
		}
		require.Equal(t, wantPostings, gotPostings)
		require.ElementsMatch(t, wantStats, gotStats)
	})

	t.Run("releases its scratch space when it succeeds", func(t *testing.T) {
		store := newLiveHandlesStore()
		c := newTestExecutorContext(t, bucket)
		c.scratchStore = store

		_, err := c.doIndexMerge(t.Context(), node)
		require.NoError(t, err)
		require.Zero(t, store.Live())
	})

	t.Run("releases its scratch space when its context is cancelled during the merge", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store := newLiveHandlesStore()
		store.onPut = cancel
		c := newTestExecutorContext(t, bucket)
		c.scratchStore = store
		// A one-byte section size makes the builder put a postings section in
		// scratch after the first row.
		c.indexobjCfg.TargetSectionSize = 1

		_, err := c.doIndexMerge(ctx, node)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, store.Live())
	})
}

// TestExecuteIndexMerge_SkipsLegacySections tests that the executor skips a
// legacy streams section while it processes a source object that holds
// streams, stats, and postings sections.
func TestExecuteIndexMerge_SkipsLegacySections(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()

	srcPath := "source/index-legacy.dat"
	buildSourceWithLegacySections(t, bucket, "tenant-1", srcPath)

	// Construct an IndexMerge node with a single RunRef.
	node := &physical.IndexMerge{
		NodeID:         ulid.Make(),
		Tenant:         "tenant-1",
		ToCWindowStart: 0,
		Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{
				{ObjectPath: srcPath, SectionIndex: 0}, // SectionIndex is a placeholder
			}},
		},
	}

	// Run the executor.
	execCtx := newTestExecutorContext(t, bucket)
	artifacts, err := oneArtifact(t)(execCtx.doIndexMerge(ctx, node))
	require.NoError(t, err, "merge should succeed despite a legacy streams section")

	// Verify the output exists.
	require.NoError(t, artifacts.Validate())
	outputPath := artifacts.Path

	exists, err := bucket.Exists(ctx, outputPath)
	require.NoError(t, err)
	require.True(t, exists, "output object must exist")

	outObj := openObjectFromBucket(ctx, t, bucket, outputPath)

	// Check what sections are present in the output.
	var sawPostings, sawStats bool
	for _, sec := range outObj.Sections() {
		if postings.CheckSection(sec) {
			sawPostings = true
		}
		if stats.CheckSection(sec) {
			sawStats = true
		}
		require.False(t, streams.CheckSection(sec), "output must not hold a streams section")
	}

	require.True(t, sawPostings, "output must contain a postings section")
	require.True(t, sawStats, "output must contain a stats section")

	// Verify content exists in both sections.
	postingsRows := readPostingsRowsFromBucket(ctx, t, bucket, outputPath)
	statsRows := readStatsRowsFromBucket(ctx, t, bucket, outputPath)

	require.NotEmpty(t, postingsRows, "output postings section should have rows")
	require.NotEmpty(t, statsRows, "output stats section should have rows")
}

// buildSourceWithLegacySections builds a dataobj containing streams, stats,
// and postings sections, then uploads it. This simulates an index object that
// still holds a legacy streams section.
func buildSourceWithLegacySections(t *testing.T, bucket objstore.Bucket, tenant, path string) {
	t.Helper()
	ts := time.Unix(0, 1_000_000)

	streamsBuilder := streams.NewBuilder(streams.NewMetrics(), 2048, 10000, streams.DefaultShardLayout())
	streamsBuilder.SetTenant(tenant)
	streamsBuilder.Record(labels.New(labels.Label{Name: "service", Value: "api"}), ts, 1000)

	statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 10000), streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"}))
	statsBuilder.SetTenant(tenant)
	statsBuilder.Append(stats.Stat{
		ObjectPath:       "log-A",
		SectionIndex:     0,
		ShardBucket:      16,
		SortSchema:       "label:service",
		Labels:           map[string]string{"service": "api"},
		MinTimestamp:     ts.UnixNano(),
		MaxTimestamp:     ts.Add(time.Second).UnixNano(),
		RowCount:         10,
		UncompressedSize: 1000,
	})

	postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
	postingsBuilder.SetTenant(tenant)
	postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
		ObjectPath:       "log-A",
		SectionIndex:     0,
		ColumnName:       "service",
		LabelValue:       "api",
		StreamID:         1,
		Time:             postings.At(ts),
		UncompressedSize: 100,
		ShardBuckets:     16,
	})

	uploadSections(t, bucket, path, streamsBuilder, statsBuilder, postingsBuilder)
}

// buildSourceIndexWithBothKinds builds a dataobj containing one postings section
// (with 1-2 LabelObservations) and one stats section (with 1-2 Stat rows),
// then uploads it to the bucket at the given path.
func buildSourceIndexWithBothKinds(t *testing.T, bucket objstore.Bucket, tenant, path string) {
	t.Helper()

	// Build postings section with one label entry
	postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
	postingsBuilder.SetTenant(tenant)
	ts := time.Unix(0, 1_000_000)

	postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
		ObjectPath:       "log-A",
		SectionIndex:     0,
		ColumnName:       "service",
		LabelValue:       "api",
		StreamID:         1,
		Time:             postings.At(ts),
		UncompressedSize: 100,
	})

	// Build stats section with one stat row
	statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service", "label:namespace"}))
	statsBuilder.SetTenant(tenant)
	statsBuilder.Append(stats.Stat{
		ObjectPath:       "log-A",
		SectionIndex:     0,
		SortSchema:       "label:service,label:namespace",
		Labels:           map[string]string{"service": "api", "namespace": "default"},
		MinTimestamp:     ts.UnixNano(),
		MaxTimestamp:     ts.UnixNano() + 1000,
		RowCount:         10,
		UncompressedSize: 1000,
	})

	uploadSections(t, bucket, path, postingsBuilder, statsBuilder)
}

// openObjectFromBucket downloads and opens a dataobj.Object from the bucket.
func openObjectFromBucket(ctx context.Context, t *testing.T, bucket objstore.Bucket, path string) *dataobj.Object {
	t.Helper()

	obj, err := dataobj.FromBucket(ctx, bucket, path, 0)
	require.NoError(t, err, "failed to open object from bucket at %s", path)

	return obj
}

// uploadSections builds an object from the given section builders, in order,
// and uploads it to the bucket at path.
func uploadSections(t testing.TB, bucket objstore.Bucket, path string, sections ...dataobj.SectionBuilder) {
	t.Helper()
	uploadSectionsWithOptions(t, bucket, path, nil, sections...)
}

// uploadSectionsWithOptions is uploadSections with options for the object builder.
func uploadSectionsWithOptions(t testing.TB, bucket objstore.Bucket, path string, opts []dataobj.BuilderOption, sections ...dataobj.SectionBuilder) {
	t.Helper()

	objBuilder := dataobj.NewBuilder(nil, opts...)
	for _, sec := range sections {
		require.NoError(t, objBuilder.Append(sec))
	}
	obj, closer, err := objBuilder.Flush()
	require.NoError(t, err)
	defer closer.Close()

	require.NoError(t, uploadObjectToBucket(t.Context(), bucket, path, obj))
}

// uploadObjectToBucket serializes a *dataobj.Object and uploads it to the bucket.
func uploadObjectToBucket(ctx context.Context, bucket objstore.Bucket, path string, obj *dataobj.Object) error {
	reader, err := obj.Reader(ctx)
	if err != nil {
		return fmt.Errorf("getting object reader: %w", err)
	}
	defer reader.Close()

	objBytes, err := io.ReadAll(reader)
	if err != nil {
		return fmt.Errorf("reading object: %w", err)
	}

	return bucket.Upload(ctx, path, io.NopCloser(bytes.NewReader(objBytes)))
}

// newTestExecutorContext constructs a minimal *Context. It uses bucket as both
// the index bucket and the data bucket. It also sets an in-memory scratch
// store, a default indexobj BuilderBaseConfig, and a no-op logger.
func newTestExecutorContext(t testing.TB, bucket objstore.Bucket) *Context {
	t.Helper()

	testBuilderCfg := logsobj.BuilderBaseConfig{
		TargetPageSize:    2048,
		MaxPageRows:       10000,
		TargetObjectSize:  1 << 22, // 4 MiB
		TargetSectionSize: 1 << 21, // 2 MiB
	}

	return &Context{
		indexBucket:     bucket,
		dataBucket:      bucket,
		rangesReader:    rangeio.DefaultRangesReader(),
		scratchStore:    scratch.NewMemory(),
		indexobjCfg:     testBuilderCfg,
		tenantOverrides: fakeTenantOverrides{},
		logsobjCfg:      testBuilderCfg,
		builderMetrics:  logsobj.NewBuilderMetrics(),

		logMergeObserver: nopLogMergeObserver{},
		logger:           log.NewNopLogger(),
	}
}

// buildSourcePostingsObject builds a dataobj containing a single postings section
// with the given label observations, then uploads it to the bucket.
func buildSourcePostingsObject(t *testing.T, bucket objstore.Bucket, tenant, path string, observations []postings.LabelObservation) {
	t.Helper()
	buildSourcePostingsObjectSized(t, bucket, tenant, path, math.MaxInt, observations)
}

// buildSourcePostingsObjectSized is buildSourcePostingsObject with a caller-chosen
// target section size. A small size splits the postings into multiple sections
// within the object, which exercises the per-object section concatenation in the
// merge readers.
func buildSourcePostingsObjectSized(t *testing.T, bucket objstore.Bucket, tenant, path string, targetSectionSize int, observations []postings.LabelObservation) {
	t.Helper()

	postingsBuilder := postings.NewBuilder(nil, 0, 0, targetSectionSize)
	postingsBuilder.SetTenant(tenant)
	for _, obs := range observations {
		postingsBuilder.ObserveLabelPosting(obs)
	}

	uploadSections(t, bucket, path, postingsBuilder)
}

// buildSourceStatsObject builds a dataobj with a single stats section that
// holds statsRows and records layout, then uploads it to the bucket.
func buildSourceStatsObject(t *testing.T, bucket objstore.Bucket, tenant, path string, layout streams.Layout, statsRows []stats.Stat) {
	t.Helper()
	buildSourceStatsObjectWithOptions(t, bucket, tenant, path, layout, statsRows, nil)
}

// buildSourceStatsObjectWithOptions is buildSourceStatsObject with options for
// the object builder.
func buildSourceStatsObjectWithOptions(t *testing.T, bucket objstore.Bucket, tenant, path string, layout streams.Layout, statsRows []stats.Stat, opts []dataobj.BuilderOption) {
	t.Helper()

	statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), layout)
	statsBuilder.SetTenant(tenant)
	for _, row := range statsRows {
		statsBuilder.Append(row)
	}

	uploadSectionsWithOptions(t, bucket, path, opts, statsBuilder)
}

// readPostingsRowsFromBucket downloads an object from the bucket, finds its
// postings section, and returns all decoded postings rows.
func readPostingsRowsFromBucket(ctx context.Context, t *testing.T, bucket objstore.Bucket, path string) []postings.Row {
	t.Helper()

	obj := openObjectFromBucket(ctx, t, bucket, path)

	var sec *postings.Section
	for _, s := range obj.Sections() {
		if !postings.CheckSection(s) {
			continue
		}
		var err error
		sec, err = postings.Open(ctx, s, postings.SectionRef{})
		require.NoError(t, err)
		break
	}

	require.NotNil(t, sec, "expected postings section in output object")

	inner := postings.NewReader(postings.ReaderOptions{ProjectedColumns: sec.Columns()})
	require.NoError(t, inner.Open(ctx))
	reader := postings.NewRowReader(ctx, inner)
	defer reader.Close()

	var rows []postings.Row
	for reader.Next() {
		rows = append(rows, reader.At())
	}
	if reader.Err() != nil {
		require.NoError(t, reader.Err())
	}

	return rows
}

// readAllPostingsRowsFromBucket reads rows from ALL postings sections of the
// object, in section order (unlike readPostingsRowsFromBucket, which reads only
// the first section). Merge output can span multiple postings sections.
func readAllPostingsRowsFromBucket(ctx context.Context, t *testing.T, bucket objstore.Bucket, path string) []postings.Row {
	t.Helper()

	obj := openObjectFromBucket(ctx, t, bucket, path)

	var rows []postings.Row
	for _, s := range obj.Sections() {
		if !postings.CheckSection(s) {
			continue
		}
		sec, err := postings.Open(ctx, s, postings.SectionRef{})
		require.NoError(t, err)
		inner := postings.NewReader(postings.ReaderOptions{ProjectedColumns: sec.Columns()})
		require.NoError(t, inner.Open(ctx))
		reader := postings.NewRowReader(ctx, inner)
		for reader.Next() {
			rows = append(rows, reader.At())
		}
		require.NoError(t, reader.Err())
		require.NoError(t, reader.Close())
	}
	return rows
}

// TestExecuteIndexMerge_StorageOrderConcat verifies that the postings merge
// orders rows by physical storage order (ColumnName-primary), not by the
// identity-key order (ObjectPath-primary), and that per-object section
// concatenation is correct.
func TestExecuteIndexMerge_StorageOrderConcat(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()
	ts := time.Unix(0, 100)

	buildSourcePostingsObjectSized(t, bucket, "tenant", "src/a", 1, []postings.LabelObservation{
		{ObjectPath: "log-B", SectionIndex: 0, ColumnName: "svc", LabelValue: "api", StreamID: 1, Time: postings.At(ts), UncompressedSize: 10},
		{ObjectPath: "log-A", SectionIndex: 0, ColumnName: "zone", LabelValue: "us", StreamID: 2, Time: postings.At(ts), UncompressedSize: 20},
	})
	buildSourcePostingsObjectSized(t, bucket, "tenant", "src/b", 1, []postings.LabelObservation{
		// (log-B, 0, svc, api) duplicates src/a's first row exactly (same ts).
		{ObjectPath: "log-B", SectionIndex: 0, ColumnName: "svc", LabelValue: "api", StreamID: 1, Time: postings.At(ts), UncompressedSize: 10},
		{ObjectPath: "log-A", SectionIndex: 0, ColumnName: "zone", LabelValue: "eu", StreamID: 3, Time: postings.At(ts), UncompressedSize: 30},
	})

	node := &physical.IndexMerge{
		NodeID: ulid.Make(),
		Tenant: "tenant",
		Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "src/a", SectionIndex: 0}}},
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "src/b", SectionIndex: 0}}},
		},
	}

	execCtx := newTestExecutorContext(t, bucket)
	artifacts, err := oneArtifact(t)(execCtx.doIndexMerge(ctx, node))
	require.NoError(t, err)

	require.NoError(t, artifacts.Validate())
	outputPath := artifacts.Path

	rows := readAllPostingsRowsFromBucket(ctx, t, bucket, outputPath)

	// Three unique identity keys; the (log-B, svc, api) duplicate collapsed.
	require.Len(t, rows, 3)

	// Output is in physical storage order (ColumnName-primary).
	for i := range len(rows) - 1 {
		require.Negative(t, comparePostingsRow(rows[i], rows[i+1]),
			"rows not in storage order at %d: %+v vs %+v", i, rows[i], rows[i+1])
	}

	// Every expected identity key is present exactly once.
	type key struct{ obj, col, val string }
	got := map[key]int{}
	for _, r := range rows {
		got[key{r.ObjectPath, r.ColumnName, r.LabelValue}]++
	}
	require.Equal(t, map[key]int{
		{"log-B", "svc", "api"}: 1,
		{"log-A", "zone", "us"}: 1,
		{"log-A", "zone", "eu"}: 1,
	}, got)
}

// readStatsRowsFromBucket downloads an object from the bucket, finds its
// stats section, and returns all decoded stats rows.
func readStatsRowsFromBucket(ctx context.Context, t *testing.T, bucket objstore.Bucket, path string) []stats.Stat {
	t.Helper()

	obj := openObjectFromBucket(ctx, t, bucket, path)

	var sec *stats.Section
	for _, s := range obj.Sections() {
		if !stats.CheckSection(s) {
			continue
		}
		var err error
		sec, err = stats.Open(ctx, s)
		require.NoError(t, err)
		break
	}

	require.NotNil(t, sec, "expected stats section in output object")

	reader := stats.NewRowReader(ctx, sec, nil)
	defer reader.Close()

	var rows []stats.Stat
	for reader.Next() {
		rows = append(rows, reader.At())
	}
	if reader.Err() != nil {
		require.NoError(t, reader.Err())
	}

	return rows
}

// TestExecuteIndexMerge_PostingsUnion tests the union operation on overlapping postings.
func TestExecuteIndexMerge_PostingsUnion(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()

	// Build two source objects with overlapping postings rows.
	// Source A has rows for (log-A, 0, service, api, sid=1) and (log-A, 0, service, auth, sid=2).
	sourceAPath := "source/index-a.dat"
	buildSourcePostingsObject(t, bucket, "tenant", sourceAPath, []postings.LabelObservation{
		{
			ObjectPath:       "log-A",
			SectionIndex:     0,
			ColumnName:       "service",
			LabelValue:       "api",
			StreamID:         1,
			Time:             postings.At(time.Unix(0, 100)),
			UncompressedSize: 100,
		},
		{
			ObjectPath:       "log-A",
			SectionIndex:     0,
			ColumnName:       "service",
			LabelValue:       "auth",
			StreamID:         2,
			Time:             postings.At(time.Unix(0, 200)),
			UncompressedSize: 200,
		},
	})

	// Source B has row for (log-A, 0, service, api, sid=99) with the time range
	// of A's first row, so the merge treats it as a repeat of that row.
	sourceBPath := "source/index-b.dat"
	buildSourcePostingsObject(t, bucket, "tenant", sourceBPath, []postings.LabelObservation{
		{
			ObjectPath:       "log-A",
			SectionIndex:     0,
			ColumnName:       "service",
			LabelValue:       "api",
			StreamID:         99,
			Time:             postings.At(time.Unix(0, 100)),
			UncompressedSize: 300,
		},
	})

	// Build IndexMerge node with two source objects. Their key ranges
	// overlap, so they are two runs.
	node := &physical.IndexMerge{
		NodeID: ulid.Make(),
		Tenant: "tenant",
		Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: sourceAPath, SectionIndex: 0}}},
			{Sections: []*compactionv2pb.SectionRef{{ObjectPath: sourceBPath, SectionIndex: 0}}},
		},
	}

	execCtx := newTestExecutorContext(t, bucket)
	artifacts, err := oneArtifact(t)(execCtx.doIndexMerge(ctx, node))
	require.NoError(t, err)

	require.NoError(t, artifacts.Validate())
	outputPath := artifacts.Path

	// Read and verify output.
	rows := readPostingsRowsFromBucket(ctx, t, bucket, outputPath)

	// Should have 2 unique full keys (overlap collapsed).
	require.Len(t, rows, 2)

	// Rows must be in sort order (Kind, ObjectPath, SectionIndex, ColumnName, LabelValue).
	for i := 0; i < len(rows)-1; i++ {
		assert := comparePostingsRow(rows[i], rows[i+1]) < 0
		require.True(t, assert, "rows not in sort order at index %d", i)
	}

	// The overlapping key (log-A, 0, service, api) should have the winner from Source A
	// (first-wins).
	var apiRow postings.Row
	for _, r := range rows {
		if r.ObjectPath == "log-A" && r.SectionIndex == 0 &&
			r.ColumnName == "service" && r.LabelValue == "api" {
			apiRow = r
			break
		}
	}

	require.NotZero(t, apiRow, "expected to find overlapping key in output")
	// The kept row carries Source A's bitmap.
	// This is a simplified check; a full check would decode the bitmap.
	require.NotEmpty(t, apiRow.StreamIDBitmap)

	// Source A's UncompressedSize is 100; Source B's is 300. The heap's stable
	// tiebreak pops the lower sequence index (Source A) first, and first-wins
	// keeps that row, dropping the later duplicate from Source B.
	// Therefore the merged row's UncompressedSize must be 100.
	require.Equal(t, int64(100), apiRow.UncompressedSize,
		"first-wins merger should keep Source A's UncompressedSize")
}

// TestExecuteIndexMerge_StatsDuplicateFirstWins verifies that stats rows
// which collide on the full merge key — (Labels, MinTimestamp,
// MaxTimestamp, ObjectPath, SectionIndex) — collapse to a single row,
// keeping the first row (first-wins).
func TestExecuteIndexMerge_StatsDuplicateFirstWins(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()

	// Build two source objects whose stats rows agree on every component of
	// the new merge key, including (ObjectPath, SectionIndex). This is the
	// only scenario in which equal-key collisions are now possible.
	ts1, ts2 := int64(100), int64(200)

	serviceLayout := streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"})
	sourceAPath := "source/index-a.dat"
	buildSourceStatsObject(t, bucket, "tenant", sourceAPath, serviceLayout, []stats.Stat{
		{
			ObjectPath:       "log-X",
			SectionIndex:     0,
			SortSchema:       "label:service",
			Labels:           map[string]string{"service": "api"},
			MinTimestamp:     ts1, // identical to source B
			MaxTimestamp:     ts2, // identical to source B
			RowCount:         10,
			UncompressedSize: 1000,
		},
	})

	sourceBPath := "source/index-b.dat"
	buildSourceStatsObject(t, bucket, "tenant", sourceBPath, serviceLayout, []stats.Stat{
		{
			ObjectPath:       "log-X",
			SectionIndex:     0,
			SortSchema:       "label:service",
			Labels:           map[string]string{"service": "api"},
			MinTimestamp:     ts1, // identical to source A
			MaxTimestamp:     ts2, // identical to source A
			RowCount:         20,
			UncompressedSize: 2000,
		},
	})

	node := &physical.IndexMerge{
		NodeID: ulid.Make(),
		Tenant: "tenant",
		Runs: []*compactionv2pb.RunRef{
			{
				Sections: []*compactionv2pb.SectionRef{
					{ObjectPath: sourceAPath, SectionIndex: 0},
					{ObjectPath: sourceBPath, SectionIndex: 0},
				},
			},
		},
	}

	execCtx := newTestExecutorContext(t, bucket)
	artifacts, err := oneArtifact(t)(execCtx.doIndexMerge(ctx, node))
	require.NoError(t, err)

	require.NoError(t, artifacts.Validate())
	outputPath := artifacts.Path

	rows := readStatsRowsFromBucket(ctx, t, bucket, outputPath)

	// Should have exactly one stats row (duplicate collapsed by first-wins).
	require.Len(t, rows, 1)

	row := rows[0]
	require.Equal(t, "log-X", row.ObjectPath)
	require.Equal(t, int64(0), row.SectionIndex)
	require.Equal(t, "label:service", row.SortSchema)
	require.Equal(t, map[string]string{"service": "api"}, row.Labels)

	// Timestamps unchanged (both inputs match).
	require.Equal(t, ts1, row.MinTimestamp)
	require.Equal(t, ts2, row.MaxTimestamp)

	require.Equal(t, int64(10), row.RowCount,
		"first-wins must keep Source A's RowCount, not aggregate")
	require.Equal(t, int64(1000), row.UncompressedSize,
		"first-wins must keep Source A's UncompressedSize, not aggregate")
}

// TestExecuteIndexMerge_MixedKinds tests merging both postings and stats sections.
func TestExecuteIndexMerge_MixedKinds(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()
	serviceLayout := streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"})

	// Build one source with the postings of log-A. Every source must record
	// the layout, so it also holds the stats of log-B.
	postingsPath := "source/index-postings.dat"
	postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
	postingsBuilder.SetTenant("tenant")
	postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
		ObjectPath:       "log-A",
		SectionIndex:     0,
		ColumnName:       "service",
		LabelValue:       "api",
		StreamID:         1,
		Time:             postings.At(time.Unix(0, 100)),
		UncompressedSize: 100,
	})
	layoutBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), serviceLayout)
	layoutBuilder.SetTenant("tenant")
	layoutBuilder.Append(stats.Stat{
		ObjectPath:       "log-B",
		SortSchema:       "label:service",
		Labels:           map[string]string{"service": "web"},
		MinTimestamp:     100,
		MaxTimestamp:     200,
		RowCount:         1,
		UncompressedSize: 100,
	})
	uploadSections(t, bucket, postingsPath, postingsBuilder, layoutBuilder)

	// Build one source with the stats of log-A only.
	statsPath := "source/index-stats.dat"
	buildSourceStatsObject(t, bucket, "tenant", statsPath, serviceLayout, []stats.Stat{
		{
			ObjectPath:       "log-A",
			SectionIndex:     0,
			SortSchema:       "label:service",
			Labels:           map[string]string{"service": "api"},
			MinTimestamp:     100,
			MaxTimestamp:     200,
			RowCount:         10,
			UncompressedSize: 1000,
		},
	})

	node := &physical.IndexMerge{
		NodeID: ulid.Make(),
		Tenant: "tenant",
		Runs: []*compactionv2pb.RunRef{
			{
				Sections: []*compactionv2pb.SectionRef{
					{ObjectPath: postingsPath, SectionIndex: 0},
				},
			},
			{
				Sections: []*compactionv2pb.SectionRef{
					{ObjectPath: statsPath, SectionIndex: 0},
				},
			},
		},
	}

	execCtx := newTestExecutorContext(t, bucket)
	artifacts, err := oneArtifact(t)(execCtx.doIndexMerge(ctx, node))
	require.NoError(t, err)

	require.NoError(t, artifacts.Validate())
	outputPath := artifacts.Path

	// Verify output contains both kinds.
	exists, err := bucket.Exists(ctx, outputPath)
	require.NoError(t, err)
	require.True(t, exists)

	outObj := openObjectFromBucket(ctx, t, bucket, outputPath)
	var sawPostings, sawStats bool
	for _, sec := range outObj.Sections() {
		if postings.CheckSection(sec) {
			sawPostings = true
		}
		if stats.CheckSection(sec) {
			sawStats = true
		}
	}

	require.True(t, sawPostings, "output must contain postings section")
	require.True(t, sawStats, "output must contain stats section")

	// Verify content from both sections.
	postingsRows := readPostingsRowsFromBucket(ctx, t, bucket, outputPath)
	statRows := readStatsRowsFromBucket(ctx, t, bucket, outputPath)

	require.Len(t, postingsRows, 1)
	require.Len(t, statRows, 2)
}

// TestExecuteIndexMerge_StatsDuplicateFirstWinsMultiSource verifies
// first-wins behavior across more than two duplicate sources. With four
// sequences colliding on the same (Labels, MinTimestamp, MaxTimestamp,
// ObjectPath, SectionIndex), the merge emits a single row carrying the
// values from the lowest sequence index (sequence 0 here).
func TestExecuteIndexMerge_StatsDuplicateFirstWinsMultiSource(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()

	// Build 4 source objects whose stats rows collide on every component of
	// the new merge key. They differ only in their counts, so we can prove
	// which sequence row survives.
	const sourceCount = 4
	rowCounts := []int64{10, 20, 30, 40}
	uncompressedSizes := []int64{1000, 2000, 3000, 4000}
	ts1, ts2 := int64(100), int64(200) // identical for all sources

	serviceLayout := streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service"})
	for i := 0; i < sourceCount; i++ {
		path := fmt.Sprintf("source/index-%d.dat", i)
		buildSourceStatsObject(t, bucket, "tenant", path, serviceLayout, []stats.Stat{
			{
				ObjectPath:       "log-X",
				SectionIndex:     0,
				SortSchema:       "label:service",
				Labels:           map[string]string{"service": "api"},
				MinTimestamp:     ts1, // identical across all sources
				MaxTimestamp:     ts2, // identical across all sources
				RowCount:         rowCounts[i],
				UncompressedSize: uncompressedSizes[i],
			},
		})
	}

	// Build IndexMerge node with all 4 sources.
	node := &physical.IndexMerge{
		NodeID: ulid.Make(),
		Tenant: "tenant",
		Runs: []*compactionv2pb.RunRef{
			{
				Sections: []*compactionv2pb.SectionRef{},
			},
		},
	}

	for i := 0; i < sourceCount; i++ {
		path := fmt.Sprintf("source/index-%d.dat", i)
		node.Runs[0].Sections = append(node.Runs[0].Sections,
			&compactionv2pb.SectionRef{ObjectPath: path, SectionIndex: 0})
	}

	execCtx := newTestExecutorContext(t, bucket)
	artifacts, err := oneArtifact(t)(execCtx.doIndexMerge(ctx, node))
	require.NoError(t, err)

	require.NoError(t, artifacts.Validate())
	outputPath := artifacts.Path

	rows := readStatsRowsFromBucket(ctx, t, bucket, outputPath)

	// Should have exactly one row (all duplicates collapsed by first-wins).
	require.Len(t, rows, 1)

	row := rows[0]
	require.Equal(t, int64(10), row.RowCount,
		"first-wins must keep the lowest sequence index's RowCount")
	require.Equal(t, int64(1000), row.UncompressedSize,
		"first-wins must keep the lowest sequence index's UncompressedSize")
	// Timestamps unchanged (all inputs identical).
	require.Equal(t, ts1, row.MinTimestamp)
	require.Equal(t, ts2, row.MaxTimestamp)
}

// TestExecuteIndexMerge_EmptyInputs tests behavior when no sections are provided.
func TestExecuteIndexMerge_EmptyInputs(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()

	node := &physical.IndexMerge{
		NodeID:         ulid.Make(),
		Tenant:         "tenant",
		ToCWindowStart: 0,
		Runs: []*compactionv2pb.RunRef{
			{
				Sections: nil, // Empty input
			},
		},
	}

	execCtx := newTestExecutorContext(t, bucket)
	artifacts, err := oneArtifact(t)(execCtx.doIndexMerge(ctx, node))
	require.ErrorIs(t, err, indexobj.ErrBuilderEmpty)
	require.Zero(t, artifacts)
}

// TestStatsRowReader_DottedLabelNames tests that label names containing dots
// are correctly decoded (not truncated by split).
func TestStatsRowReader_DottedLabelNames(t *testing.T) {
	ctx := context.Background()

	// Build a stats section with a label name containing a dot, e.g., "my.svc"
	b := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(1024*1024, 10000), streams.NewLayout(streams.DefaultShardLayout(), []string{"label:my.svc"}))

	b.Append(stats.Stat{
		ObjectPath:       "/obj1",
		SectionIndex:     0,
		SortSchema:       "label:my.svc",
		Labels:           map[string]string{"my.svc": "api"},
		MinTimestamp:     100,
		MaxTimestamp:     200,
		RowCount:         5,
		UncompressedSize: 50,
	})

	// Flush to a dataobj
	objBuilder := dataobj.NewBuilder(nil)
	require.NoError(t, objBuilder.Append(b))
	obj, closer, err := objBuilder.Flush()
	require.NoError(t, err)
	defer closer.Close()

	// Find and open the stats section
	var sec *stats.Section
	for _, s := range obj.Sections() {
		if !stats.CheckSection(s) {
			continue
		}
		sec, err = stats.Open(ctx, s)
		require.NoError(t, err)
		break
	}
	require.NotNil(t, sec)

	// Create a reader and read the row
	reader := stats.NewRowReader(ctx, sec, nil)
	defer reader.Close()

	if !reader.Next() {
		require.Fail(t, "expected to read a row")
	}
	row := reader.At()
	if reader.Err() != nil {
		require.NoError(t, reader.Err())
	}

	// Verify the label name is NOT truncated: should be "my.svc", not "my"
	require.Equal(t, "label:my.svc", row.SortSchema)
	require.Equal(t, map[string]string{"my.svc": "api"}, row.Labels)
	require.Equal(t, "api", row.Labels["my.svc"])

	// Verify we don't have a truncated label
	_, hasTruncated := row.Labels["my"]
	require.False(t, hasTruncated, "label should not be truncated to 'my'")
}

// tenantRows describes how many postings and stats rows to seed for a tenant
// in a multi-tenant source object.
type tenantRows struct {
	tenant   string
	rowCount int
}

// buildMultiTenantSourceObject builds a single index object holding postings
// and stats sections for multiple tenants. Every row references an
// object_path that embeds the tenant name, so foreign rows are identifiable in
// the merged output.
func buildMultiTenantSourceObject(t *testing.T, bucket objstore.Bucket, path string, tenants []tenantRows) {
	t.Helper()
	ctx := context.Background()

	objBuilder := dataobj.NewBuilder(nil)

	for _, tr := range tenants {
		// Tiny targetSectionSizeBytes so postings spill into multiple sections.
		postingsBuilder := postings.NewBuilder(nil, 0, 0, 64)
		postingsBuilder.SetTenant(tr.tenant)

		statsBuilder := stats.NewBuilder(nil, stats.ColumnarSectionEncoder(2048, 1000), streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service_name"}))
		statsBuilder.SetTenant(tr.tenant)

		for i := 0; i < tr.rowCount; i++ {
			// Embed the source object path so rows from different source objects
			// are distinct and do not collapse during the merge dedup.
			objectPath := fmt.Sprintf("logs/%s/%s/obj-%d.dat", tr.tenant, path, i)
			ts := time.Unix(0, int64(1_000_000+i))

			postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
				ObjectPath:       objectPath,
				SectionIndex:     int64(i),
				ColumnName:       "service_name",
				LabelValue:       fmt.Sprintf("svc-%s-%s-%d", tr.tenant, path, i),
				StreamID:         int64(i + 1),
				Time:             postings.At(ts),
				UncompressedSize: 100,
			})

			statsBuilder.Append(stats.Stat{
				ObjectPath:       objectPath,
				SectionIndex:     int64(i),
				SortSchema:       "label:service_name",
				Labels:           map[string]string{"service_name": fmt.Sprintf("svc-%s-%s-%d", tr.tenant, path, i)},
				MinTimestamp:     ts.UnixNano(),
				MaxTimestamp:     ts.UnixNano() + 1000,
				RowCount:         int64(10),
				UncompressedSize: int64(1000),
			})

			// Flush stats mid-stream every 2 rows to produce multiple stats
			// sections per tenant. Builder.Flush resets after each flush.
			if (i+1)%2 == 0 {
				require.NoError(t, objBuilder.Append(statsBuilder))
			}
		}

		// Final flush of any remaining stats rows and all postings.
		require.NoError(t, objBuilder.Append(statsBuilder))
		require.NoError(t, objBuilder.Append(postingsBuilder))
	}

	obj, closer, err := objBuilder.Flush()
	require.NoError(t, err)
	defer closer.Close()

	require.NoError(t, uploadObjectToBucket(ctx, bucket, path, obj))
}

// TestExecuteIndexMerge_CrossTenantSectionsExcluded verifies that an IndexMerge
// for one tenant only merges sections belonging to that tenant.
func TestExecuteIndexMerge_CrossTenantSectionsExcluded(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()

	const targetTenant = "tenant-A"

	// Intentionally mirroring a case where one tenant's small slice is buried under
	// everyone else's.
	layout := []tenantRows{
		{tenant: targetTenant, rowCount: 3},
		{tenant: "tenant-B", rowCount: 20},
		{tenant: "tenant-C", rowCount: 25},
	}

	source0 := "source/index-0.dat"
	source1 := "source/index-1.dat"
	buildMultiTenantSourceObject(t, bucket, source0, layout)
	buildMultiTenantSourceObject(t, bucket, source1, layout)

	node := &physical.IndexMerge{
		NodeID: ulid.Make(),
		Tenant: targetTenant,
		Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{
				{ObjectPath: source0, SectionIndex: 0},
			}},
			{Sections: []*compactionv2pb.SectionRef{
				{ObjectPath: source1, SectionIndex: 0},
			}},
		},
	}

	execCtx := newTestExecutorContext(t, bucket)
	artifacts, err := oneArtifact(t)(execCtx.doIndexMerge(ctx, node))
	require.NoError(t, err)

	require.NoError(t, artifacts.Validate())
	outputPath := artifacts.Path

	// Only the target tenant's rows must appear: 2 sources × 3 rows = 6.
	statsRows := readStatsRowsFromBucket(ctx, t, bucket, outputPath)
	require.Len(t, statsRows, 6,
		"output must contain only the target tenant's stats rows, not every tenant's")
	for _, row := range statsRows {
		require.Contains(t, row.ObjectPath, targetTenant,
			"foreign-tenant stats row leaked into output: %q", row.ObjectPath)
	}

	postingsRows := readPostingsRowsFromBucket(ctx, t, bucket, outputPath)
	require.Len(t, postingsRows, 6,
		"output must contain only the target tenant's postings rows, not every tenant's")
	for _, row := range postingsRows {
		require.Contains(t, row.ObjectPath, targetTenant,
			"foreign-tenant postings row leaked into output: %q", row.ObjectPath)
	}
}

// TestExecuteIndexMerge_ContentHashAndRecord verifies that executeIndexMerge
// reports a content-hash-based path via a result record.
func TestExecuteIndexMerge_ContentHashAndRecord(t *testing.T) {
	ctx := context.Background()
	bucket := objstore.NewInMemBucket()

	// Build and upload a source index object containing both postings and stats.
	srcPath := "source/index-0.dat"
	tenant := "tenant-1"
	buildSourceIndexWithBothKinds(t, bucket, tenant, srcPath)

	// Construct an IndexMerge node.
	node := &physical.IndexMerge{
		NodeID:         ulid.Make(),
		Tenant:         tenant,
		ToCWindowStart: 0,
		Runs: []*compactionv2pb.RunRef{
			{Sections: []*compactionv2pb.SectionRef{
				{ObjectPath: srcPath, SectionIndex: 0},
			}},
		},
	}

	// Create executor context and run executeIndexMerge.
	execCtx := newTestExecutorContext(t, bucket)
	pipeline := execCtx.executeIndexMerge(ctx, node)

	// Drain the pipeline and collect records.
	reader := TranslateEOF(pipeline)
	defer reader.Close()
	require.NoError(t, reader.Open(ctx))

	var records []arrow.RecordBatch
	for {
		rec, err := reader.Read(ctx)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		records = append(records, rec)
	}

	// Verify exactly one record was emitted.
	require.Len(t, records, 1, "executeIndexMerge must emit exactly one result record")
	resultRec := records[0]
	require.NotNil(t, resultRec, "result record must not be nil")

	// Read the artifacts from the record.
	artifacts, err := oneArtifact(t)(v2.DecodeResultArtifacts(resultRec))
	require.NoError(t, err)

	// Verify the artifact path matches the content-hash naming scheme.
	path := artifacts.Path
	require.True(t, strings.HasPrefix(path, "indexes/tenants/"+tenant+"/"),
		"artifact path must start with indexes/tenants/<tenant>/, got %q", path)

	// Verify the object exists at the reported path in the bucket.
	exists, err := bucket.Exists(ctx, path)
	require.NoError(t, err)
	require.True(t, exists, "output object must exist at path %q", path)

	// Verify the content can be read and is a valid index object.
	outObj := openObjectFromBucket(ctx, t, bucket, path)
	var sawPostings, sawStats bool
	for _, sec := range outObj.Sections() {
		if postings.CheckSection(sec) {
			sawPostings = true
		}
		if stats.CheckSection(sec) {
			sawStats = true
		}
	}
	require.True(t, sawPostings, "output must contain a postings section")
	require.True(t, sawStats, "output must contain a stats section")
}

// recordingIndexMergeObserver records every ObserveIndexMergeOutput and
// ObserveIndexMergeInput call.
type recordingIndexMergeObserver struct {
	tenants                            []string
	compressedSizes, uncompressedSizes []int64

	inputTenants                                 []string
	inputCompressedSizes, inputUncompressedSizes []int64
}

func (o *recordingIndexMergeObserver) ObserveIndexMergeOutput(tenant string, compressedBytes, uncompressedBytes int64) {
	o.tenants = append(o.tenants, tenant)
	o.compressedSizes = append(o.compressedSizes, compressedBytes)
	o.uncompressedSizes = append(o.uncompressedSizes, uncompressedBytes)
}

func (o *recordingIndexMergeObserver) ObserveIndexMergeInput(tenant string, compressedBytes, uncompressedBytes int64) {
	o.inputTenants = append(o.inputTenants, tenant)
	o.inputCompressedSizes = append(o.inputCompressedSizes, compressedBytes)
	o.inputUncompressedSizes = append(o.inputUncompressedSizes, uncompressedBytes)
}

func TestExecuteIndexMerge_ObservesSizes(t *testing.T) {
	t.Run("reports the source page sizes, and the tenant and compressed size of the uploaded index once", func(t *testing.T) {
		ctx := context.Background()
		bucket := objstore.NewInMemBucket()
		buildSourceIndexWithBothKinds(t, bucket, "tenant-1", "source/index-0.dat")
		observer := &recordingIndexMergeObserver{}
		execCtx := newTestExecutorContext(t, bucket)
		execCtx.indexMergeObserver = observer

		artifact, err := oneArtifact(t)(execCtx.doIndexMerge(ctx, &physical.IndexMerge{
			NodeID: ulid.Make(), Tenant: "tenant-1",
			Runs: []*compactionv2pb.RunRef{{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "source/index-0.dat"}}}},
		}))
		require.NoError(t, err)

		attrs, err := bucket.Attributes(ctx, artifact.Path)
		require.NoError(t, err)
		require.Equal(t, []string{"tenant-1"}, observer.tenants)
		require.Equal(t, []int64{attrs.Size}, observer.compressedSizes)
		require.Len(t, observer.uncompressedSizes, 1)
		require.Positive(t, observer.uncompressedSizes[0])

		sourceCompressed, sourceUncompressed := indexPageBytes(t, bucket, "tenant-1", "source/index-0.dat")
		require.Positive(t, sourceCompressed)
		require.Equal(t, sourceCompressed, totalBytes(observer.inputCompressedSizes))
		require.Equal(t, sourceUncompressed, totalBytes(observer.inputUncompressedSizes))
		require.Equal(t, []string{"tenant-1"}, slices.Compact(observer.inputTenants))
	})

	t.Run("reports fewer source bytes when the key span rules out postings pages", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		postingsBuilder := postings.NewBuilder(nil, 1, 4, math.MaxInt)
		postingsBuilder.SetTenant("tenant-1")
		for i := range 300 {
			postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
				ObjectPath: "log-0", ColumnName: fmt.Sprintf("c%04d", i), LabelValue: "v", StreamID: 1,
				Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
			})
		}
		uploadSections(t, bucket, "source/index-0.dat", postingsBuilder)
		start := postings.Key{Kind: postings.KindLabel, ColumnName: "c0000"}
		end := postings.Key{Kind: postings.KindLabel, ColumnName: "c0010"}
		keySpan, err := postings.NewKeySpan(&start, &end)
		require.NoError(t, err)
		observer := &recordingIndexMergeObserver{}
		execCtx := newTestExecutorContext(t, bucket)
		execCtx.indexMergeObserver = observer

		_, err = execCtx.doIndexMerge(t.Context(), &physical.IndexMerge{
			NodeID: ulid.Make(), Tenant: "tenant-1", KeySpan: keySpan,
			Runs: []*compactionv2pb.RunRef{{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "source/index-0.dat"}}}},
		})
		require.NoError(t, err)

		sourceCompressed, _ := indexPageBytes(t, bucket, "tenant-1", "source/index-0.dat")
		require.Positive(t, totalBytes(observer.inputCompressedSizes))
		require.Less(t, totalBytes(observer.inputCompressedSizes), sourceCompressed)
	})

	t.Run("reports the summed compressed size of every index object of a run once", func(t *testing.T) {
		ctx := context.Background()
		bucket := objstore.NewInMemBucket()
		postingsBuilder := postings.NewBuilder(nil, 0, 0, math.MaxInt)
		postingsBuilder.SetTenant("tenant-1")
		for i := range 300 {
			postingsBuilder.ObserveLabelPosting(postings.LabelObservation{
				ObjectPath: "log-0", ColumnName: fmt.Sprintf("c%04d", i), LabelValue: "v", StreamID: 1,
				Time: postings.At(time.Unix(0, 100)), UncompressedSize: 100,
			})
		}
		uploadSections(t, bucket, "source/index-0.dat", postingsBuilder)
		observer := &recordingIndexMergeObserver{}
		execCtx := newSplittingContext(t, bucket)
		execCtx.indexMergeObserver = observer

		artifacts, err := execCtx.doIndexMerge(ctx, &physical.IndexMerge{
			NodeID: ulid.Make(), Tenant: "tenant-1",
			Runs: []*compactionv2pb.RunRef{{Sections: []*compactionv2pb.SectionRef{{ObjectPath: "source/index-0.dat"}}}},
		})
		require.NoError(t, err)
		require.Greater(t, len(artifacts), 1)

		var uploaded int64
		for _, artifact := range artifacts {
			attrs, err := bucket.Attributes(ctx, artifact.Path)
			require.NoError(t, err)
			uploaded += attrs.Size
		}
		require.Equal(t, []int64{uploaded}, observer.compressedSizes)
		require.Len(t, observer.uncompressedSizes, 1)
		require.Greater(t, observer.uncompressedSizes[0], int64(4096*(len(artifacts)-1)))
	})
}

func TestExecuteIndexMerge_StreamsLayout(t *testing.T) {
	serviceLayout := streams.NewLayout(streams.DefaultShardLayout(), []string{"label:service_name"})
	merge := func(t *testing.T, bucket objstore.Bucket, paths ...string) *dataobj.Object {
		t.Helper()
		node := &physical.IndexMerge{NodeID: ulid.Make(), Tenant: "acme", Runs: []*compactionv2pb.RunRef{{}}}
		for _, path := range paths {
			node.Runs[0].Sections = append(node.Runs[0].Sections, &compactionv2pb.SectionRef{ObjectPath: path})
		}
		artifacts, err := oneArtifact(t)(newTestExecutorContext(t, bucket).doIndexMerge(t.Context(), node))
		require.NoError(t, err)
		obj, err := dataobj.FromBucket(t.Context(), bucket, artifacts.Path, 0)
		require.NoError(t, err)
		return obj
	}

	t.Run("records the layout of a legacy source merged with a source of the same layout", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "dataobj", "testdata", "legacy", "legacy-index.dataobj"))
		require.NoError(t, err)
		require.NoError(t, bucket.Upload(t.Context(), "source/legacy", bytes.NewReader(data)))
		buildSourceStatsObject(t, bucket, "acme", "source/new", serviceLayout, []stats.Stat{{
			ObjectPath: "logs/new", SortSchema: "label:service_name",
			Labels: map[string]string{"service_name": "api"}, MinTimestamp: 1, MaxTimestamp: 2,
		}})

		got, ok, err := indexobj.TenantLayout(t.Context(), merge(t, bucket, "source/legacy", "source/new"), "acme")
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, serviceLayout, got)
	})

	for _, buckets := range []uint32{1, 8, 256} {
		t.Run(fmt.Sprintf("records the layout of two sources with a shard bucket count of %d", buckets), func(t *testing.T) {
			layout := streams.NewLayout(streams.MustShardLayoutFromBuckets(buckets), []string{"label:service_name"})
			bucket := objstore.NewInMemBucket()
			for _, name := range []string{"a", "b"} {
				buildSourceStatsObject(t, bucket, "acme", "source/"+name, layout, []stats.Stat{{
					ObjectPath: "logs/" + name, SortSchema: "label:service_name",
					Labels: map[string]string{"service_name": name}, ShardBucket: buckets - 1, MinTimestamp: 1, MaxTimestamp: 2,
				}})
			}

			got, ok, err := indexobj.TenantLayout(t.Context(), merge(t, bucket, "source/a", "source/b"), "acme")
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, layout, got)
		})
	}
}

// closeErrIter yields rows and then fails to close.
type closeErrIter struct {
	rows     []int
	next     int
	closeErr error
}

func (it *closeErrIter) Next() bool {
	if it.next >= len(it.rows) {
		return false
	}
	it.next++
	return true
}

func (it *closeErrIter) At() int      { return it.rows[it.next-1] }
func (it *closeErrIter) Err() error   { return nil }
func (it *closeErrIter) Close() error { return it.closeErr }

// countingIter returns rows and calls onClose when it closes.
type countingIter struct {
	rows    []int
	next    int
	onClose func()
}

func (it *countingIter) Next() bool {
	if it.next >= len(it.rows) {
		return false
	}
	it.next++
	return true
}

func (it *countingIter) At() int    { return it.rows[it.next-1] }
func (it *countingIter) Err() error { return nil }
func (it *countingIter) Close() error {
	it.onClose()
	return nil
}

func TestSectionConcatSeq(t *testing.T) {
	t.Run("stops with the close error of a drained section reader", func(t *testing.T) {
		closeErr := errors.New("close failed")
		seq := &sectionConcatSeq[int]{
			ctx:      context.Background(),
			sections: []sourceSection{{objectPath: "indexes/a"}, {objectPath: "indexes/a"}},
			open: func(context.Context, *dataobj.Section) (iter.CloseIterator[int], error) {
				return &closeErrIter{rows: []int{1}, closeErr: closeErr}, nil
			},
		}

		require.True(t, seq.Next())
		require.Equal(t, 1, seq.At())
		require.False(t, seq.Next())
		require.ErrorIs(t, seq.Err(), closeErr)
	})

	inOrderSeq := func(sections ...[]int) *sectionConcatSeq[int] {
		var refs []sourceSection
		for i := range sections {
			refs = append(refs, sourceSection{objectPath: fmt.Sprintf("indexes/%d", i)})
		}
		next := 0
		return &sectionConcatSeq[int]{
			ctx:      context.Background(),
			sections: refs,
			compare:  func(a, b int) int { return a - b },
			open: func(context.Context, *dataobj.Section) (iter.CloseIterator[int], error) {
				if next >= len(sections) {
					return nil, errors.New("opened more sections than the sequence holds")
				}
				rows := sections[next]
				next++
				return &closeErrIter{rows: rows}, nil
			},
		}
	}
	drain := func(seq *sectionConcatSeq[int]) []int {
		var rows []int
		for seq.Next() {
			rows = append(rows, seq.At())
		}
		return rows
	}

	t.Run("returns the rows of every section in order when each row sorts at or above the row before it", func(t *testing.T) {
		seq := inOrderSeq([]int{1, 2, 2}, []int{2, 5})
		require.Equal(t, []int{1, 2, 2, 2, 5}, drain(seq))
		require.NoError(t, seq.Err())
	})

	t.Run("keeps at most one section reader open while it reads the sections of several objects", func(t *testing.T) {
		var open, maxOpen int
		seq := &sectionConcatSeq[int]{
			ctx: context.Background(),
			sections: []sourceSection{
				{objectPath: "indexes/a"}, {objectPath: "indexes/a"}, {objectPath: "indexes/b"},
			},
			open: func(context.Context, *dataobj.Section) (iter.CloseIterator[int], error) {
				open++
				maxOpen = max(maxOpen, open)
				return &countingIter{rows: []int{1, 2}, onClose: func() { open-- }}, nil
			},
		}

		require.Len(t, drain(seq), 6)
		require.NoError(t, seq.Err())
		require.Equal(t, 1, maxOpen)
		require.Zero(t, open)
	})

	t.Run("stops with an error that names the object when a section starts below the end of the section before it", func(t *testing.T) {
		seq := inOrderSeq([]int{1, 4}, []int{3})
		require.Equal(t, []int{1, 4}, drain(seq))
		require.ErrorContains(t, seq.Err(), `a row of section 1/2 of the sequence, of object "indexes/1", sorts below the row before it, of object "indexes/0"`)
	})
}

// oneArtifact returns a function that takes the results of a task and
// returns its only artifact, or the error of the task. It returns a function
// so a call can take the results of the task directly, as in
// oneArtifact(t)(c.doIndexMerge(ctx, node)).
func oneArtifact(t testing.TB) func([]v2.ResultArtifact, error) (v2.ResultArtifact, error) {
	return func(artifacts []v2.ResultArtifact, err error) (v2.ResultArtifact, error) {
		t.Helper()
		if err != nil {
			return v2.ResultArtifact{}, err
		}
		require.Len(t, artifacts, 1)
		return artifacts[0], nil
	}
}

// indexPageBytes returns the total compressed and uncompressed size of the pages in the
// postings and stats sections of tenant in the object at path.
func indexPageBytes(t *testing.T, bucket objstore.Bucket, tenant, path string) (compressed, uncompressed int64) {
	t.Helper()
	obj, err := dataobj.FromBucket(t.Context(), bucket, path, 0)
	require.NoError(t, err)
	for _, section := range obj.Sections() {
		if section.Tenant != tenant {
			continue
		}
		switch {
		case postings.CheckSection(section):
			opened, err := postings.Open(t.Context(), section, postings.SectionRef{})
			require.NoError(t, err)
			sectionStats, err := postings.ReadStats(t.Context(), opened)
			require.NoError(t, err)
			for _, column := range sectionStats.Columns {
				for _, page := range column.Pages {
					compressed += int64(page.CompressedSize)
					uncompressed += int64(page.UncompressedSize)
				}
			}
		case stats.CheckSection(section):
			opened, err := stats.Open(t.Context(), section)
			require.NoError(t, err)
			sectionStats, err := stats.ReadStats(t.Context(), opened)
			require.NoError(t, err)
			for _, column := range sectionStats.Columns {
				for _, page := range column.Pages {
					compressed += int64(page.CompressedSize)
					uncompressed += int64(page.UncompressedSize)
				}
			}
		}
	}
	return compressed, uncompressed
}

func totalBytes(values []int64) int64 {
	var total int64
	for _, value := range values {
		total += value
	}
	return total
}

// fakeTenantOverrides is a [TenantOverrides] that gives each tenant its own
// bloom deny list. A tenant that is not in the map has an empty list.
type fakeTenantOverrides map[string][]string

func (o fakeTenantOverrides) DataObjBloomDenyList(tenant string) []string { return o[tenant] }

func (fakeTenantOverrides) DataObjLabelEncoding(string) labelencoding.Encoding {
	return labelencoding.Plain
}

func (fakeTenantOverrides) DataObjMessageEncoding(string) logs.MessageEncoding {
	return logs.MessageEncodingPlain
}

func TestExecuteIndexMerge_BloomDenyList(t *testing.T) {
	ctx := context.Background()
	overrides := fakeTenantOverrides{"tenant-a": {"observed_timestamp"}}

	for _, tc := range []struct {
		tenant      string
		wantPassAll bool
	}{
		{tenant: "tenant-a", wantPassAll: true},
		{tenant: "tenant-b", wantPassAll: false},
	} {
		t.Run("merges the filters of "+tc.tenant, func(t *testing.T) {
			bucket := objstore.NewInMemBucket()
			srcPath := "source/index-0.dat"

			// The source index has a real filter for each column.
			b := postings.NewBuilder(nil, 0, 0, math.MaxInt)
			b.SetTenant(tc.tenant)
			for _, column := range []string{"observed_timestamp", "trace_id"} {
				b.PrepareBloomColumn("log-A", 0, column, 100, 0)
				require.NoError(t, b.ObserveBloomPosting(postings.BloomObservation{
					ObjectPath: "log-A", SectionIndex: 0, ColumnName: column, Value: "1", StreamID: 1, Timestamp: time.Unix(0, 1_000_000),
				}))
			}
			uploadSections(t, bucket, srcPath, b)

			c := newTestExecutorContext(t, bucket)
			c.tenantOverrides = overrides
			node := &physical.IndexMerge{
				NodeID: ulid.Make(),
				Tenant: tc.tenant,
				Runs:   []*compactionv2pb.RunRef{{Sections: []*compactionv2pb.SectionRef{{ObjectPath: srcPath, SectionIndex: 0}}}},
			}
			arts, err := oneArtifact(t)(c.doIndexMerge(ctx, node))
			require.NoError(t, err)

			requireBloomFilters(t, readAllPostingsRowsFromBucket(ctx, t, bucket, arts.Path), tc.wantPassAll)
		})
	}
}

// requireBloomFilters checks the bloom rows of the columns observed_timestamp
// and trace_id. The trace_id filter must prune the value "2". The
// observed_timestamp filter must match every value if wantPassAll is true, and
// must prune the value "2" otherwise.
func requireBloomFilters(t *testing.T, rows []postings.Row, wantPassAll bool) {
	t.Helper()

	matches := func(row postings.Row, value string) bool {
		var filter bloom.BloomFilter
		require.NoError(t, filter.UnmarshalBinary(row.BloomFilter))
		return filter.Test([]byte(value))
	}

	seen := map[string]bool{}
	for _, row := range rows {
		if row.Kind != postings.KindBloom {
			continue
		}
		seen[row.ColumnName] = true
		require.True(t, matches(row, "1"), "column %s must match its own value", row.ColumnName)
		switch row.ColumnName {
		case "observed_timestamp":
			require.Equal(t, wantPassAll, matches(row, "2"))
		case "trace_id":
			require.False(t, matches(row, "2"))
		}
	}
	require.Equal(t, map[string]bool{"observed_timestamp": true, "trace_id": true}, seen)
}
