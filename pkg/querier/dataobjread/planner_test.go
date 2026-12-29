package dataobjread

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/bucketstat"
	"github.com/grafana/loki/v3/pkg/dataobj/fixtures"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/objtest"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/xcap"

	"github.com/grafana/loki/pkg/push"
)

func TestPlanner_Plan(t *testing.T) {
	fixtureStreams := []logproto.Stream{
		{Labels: `{app="a"}`, Entries: []push.Entry{entry(t, 1, "one")}},
		{Labels: `{app="b"}`, Entries: []push.Entry{entry(t, 1, "two")}},
	}

	// newTestPlanner returns a planner over the fixture's objects, together with the descriptors
	// the metastore resolved for them.
	newTestPlanner := func(t *testing.T, ms metastore.Metastore) (*Planner, metastore.DataobjSectionDescriptors) {
		t.Helper()
		fixture := newObjectsFixture(t, fixtureStreams...)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		if ms == nil {
			ms = &fixedMetastore{descriptors: fixture.descriptors}
		}
		return NewPlanner(ms, opener, nil), fixture.descriptors
	}

	plainQuery := func(t *testing.T) QueryParams {
		t.Helper()
		expr, err := syntax.ParseSampleExpr(`sum by (app) (count_over_time({app=~".+"}[1m]))`)
		require.NoError(t, err)
		projection, err := NewProjectionPlan(expr, nil)
		require.NoError(t, err)
		return QueryParams{
			TimeRange:  NewQueryTimeRange(at(0), at(100), nil),
			Matchers:   syntax.MustParseLogSelector(`{app=~".+"}`, true).Matchers(),
			Projection: projection,
		}
	}

	hintedQuery := func(t *testing.T, ranges ...logproto.HintTimeRange) QueryParams {
		t.Helper()
		query := plainQuery(t)
		query.TimeRange = NewQueryTimeRange(at(0), at(100), ranges)
		return query
	}

	t.Run("it plans one task per resolved logs section", func(t *testing.T) {
		readPlanner, descriptors := newTestPlanner(t, nil)
		tasks, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))
		require.NoError(t, err)
		require.Len(t, tasks, len(descriptors))
	})

	t.Run("it omits the line from every task when only a pushed line filter reads it", func(t *testing.T) {
		readPlanner, _ := newTestPlanner(t, nil)
		expr, err := syntax.ParseSampleExpr(`sum by (app) (count_over_time({app=~".+"} |= "x" [1m]))`)
		require.NoError(t, err)
		projection, err := NewProjectionPlan(expr, nil)
		require.NoError(t, err)

		query := plainQuery(t)
		query.Projection = projection
		tasks, err := drainTasks(readPlanner.Plan(t.Context(), query))
		require.NoError(t, err)
		require.NotEmpty(t, tasks)
		for _, task := range tasks {
			require.False(t, task.needReturningLine)
		}
	})

	t.Run("it plans the stream IDs and no row ranges when the streams section has no start_row column", func(t *testing.T) {
		rows := fixtures.NewLogsFixtureBuilder(t)
		rows.ForStream(`{app="a"}`).Entry(1, "{}", "a1").Entry(2, "{}", "a2")
		fixture := newObjectsFixtureWithoutStartRow(t, rows)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		tasks, err := drainTasks(NewPlanner(&fixedMetastore{descriptors: fixture.descriptors}, opener, nil).Plan(t.Context(), plainQuery(t)))

		require.NoError(t, err)
		require.Len(t, tasks, 1)
		require.Equal(t, []int64{1}, tasks[0].streamIDs)
		require.Nil(t, tasks[0].streamRowRanges)
	})

	t.Run("it fails the query with the object path when the logs sections are not sorted by stream ID", func(t *testing.T) {
		rows := fixtures.NewLogsFixtureBuilder(t)
		rows.ForStream(`{app="a"}`).Entry(1, "{}", "a1").Entry(2, "{}", "a2")

		bucket := objstore.NewInMemBucket()
		t.Cleanup(func() { require.NoError(t, bucket.Close()) })
		sortedByTimestamp := fixtures.WithBuilderOptions(&logs.BuilderOptions{PageSizeHint: 1024 * 1024, PageMaxRowCount: 10000, SortOrder: logs.SortTimestampDESC})
		path := fixtures.StoredDataObject(t, bucket,
			fixtures.StreamsSection(t, objtest.Tenant, rows.Streams()),
			fixtures.LogsSection(t, objtest.Tenant, rows.Logs(), sortedByTimestamp),
		)
		opener := NewObjectOpener(bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		descriptor := &metastore.DataobjSectionDescriptor{
			SectionKey: metastore.SectionKey{ObjectPath: path, SectionIdx: 0},
			StreamIDs:  []int64{1},
		}
		readPlanner := NewPlanner(&fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{descriptor}}, opener, nil)

		_, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))

		require.EqualError(t, err, fmt.Sprintf("data object %q: logs section 0 is not sorted by stream ID", path))
	})

	t.Run("it fails the query when the metastore lists a stream that the logs section does not hold", func(t *testing.T) {
		fixture := newObjectsFixtureWithOptions(t, []objtest.Option{objtest.WithTargetSectionSize(1)}, fixtureStreams...)
		require.Len(t, fixture.descriptors, 2, "each stream must land in its own logs section")
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		descriptor := *fixture.descriptors[0]
		descriptor.StreamIDs = fixture.descriptors[1].StreamIDs
		readPlanner := NewPlanner(&fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&descriptor}}, opener, nil)

		_, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))

		require.EqualError(t, err, fmt.Sprintf("data object %q logs section %d: stream %d has no rows in the section",
			descriptor.ObjectPath, descriptor.SectionIdx, descriptor.StreamIDs[0]))
	})

	t.Run("it plans the rows of the streams it reads and none of the others in the section", func(t *testing.T) {
		fixture := newObjectsFixture(t,
			logproto.Stream{Labels: `{app="a"}`, Entries: []push.Entry{entry(t, 1, "a1"), entry(t, 2, "a2")}},
			logproto.Stream{Labels: `{app="b"}`, Entries: []push.Entry{entry(t, 1, "b1"), entry(t, 2, "b2"), entry(t, 3, "b3")}},
			logproto.Stream{Labels: `{app="c"}`, Entries: []push.Entry{entry(t, 1, "c1")}},
			logproto.Stream{Labels: `{app="d"}`, Entries: []push.Entry{entry(t, 1, "d1")}},
		)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		descriptor := *fixture.descriptors[0]
		descriptor.StreamIDs = []int64{1, 3}
		readPlanner := NewPlanner(&fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&descriptor}}, opener, nil)

		tasks, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))

		require.NoError(t, err)
		require.Len(t, tasks, 1)
		require.Equal(t, logs.StreamRowRanges{
			{StreamID: 1, SectionStartRow: 0, SectionEndRow: 1},
			{StreamID: 3, SectionStartRow: 4, SectionEndRow: 5},
		}, tasks[0].streamRowRanges, "the rows of stream 2 sit between the two ranges")
		require.Equal(t, []int64{1, 3}, tasks[0].streamIDs)
	})

	t.Run("it forwards the query's metadata predicates to the metastore for bloom pruning", func(t *testing.T) {
		fixture := newObjectsFixture(t, fixtureStreams...)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		ms := &fixedMetastore{descriptors: fixture.descriptors}
		readPlanner := NewPlanner(ms, opener, nil)

		expr, err := syntax.ParseSampleExpr(`sum by (app) (count_over_time({app=~".+"} | level="error" [1m]))`)
		require.NoError(t, err)
		projection, err := NewProjectionPlan(expr, nil)
		require.NoError(t, err)

		query := plainQuery(t)
		query.Projection = projection
		_, err = drainTasks(readPlanner.Plan(t.Context(), query))
		require.NoError(t, err)

		require.Len(t, ms.gotRequest.Predicates, 1)
		require.Equal(t, `level="error"`, ms.gotRequest.Predicates[0].String())
	})

	for _, test := range []struct {
		name  string
		shard *QueryShard
		want  *streams.HashRange
	}{
		{
			name:  "an unsharded query asks the metastore for no hash range",
			shard: nil,
			want:  nil,
		},
		{
			name:  "a shard count of one restricts no stream, so the planner asks the metastore for no hash range",
			shard: NewQueryShard(powerOfTwoShard(0, 1)),
			want:  nil,
		},
		{
			name:  "the first of two shards asks the metastore for the lower half of the hashes",
			shard: NewQueryShard(powerOfTwoShard(0, 2)),
			want:  &streams.HashRange{From: 0, To: 1<<63 - 1},
		},
		{
			name:  "the last of two shards asks the metastore for the upper half of the hashes",
			shard: NewQueryShard(powerOfTwoShard(1, 2)),
			want:  &streams.HashRange{From: 1 << 63, To: math.MaxUint64},
		},
		{
			name:  "a bounded shard of the whole fingerprint space restricts no stream, so the planner asks the metastore for no hash range",
			shard: NewQueryShard(boundedShard(0, math.MaxUint64)),
			want:  nil,
		},
		{
			name:  "one of many shards asks the metastore for the hashes of that shard",
			shard: NewQueryShard(powerOfTwoShard(5, 128)),
			want:  &streams.HashRange{From: 5 << 57, To: 6<<57 - 1},
		},
		{
			name:  "a bounded shard asks the metastore for the hashes of its bounds",
			shard: NewQueryShard(boundedShard(0, ^uint64(0)/2)),
			want:  &streams.HashRange{From: 0, To: ^uint64(0) / 2},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ms := &fixedMetastore{}
			readPlanner, _ := newTestPlanner(t, ms)

			query := plainQuery(t)
			query.Shard = test.shard
			_, err := drainTasks(readPlanner.Plan(t.Context(), query))
			require.NoError(t, err)

			require.Equal(t, test.want, ms.gotRequest.StreamHashRange)
		})
	}

	t.Run("a stream the metastore lists but the object does not hold fails the query", func(t *testing.T) {
		fixture := newObjectsFixture(t, fixtureStreams...)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		// Claim a stream ID no object holds, which is the index and the object disagreeing.
		corrupted := *fixture.descriptors[0]
		corrupted.StreamIDs = append([]int64{}, corrupted.StreamIDs...)
		corrupted.StreamIDs = append(corrupted.StreamIDs, 9999)

		ms := &fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&corrupted}}
		readPlanner := NewPlanner(ms, opener, nil)

		_, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))
		require.ErrorContains(t, err, "listed by the metastore is missing")
	})

	t.Run("a stream missing from a shard bucket-pruned read is taken as out of shard rather than an error", func(t *testing.T) {
		fixture := newObjectsFixture(t, fixtureStreams...)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		corrupted := *fixture.descriptors[0]
		corrupted.StreamIDs = append([]int64{}, corrupted.StreamIDs...)
		corrupted.StreamIDs = append(corrupted.StreamIDs, 9999)

		ms := &fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&corrupted}}
		readPlanner := NewPlanner(ms, opener, nil)

		// Two shards, so the read is bucket-pruned and a listed stream the pruned read did not
		// return is taken as out of shard.
		query := plainQuery(t)
		query.Shard = NewQueryShard(powerOfTwoShard(0, 2))
		require.NotNil(t, query.Shard.bucketRange(streams.DefaultShardLayout()), "the shard should map to a bucket range")

		tasks, err := drainTasks(readPlanner.Plan(t.Context(), query))
		require.NoError(t, err)
		require.NotEmpty(t, tasks)
		for _, task := range tasks {
			for _, rng := range task.streamRowRanges {
				require.NotEqual(t, int64(9999), rng.StreamID)
			}
		}
	})

	t.Run("a stream the metastore lists but the object does not hold fails the query when the shard can hold every hash", func(t *testing.T) {
		fixture := newObjectsFixture(t, fixtureStreams...)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		corrupted := *fixture.descriptors[0]
		corrupted.StreamIDs = append([]int64{}, corrupted.StreamIDs...)
		corrupted.StreamIDs = append(corrupted.StreamIDs, 9999)

		ms := &fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&corrupted}}
		readPlanner := NewPlanner(ms, opener, nil)

		query := plainQuery(t)
		query.Shard = NewQueryShard(boundedShard(0, math.MaxUint64))
		require.Nil(t, query.Shard.bucketRange(streams.DefaultShardLayout()), "the shard should map to no bucket range")

		_, err := drainTasks(readPlanner.Plan(t.Context(), query))
		require.EqualError(t, err, fmt.Sprintf("data object %q logs section %d: stream ID 9999 listed by the metastore is missing from the object's streams section", corrupted.ObjectPath, corrupted.SectionIdx))
	})

	for _, test := range []struct {
		name                   string
		buckets                uint32
		wantMissingStreamError bool
	}{
		{
			name:                   "a stream the metastore lists but the object does not hold fails the query when the object has one bucket, which the shard cannot prune",
			buckets:                1,
			wantMissingStreamError: true,
		},
		{
			name:    "a stream the metastore lists but the object does not hold is taken as out of shard when the object has 8 buckets, which the shard prunes",
			buckets: 8,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			layout := streams.NewLayout(streams.MustShardLayoutFromBuckets(test.buckets), []string{"label:app"})
			bucket, path, _ := createTestStoredObject(t, objtest.Tenant, &layout, `{app="a"}`, `{app="b"}`)
			opener := NewObjectOpener(bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

			descriptor := &metastore.DataobjSectionDescriptor{
				SectionKey: metastore.SectionKey{ObjectPath: path, SectionIdx: 0},
				StreamIDs:  []int64{1, 2, 9999},
			}
			readPlanner := NewPlanner(&fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{descriptor}}, opener, nil)

			query := plainQuery(t)
			query.Shard = NewQueryShard(powerOfTwoShard(0, 2))
			_, err := drainTasks(readPlanner.Plan(t.Context(), query))

			if !test.wantMissingStreamError {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, fmt.Sprintf("data object %q logs section 0: stream ID 9999 listed by the metastore is missing from the object's streams section", path))
		})
	}

	t.Run("a section the metastore lists with no stream fails the query", func(t *testing.T) {
		fixture := newObjectsFixture(t, fixtureStreams...)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		empty := *fixture.descriptors[0]
		empty.StreamIDs = nil

		ms := &fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&empty}}
		readPlanner := NewPlanner(ms, opener, nil)

		_, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))
		require.ErrorContains(t, err, "listed no stream")
	})

	t.Run("an object the bucket does not hold fails the query", func(t *testing.T) {
		fixture := newObjectsFixture(t, fixtureStreams...)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		missing := *fixture.descriptors[0]
		missing.ObjectPath = "objects/does-not-exist"

		ms := &fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&missing}}
		readPlanner := NewPlanner(ms, opener, nil)

		_, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))
		require.ErrorContains(t, err, `opening data object "objects/does-not-exist"`)
	})

	t.Run("a section listed twice by the metastore fails the query rather than counting it twice", func(t *testing.T) {
		fixture := newObjectsFixture(t, fixtureStreams...)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		repeated := *fixture.descriptors[0]
		ms := &fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{
			fixture.descriptors[0],
			&repeated,
		}}
		readPlanner := NewPlanner(ms, opener, nil)

		_, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))
		require.ErrorContains(t, err, "was listed twice")
	})

	t.Run("it plans the tasks of a batch before the metastore yields the next batch of the same object", func(t *testing.T) {
		fixture := newObjectsFixtureWithOptions(t, []objtest.Option{objtest.WithTargetSectionSize(1)}, fixtureStreams...)
		require.Len(t, fixture.descriptors, 2, "each stream must land in its own logs section")
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		ms := &streamingMetastore{
			batches: []metastore.DataobjSectionDescriptors{fixture.descriptors[:1], fixture.descriptors[1:]},
			next:    make(chan struct{}),
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		it := NewPlanner(ms, opener, nil).Plan(ctx, plainQuery(t))
		require.True(t, it.Next(), "no task arrived before the second batch")
		tasks := []ReadTask{it.At()}
		close(ms.next)

		rest, err := drainTasks(it)
		require.NoError(t, err)
		require.Len(t, append(tasks, rest...), 2)
	})

	t.Run("the sections of one object in one batch share one opened object", func(t *testing.T) {
		fixture := newObjectsFixtureWithOptions(t, []objtest.Option{objtest.WithTargetSectionSize(1)}, fixtureStreams...)
		require.Len(t, fixture.descriptors, 2, "each stream must land in its own logs section")
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		ms := &fixedMetastore{descriptors: fixture.descriptors}
		ctx, capture := xcap.NewCapture(t.Context(), nil)

		tasks, err := drainTasks(NewPlanner(ms, opener, nil).Plan(ctx, plainQuery(t)))
		require.NoError(t, err)
		require.Len(t, tasks, 2)

		for _, task := range tasks {
			require.Same(t, tasks[0].object, task.object)
		}
		require.Equal(t, int64(1), xcap.Value[int64](capture, dataobj.StatObjectsOpenedUncompacted))
	})

	t.Run("an object that two batches list is opened once for each batch", func(t *testing.T) {
		fixture := newObjectsFixtureWithOptions(t, []objtest.Option{objtest.WithTargetSectionSize(1)}, fixtureStreams...)
		require.Len(t, fixture.descriptors, 2, "each stream must land in its own logs section")
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		ms := &streamingMetastore{batches: []metastore.DataobjSectionDescriptors{fixture.descriptors[:1], fixture.descriptors[1:]}}
		ctx, capture := xcap.NewCapture(t.Context(), nil)

		tasks, err := drainTasks(NewPlanner(ms, opener, nil).Plan(ctx, plainQuery(t)))
		require.NoError(t, err)
		require.Len(t, tasks, 2)

		require.NotSame(t, tasks[0].object, tasks[1].object)
		require.Equal(t, int64(2), xcap.Value[int64](capture, dataobj.StatObjectsOpenedUncompacted))
	})

	t.Run("a section that two batches list fails the query rather than counting it twice", func(t *testing.T) {
		fixture := newObjectsFixture(t, fixtureStreams...)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		repeated := *fixture.descriptors[0]
		ms := &streamingMetastore{batches: []metastore.DataobjSectionDescriptors{fixture.descriptors, {&repeated}}}

		_, err := drainTasks(NewPlanner(ms, opener, nil).Plan(t.Context(), plainQuery(t)))
		require.ErrorContains(t, err, "was listed twice")
	})

	t.Run("aborting the iterator stops a running resolution and reports no error", func(t *testing.T) {
		fixture := newObjectsFixtureWithOptions(t, []objtest.Option{objtest.WithTargetSectionSize(1)}, fixtureStreams...)
		require.Len(t, fixture.descriptors, 2, "each stream must land in its own logs section")
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		ms := &streamingMetastore{
			batches: []metastore.DataobjSectionDescriptors{fixture.descriptors[:1], fixture.descriptors[1:]},
			next:    make(chan struct{}),
		}

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		it := NewPlanner(ms, opener, nil).Plan(ctx, plainQuery(t))
		require.True(t, it.Next())
		it.Abort(nil)

		require.NoError(t, it.Err())
	})

	t.Run("a resolution error surfaces through the iterator", func(t *testing.T) {
		wantErr := errors.New("metastore is down")
		readPlanner, _ := newTestPlanner(t, &fixedMetastore{err: wantErr})

		tasks, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))
		require.ErrorIs(t, err, wantErr)
		require.Empty(t, tasks)
	})

	t.Run("it opens no object when the hints skip every one of its sections", func(t *testing.T) {
		readPlanner, descriptors := newTestPlanner(t, nil)
		section := *descriptors[0]
		section.Start, section.End = at(70), at(80)
		readPlanner.metastore = &fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&section}}
		ctx, capture := xcap.NewCapture(t.Context(), nil)

		tasks, err := drainTasks(readPlanner.Plan(ctx, hintedQuery(t, hintRange(50, 60))))
		require.NoError(t, err)

		require.Empty(t, tasks)
		require.Zero(t, xcap.ValueFromRegion[int64](capture, regionStreamsReader, bucketstat.StatObjectRequestsGetRange))
		require.Zero(t, xcap.ValueFromRegion[int64](capture, regionStreamsReader, bucketstat.StatObjectRequestsGet))
	})

	t.Run("it plans the sections that a hint range overlaps and skips the others of the same object", func(t *testing.T) {
		readPlanner, descriptors := newTestPlanner(t, nil)
		kept, skipped := *descriptors[0], *descriptors[0]
		kept.Start, kept.End = at(50), at(55)
		skipped.SectionIdx += 100
		skipped.Start, skipped.End = at(70), at(80)
		readPlanner.metastore = &fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&kept, &skipped}}

		tasks, err := drainTasks(readPlanner.Plan(t.Context(), hintedQuery(t, hintRange(50, 60))))
		require.NoError(t, err)

		require.Len(t, tasks, 1)
		require.Equal(t, int(kept.SectionIdx), tasks[0].sectionIdx)
	})

	t.Run("it fails the query when the metastore lists a section twice, even if the hints skip it", func(t *testing.T) {
		readPlanner, descriptors := newTestPlanner(t, nil)
		section := *descriptors[0]
		section.Start, section.End = at(70), at(80)
		repeated := section
		readPlanner.metastore = &fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&section, &repeated}}

		_, err := drainTasks(readPlanner.Plan(t.Context(), hintedQuery(t, hintRange(50, 60))))
		require.ErrorContains(t, err, "was listed twice")
	})

	t.Run("it counts the sections the hints check and prune in the capture", func(t *testing.T) {
		readPlanner, descriptors := newTestPlanner(t, nil)
		kept, skipped, alsoSkipped := *descriptors[0], *descriptors[0], *descriptors[0]
		kept.Start, kept.End = at(50), at(55)
		skipped.SectionIdx += 100
		skipped.Start, skipped.End = at(70), at(80)
		alsoSkipped.SectionIdx += 200
		alsoSkipped.Start, alsoSkipped.End = at(80), at(90)
		readPlanner.metastore = &fixedMetastore{descriptors: metastore.DataobjSectionDescriptors{&kept, &skipped, &alsoSkipped}}
		ctx, capture := xcap.NewCapture(t.Context(), nil)

		_, err := drainTasks(readPlanner.Plan(ctx, hintedQuery(t, hintRange(50, 60))))
		require.NoError(t, err)

		require.Equal(t, int64(3), xcap.ValueFromRegion[int64](capture, regionStreamsReader, statTimeRangeHintSectionsChecked))
		require.Equal(t, int64(2), xcap.ValueFromRegion[int64](capture, regionStreamsReader, statTimeRangeHintSectionsPruned))
	})

	t.Run("it counts no section as checked when the query has no hints", func(t *testing.T) {
		readPlanner, _ := newTestPlanner(t, nil)
		ctx, capture := xcap.NewCapture(t.Context(), nil)

		_, err := drainTasks(readPlanner.Plan(ctx, plainQuery(t)))
		require.NoError(t, err)

		require.Zero(t, xcap.ValueFromRegion[int64](capture, regionStreamsReader, statTimeRangeHintSectionsChecked))
		require.Zero(t, xcap.ValueFromRegion[int64](capture, regionStreamsReader, statTimeRangeHintSectionsPruned))
	})

	t.Run("no task is planned when the access-control filter denies every stream", func(t *testing.T) {
		fixture := newObjectsFixture(t, fixtureStreams...)
		opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

		ms := &fixedMetastore{descriptors: fixture.descriptors}
		readPlanner := NewPlanner(ms, opener, denyEverythingFilterer{})

		tasks, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))
		require.NoError(t, err)
		require.Empty(t, tasks)
	})

	t.Run("planning releases the streams section of an object", func(t *testing.T) {
		readPlanner, _ := newTestPlanner(t, nil)

		tasks, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))
		require.NoError(t, err)
		require.NotEmpty(t, tasks)

		for _, task := range tasks {
			require.Nil(t, task.object.streamsSection)
		}
	})

	t.Run("an opened object is freed once the iterator moves past its last task", func(t *testing.T) {
		readPlanner, _ := newTestPlanner(t, nil)

		it := readPlanner.Plan(t.Context(), plainQuery(t))
		require.True(t, it.Next())
		opened := weak.Make(it.At().object)
		runtime.GC()
		require.NotNil(t, opened.Value(), "the iterator holds the task, so the object is still reachable")

		for it.Next() {
		}
		require.NoError(t, it.Err())

		require.Eventually(t, func() bool {
			runtime.GC()
			return opened.Value() == nil
		}, 10*time.Second, 10*time.Millisecond, "the planner, the opener or the iterator still holds the opened object")
		runtime.KeepAlive(it)
		runtime.KeepAlive(readPlanner)
	})

	t.Run("resolving no section plans no task and reports no error", func(t *testing.T) {
		readPlanner, _ := newTestPlanner(t, &fixedMetastore{})

		tasks, err := drainTasks(readPlanner.Plan(t.Context(), plainQuery(t)))
		require.NoError(t, err)
		require.Empty(t, tasks)
	})

	t.Run("it reads the objects it plans in a root region of their own", func(t *testing.T) {
		readPlanner, _ := newTestPlanner(t, nil)
		ctx, capture := xcap.NewCapture(t.Context(), nil)

		_, err := drainTasks(readPlanner.Plan(ctx, plainQuery(t)))
		require.NoError(t, err)

		var region *xcap.Region
		for _, r := range capture.Regions() {
			if r.Name() == regionStreamsReader {
				region = r
			}
		}
		require.NotNil(t, region, "the planner opens its objects in the streams-reader region")
		require.True(t, region.ParentID().IsZero(), "the region is a root, so its requests count for the streams-reader component")
		require.Positive(t, xcap.ValueFromRegion[int64](capture, regionStreamsReader, bucketstat.StatObjectRequestsGetRange))
		require.Positive(t, xcap.ValueFromRegion[int64](capture, regionStreamsReader, bucketstat.StatObjectBytesDownloaded))
	})
}

