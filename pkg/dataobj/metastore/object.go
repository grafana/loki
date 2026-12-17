package metastore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/thanos-io/objstore"
	"go.opentelemetry.io/otel"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	utillog "github.com/grafana/loki/v3/pkg/util/log"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
	serverutil "github.com/grafana/loki/v3/pkg/util/server"
	"github.com/grafana/loki/v3/pkg/xcap"
)

const (
	// MetastoreWindowSize is the duration covered by a single Table of
	// Contents file in the metastore. ToC files are aligned to multiples of
	// this duration. Exported so external packages (e.g. the dataobj
	// compactor) can iterate over the same time windows used internally.
	MetastoreWindowSize = 12 * time.Hour

	// TocPrefix is the prefix under which ToC files are stored in the object
	// storage, laid out as tocs/<window>/<tenant>/toc.toc.
	TocPrefix = "tocs/"

	tocFileName = "toc.toc"

	// indexPrefetchBytes is how many bytes Sections reads up front from an index object. A cache hit
	// replaces this read.
	indexPrefetchBytes = 64 * 1024
)

var (
	tracer = otel.Tracer("pkg/dataobj/metastore")

	// errNoMatchers is the error of a lookup without a stream matcher. The metastore cannot select
	// sections without one, and an empty result would hide the mistake.
	errNoMatchers = errors.New("at least one stream matcher is required")

	// ErrInvalidRequest marks an error that the arguments of a call cause. A call with the same
	// arguments fails the same way. An example is a request without a stream matcher.
	ErrInvalidRequest = errors.New("invalid request")

	// errDifferentSectionStreams is the error of a lookup that finds one section described by more
	// than one index object, with different streams.
	errDifferentSectionStreams = errors.New("the same section was found in multiple index objects with different streams")
)

// ObjectMetastoreOption customizes an ObjectMetastore.
type ObjectMetastoreOption func(*ObjectMetastore)

// WithIndexMetadataCache serves the metadata region of index objects through cache, or the entire
// object if it is tiny. A nil cache disables it.
func WithIndexMetadataCache(cache dataobj.MetadataCache) ObjectMetastoreOption {
	return func(m *ObjectMetastore) { m.indexMetadataCache = cache }
}

// WithTOCResolverCache makes the ToC resolver of the metastore read through cache when it refreshes a ToC. A nil cache
// disables it.
func WithTOCResolverCache(cache *metadata.Cache) ObjectMetastoreOption {
	return func(m *ObjectMetastore) { m.tocCache = cache }
}

// WithFallbackRangeIOConfig makes the metastore read with cfg when the context of a call holds no
// [rangeio.Config]. A context that holds a config wins.
//
// A cfg with a [rangeio.BufferPool] lets those reads reuse buffers. Without this option, those reads
// use the result of [rangeio.DefaultConfig].
//
// The metastore keeps cfg for its whole life, so the pool of cfg keeps its idle buffers, up to its
// limit, as long as the metastore lives.
func WithFallbackRangeIOConfig(cfg rangeio.Config) ObjectMetastoreOption {
	return func(m *ObjectMetastore) { m.fallbackRangeIOConfig = &cfg }
}

// WithRemoteSectionsResolver makes the metastore ask resolver for the sections of the index runs
// of each resolution. The metastore does not read an index run itself then. A resolution fails
// when resolver fails. A nil resolver disables it.
func WithRemoteSectionsResolver(resolver RemoteSectionsResolver) ObjectMetastoreOption {
	return func(m *ObjectMetastore) { m.remoteSectionsResolver = resolver }
}

// RemoteSectionsResolver resolves the logs sections of index runs outside the metastore. See
// [WithRemoteSectionsResolver].
type RemoteSectionsResolver interface {
	// SectionsFromIndexRuns resolves the logs sections of each run that holds a stream that req selects.
	// Each run holds at least one index object. The index objects of a run share the table of
	// contents path and the run ID. An index object that has no run ID is a run of its own. The
	// context must carry exactly one tenant ID.
	//
	// The sequence yields the sections of each run when they are ready, in any order. It yields the
	// sections of one run together, in one slice. They are the sections that
	// [ObjectMetastore.SectionsFromIndexRun] gives for the run, with the name of the run in
	// IndexRun. [NewDataobjSectionDescriptorsWithIndex] builds them. A run with no section yields
	// nothing.
	//
	// The sequence yields at most one error. The error ends the sequence, and the resolution fails
	// with it. A sequence that ends without an error has yielded the sections of every run exactly
	// once. The resolver must give this guarantee, because nothing checks it. A sequence that ends
	// because ctx ended, while yield still accepts values, yields an error that wraps the error of
	// ctx.
	//
	// When yield returns false, the sequence cancels its work, waits for it to end, and returns. It
	// does not call yield again.
	//
	// The resolver can read runs until the sequence ends, so the caller must not modify them. The
	// caller owns the sections that the sequence yields.
	SectionsFromIndexRuns(ctx context.Context, req SectionsRequest, runs []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error]
}

