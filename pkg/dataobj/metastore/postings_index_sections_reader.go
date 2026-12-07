package metastore

import (
	"context"
	"fmt"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/prometheus/model/labels"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/xcap"
)

// maxConcurrentSectionOpens caps how many postings sections are opened
// concurrently in Open. Hardcoded for now.
const maxConcurrentSectionOpens = 64

// indexObject is one index object of an index run, with the shard layout
// that its ToC entry records.
type indexObject struct {
	obj *dataobj.Object

	// path is the path of obj in the bucket. It names the object in the errors of its sections.
	path string

	// shardBuckets is the shard layout from the ToC. The zero value means the
	// reader reads the layout from obj.
	shardBuckets indexpointers.ShardBuckets
}

// postingsIndexSectionsReader selects the streams that its matchers match. It reads the postings
// sections of one index run through one streamSelector.
//
// The reader works in one pass: Open, then selectStreams, then Close. It is not safe for
// concurrent use.
//
// A postings section lives as long as its *dataobj.Object, so the reader does not close it.
type postingsIndexSectionsReader struct {
	logger  log.Logger
	objects []indexObject

	matchers   []*labels.Matcher
	predicates []*labels.Matcher
	start, end time.Time
	hashRange  *streams.HashRange

	initialized bool
	selector    *streamSelector
}

func newPostingsIndexSectionsReader(
	logger log.Logger,
	objects []indexObject,
	start, end time.Time,
	matchers []*labels.Matcher,
	predicates []*labels.Matcher,
	hashRange *streams.HashRange,
) *postingsIndexSectionsReader {
	return &postingsIndexSectionsReader{
		logger:     logger,
		objects:    objects,
		matchers:   matchers,
		predicates: predicates,
		start:      start,
		end:        end,
		hashRange:  hashRange,
	}
}

// Open opens the postings sections of the index objects, and the stream selector over them.
//
// It returns an error in these cases:
//
//   - The context has no tenant ID.
//   - A read of a postings section or of a shard layout fails.
//   - The index objects have different shard layouts.
//   - Every matcher is a filter, so the postings cannot list the streams.
//
// A call after a successful call does nothing, even after Close.
func (r *postingsIndexSectionsReader) Open(ctx context.Context) error {
	if r.initialized {
		return nil
	}

	ctx, sp := xcap.StartSpan(ctx, tracer, "metastore.postingsIndexSectionsReader.Open")
	defer sp.End()

	tenant, err := user.ExtractOrgID(ctx)
	if err != nil {
		return fmt.Errorf("extracting org ID: %w", err)
	}

	matchingPostings, matchingIndexes := postingsSectionsOf(r.objects, tenant)

	// A request without a hash range has nothing to prune, so it reads no layout.
	var layoutObjects []indexObject
	if r.hashRange != nil {
		layoutObjects = matchingIndexes
	}
	opened, layouts, err := openPostingsFromIndexRun(ctx, tenant, matchingPostings, layoutObjects)
	if err != nil {
		return err
	}
	bucketRange, err := shardBucketRange(r.hashRange, layouts)
	if err != nil {
		return err
	}

	// Open readers of the sections, configured with the input predicates
	selector := newUnbucketedStreamSelector(r.matchers, r.predicates, bucketRange)
	if err := selector.open(ctx, opened, maxConcurrentSectionOpens); err != nil {
		return fmt.Errorf("opening postings readers: %w", err)
	}
	r.selector = selector

	r.initialized = true
	return nil
}

// selectStreams returns one SectionStreams for each logs section with a stream that the matchers
// select in the time range. An equality predicate drops a section that cannot hold its value. The
// sections are in the order of their object path and section index.
//
// A hash range prunes by shard bucket, so a section can list streams outside the range.
//
// selectStreams panics unless Open succeeded. It scans the postings sections once, so a second
// call returns an error. A reader with no matcher scans nothing, so every call returns no section.
func (r *postingsIndexSectionsReader) selectStreams(ctx context.Context) ([]SectionStreams, error) {
	// The selector gets ctx, not the context of the span. It records its statistics in the region
	// of ctx.
	_, sp := xcap.StartSpan(ctx, tracer, "metastore.postingsIndexSectionsReader.selectStreams")
	defer sp.End()

	return r.selector.selectStreams(ctx, r.start, r.end)
}

