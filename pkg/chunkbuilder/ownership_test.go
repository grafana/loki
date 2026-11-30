package chunkbuilder

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	lokiring "github.com/grafana/loki/v3/pkg/util/ring"
)

func TestOwnership_FlagsTheStreamsThatMoveToAnotherPartition(t *testing.T) {
	b, m := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v13"))
	streams := pushStreams(t, b, "tenant", 100)
	r := newFakePartitionRing(map[int32]ring.PartitionState{0: ring.PartitionActive})
	o := newTestOwnership(r, b)

	o.check()
	require.Empty(t, notOwned(b), "partition 0 owns every stream while it is the only active one")

	// A new active partition takes some of the streams, as the distributor
	// routes them.
	r.set(map[int32]ring.PartitionState{0: ring.PartitionActive, 1: ring.PartitionActive})
	o.check()
	var moved []string
	for _, ls := range streams {
		if routeOf(t, r, "tenant", ls) == 1 {
			moved = append(moved, ls.String())
		}
	}
	require.NotEmpty(t, moved)
	require.Less(t, len(moved), len(streams))
	require.ElementsMatch(t, moved, notOwned(b))
	require.Equal(t, float64(len(moved)), testutil.ToFloat64(m.notOwnedStreams))

	// The sweep finalizes the open chunks of the streams that moved, and
	// leaves the others open.
	b.sweep(testNow)
	require.Equal(t, float64(len(moved)), testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeNotOwned)))
	require.Equal(t, float64(len(streams)-len(moved)), testutil.ToFloat64(m.openChunks))
	require.Len(t, b.takeFinalized(t), len(moved))

	// The next sweep removes the streams that moved, now without chunks.
	b.sweep(testNow)
	require.Zero(t, testutil.ToFloat64(m.notOwnedStreams))
	require.Empty(t, notOwned(b))
}

func TestOwnership_IdleComesFirst(t *testing.T) {
	b, m := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v13"))
	pushStreams(t, b, "tenant", 10)
	r := newFakePartitionRing(map[int32]ring.PartitionState{0: ring.PartitionInactive, 1: ring.PartitionActive})
	o := newTestOwnership(r, b)
	o.check()
	require.Len(t, notOwned(b), 10)

	b.sweep(testNow.Add(24 * time.Hour))
	require.Equal(t, 10.0, testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeIdle)))
	require.Zero(t, testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeNotOwned)))
}

func TestOwnership_AnInactivePartitionOwnsNoStream(t *testing.T) {
	b, m := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v13"))
	pushStreams(t, b, "tenant-a", 10)
	pushStreams(t, b, "tenant-b", 10)
	r := newFakePartitionRing(map[int32]ring.PartitionState{0: ring.PartitionActive, 1: ring.PartitionActive})
	o := newTestOwnership(r, b)
	o.check()

	// Downscaling partition 0 makes it inactive, and partition 1 takes all of
	// its streams.
	r.set(map[int32]ring.PartitionState{0: ring.PartitionInactive, 1: ring.PartitionActive})
	o.check()
	require.Len(t, notOwned(b), 20)

	b.sweep(testNow)
	require.Equal(t, 20.0, testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeNotOwned)))
	require.Zero(t, testutil.ToFloat64(m.openChunks))
}

func TestOwnership_FailsOpenWithoutAnActivePartition(t *testing.T) {
	b, m := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v13"))
	pushStreams(t, b, "tenant", 10)
	r := newFakePartitionRing(map[int32]ring.PartitionState{0: ring.PartitionInactive, 1: ring.PartitionActive})
	o := newTestOwnership(r, b)
	o.check()
	require.Len(t, notOwned(b), 10)

	// As the ingester's check, an error leaves the streams it did not reach
	// owned.
	r.set(map[int32]ring.PartitionState{0: ring.PartitionInactive, 1: ring.PartitionInactive})
	o.check()
	require.Empty(t, notOwned(b))
	require.Zero(t, testutil.ToFloat64(m.notOwnedStreams))

	b.sweep(testNow)
	require.Zero(t, testutil.ToFloat64(m.chunksFinalized.WithLabelValues(finalizeNotOwned)))
}

func TestOwnership_ChecksOnlyWhenTheActivePartitionsChange(t *testing.T) {
	b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v13"))
	r := newFakePartitionRing(map[int32]ring.PartitionState{0: ring.PartitionActive, 1: ring.PartitionActive})
	o := newTestOwnership(r, b)
	o.check()

	// A stream that arrives after the check is owned, as in ingesters, until
	// the active partitions change again. A pending partition does not count.
	streams := pushStreams(t, b, "tenant", 50)
	r.set(map[int32]ring.PartitionState{0: ring.PartitionActive, 1: ring.PartitionActive, 2: ring.PartitionPending})
	o.check()
	require.Empty(t, notOwned(b))

	r.set(map[int32]ring.PartitionState{0: ring.PartitionActive, 1: ring.PartitionActive, 2: ring.PartitionActive})
	o.check()
	var moved int
	for _, ls := range streams {
		if routeOf(t, r, "tenant", ls) != 0 {
			moved++
		}
	}
	require.Len(t, notOwned(b), moved)
}

