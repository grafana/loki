package dataobjread

import (
	"context"
	"fmt"
	"runtime/debug"

	"github.com/go-kit/log/level"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
	util_server "github.com/grafana/loki/v3/pkg/util/server"
	"github.com/grafana/loki/v3/pkg/xcap"
)

const (
	// maxParallelObjectResolves caps how many planObject goroutines run at once. Each one opens and
	// reads the streams of one object, then sends its tasks. A send blocks while the task queue is
	// full. A goroutine holds its opened object until its last send returns. So this cap also
	// bounds the objects that blocked sends hold.
	maxParallelObjectResolves = 128
)

// statTimeRangeHintSectionsChecked counts the logs sections that the planner checks against the time
// range hints. A query without hints checks no section.
var statTimeRangeHintSectionsChecked = xcap.NewStatisticInt64("dataobj.hints.time_range.sections.checked", xcap.AggregationTypeSum)

// statTimeRangeHintSectionsPruned counts the logs sections that the planner prunes because no time
// range hint overlaps their time range.
var statTimeRangeHintSectionsPruned = xcap.NewStatisticInt64("dataobj.hints.time_range.sections.pruned", xcap.AggregationTypeSum)

// Planner turns a metric query into the section-read tasks the reader runs. It takes the sections
// from the metastore, reads their streams to compute stream hashes, and applies the per-stream
// filters. It also narrows the metastore window to the hint ranges of the query. It skips the
// sections that no hint range overlaps.
type Planner struct {
	metastore metastore.Metastore
	opener    *ObjectOpener

	// filterer rejects streams a request may not read. It is nil when nothing filters.
	filterer chunk.Filterer
}

// NewPlanner returns a Planner that lists sections from ms and opens their objects with opener.
// A nil filterer rejects no stream.
func NewPlanner(ms metastore.Metastore, opener *ObjectOpener, filterer chunk.Filterer) *Planner {
	return &Planner{metastore: ms, opener: opener, filterer: filterer}
}

// Plan streams the query's read tasks through the returned iterator.
//
// A background goroutine plans the sections of each index object as soon as the metastore has read
// it. The reader can start on one object's logs while the metastore still reads later index
// objects.
//
// The iterator records an error from the metastore or from planning. Err returns it.
func (p *Planner) Plan(ctx context.Context, query QueryParams) *TaskIterator {
	ctx, cancel := context.WithCancel(ctx)
	tasks := make(chan ReadTask, planBufferSize)
	it := newTaskIterator(tasks, cancel)

	go func() {
		defer close(it.done)
		defer close(tasks)

		// Fail the query rather than the process. Every goroutine this package starts recovers:
		// none of them is covered by the server's request-level recovery, and the metastore lookup
		// on this goroutine decodes stored objects, so one malformed object would otherwise take
		// the querier down and abort every other in-flight query.
		defer func() {
			if panicked := recover(); panicked != nil {
				util_server.RecordPanic()

				level.Error(util_log.Logger).Log(
					"msg", "panic planning data object reads",
					"panic", panicked,
					"stack", string(debug.Stack()),
				)
				it.setErr(fmt.Errorf("planning data object reads: %v", panicked))
			}
		}()

		// The object opens and streams reads get a root region of their own. Without one their
		// requests and bytes run outside any region and go uncounted.
		planCtx, _ := xcap.StartRegion(ctx, regionStreamsReader)
		if err := p.planSections(ctx, planCtx, query, tasks); err != nil {
			it.setErr(err)
		}
	}()

	return it
}