func TestPlanner_Admits(t *testing.T) {
	const (
		hashInShard    = uint64(0)
		hashOutOfShard = uint64(1) << 63
	)
	shard := NewQueryShard(powerOfTwoShard(0, 2))

	tests := []struct {
		name    string
		shard   *QueryShard
		buckets *shardBucketRange
		hash    uint64
		want    bool
	}{
		{
			name:    "admits a stream of an unsharded query",
			shard:   nil,
			buckets: nil,
			hash:    hashOutOfShard,
			want:    true,
		},
		{
			name:    "admits a stream inside the shard when the read pushed no bucket range down",
			shard:   shard,
			buckets: nil,
			hash:    hashInShard,
			want:    true,
		},
		{
			name:    "rejects a stream outside the shard when the read pushed no bucket range down",
			shard:   shard,
			buckets: nil,
			hash:    hashOutOfShard,
			want:    false,
		},
		{
			name:    "rejects a stream outside the shard when the bucket range is inexact",
			shard:   shard,
			buckets: &shardBucketRange{from: 0, to: 15, exact: false},
			hash:    hashOutOfShard,
			want:    false,
		},
		{
			name:    "admits a stream without checking its hash when the bucket range is exact",
			shard:   shard,
			buckets: &shardBucketRange{from: 0, to: 15, exact: true},
			hash:    hashOutOfShard,
			want:    true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := (&Planner{}).admits(labels.EmptyLabels(), test.hash, test.shard, test.buckets)

			require.Equal(t, test.want, got)
		})
	}
}

