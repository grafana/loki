package metastore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/prometheus/model/labels"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

// ErrInvalidRequest is the error of a request that no retry can fix, such as a request without a
// stream matcher.
var ErrInvalidRequest = errors.New("invalid request")

// ErrCorruptIndex is the error of an index object with a label row whose shard bucket span does not
// fit the shard layout that the table of contents records, or whose first bucket is after its last
// bucket. Every retry fails the same way.
var ErrCorruptIndex = errors.New("corrupt index")

// RunResolverConfig configures a [RunResolver].
type RunResolverConfig struct {
	Cache RunEntryCacheConfig
}

// RunResolver resolves the sections of index runs for many requests. It scans the postings of a
// run once for each stream selector, and once for each equality predicate, while the entries stay in
// the cache. It answers any hash range, time range, and set of equality predicates from the entries.
//
// It is safe for concurrent use.
type RunResolver struct {
	metastore *ObjectMetastore
	cache     *runEntryCache
	logger    log.Logger
	runs      *prometheus.CounterVec

	// checkShardBucketSpans returns an error when a label row of a postings section has no shard bucket
	// span. A test replaces it to simulate an index object from an old writer, because the index
	// builder always writes the spans.
	checkShardBucketSpans func(*postings.Section) error
}

// RunResolution is the answer of a [RunResolver] for one index run.
type RunResolution struct {
	// Sections are the sections of the run that hold a stream of the request. The order is
	// unspecified. The caller owns the slice.
	Sections []SectionStreams

	// ReadRows is the number of streams that Sections list. The metastore reports it as the rows
	// that the index reader resolved.
	ReadRows int

	// CacheResult tells how the resolver found the entries that it needed.
	CacheResult CacheResult
}

// NewRunResolver returns a resolver that reads index objects through m. It registers its metrics on
// reg, which may be nil.
func NewRunResolver(m *ObjectMetastore, cfg RunResolverConfig, logger log.Logger, reg prometheus.Registerer) *RunResolver {
	if logger == nil {
		logger = log.NewNopLogger()
	}
	return &RunResolver{
		metastore: m,
		cache:     newRunEntryCache(cfg.Cache, logger, reg),
		logger:    logger,
		runs: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Name: "loki_dataobj_resolver_runs_total",
			Help: "Number of index runs that the resolver resolved, by how it found the entries.",
		}, []string{"cache_result"}),
		checkShardBucketSpans: postings.CheckShardBucketSpans,
	}
}

