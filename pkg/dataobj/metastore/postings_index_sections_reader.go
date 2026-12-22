package metastore

import (
	"context"
	"fmt"

	"github.com/grafana/dskit/user"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/xcap"
)

// maxConcurrentSectionOpens caps how many postings sections open at the same time. It also caps
// how many postings sections a stream selector opens readers for at the same time.
const maxConcurrentSectionOpens = 64

// indexObject is one index object of an index run, with the shard layout
// that its ToC entry records.
type indexObject struct {
	obj *dataobj.Object

	// path is the path of obj in the bucket. It names the object in the errors of its sections.
	path string

	// shardBuckets is the shard layout from the ToC. The zero value means that shardLayout reads
	// the layout from obj.
	shardBuckets indexpointers.ShardBuckets
}

// openUnbucketedStreamSelector returns an open unbucketed stream selector over the postings
// sections in objects. It uses only the postings sections of the tenant of ctx. The stream
// selector holds req.Matchers and the equality predicates of req.Predicates. When
// req.StreamHashRange is set, it reads only the label rows that overlap the shard buckets of that
// range.
//
// The close method of the stream selector closes its scanners, not the postings sections. A
// postings section lives as long as its *dataobj.Object.
func openUnbucketedStreamSelector(ctx context.Context, req SectionsRequest, objects []indexObject) (*streamSelector, error) {
	ctx, sp := xcap.StartSpan(ctx, tracer, "metastore.openUnbucketedStreamSelector")
	defer sp.End()

	tenant, err := user.ExtractOrgID(ctx)
	if err != nil {
		return nil, fmt.Errorf("extracting org ID: %w", err)
	}

	matchingPostings, matchingIndexes := postingsSectionsOf(objects, tenant)

	// A request without a hash range has nothing to prune, so it reads no layout.
	var layoutObjects []indexObject
	if req.StreamHashRange != nil {
		layoutObjects = matchingIndexes
	}
	opened, layouts, err := openPostingsFromIndexRun(ctx, tenant, matchingPostings, layoutObjects)
	if err != nil {
		return nil, err
	}
	bucketRange, err := shardBucketRange(req.StreamHashRange, layouts)
	if err != nil {
		return nil, err
	}

	selector := newUnbucketedStreamSelector(req.Matchers, req.Predicates, bucketRange)
	if err := selector.open(ctx, opened, maxConcurrentSectionOpens); err != nil {
		return nil, fmt.Errorf("opening postings readers: %w", err)
	}
	return selector, nil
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