// ObjectMetastore is a metastore that stores data objects in object storage.
//
// It is also a service that refreshes the ToCs it keeps in memory. Run it when the ToC resolver is enabled in the
// config. With the resolver disabled, the service does nothing and the metastore reads every ToC from object storage.
type ObjectMetastore struct {
	services.Service

	bucket      objstore.BucketReader
	parallelism int
	logger      log.Logger
	metrics     *ObjectMetastoreMetrics

	// tocResolver serves every ToC the metastore reads. It is never nil.
	tocResolver *TOCResolver

	// tocCache is the shared cache that tocResolver reads through when it refreshes a ToC. It is separate from
	// indexMetadataCache because the resolver rejects a cached ToC that is too old, and indexMetadataCache accepts every
	// cached value.
	tocCache *metadata.Cache

	// indexMetadataCache caches the metadata region of index objects. It is nil when no cache is
	// configured.
	//
	// It must never serve a ToC. The writer rewrites a ToC at the same path, so a cached copy would go
	// stale.
	indexMetadataCache dataobj.MetadataCache

	// sectionsResolverCache keeps the values that index runs give for a stream selector or an
	// equality predicate. It is nil when the cache is disabled in the config.
	sectionsResolverCache *sectionsResolverCache

	// remoteSectionsResolver resolves the sections of the index runs of a resolution. It is nil when no
	// remote resolver is configured. The metastore then reads every index run itself.
	remoteSectionsResolver RemoteSectionsResolver

	// fallbackRangeIOConfig configures the range reads of a call whose context holds no config. It is nil
	// when the option is not set.
	fallbackRangeIOConfig *rangeio.Config
}

// withFallbackRangeIOConfig returns ctx with the fallback range I/O config of the metastore when ctx holds
// no config. It returns ctx when the metastore has no fallback config.
func (m *ObjectMetastore) withFallbackRangeIOConfig(ctx context.Context) context.Context {
	if m.fallbackRangeIOConfig == nil {
		return ctx
	}
	return rangeio.WithFallbackConfig(ctx, m.fallbackRangeIOConfig)
}

// SectionKey is a unique identifier for a section of a data object.
type SectionKey struct {
	ObjectPath string
	SectionIdx int64
}

// DataobjSectionDescriptor is a descriptor for single section of a data object, containing some useful information about that section.
type DataobjSectionDescriptor struct {
	SectionKey

	// StreamIDs lists the streams of the section in ascending order.
	StreamIDs []int64
	Start     time.Time
	End       time.Time
}

// DataobjSectionDescriptors is a set of section descriptors. A resolution covers every object
// whose sections match, so a set generally holds sections of several objects.
type DataobjSectionDescriptors []*DataobjSectionDescriptor

// ByObject groups the descriptors by the object that holds them.
//
// A stream ID means something only within one object, so a caller that reads streams has to
// work one object at a time. [DataobjSectionDescriptors.StreamIDs] takes one of these groups.
func (d DataobjSectionDescriptors) ByObject() map[string]DataobjSectionDescriptors {
	byObject := make(map[string]DataobjSectionDescriptors)
	for _, descriptor := range d {
		byObject[descriptor.ObjectPath] = append(byObject[descriptor.ObjectPath], descriptor)
	}
	return byObject
}