// ResolveRun resolves the sections of the index run that run describes. The context must carry
// the tenant. run must list the index objects of one run, already pruned to the objects that can hold
// a posting of the request.
//
// A flight that ResolveRun starts can read run after ResolveRun returns, so the caller must not
// modify run.
//
// It returns an error that wraps [ErrInvalidRequest] when the request cannot succeed on any retry.
func (r *RunResolver) ResolveRun(ctx context.Context, req SectionsRequest, run []IndexEntry) (RunResolution, error) {
	if len(req.Matchers) == 0 {
		return RunResolution{}, fmt.Errorf("%w: %w", ErrInvalidRequest, errNoMatchers)
	}
	if len(run) == 0 {
		return RunResolution{}, fmt.Errorf("%w: at least one index object is required", ErrInvalidRequest)
	}
	if req.StreamHashRange != nil && req.StreamHashRange.From > req.StreamHashRange.To {
		return RunResolution{}, fmt.Errorf("%w: stream hash range from %d exceeds to %d", ErrInvalidRequest, req.StreamHashRange.From, req.StreamHashRange.To)
	}
	if _, matchers := (&streamSelector{matchers: req.Matchers}).splitFiltersAndMatchers(); len(matchers) == 0 {
		return RunResolution{}, fmt.Errorf("%w: stream selector requires at least one non-filter matcher", ErrInvalidRequest)
	}
	if err := checkDistinctPredicateNames(req.Predicates); err != nil {
		return RunResolution{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}

	tenant, err := user.ExtractOrgID(ctx)
	if err != nil {
		return RunResolution{}, fmt.Errorf("%w: extracting org ID: %w", ErrInvalidRequest, err)
	}

	resolution, err := r.resolve(ctx, tenant, req, run)
	if err != nil {
		return RunResolution{}, err
	}

	r.runs.WithLabelValues(resolution.CacheResult.String()).Inc()
	return resolution, nil
}

// resolve answers the request from the entries of the cache. It reads the run without the cache when
// the cache cannot hold it: the ToC records no shard layout for an index object, the index objects
// record different layouts, or the label rows of an index object have no shard bucket span.
//
// The ToC is the only source of the layout for the cache. An index object without it would need its
// layout read from the object, so the resolver reads such a run without the cache.
func (r *RunResolver) resolve(ctx context.Context, tenant string, req SectionsRequest, run []IndexEntry) (RunResolution, error) {
	layout, ok := commonShardLayout(run)
	if !ok {
		return r.resolveUncached(ctx, tenant, req, run)
	}

	var (
		runKey      = runKeyOf(run)
		matchers    = sortedMatchers(req.Matchers)
		predicates  = equalityPredicates(req.Predicates)
		admissions  = make(predicateAdmissions, len(predicates))
		entry       cachedRunEntry
		g, groupCtx = errgroup.WithContext(ctx)

		mu     sync.Mutex
		result = CacheResultHit
	)
	record := func(res CacheResult) {
		mu.Lock()
		defer mu.Unlock()
		result = result.combine(res)
	}

	g.Go(func() error {
		found, res, err := r.cache.get(groupCtx, newSelectorMatchesKey(tenant, runKey, matchers, layout), func(ctx context.Context) (cachedRunEntry, error) {
			return r.fillSelectorMatches(ctx, tenant, run, matchers, layout)
		})
		if err != nil {
			return err
		}
		entry = found
		record(res)
		return nil
	})
	for i, predicate := range predicates {
		g.Go(func() error {
			found, res, err := r.cache.get(groupCtx, newAdmissionKey(tenant, runKey, predicate), func(ctx context.Context) (cachedRunEntry, error) {
				return r.fillPredicateAdmission(ctx, tenant, run, predicate)
			})
			if err != nil {
				return err
			}
			admission, ok := found.(*predicateAdmission)
			if !ok {
				return fmt.Errorf("the entry of predicate %s is a %T", predicate, found)
			}
			admissions[i] = admission
			record(res)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return RunResolution{}, err
	}

	matches, ok := entry.(*bucketedSelectorMatches)
	if !ok {
		// The label rows of the run have no shard bucket span. The cache holds this fact, so no later
		// request opens the run again to find it out.
		return r.resolveUncached(ctx, tenant, req, run)
	}

	sections := matches.sectionStreams(admissions, req.StreamHashRange, newRequestTimeWindow(req.Start, req.End))
	return RunResolution{
		Sections:    sections,
		ReadRows:    countStreams(sections),
		CacheResult: result,
	}, nil
}

// resolveUncached reads the run with the stream selector of the metastore. It does not use the
// entries of the cache, and it prunes by shard bucket range as the metastore does. It takes a flight
// slot, because it loads the object store like a flight.
func (r *RunResolver) resolveUncached(ctx context.Context, tenant string, req SectionsRequest, run []IndexEntry) (resolution RunResolution, err error) {
	err = r.cache.limit(ctx, tenant, func(ctx context.Context) error {
		objects, err := r.metastore.openIndexObjects(ctx, run, indexPrefetchBytes)
		if err != nil {
			return err
		}

		reader := newPostingsIndexSectionsReader(r.logger, objects, req.Start, req.End, req.Matchers, req.Predicates, 0, req.StreamHashRange)
		defer reader.Close()
		if err := reader.Open(ctx); err != nil {
			return err
		}
		sections, err := reader.selectSections(ctx)
		if err != nil {
			return err
		}
		resolution = RunResolution{
			Sections:    sections,
			ReadRows:    countStreams(sections),
			CacheResult: CacheResultUncached,
		}
		return nil
	})
	return resolution, err
}

// noShardBucketSpans is the entry of a run whose label rows have no shard bucket span. The resolver
// cannot split such a run by shard bucket, so it reads the run without the cache.
type noShardBucketSpans struct{}

func (noShardBucketSpans) sizeBytes() int64 { return 0 }

// fillSelectorMatches scans the postings of the run once, with no shard bucket filter, and returns
// what the matchers match in every shard bucket. It returns [noShardBucketSpans] for a run that has no
// shard bucket spans.
func (r *RunResolver) fillSelectorMatches(ctx context.Context, tenant string, run []IndexEntry, matchers []*labels.Matcher, layout streams.ShardLayout) (_ cachedRunEntry, err error) {
	opened, err := r.openPostingsSections(ctx, tenant, run)
	if err != nil {
		return nil, err
	}
	for _, section := range opened {
		if err := r.checkShardBucketSpans(section); err != nil {
			level.Warn(r.logger).Log("msg", "reading a run without the cache because its postings have no shard bucket spans", "tenant", tenant, "run", indexRun{entries: run}.String(), "err", err)
			return noShardBucketSpans{}, nil
		}
	}

	selector := newStreamSelector(matchers, nil, time.Time{}, time.Time{}, nil)
	if err := selector.open(ctx, opened, maxConcurrentSectionOpens); err != nil {
		return nil, fmt.Errorf("opening postings readers: %w", err)
	}
	defer func() { err = errors.Join(err, selector.close()) }()

	return selector.scanBucketedRows(ctx, layout)
}

// fillPredicateAdmission scans the postings of the run for one equality predicate.
func (r *RunResolver) fillPredicateAdmission(ctx context.Context, tenant string, run []IndexEntry, predicate *labels.Matcher) (_ cachedRunEntry, err error) {
	opened, err := r.openPostingsSections(ctx, tenant, run)
	if err != nil {
		return nil, err
	}

	selector := newStreamSelector(nil, []*labels.Matcher{predicate}, time.Time{}, time.Time{}, nil)
	if err := selector.openForPredicates(ctx, opened, maxConcurrentSectionOpens); err != nil {
		return nil, fmt.Errorf("opening postings readers: %w", err)
	}
	defer func() { err = errors.Join(err, selector.close()) }()

	admissions, err := selector.scanPredicateAdmissions(ctx)
	if err != nil {
		return nil, err
	}
	if len(admissions) != 1 {
		return nil, fmt.Errorf("scanning one predicate returned %d admissions", len(admissions))
	}
	return admissions[0], nil
}

// openPostingsSections opens the postings sections of the tenant in the index objects of run.
func (r *RunResolver) openPostingsSections(ctx context.Context, tenant string, run []IndexEntry) ([]*postings.Section, error) {
	objects, err := r.metastore.openIndexObjects(ctx, run, indexPrefetchBytes)
	if err != nil {
		return nil, err
	}

	matching, _ := postingsSectionsOf(objects, tenant)
	opened := make([]*postings.Section, len(matching))
	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrentSectionOpens)
	for i, section := range matching {
		g.Go(func() (err error) {
			defer recoverPanic(r.logger, "opening a postings section", &err)

			sec, err := postings.Open(groupCtx, section)
			if err != nil {
				return fmt.Errorf("opening postings section: %w", err)
			}
			opened[i] = sec
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return opened, nil
}

// postingsSectionsOf returns the postings sections of tenant in objects, and the objects that hold
// at least one of them.
func postingsSectionsOf(objects []indexObject, tenant string) (matching []*dataobj.Section, withPostings []indexObject) {
	for _, object := range objects {
		objectHasPostings := false
		for _, section := range object.obj.Sections() {
			if section.Tenant != tenant || !postings.CheckSection(section) {
				continue
			}
			matching = append(matching, section)
			objectHasPostings = true
		}
		if objectHasPostings {
			withPostings = append(withPostings, object)
		}
	}
	return matching, withPostings
}

// commonShardLayout returns the shard layout that the ToC records for every index object of run. ok
// is false when the run is empty, when an object records no layout, and when the objects record
// different layouts.
func commonShardLayout(run []IndexEntry) (layout streams.ShardLayout, ok bool) {
	for i, entry := range run {
		entryLayout, recorded := entry.ShardBuckets.Layout()
		if !recorded || (i > 0 && entryLayout != layout) {
			return streams.ShardLayout{}, false
		}
		layout = entryLayout
	}
	return layout, len(run) > 0
}

// runKeyOf returns the identity of the index objects of a run: the first 16 bytes of the SHA-256
// hash of their sorted paths.
func runKeyOf(run []IndexEntry) string {
	paths := make([]string, len(run))
	for i, entry := range run {
		paths[i] = entry.Path
	}
	slices.Sort(paths)

	sum := sha256.Sum256([]byte(strings.Join(paths, "\n")))
	return hex.EncodeToString(sum[:16])
}

// newSelectorMatchesKey returns the key of the entry that holds what the matchers match in the run.
// The matchers must be in the order that sortedMatchers returns.
func newSelectorMatchesKey(tenant, runKey string, matchers []*labels.Matcher, layout streams.ShardLayout) runEntryKey {
	return runEntryKey{
		kind:       entryKindSelectorMatches,
		tenant:     tenant,
		runKey:     runKey,
		query:      matchersToString(matchers),
		layoutBits: uint8(layout.Bits()),
	}
}

// newAdmissionKey returns the key of the entry that holds the answer of the run to a predicate.
func newAdmissionKey(tenant, runKey string, predicate *labels.Matcher) runEntryKey {
	return runEntryKey{
		kind:   entryKindPredicateAdmission,
		tenant: tenant,
		runKey: runKey,
		query:  predicate.String(),
	}
}

// sortedMatchers returns the matchers ordered by their text, without the nil ones. The entry that a
// scan builds does not depend on the order of the matchers, so equal sets share an entry.
func sortedMatchers(matchers []*labels.Matcher) []*labels.Matcher {
	out := make([]*labels.Matcher, 0, len(matchers))
	for _, m := range matchers {
		if m != nil {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b *labels.Matcher) int { return strings.Compare(a.String(), b.String()) })
	return out
}

// checkDistinctPredicateNames returns an error when two equality predicates have the same name. The
// postings scanner rejects such a request. The resolver scans each predicate alone, so without this
// check it would answer a request that the local read path rejects.
func checkDistinctPredicateNames(predicates []*labels.Matcher) error {
	seen := map[string]*labels.Matcher{}
	for _, predicate := range equalityPredicates(predicates) {
		if existing, duplicate := seen[predicate.Name]; duplicate {
			return fmt.Errorf("duplicate equal-predicate name %q (%q, %q)", predicate.Name, existing.Value, predicate.Value)
		}
		seen[predicate.Name] = predicate
	}
	return nil
}

// countStreams returns the number of streams that sections list.
func countStreams(sections []SectionStreams) int {
	var total int
	for _, section := range sections {
		for _, b := range section.StreamBitmap {
			total += bits.OnesCount8(b)
		}
	}
	return total
}

// sizeBytes estimates the memory of the admission. It counts the keys of both sets.
func (a *predicateAdmission) sizeBytes() int64 {
	const keyOverheadBytes = 48
	total := int64(stringHeaderBytes + len(a.predicateName))
	for _, set := range []sectionKeySet{a.bloomHitSections, a.streamLabelSections} {
		for key := range set {
			total += keyOverheadBytes + int64(len(key.ObjectPath))
		}
	}
	return total
}