// planSections plans the sections the metastore yields, as it yields them.
//
// The metastore yields one batch per index object: the sections that index object lists and no
// earlier batch did. planSections groups a batch by data object and plans the data objects
// concurrently. It sends the tasks of a data object as soon as that object is planned.
//
// ctx reaches the metastore and planCtx reaches the planning goroutines, so their requests count
// in different regions.
func (p *Planner) planSections(ctx, planCtx context.Context, query QueryParams, out chan<- ReadTask) error {
	// The hint ranges can cover a small part of the query window. A narrow window makes the
	// metastore open fewer index objects and return fewer sections.
	//
	// Hints that match nothing in the query window leave nothing to read. Return before any
	// request to the metastore or to object storage.
	start, end, ok := query.TimeRange.window()
	if !ok {
		return nil
	}

	planCtx, cancelPlans := context.WithCancel(planCtx)
	group, planCtx := errgroup.WithContext(planCtx)
	group.SetLimit(maxParallelObjectResolves)

	// Stop the planning goroutines and wait for them however this function ends, including a
	// panic. The caller closes the out channel after this function returns. A goroutine that still
	// sends would panic on the closed channel.
	defer func() {
		cancelPlans()
		_ = group.Wait()
	}()

	// The metastore yields each section once. A repeat is a metastore bug. The planner then fails
	// the query, because planning a section twice emits its rows twice.
	planned := make(map[metastore.SectionKey]struct{})

	for batch, streamErr := range p.metastore.SectionsStream(ctx, metastore.SectionsRequest{
		Start:           start,
		End:             end,
		Matchers:        query.Matchers,
		Predicates:      query.Projection.sectionPredicates(),
		StreamHashRange: query.Shard.hashRange(),
	}) {
		// Planning failed or the query context ended. Returning from the loop cancels the metastore
		// reads and waits for them to end.
		if planCtx.Err() != nil {
			return context.Cause(planCtx)
		}

		if streamErr != nil {
			return fmt.Errorf("resolving data object sections: %w", streamErr)
		}

		for _, descriptor := range batch {
			if _, repeated := planned[descriptor.SectionKey]; repeated {
				return fmt.Errorf(
					"data object %q logs section %d was listed twice, so reading it would count its rows twice",
					descriptor.ObjectPath, descriptor.SectionIdx,
				)
			}
			planned[descriptor.SectionKey] = struct{}{}
		}

		// Skip the sections that no hint range overlaps, before the planner opens their objects.
		// The repeat check above covers the whole batch. A metastore bug therefore fails the query,
		// even for a section that the hints skip.
		admitted := query.TimeRange.admittedSections(batch)
		if query.TimeRange.hasHints() {
			region := xcap.RegionFromContext(planCtx)
			region.Record(statTimeRangeHintSectionsChecked.Observe(int64(len(batch))))
			region.Record(statTimeRangeHintSectionsPruned.Observe(int64(len(batch) - len(admitted))))
		}
		batch = admitted

		for path, descriptors := range batch.ByObject() {
			group.Go(func() (err error) {
				// Decoding an object can panic on a column whose type does not match its schema.
				// This runs on a goroutine an errgroup deliberately does not recover, so without
				// this the panic takes the querier process down instead of one query.
				defer func() {
					if panicked := recover(); panicked != nil {
						util_server.RecordPanic()

						level.Error(util_log.Logger).Log(
							"msg", "panic planning reads of a data object",
							"object", path,
							"panic", panicked,
							"stack", string(debug.Stack()),
						)
						err = fmt.Errorf("planning reads of data object %q: %v", path, panicked)
					}
				}()

				tasks, err := p.planObject(planCtx, path, descriptors, query)
				if err != nil {
					return err
				}

				for _, task := range tasks {
					select {
					case out <- task:
					case <-planCtx.Done():
						return planCtx.Err()
					}
				}
				return nil
			})
		}
	}
	return group.Wait()
}