// Close closes the scanners that Open created, and returns their joined close errors. It does
// nothing when Open did not succeed.
func (r *postingsIndexSectionsReader) Close() error {
	if r.selector == nil {
		return nil
	}
	return r.selector.close()
}

// shardBucketRange maps hashRange to the shard buckets of layouts. It returns nil when hashRange
// is nil, because the request has no range to prune. It returns nil when layouts is empty, because
// no index object has postings to prune. It returns nil when the range covers every shard bucket,
// because such a range prunes nothing.
//
// Every layout must be the same. It returns an error that wraps [streams.ErrMixedShardLayouts]
// otherwise. Writers never produce such a run.
func shardBucketRange(hashRange *streams.HashRange, layouts []streams.ShardLayout) (*postings.ShardBucketRange, error) {
	if hashRange == nil || len(layouts) == 0 {
		return nil, nil
	}

	layout, err := streams.CommonShardLayout(layouts)
	if err != nil {
		return nil, err
	}

	from, to := layout.BucketRange(*hashRange)
	if layout.CoversAllShardBuckets(from, to) {
		return nil, nil
	}
	return &postings.ShardBucketRange{From: from, To: to}, nil
}

// objectSection is a section of an index object, with its reference: the path of the object and the
// position of the section in it.
type objectSection struct {
	section *dataobj.Section
	ref     postings.SectionRef
}

// postingsSectionsOf returns the postings sections of tenant in objects, and the objects that hold
// at least one of them. Both keep the order of objects.
func postingsSectionsOf(objects []indexObject, tenant string) (matchingPostings []objectSection, matchingIndexes []indexObject) {
	for _, object := range objects {
		objectHasPostings := false
		for index, section := range object.obj.Sections() {
			if section.Tenant != tenant || !postings.CheckSection(section) {
				continue
			}
			matchingPostings = append(matchingPostings, objectSection{
				section: section,
				ref:     postings.SectionRef{ObjectPath: object.path, SectionIndex: int64(index)},
			})
			objectHasPostings = true
		}
		if objectHasPostings {
			matchingIndexes = append(matchingIndexes, object)
		}
	}
	return matchingPostings, matchingIndexes
}

// openPostingsFromIndexRun opens sections in parallel, and returns them in their order. It also
// reads the shard layout of tenant in each of layoutObjects, one after another, and returns the
// layouts in their order. A failed read or open cancels the others.
func openPostingsFromIndexRun(ctx context.Context, tenant string, sections []objectSection, layoutObjects []indexObject) ([]*postings.Section, []streams.ShardLayout, error) {
	opened := make([]*postings.Section, len(sections))
	layouts := make([]streams.ShardLayout, len(layoutObjects))
	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrentSectionOpens)

	// Read the layout in parallel with the postings sections, so the two reads overlap.
	if len(layoutObjects) > 0 {
		g.Go(func() error {
			for i, object := range layoutObjects {
				layout, err := object.shardLayout(groupCtx, tenant)
				if err != nil {
					return err
				}
				layouts[i] = layout
			}
			return nil
		})
	}

	for i, section := range sections {
		g.Go(func() error {
			sec, err := postings.Open(groupCtx, section.section, section.ref)
			if err != nil {
				return wrapErrWithPostingsSection(fmt.Errorf("opening postings section: %w", err), section.ref)
			}
			opened[i] = sec
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	return opened, layouts, nil
}

// shardLayout returns the shard layout of tenant in o. It takes the layout from
// the ToC if the ToC records it, so it reads no stats section.
func (o indexObject) shardLayout(ctx context.Context, tenant string) (streams.ShardLayout, error) {
	if layout, ok := o.shardBuckets.Layout(); ok {
		return layout, nil
	}
	layout, err := indexobj.TenantShardLayout(ctx, o.obj, tenant)
	if err != nil {
		return streams.ShardLayout{}, fmt.Errorf("reading the shard layout of index object %s: %w", o.path, err)
	}
	return layout, nil
}