func TestOwnership_WaitsForItsPartitionToBeActive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		waiting map[int32]ring.PartitionState
	}{
		{
			name:    "while it is pending",
			waiting: map[int32]ring.PartitionState{0: ring.PartitionPending, 1: ring.PartitionActive},
		},
		{
			name:    "while it is missing",
			waiting: map[int32]ring.PartitionState{1: ring.PartitionActive},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v13"))
			streams := pushStreams(t, b, "tenant", 50)
			r := newFakePartitionRing(tc.waiting)
			o := newTestOwnership(r, b)

			// Partition 1 is the only active one, but the ring routes nothing
			// to partition 0 yet, so its streams are not checked.
			o.check()
			require.Empty(t, notOwned(b))
			require.Nil(t, o.previousActive, "the partition switching to ACTIVE is still a change")

			r.set(map[int32]ring.PartitionState{0: ring.PartitionActive, 1: ring.PartitionActive})
			o.check()
			var moved []string
			for _, ls := range streams {
				if routeOf(t, r, "tenant", ls) == 1 {
					moved = append(moved, ls.String())
				}
			}
			require.NotEmpty(t, moved)
			require.ElementsMatch(t, moved, notOwned(b))
		})
	}
}

func TestOwnership_SkipsAnEmptyRing(t *testing.T) {
	b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v13"))
	pushStreams(t, b, "tenant", 10)
	o := newTestOwnership(newFakePartitionRing(nil), b)
	o.check()
	require.Empty(t, notOwned(b))
	require.Nil(t, o.previousActive, "an empty ring is not a change")
}

func TestOwnershipService_ChecksEveryInterval(t *testing.T) {
	b, _ := newTestBuilder(t, testBuilderConfig(t), testSchemaConfig("2020-10-24:v13"))
	pushStreams(t, b, "tenant", 10)
	r := newFakePartitionRing(map[int32]ring.PartitionState{0: ring.PartitionInactive, 1: ring.PartitionActive})
	svc := newOwnershipService(0, r, b.builder, 10*time.Millisecond, log.NewNopLogger())
	require.NoError(t, services.StartAndAwaitRunning(t.Context(), svc))
	defer func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), svc)) }()

	require.Eventually(t, func() bool { return len(notOwned(b)) == 10 }, 10*time.Second, 10*time.Millisecond)
}

// newTestOwnership returns the ownership of partition 0 in r.
func newTestOwnership(r ring.PartitionRingReader, b *testBuilder) *ownership {
	return &ownership{partitionID: 0, ring: r, builder: b.builder, logger: log.NewNopLogger()}
}

// pushStreams pushes one entry to each of n streams of tenant, and returns
// their labels.
func pushStreams(t *testing.T, b *testBuilder, tenant string, n int) []labels.Labels {
	t.Helper()
	streams := make([]labels.Labels, 0, n)
	for i := range n {
		ls := labels.FromStrings("app", fmt.Sprintf("app-%d", i))
		pushEntries(t, b, tenant, ls, testNow, entry(testNow, "line"))
		streams = append(streams, ls)
	}
	return streams
}

// routeOf returns the partition that a distributor routes the stream of
// tenant with ls to in r: the active partition of the stream's token.
func routeOf(t *testing.T, r ring.PartitionRingReader, tenant string, ls labels.Labels) int32 {
	t.Helper()
	partition, err := r.PartitionRing().ActivePartitionForKey(lokiring.TokenFor(tenant, ls.String()))
	require.NoError(t, err)
	return partition
}

// notOwned returns the labels of the streams that are flagged as not owned.
func notOwned(b *testBuilder) []string {
	var out []string
	for _, tn := range b.tenantList() {
		for _, s := range tn.streamList() {
			s.chunkMtx.Lock()
			if s.notOwned {
				out = append(out, s.labels.String())
			}
			s.chunkMtx.Unlock()
		}
	}
	return out
}

// A fakePartitionRing is a partition ring that tests change.
type fakePartitionRing struct {
	mtx sync.Mutex
	r   *ring.PartitionRing
}

// newFakePartitionRing returns a ring with the partitions in their states.
func newFakePartitionRing(partitions map[int32]ring.PartitionState) *fakePartitionRing {
	f := &fakePartitionRing{}
	f.set(partitions)
	return f
}

func (f *fakePartitionRing) set(partitions map[int32]ring.PartitionState) {
	desc := ring.NewPartitionRingDesc()
	for id, state := range partitions {
		desc.AddPartition(id, state, time.Now())
	}
	r, err := ring.NewPartitionRing(*desc)
	if err != nil {
		panic(err)
	}
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.r = r
}

// PartitionRing implements ring.PartitionRingReader.
func (f *fakePartitionRing) PartitionRing() *ring.PartitionRing {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	return f.r
}