// TestPlanner_RecoversPanics asserts a panic on the planner's own goroutine fails the
// query instead of the process. Nothing above the planner can recover it, because it runs on a
// goroutine of its own.
func TestPlanner_RecoversPanics(t *testing.T) {
	fixture := newObjectsFixture(t, logproto.Stream{
		Labels:  `{app="a"}`,
		Entries: []push.Entry{entry(t, 1, "one")},
	})
	opener := NewObjectOpener(fixture.bucket, objtest.Tenant, DefaultHeadPrefetchBytes)

	expr, err := syntax.ParseSampleExpr(`count_over_time({app=~".+"}[1m])`)
	require.NoError(t, err)
	projection, err := NewProjectionPlan(expr, nil)
	require.NoError(t, err)

	readPlanner := NewPlanner(panickingMetastore{message: "metastore exploded"}, opener, nil)
	tasks, err := drainTasks(readPlanner.Plan(t.Context(), QueryParams{
		TimeRange:  NewQueryTimeRange(at(0), at(100), nil),
		Matchers:   syntax.MustParseLogSelector(`{app=~".+"}`, true).Matchers(),
		Projection: projection,
	}))
	require.ErrorContains(t, err, "metastore exploded")
	require.Empty(t, tasks)
}

// panickingMetastore panics instead of resolving, to drive the planner goroutine's panic
// recovery.
type panickingMetastore struct {
	metastore.Metastore

	message string
}