// StreamIDs returns the stream IDs the descriptors list, deduplicated and in first-seen order.
//
// Call it on one object's descriptors, which [DataobjSectionDescriptors.ByObject] returns. A
// data object's builder assigns its own stream IDs, so the same ID names a different stream in
// another object.
func (d DataobjSectionDescriptors) StreamIDs() []int64 {
	// One object holds far more streams than sections, so size by the stream IDs rather than by
	// the descriptors that carry them.
	var total int
	for _, descriptor := range d {
		total += len(descriptor.StreamIDs)
	}

	var (
		out  = make([]int64, 0, total)
		seen = make(map[int64]struct{})
	)

	for _, descriptor := range d {
		for _, id := range descriptor.StreamIDs {
			if _, duplicate := seen[id]; duplicate {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

// newSectionDescriptors returns one descriptor for each element of results, in the same order.
// Each descriptor lists the streams of its section in ascending order. Its Start and End are the
// time range of the result, which can be narrower than the section.
//
// A timestamp of 0 means unknown. Start or End is then the Unix epoch.
//
// It does not merge the results of one section. A result with no stream gives a descriptor with no
// stream ID.
func newSectionDescriptors(results []SectionStreams) DataobjSectionDescriptors {
	descriptors := make(DataobjSectionDescriptors, 0, len(results))
	for _, result := range results {
		streamIDs := make([]int64, 0, result.StreamBitmap.SetCount())
		for id := range result.StreamBitmap.IterValues(true) {
			streamIDs = append(streamIDs, int64(id))
		}

		descriptors = append(descriptors, &DataobjSectionDescriptor{
			SectionKey: SectionKey{
				ObjectPath: result.Section.ObjectPath,
				SectionIdx: result.Section.SectionIndex,
			},
			StreamIDs: streamIDs,
			Start:     time.Unix(0, result.MinTimestamp),
			End:       time.Unix(0, result.MaxTimestamp),
		})
	}
	return descriptors
}

// sameStreams reports whether two descriptors of one section list the same streams.
func (d *DataobjSectionDescriptor) sameStreams(other *DataobjSectionDescriptor) bool {
	return slices.Equal(sortedIDs(d.StreamIDs), sortedIDs(other.StreamIDs))
}

// DataobjSectionDescriptorWithIndex is a section descriptor with the index run that listed
// it.
type DataobjSectionDescriptorWithIndex struct {
	*DataobjSectionDescriptor

	// IndexRun describes the index run that listed the section, for logs.
	IndexRun string
}

// NewDataobjSectionDescriptorsWithIndex returns one descriptor for each element of results, in the
// same order. Each descriptor lists the streams of its section in ascending order, and names run
// as the index run that listed the section. run must hold at least one index object.
func NewDataobjSectionDescriptorsWithIndex(run IndexRun, results []SectionStreams) []DataobjSectionDescriptorWithIndex {
	name := run.String()
	descriptors := newSectionDescriptors(results)
	sections := make([]DataobjSectionDescriptorWithIndex, 0, len(descriptors))
	for _, descriptor := range descriptors {
		sections = append(sections, DataobjSectionDescriptorWithIndex{descriptor, name})
	}
	return sections
}

// sortedIDs returns the IDs in ascending order. It returns ids itself when they already are, so
// the caller must not modify the result. It never modifies ids.
func sortedIDs(ids []int64) []int64 {
	if slices.IsSorted(ids) {
		return ids
	}
	return slices.Sorted(slices.Values(ids))
}

// TableOfContentsPath returns the path of the tenant's ToC for window.
// window must be aligned to MetastoreWindowSize.
func TableOfContentsPath(tenant string, window time.Time) string {
	return TableOfContentsWindowPrefix(window) + tenant + "/" + tocFileName
}

// TableOfContentsWindowPrefix returns the folder holding every tenant's ToC for window.
// window must be aligned to MetastoreWindowSize.
func TableOfContentsWindowPrefix(window time.Time) string {
	return TocPrefix + strings.ReplaceAll(window.Format(time.RFC3339), ":", "_") + "/"
}

// ListTableOfContentsTenants returns the tenants that have a ToC for window, sorted.
// An empty window returns no tenants and no error.
func ListTableOfContentsTenants(ctx context.Context, bucket objstore.BucketReader, window time.Time) ([]string, error) {
	prefix := TableOfContentsWindowPrefix(window)

	var tenants []string
	err := bucket.Iter(ctx, prefix, func(name string) error {
		// Each tenant's ToC sits in its own folder; skip anything else.
		tenant, ok := strings.CutSuffix(strings.TrimPrefix(name, prefix), "/")
		if ok && tenant != "" && !strings.Contains(tenant, "/") {
			tenants = append(tenants, tenant)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing ToCs under %s: %w", prefix, err)
	}
	slices.Sort(tenants)
	return tenants, nil
}

// IterTableOfContentsPaths returns the paths of the tenant's ToCs for every
// window that overlaps [start, end]. start and end may be unaligned; the
// iterator truncates them to MetastoreWindowSize boundaries.
func IterTableOfContentsPaths(tenant string, start, end time.Time) iter.Seq[string] {
	minTocWindow := start.Truncate(MetastoreWindowSize).UTC()
	maxTocWindow := end.Truncate(MetastoreWindowSize).UTC()

	return func(yield func(string) bool) {
		for tocWindow := minTocWindow; !tocWindow.After(maxTocWindow); tocWindow = tocWindow.Add(MetastoreWindowSize) {
			if !yield(TableOfContentsPath(tenant, tocWindow)) {
				return
			}
		}
	}
}

// NewObjectMetastore returns a metastore that reads tables of contents and index objects under [IndexStoragePrefix] in
// b. It registers its metrics, those of its ToC resolver and those of its sections resolver cache,
// on reg. reg may be nil, and a registerer accepts one metastore. [Config.Validate] must have
// accepted cfg.
func NewObjectMetastore(b objstore.Bucket, cfg Config, logger log.Logger, reg prometheus.Registerer, opts ...ObjectMetastoreOption) *ObjectMetastore {
	if logger == nil {
		logger = log.NewNopLogger()
	}

	store := &ObjectMetastore{
		bucket:      dataobj.NewInstrumentedBucketReader(NewIndexBucket(b)),
		parallelism: 64,
		logger:      logger,
		metrics:     NewObjectMetastoreMetrics(reg),
	}
	for _, opt := range opts {
		opt(store)
	}
	if cfg.SectionsResolverCache.Enabled {
		store.sectionsResolverCache = newSectionsResolverCache(cfg.SectionsResolverCache, logger, reg)
	}

	// The resolver reads the bucket of the metastore. Its cache keys carry the same index storage prefix.
	store.tocResolver = NewTOCResolver(store.bucket, cfg.TOCResolver, store.tocCache, IndexStoragePrefix+"/", logger, reg)
	store.Service = store.tocResolver.Service

	return store
}

func matchersToString(matchers []*labels.Matcher) string {
	var s strings.Builder
	s.WriteString("{")
	for i, m := range matchers {
		if i > 0 {
			s.WriteString(",")
		}
		s.WriteString(m.String())
	}
	s.WriteString("}")
	return s.String()
}

func (m *ObjectMetastore) DataObjects(ctx context.Context, start, end time.Time, _ ...*labels.Matcher) ([]string, error) {
	ctx = m.withFallbackRangeIOConfig(ctx)

	tenantID, err := tenant.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	level.Debug(utillog.WithContext(ctx, m.logger)).Log("msg", "ObjectMetastore.DataObjects", "tenant", tenantID, "start", start, "end", end)

	// Get all metastore paths for the time range
	var tablePaths []string
	for path := range IterTableOfContentsPaths(tenantID, start, end) {
		tablePaths = append(tablePaths, path)
	}

	// List objects from all tables concurrently
	entries, err := m.listObjectsFromTables(ctx, tablePaths, start, end)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	return paths, nil
}

// listObjectsFromTables concurrently lists objects from multiple metastore files
func (m *ObjectMetastore) listObjectsFromTables(ctx context.Context, tablePaths []string, start, end time.Time) ([]IndexEntry, error) {
	objects := make([][]IndexEntry, len(tablePaths))
	g, ctx := errgroup.WithContext(ctx)

	for i, path := range tablePaths {
		g.Go(func() error {
			var err error
			// A missing ToC means the window holds no data, so listObjects returns no entries and no error.
			objects[i], err = m.listObjects(ctx, path, start, end)
			if err != nil {
				return fmt.Errorf("listing objects from metastore %s: %w", path, err)
			}
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	return dedupeAndSortEntries(objects), nil
}

// listObjects returns the entries of the ToC at path that overlap [start, end] and belong to the tenant in ctx. A
// missing ToC yields no entries.
func (m *ObjectMetastore) listObjects(ctx context.Context, path string, start, end time.Time) ([]IndexEntry, error) {
	data, err := m.tocResolver.ReadTOC(ctx, path)
	if err != nil {
		return nil, err
	}

	// The resolver returns no bytes for a ToC that does not exist, which means the window holds no data.
	if len(data) == 0 {
		return nil, nil
	}

	object, err := decodeTableOfContents(data)
	if err != nil {
		return nil, fmt.Errorf("getting object from reader: %w", err)
	}
	var entries []IndexEntry

	err = forEachIndexPointer(ctx, object, start, end, func(indexPointer indexpointers.IndexPointer) {
		entries = append(entries, IndexEntry{
			Path:                indexPointer.Path,
			Start:               indexPointer.StartTs,
			End:                 indexPointer.EndTs,
			ShardBuckets:        indexPointer.ShardBuckets,
			TableOfContentsPath: path,
			RunID:               indexPointer.RunID,
			RunLength:           indexPointer.RunLength,
			PostingKeys:         indexPointer.PostingKeys,
		})
	})
	if err != nil {
		return nil, err
	}

	return entries, nil
}

// dedupeAndSortEntries takes a slice of IndexEntry slices and returns a sorted slice of unique entries (by path).
func dedupeAndSortEntries(batches [][]IndexEntry) []IndexEntry {
	uniqueEntries := make(map[string]IndexEntry)
	for _, batch := range batches {
		for _, entry := range batch {
			// This should not happen, but just in case, adjust the index time range to cover the union of the time ranges.
			// E.g. if first entry covers [T0, T10] and second [T5, T15], the final index time range should be [T0, T15].
			if existing, ok := uniqueEntries[entry.Path]; ok {
				if entry.Start.Before(existing.Start) {
					existing.Start = entry.Start
				}
				if entry.End.After(existing.End) {
					existing.End = entry.End
				}
				uniqueEntries[entry.Path] = existing
				continue
			}

			uniqueEntries[entry.Path] = entry
		}
	}

	entries := make([]IndexEntry, 0, len(uniqueEntries))
	for _, entry := range uniqueEntries {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Path < entries[j].Path
	})
	return entries
}

// Sections collects every batch of SectionsStream. It returns no section when the sequence fails.
func (m *ObjectMetastore) Sections(ctx context.Context, req SectionsRequest) (SectionsResponse, error) {
	var sections DataobjSectionDescriptors
	for batch, err := range m.SectionsStream(ctx, req) {
		if err != nil {
			return SectionsResponse{}, err
		}
		sections = append(sections, batch...)
	}
	return SectionsResponse{Sections: sections}, nil
}

func (m *ObjectMetastore) SectionsStream(ctx context.Context, req SectionsRequest) iter.Seq2[DataobjSectionDescriptors, error] {
	ctx = m.withFallbackRangeIOConfig(ctx)

	return func(yield func(DataobjSectionDescriptors, error) bool) {
		ctx, span := xcap.StartSpan(ctx, tracer, RegionSections)
		defer span.End()

		m.streamSections(ctx, span, req, yield)
	}
}

// streamSections runs one resolution and yields its batches from the calling goroutine. It returns
// after every read ends.
func (m *ObjectMetastore) streamSections(ctx context.Context, span *xcap.Span, req SectionsRequest, yield func(DataobjSectionDescriptors, error) bool) {
	start := time.Now()

	if len(req.Matchers) == 0 {
		yield(nil, errNoMatchers)
		return
	}

	indexes, err := m.GetIndexes(ctx, GetIndexesRequest{Start: req.Start, End: req.End})
	if err != nil {
		yield(nil, err)
		return
	}

	// Return early if no index files found
	if len(indexes.Indexes) == 0 {
		m.metrics.resolvedSectionsTotal.Observe(0)
		level.Debug(utillog.WithContext(ctx, m.logger)).Log("msg", "no sections resolved", "reason", "no index paths")
		span.Record(StatMetastoreSectionsDuration.Observe(int64(time.Since(start))))
		return
	}

	// Keep only the index objects of each index run that can hold a posting that the request reads.
	// The read below treats each index run as one index.
	var (
		toRead  []IndexRun
		skipped int
	)
	for _, run := range indexRuns(indexes.Indexes) {
		if err := run.checkLength(); err != nil {
			yield(nil, err)
			return
		}
		kept, ok := run.withPostingsFor(req.Matchers, req.Predicates)
		skipped += len(run) - len(kept)
		if ok {
			toRead = append(toRead, kept)
		}
	}
	m.metrics.skippedIndexObjects.Observe(float64(skipped))

	if len(toRead) == 0 {
		m.metrics.resolvedSectionsTotal.Observe(0)
		level.Debug(utillog.WithContext(ctx, m.logger)).Log("msg", "no sections resolved", "reason", "no index object holds postings of the matchers")
		span.Record(StatMetastoreSectionsDuration.Observe(int64(time.Since(start))))
		return
	}

	// batch carries the deduplicated sections of one index run, or the error that ends the
	// resolution. A batch without an error holds at least one section.
	type batch struct {
		sections DataobjSectionDescriptors

		// err is the error that ends the resolution. When err is set, sections is nil.
		err error
	}

	// The resolution runs in the background and never waits for the caller. So its duration excludes
	// the time the caller spends on the batches.
	//
	// The channel holds one batch for each index run and one batch for the error, so no send waits
	// for the caller. The batches stay in memory until the caller receives them. The channel closes
	// after the resolution ends.
	readCtx, cancelReads := context.WithCancel(ctx)
	batches := make(chan batch, len(toRead)+1)

	go func() {
		defer close(batches)

		var (
			// deduplicator keeps the first descriptor of each section until the resolution ends. It
			// compares each later copy with that descriptor, which the caller can already hold.
			deduplicator = newSectionsDeduplicator(m.logger, m.metrics)

			// totalSections counts the sections that the runs list, before deduplication.
			// uniqueSections counts the sections that remain after it.
			totalSections  int
			uniqueSections int
		)

		resolve := m.resolveSectionsFromIndexRunsLocally
		if m.remoteSectionsResolver != nil {
			resolve = m.resolveSectionsFromIndexRunsRemotely
		}

		// Returning from the loop stops the reads that still run, so an error ends the resolution.
		for sections, err := range resolve(readCtx, req, toRead) {
			if err != nil {
				batches <- batch{err: err}
				return
			}

			indexUniqueSections, err := deduplicator.deduplicate(ctx, sections)
			if err != nil {
				batches <- batch{err: err}
				return
			}

			totalSections += len(sections)
			if len(indexUniqueSections) == 0 {
				continue
			}

			if uniqueSections == 0 {
				firstIndex := time.Since(start)
				m.metrics.resolvedSectionsFirstIndexDuration.Observe(firstIndex.Seconds())
				span.Record(StatMetastoreSectionsFirstIndexDuration.Observe(int64(firstIndex)))
			}
			uniqueSections += len(indexUniqueSections)

			batches <- batch{sections: indexUniqueSections}
		}

		// A canceled resolution skips the totals below. A read can succeed after the cancel, so the
		// resolution can end without an error.
		if readCtx.Err() != nil {
			return
		}

		m.metrics.streamFilterSections.Observe(float64(totalSections))
		m.metrics.resolvedSectionsTotal.Observe(float64(uniqueSections))

		// The stream filters can resolve no section, and then the ratio is undefined. Observing 0/0
		// would turn the histogram sum into NaN. Observing 0 would claim that deduplication dropped
		// every section.
		var ratio float64
		if totalSections > 0 {
			ratio = float64(uniqueSections) / float64(totalSections)
			m.metrics.resolvedSectionsRatio.Observe(ratio)
		}
		duration := time.Since(start)
		m.metrics.resolvedSectionsTotalDuration.Observe(duration.Seconds())
		span.Record(StatMetastoreSectionsDuration.Observe(int64(duration)))

		level.Debug(utillog.WithContext(ctx, m.logger)).Log(
			"msg", "resolved sections",
			"duration", duration,
			"tables", len(indexes.TableOfContentsPaths),
			"indexes", len(indexes.Indexes),
			"skipped_indexes", skipped,
			"sections", uniqueSections,
			"ratio", ratio,
			"matchers", matchersToString(req.Matchers),
			"start", req.Start,
			"end", req.End,
		)
	}()

	// On return, cancel the reads and drop the batches left in the channel. The channel closes only
	// after every read ends, so this loop also waits for the reads. It also makes every span.Record
	// of the resolution happen before span.End.
	defer func() {
		cancelReads()
		for range batches {
		}
	}()

	for b := range batches {
		if b.err != nil {
			yield(nil, b.err)
			return
		}
		if !yield(b.sections, nil) {
			return
		}
	}
}

// resolveSectionsFromIndexRunsLocally returns the sections of each of runs, which the metastore
// reads itself with readIndexSections. It reads at most m.parallelism index runs at once.
//
// The sequence yields the sections of a run when its read ends, in any order. A run with no section
// yields nothing. The sequence yields at most one error, which ends it. Returning from the loop
// cancels the reads that still run, and waits for them.
func (m *ObjectMetastore) resolveSectionsFromIndexRunsLocally(ctx context.Context, req SectionsRequest, runs []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error] {
	// readResult is the result of the read of one index run.
	type readResult struct {
		sections []DataobjSectionDescriptorWithIndex
		err      error
	}

	return func(yield func([]DataobjSectionDescriptorWithIndex, error) bool) {
		ctx, cancel := context.WithCancel(ctx)

		// Each read sends one result, so no read waits for the caller.
		results := make(chan readResult, len(runs))
		go func() {
			defer close(results)

			var g errgroup.Group
			g.SetLimit(m.parallelism)
			for _, run := range runs {
				g.Go(func() error {
					sections, err := m.readIndexSections(ctx, req, run)
					results <- readResult{sections: sections, err: err}
					return nil
				})
			}
			_ = g.Wait()
		}()

		defer func() {
			cancel()
			for range results {
			}
		}()

		for result := range results {
			if result.err != nil {
				yield(nil, result.err)
				return
			}
			if len(result.sections) == 0 {
				continue
			}
			if !yield(result.sections, nil) {
				return
			}
		}
	}
}

// resolveSectionsFromIndexRunsRemotely returns the sections of each of runs, which the remote
// sections resolver resolves. The sequence is the one of [RemoteSectionsResolver].
//
// It observes the resolved sections of each run that it yields, like the local read. The remote
// resolver yields nothing for a run without sections, so the sequence observes those runs when it
// ends without an error. When the resolution fails, the runs that were not yielded yet observe
// nothing, like a run that the local read fails.
func (m *ObjectMetastore) resolveSectionsFromIndexRunsRemotely(ctx context.Context, req SectionsRequest, runs []IndexRun) iter.Seq2[[]DataobjSectionDescriptorWithIndex, error] {
	return func(yield func([]DataobjSectionDescriptorWithIndex, error) bool) {
		var yielded int
		for sections, err := range m.remoteSectionsResolver.SectionsFromIndexRuns(ctx, req, runs) {
			if err != nil {
				yield(nil, err)
				return
			}

			m.metrics.resolvedSectionsPerObject.Observe(float64(len(sections)))

			yielded++
			if !yield(sections, nil) {
				return
			}
		}

		// The resolver yields nothing for a run without sections, but the local read observes 0 for
		// such a run. Observe the same here, so both reads add one value to the histogram for each run.
		// The resolver yields each run at most once, so yielded does not exceed len(runs). The max keeps
		// the count at zero, and not negative, if a resolver breaks that rule.
		for range max(0, len(runs)-yielded) {
			m.metrics.resolvedSectionsPerObject.Observe(0)
		}
	}
}

// readIndexSections reads the sections that one index run lists. The sections are in the order of
// their object path and section index.
//
// A request with no selector gives no section. A request with only filters and match-all selectors
// gives an error. The postings cannot list the streams that lack a label.
//
// It returns no section when it fails. The error names the run. A panic of the read is a failure.
func (m *ObjectMetastore) readIndexSections(ctx context.Context, req SectionsRequest, run IndexRun) (sections []DataobjSectionDescriptorWithIndex, err error) {
	defer func() {
		// Nothing recovers the goroutine that calls this function, so a panic would end the process.
		if panicked := recover(); panicked != nil {
			serverutil.RecordPanic()
			level.Error(utillog.WithContext(ctx, m.logger)).Log(
				"msg", "panic reading the sections of an index object",
				"index", run.String(),
				"panic", panicked,
				"stack", string(debug.Stack()),
			)
			err = fmt.Errorf("panic: %v", panicked)
		}
		if err != nil {
			sections = nil
			err = fmt.Errorf("resolving %s: %w", run, err)
		}
	}()

	objects, err := m.openIndexObjects(ctx, run, indexPrefetchBytes)
	if err != nil {
		return nil, err
	}

	selector, err := openUnbucketedStreamSelector(ctx, req, objects)
	if err != nil {
		return nil, err
	}

	// The close defer below runs before this one. So a close error counts as a failed read, which
	// observes nothing.
	defer func() {
		if err == nil {
			m.metrics.resolvedSectionsPerObject.Observe(float64(len(sections)))
		}
	}()
	defer func() { err = errors.Join(err, selector.close()) }()

	results, err := selector.selectStreams(ctx, req.Start, req.End)
	if err != nil {
		return nil, err
	}

	return NewDataobjSectionDescriptorsWithIndex(run, results), nil
}

// SectionsFromIndexRun lists the logs sections of one index run that hold a stream that req
// selects. The sections are in the order of the path of their data object and their section index.
// The context must carry exactly one tenant ID.
//
// run holds the index objects of one index run, and the method reads them as one index. The method
// reads every index object of run. It does not prune run by posting key range. run must hold every
// index object of the index run that can hold a posting that req reads. The method does not check
// this. If run misses such an index object, the result can be wrong and the method returns no
// error.
//
// The result is a subset of what [ObjectMetastore.Sections] lists for req. A section can list
// fewer streams, and can have a narrower time range.
//
// With the sections resolver cache enabled (see [SectionsResolverCacheConfig]), a call reuses what
// an earlier call read. The earlier call must have the same tenant, the same index objects, and the same
// stream selector or predicate. The time window and the hash range of the call do not matter. A
// read that outlasts the resolve timeout of the cache gives an error that does not wrap
// [context.DeadlineExceeded].
//
// It returns no section and no error when no index object of run has a postings section of the
// tenant.
//
// It returns an error that wraps [ErrInvalidRequest] when the context, req or run is invalid.
//
// It returns an error that wraps [ErrCorruptIndex] when a label row has an invalid shard bucket
// span. It returns an error that wraps [streams.ErrMixedShardLayouts] when two index objects of
// run record different shard layouts. It returns an error that wraps indexobj.ErrMixedLayouts
// when one index object records different shard layouts.
//
// It also returns an error when a postings section with label rows lacks a valid shard bucket
// span column. It returns an error when a read fails.
//
// SectionsFromIndexRun is safe for concurrent use.
func (m *ObjectMetastore) SectionsFromIndexRun(ctx context.Context, req SectionsRequest, run IndexRun) (sections []SectionStreams, err error) {
	if err := validateSectionsFromIndexRunRequest(req, run); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	tenantID, err := tenant.TenantID(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: extracting org ID: %w", ErrInvalidRequest, err)
	}

	// IndexRun.String names only a valid run. The checks above reject an empty run. They also
	// reject a run of several entries that are in different index runs or in no index run. So their
	// errors do not name the run. The errors below name it.
	defer func() {
		if err != nil {
			sections = nil
			err = fmt.Errorf("resolving %s: %w", run, err)
		}
	}()

	matches, admissions, err := m.scanFromIndexRun(ctx, tenantID, req, run)
	if err != nil {
		return nil, err
	}
	return matches.sectionStreams(admissions, req.StreamHashRange, newRequestTimeWindow(req.Start, req.End))
}

// scanFromIndexRun returns what the index objects of run hold for req. That is the matches of its
// stream selector, and the admission of each equality predicate with a non-empty value. It reads
// the values in parallel. With the sections resolver cache enabled, it gets each value from the
// cache, which loads a value that it lacks with one read of the index objects for each value.
func (m *ObjectMetastore) scanFromIndexRun(ctx context.Context, tenantID string, req SectionsRequest, run IndexRun) (*bucketedSelectorSectionMatches, predicateAdmissions, error) {
	selectors := req.Matchers
	predicates := equalNonEmptyPredicates(req.Predicates)

	// Building the key costs a sort of the run, so only the cache builds it.
	var runKey indexRunCacheKey
	if m.sectionsResolverCache != nil {
		// A load can outlive this call, because other calls can join it. The load must not share the
		// slices of the arguments of this call.
		run = slices.Clone(run)
		selectors = slices.Clone(selectors)
		runKey = newIndexRunCacheKey(run)
	}

	var (
		matches    *bucketedSelectorSectionMatches
		admissions = make(predicateAdmissions, len(predicates))
	)
	// Every read of this call runs in loadMatches or loadAdmission. The cache runs a load on a new
	// context that holds no range I/O config, so the load reads with the fallback config. A load can
	// outlive this call and serve other calls, so it must not use the config of this call. Without
	// the cache, a load runs on the context of this call and keeps the config that context holds.
	loadMatches := func(ctx context.Context) (*bucketedSelectorSectionMatches, error) {
		return m.scanSelectorMatchesFromIndexRun(m.withFallbackRangeIOConfig(ctx), tenantID, run, selectors)
	}
	g, groupCtx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		if m.sectionsResolverCache == nil {
			matches, err = loadMatches(groupCtx)
			return err
		}
		var triggeredLoad bool
		matches, triggeredLoad, err = m.sectionsResolverCache.getOrLoadSelectorMatches(groupCtx, tenantID, runKey, selectors, loadMatches)
		if err == nil && !triggeredLoad {
			recordIndexObjectsResolvedFromCache(groupCtx, run)
		}
		return err
	})
	for i, predicate := range predicates {
		loadAdmission := func(ctx context.Context) (*predicateAdmission, error) {
			return m.scanPredicateAdmissionFromIndexRun(m.withFallbackRangeIOConfig(ctx), tenantID, run, predicate)
		}
		g.Go(func() (err error) {
			if m.sectionsResolverCache == nil {
				admissions[i], err = loadAdmission(groupCtx)
				return err
			}
			var triggeredLoad bool
			admissions[i], triggeredLoad, err = m.sectionsResolverCache.getOrLoadPredicateAdmission(groupCtx, tenantID, runKey, predicate, loadAdmission)
			if err == nil && !triggeredLoad {
				recordIndexObjectsResolvedFromCache(groupCtx, run)
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	return matches, admissions, nil
}

// recordIndexObjectsResolvedFromCache records, in the xcap region of ctx, that a lookup of the
// sections resolver cache covered the index objects of run without reading them.
func recordIndexObjectsResolvedFromCache(ctx context.Context, run IndexRun) {
	xcap.RegionFromContext(ctx).Record(StatMetastoreIndexObjectsResolvedFromCache.Observe(int64(len(run))))
}

// scanSelectorMatchesFromIndexRun reads what the stream selector matches in the index objects of
// run. It does not depend on the time window, the hash range or the equality predicates of a
// request.
//
// It returns matches without any section when no index object of run has a postings section of the
// tenant.
func (m *ObjectMetastore) scanSelectorMatchesFromIndexRun(ctx context.Context, tenantID string, run IndexRun, selectors []*labels.Matcher) (matches *bucketedSelectorSectionMatches, err error) {
	opened, layouts, err := m.openTenantPostingsFromIndexRun(ctx, tenantID, run, true)
	if err != nil {
		return nil, err
	}
	if len(opened) == 0 {
		return newEmptyBucketedSelectorSectionMatches(), nil
	}
	layout, err := streams.CommonShardLayout(layouts)
	if err != nil {
		return nil, err
	}

	selector := newBucketedStreamSelector(selectors, nil)
	if err := selector.open(ctx, opened, maxConcurrentSectionOpens); err != nil {
		return nil, fmt.Errorf("opening postings readers: %w", err)
	}
	defer func() { err = errors.Join(err, selector.close()) }()

	return selector.scanBucketedRows(ctx, layout)
}

// scanPredicateAdmissionFromIndexRun reads the answer of the index objects of run to the equality
// predicate. The answer does not depend on the stream selector, the shard layout or the time window
// of a request.
func (m *ObjectMetastore) scanPredicateAdmissionFromIndexRun(ctx context.Context, tenantID string, run IndexRun, predicate *labels.Matcher) (admission *predicateAdmission, err error) {
	opened, _, err := m.openTenantPostingsFromIndexRun(ctx, tenantID, run, false)
	if err != nil {
		return nil, err
	}

	selector := newPredicateAdmissionsStreamSelector(predicate)
	if err := selector.open(ctx, opened, maxConcurrentSectionOpens); err != nil {
		return nil, fmt.Errorf("opening postings readers: %w", err)
	}
	defer func() { err = errors.Join(err, selector.close()) }()

	admissions, err := selector.scanPredicateAdmissions(ctx)
	if err != nil {
		return nil, err
	}
	if len(admissions) != 1 {
		return nil, fmt.Errorf("the scan of the predicate %s returned %d admissions, want 1", predicate, len(admissions))
	}
	return admissions[0], nil
}

// openTenantPostingsFromIndexRun opens the postings sections of tenantID in the index objects of
// run. With readLayouts, it also returns the shard layout of each index object that has such a
// section.
func (m *ObjectMetastore) openTenantPostingsFromIndexRun(ctx context.Context, tenantID string, run IndexRun, readLayouts bool) ([]*postings.Section, []streams.ShardLayout, error) {
	objects, err := m.openIndexObjects(ctx, run, indexPrefetchBytes)
	if err != nil {
		return nil, nil, err
	}

	matchingPostings, matchingIndexes := postingsSectionsOf(objects, tenantID)
	if !readLayouts {
		matchingIndexes = nil
	}
	return openPostingsFromIndexRun(ctx, tenantID, matchingPostings, matchingIndexes)
}

// openIndexObjects opens the index objects of entries in parallel.
//
// A panic of an open becomes an error of that open. The caller can't recover a
// panic on another goroutine, so the open logs the panic with its stack, and
// counts it in the panic total.
func (m *ObjectMetastore) openIndexObjects(ctx context.Context, entries []IndexEntry, prefetchBytes int64) ([]indexObject, error) {
	objects := make([]indexObject, len(entries))
	g, groupCtx := errgroup.WithContext(ctx)
	for i, entry := range entries {
		g.Go(func() (err error) {
			defer func() {
				if panicked := recover(); panicked != nil {
					serverutil.RecordPanic()
					level.Error(utillog.WithContext(ctx, m.logger)).Log(
						"msg", "panic opening an index object",
						"index", entry.Path,
						"panic", panicked,
						"stack", string(debug.Stack()),
					)
					err = fmt.Errorf("opening index object %s: panic: %v", entry.Path, panicked)
				}
			}()

			obj, err := dataobj.FromBucket(groupCtx, m.bucket, entry.Path, prefetchBytes, dataobj.WithMetadataCache(m.indexMetadataCache))
			if err != nil {
				return fmt.Errorf("prepare obj %s: %w", entry.Path, err)
			}
			objects[i] = indexObject{obj: obj, path: entry.Path, shardBuckets: entry.ShardBuckets}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return objects, nil
}

func (m *ObjectMetastore) GetIndexes(ctx context.Context, req GetIndexesRequest) (_ GetIndexesResponse, returnErr error) {
	ctx = m.withFallbackRangeIOConfig(ctx)

	ctx, span := xcap.StartSpan(ctx, tracer, RegionGetIndexes)
	defer span.End()
	start := time.Now()
	defer func() {
		m.metrics.getIndexesTotalDuration.WithLabelValues(getIndexesResult(returnErr)).Observe(time.Since(start).Seconds())
	}()

	tenantID, err := tenant.TenantID(ctx)
	if err != nil {
		return GetIndexesResponse{}, err
	}

	resp := GetIndexesResponse{}

	// Get all metastore paths for the time range
	for path := range IterTableOfContentsPaths(tenantID, req.Start, req.End) {
		resp.TableOfContentsPaths = append(resp.TableOfContentsPaths, path)
	}
	span.Record(StatMetastoreTocTables.Observe(int64(len(resp.TableOfContentsPaths))))

	// Return early if no toc files are found
	if len(resp.TableOfContentsPaths) == 0 {
		m.metrics.indexObjectsTotal.Observe(0)
		m.metrics.resolvedSectionsTotal.Observe(0)
		level.Warn(utillog.WithContext(ctx, m.logger)).Log(
			"msg", "no sections resolved",
			"reason", "no toc paths",
			"start", req.Start,
			"end", req.End,
		)
		return GetIndexesResponse{}, nil
	}

	// List index objects from all tables concurrently
	indexEntries, err := m.listObjectsFromTables(ctx, resp.TableOfContentsPaths, req.Start, req.End)
	if err != nil {
		return resp, err
	}

	resp.Indexes = indexEntries

	m.metrics.indexObjectsTotal.Observe(float64(len(indexEntries)))
	span.Record(StatMetastoreIndexObjects.Observe(int64(len(indexEntries))))

	return resp, nil
}

// IndexStoragePrefix is the object storage prefix of the index objects and the
// tables of contents.
const IndexStoragePrefix = "index/v0"

// NewIndexBucket returns b scoped to [IndexStoragePrefix].
//
// Use it to write or read index objects and tables of contents without a
// metastore. [NewObjectMetastore] adds the prefix itself, so pass it the
// unwrapped bucket.
func NewIndexBucket(b objstore.Bucket) objstore.Bucket {
	return objstore.NewPrefixedBucket(b, IndexStoragePrefix)
}

// validateSectionsFromIndexRunRequest returns an error when req or run is invalid. It reads no
// index object.
func validateSectionsFromIndexRunRequest(req SectionsRequest, run IndexRun) error {
	if len(req.Matchers) == 0 {
		return errNoMatchers
	}
	if len(run) == 0 {
		return errors.New("at least one index object is required")
	}
	if len(run) > 1 && run[0].RunID == 0 {
		return fmt.Errorf("index object %q is in no run, so it cannot be read with %q", run[0].Path, run[1].Path)
	}
	for _, entry := range run[1:] {
		if entry.TableOfContentsPath != run[0].TableOfContentsPath || entry.RunID != run[0].RunID {
			return fmt.Errorf("index objects %q and %q are not in the same run", run[0].Path, entry.Path)
		}
	}
	if req.StreamHashRange != nil {
		if err := req.StreamHashRange.Validate(); err != nil {
			return err
		}
	}
	if _, matchers := newBucketedStreamSelector(req.Matchers, nil).splitFiltersAndMatchers(); len(matchers) == 0 {
		return errNoNonFilterMatcher
	}

	// The postings scanner rejects the same request, but only for an index object with a postings
	// section. Checking here gives the same answer for every run.
	seen := make(map[string]*labels.Matcher)
	for _, predicate := range equalNonEmptyPredicates(req.Predicates) {
		if existing, duplicate := seen[predicate.Name]; duplicate {
			return fmt.Errorf("duplicate equal-predicate name %q (%q, %q)", predicate.Name, existing.Value, predicate.Value)
		}
		seen[predicate.Name] = predicate
	}
	return nil
}