// planObject opens the object, and reads the streams of the given sections in one read. When the
// streams section has the start_row column, it also builds the row layout from all logs sections
// of the object. It then plans one task for each logs section that keeps a stream after filtering.
//
// The tasks share the opened object.
//
// descriptors must all belong to the object at path. Their stream IDs are only meaningful there,
// because each object's builder assigns its own. Another index object can list the other sections
// of the same data object. planObject then runs again for that object, and opens it again.
func (p *Planner) planObject(ctx context.Context, path string, descriptors metastore.DataobjSectionDescriptors, query QueryParams) ([]ReadTask, error) {
	object, err := p.opener.open(ctx, path)
	if err != nil {
		return nil, err
	}

	// Only planning reads the streams section. The tasks reference the object, so a section that
	// the object kept would stay in memory until the last task is gone.
	defer object.releaseStreamsSection()

	// The shard bucket range depends on the shard layout of this object, which can differ from the
	// layout of the other objects of the query.
	buckets, err := object.shardBucketRange(ctx, query.Shard)
	if err != nil {
		return nil, err
	}

	// A streams section with the start_row column places each stream in the row sequence of the
	// object. The tasks then read row ranges. Without the column, they match stream IDs against the
	// stream-ID column of the logs sections.
	hasStartRow, err := object.hasStartRow(ctx)
	if err != nil {
		return nil, err
	}

	// With the start_row column, open all logs sections while the streams read runs. The row layout
	// needs all of them.
	var (
		decoded        map[int64]labels.Labels
		streamRowSpans []logs.StreamRowSpan
		logsSections   []*logs.Section
	)
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() (err error) {
		decoded, streamRowSpans, err = object.readStreams(groupCtx, descriptors.StreamIDs(), buckets)
		return err
	})
	if hasStartRow {
		group.Go(func() (err error) {
			logsSections, err = object.openLogsSections(groupCtx)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}

	var layout *logs.RowLayout
	if hasStartRow {
		layout, err = logs.NewRowLayout(logsSections, streamRowSpans)
		if err != nil {
			return nil, fmt.Errorf("data object %q: %w", path, err)
		}
	}

	streams := newObjectStreams(decoded, func(streamLabels labels.Labels, streamHash uint64) bool {
		return p.admits(streamLabels, streamHash, query.Shard, buckets)
	})

	tasks := make([]ReadTask, 0, len(descriptors))
	for _, descriptor := range descriptors {
		task, ok, err := p.planSection(object, descriptor, streams, query, buckets != nil, layout)
		if err != nil {
			return nil, err
		}
		if ok {
			tasks = append(tasks, task)
		}
	}
	return tasks, nil
}

// planSection plans the read of one logs section. ok is false when no stream of it survives
// filtering, so there is nothing to read.
//
// A stream the metastore lists but the streams read did not return means one of two things,
// which prunedShardBuckets tells apart. prunedShardBuckets reports whether the streams read pushed
// a shard bucket range down.
//
// A read without a shard bucket range returns every listed stream, so a missing one is a broken
// invariant between the index and the object. That fails the query: dropping the stream would
// under-count it silently.
//
// A read with a shard bucket range pushes the shard bucket predicate down, so a missing stream is
// out of shard. One pruned read cannot tell that from a genuinely missing stream, and the extra
// read it would take to find out costs more than the invariant is worth here.
//
// layout locates the streams in the rows of the object, and is nil for an object whose streams
// section has no start_row column. With a layout, a stream that the layout does not place in the
// section fails the query. Without one, the task matches the stream IDs while it reads the section.
func (p *Planner) planSection(object *openObject, descriptor *metastore.DataobjSectionDescriptor, streams *objectStreams, query QueryParams, prunedShardBuckets bool, layout *logs.RowLayout) (ReadTask, bool, error) {
	if len(descriptor.StreamIDs) == 0 {
		return ReadTask{}, false, fmt.Errorf(
			"data object %q logs section %d: the resolver listed no stream for the section",
			descriptor.ObjectPath, descriptor.SectionIdx,
		)
	}

	var (
		streamIDs  = make([]int64, 0, len(descriptor.StreamIDs))
		labelNames = map[string]struct{}{}
		seen       = map[int64]struct{}{}
	)

	for _, id := range descriptor.StreamIDs {
		if !streams.decoded(id) {
			if prunedShardBuckets {
				continue
			}
			return ReadTask{}, false, fmt.Errorf(
				"data object %q logs section %d: stream ID %d listed by the metastore is missing from the object's streams section",
				descriptor.ObjectPath, descriptor.SectionIdx, id,
			)
		}
		if !streams.admits(id) {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		streamIDs = append(streamIDs, id)
		streams.admittedByID[id].streamLabels.Range(func(label labels.Label) { labelNames[label.Name] = struct{}{} })
	}

	if len(streamIDs) == 0 {
		return ReadTask{}, false, nil
	}

	// Decide pushdown against this section's stream labels alone, so the gate stays as narrow
	// as it can be: a key that is a stream label in another section can still be pushed here.
	columns, metadataNames, predicates := query.Projection.forStreams(labelNames)

	var streamRowRanges logs.StreamRowRanges
	if layout != nil {
		var err error
		streamRowRanges, err = layout.StreamRowRanges(int(descriptor.SectionIdx), streamIDs)
		if err != nil {
			return ReadTask{}, false, fmt.Errorf("data object %q logs section %d: %w", descriptor.ObjectPath, descriptor.SectionIdx, err)
		}
	}

	return ReadTask{
		object:            object,
		sectionIdx:        int(descriptor.SectionIdx),
		streamIDs:         streamIDs,
		streamRowRanges:   streamRowRanges,
		streams:           streams,
		columns:           columns,
		metadataNames:     metadataNames,
		predicates:        predicates,
		needReturningLine: query.Projection.needReturningLine,
		timePredicate:     query.TimeRange.predicate,
	}, true, nil
}

// admits reports whether a stream passes the query's per-stream filters. buckets is the shard
// bucket range that the streams read of the object pushed down, or nil if it pushed none.
func (p *Planner) admits(streamLabels labels.Labels, streamHash uint64, shard *QueryShard, buckets *shardBucketRange) bool {
	if p.filterer != nil && p.filterer.ShouldFilter(streamLabels) {
		return false
	}

	// The shard bucket range resolves a shard exactly only for a power-of-two shard of at most the
	// shard bucket count of the object. Any other shard maps to a range that covers streams outside
	// it, or to no range, so the stream hash still has to be checked.
	if shard != nil && !buckets.isExact() {
		if !shard.assignment.Match(model.Fingerprint(streamHash)) {
			return false
		}
	}

	return true
}