func (m panickingMetastore) SectionsStream(context.Context, metastore.SectionsRequest) iter.Seq2[metastore.DataobjSectionDescriptors, error] {
	panic(m.message)
}

// fixedMetastore yields the descriptors a test supplies as one batch, then err when it is set. A
// test uses it to present the planner with a section list a real metastore would not produce.
// Every other method is nil, so a call the planner should not make panics.
type fixedMetastore struct {
	metastore.Metastore

	descriptors metastore.DataobjSectionDescriptors
	err         error

	// gotRequest records what the planner asked for.
	gotRequest metastore.SectionsRequest
}

func (m *fixedMetastore) SectionsStream(_ context.Context, req metastore.SectionsRequest) iter.Seq2[metastore.DataobjSectionDescriptors, error] {
	m.gotRequest = req
	return func(yield func(metastore.DataobjSectionDescriptors, error) bool) {
		if len(m.descriptors) > 0 && !yield(m.descriptors, nil) {
			return
		}
		if m.err != nil {
			yield(nil, m.err)
		}
	}
}

// streamingMetastore yields the batches a test supplies. When next is set, the stream receives
// from next before each batch after the first. A test closes next to release the later batches.
type streamingMetastore struct {
	metastore.Metastore

	batches []metastore.DataobjSectionDescriptors
	next    chan struct{}
}

func (m *streamingMetastore) SectionsStream(ctx context.Context, _ metastore.SectionsRequest) iter.Seq2[metastore.DataobjSectionDescriptors, error] {
	return func(yield func(metastore.DataobjSectionDescriptors, error) bool) {
		for i, batch := range m.batches {
			if i > 0 && m.next != nil {
				select {
				case <-m.next:
				case <-ctx.Done():
					yield(nil, ctx.Err())
					return
				}
			}
			if !yield(batch, nil) {
				return
			}
		}
	}
}

// drainTasks collects every task the planner produces.
func drainTasks(it *TaskIterator) ([]ReadTask, error) {
	var tasks []ReadTask
	for it.Next() {
		tasks = append(tasks, it.At())
	}
	it.Abort(nil)
	return tasks, it.Err()
}
