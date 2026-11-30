package metastore

import (
	"context"
	"fmt"
	"iter"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log/level"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/grafana/loki/v3/pkg/util/httpreq"
	utillog "github.com/grafana/loki/v3/pkg/util/log"
	serverutil "github.com/grafana/loki/v3/pkg/util/server"
)

// runSections is the resolution of one index run.
type runSections struct {
	run indexRun

	// sections are the sections that the run lists, each tagged with the run that listed it.
	sections []DataobjSectionDescriptorWithIndex

	// readRows is the number of rows that the index reader resolved, before deduplication.
	readRows int
}

// runSectionsReader resolves index runs for one request.
type runSectionsReader interface {
	// readRuns yields the resolution of each run when it ends, without waiting for the slowest run.
	// The sequence yields at most one error, which ends it. Breaking out of the loop cancels the
	// reads and waits for them to end.
	//
	// A sequence that ends without an error has yielded every run.
	readRuns(ctx context.Context, req SectionsRequest, runs []indexRun) iter.Seq2[runSections, error]
}

// RemoteRunReader resolves index runs in the resolver component.
type RemoteRunReader interface {
	// ResolveRuns yields the result of each run when it ends. It yields each run at most once, in any
	// order. A run that the component cannot resolve comes back with Fallback set. The metastore also
	// reads a run itself when the sequence ends without yielding it.
	//
	// The sequence yields at most one error. The error is final: it ends the resolution of the
	// request, and the metastore does not resolve the runs that remain. A sequence that ends because
	// ctx ended must yield the error of ctx.
	//
	// ResolveRuns may read runs after it returns, so the caller must not modify them. The caller owns
	// the sections of a result.
	ResolveRuns(ctx context.Context, req SectionsRequest, runs [][]IndexEntry) iter.Seq2[RemoteRunResult, error]
}

// RemoteRunResult is the result of one run from a [RemoteRunReader].
type RemoteRunResult struct {
	// RunIndex is the position of the run in the request.
	RunIndex int

	// Sections are the sections of the run that hold a stream of the request. The order is
	// unspecified.
	Sections []SectionStreams

	// ReadRows is the number of streams that Sections list.
	ReadRows int

	// FromCache is true when the component answered from the entries of its cache, and false when it
	// read the run without the cache. The cache evaluates each shard bucket alone, so it can list
	// fewer streams than a read without the cache. The metastore deduplicates the two kinds of copies
	// differently.
	FromCache bool

	// Fallback asks the metastore to resolve the run itself. Sections must be empty and ReadRows must
	// be zero then.
	Fallback bool
}

// validate returns an error when the result is not one that a [RemoteRunReader] may yield for a
// request of the given number of runs.
func (r RemoteRunResult) validate(runs int) error {
	switch {
	case r.RunIndex < 0 || r.RunIndex >= runs:
		return fmt.Errorf("the resolver answered for run %d of %d runs", r.RunIndex, runs)
	case r.ReadRows < 0:
		return fmt.Errorf("the resolver answered for run %d with %d rows", r.RunIndex, r.ReadRows)
	case r.Fallback && (len(r.Sections) > 0 || r.ReadRows != 0):
		return fmt.Errorf("the resolver answered for run %d with both sections and a request to read the run", r.RunIndex)
	default:
		return nil
	}
}

// WithRemoteRunReader makes the metastore resolve index runs through reader. The metastore reads a
// run itself when reader asks for it, and for a request that carries the query tag resolver=local.
//
// maxLocalFallbacks caps the runs that the metastore reads itself at the same time because reader did
// not answer them. The cap holds across all requests, so a resolver that fails does not make every
// request read the index objects at the same time. A request with the tag resolver=local is not
// capped. Zero or less means no cap.
func WithRemoteRunReader(reader RemoteRunReader, maxLocalFallbacks int) ObjectMetastoreOption {
	return func(m *ObjectMetastore) {
		m.remoteRunReader = reader
		m.fallbackSlots = nil
		if maxLocalFallbacks > 0 {
			m.fallbackSlots = semaphore.NewWeighted(int64(maxLocalFallbacks))
		}
	}
}

// runSectionsReaderFor returns the reader that resolves the runs of one request.
func (m *ObjectMetastore) runSectionsReaderFor(ctx context.Context) runSectionsReader {
	local := localRunSectionsReader{m: m}
	if m.remoteRunReader == nil || resolverTag(ctx) == resolverTagLocal {
		return local
	}
	return &remoteRunSectionsReader{
		local:         local,
		remote:        m.remoteRunReader,
		fallbackSlots: m.fallbackSlots,
	}
}

// Query tag that selects how a request resolves its runs. The value local makes the metastore read
// every run itself.
const (
	resolverTagName  = "resolver"
	resolverTagLocal = "local"
)

// resolverTag returns the value of the resolver query tag of the request, in lower case. It returns an
// empty string when the request has no such tag.
func resolverTag(ctx context.Context) string {
	tags := httpreq.TagsToKeyValues(httpreq.ExtractQueryTagsFromContext(ctx))
	for i := 0; i+1 < len(tags); i += 2 {
		if name, _ := tags[i].(string); name == resolverTagName {
			value, _ := tags[i+1].(string)
			return strings.ToLower(value)
		}
	}
	return ""
}

// runSectionsResult carries one resolution, or the error that ends the sequence.
type runSectionsResult struct {
	runSections
	err error
}

// localRunSectionsReader reads the index objects of each run itself.
type localRunSectionsReader struct {
	m *ObjectMetastore
}

func (r localRunSectionsReader) readRuns(ctx context.Context, req SectionsRequest, runs []indexRun) iter.Seq2[runSections, error] {
	return func(yield func(runSections, error) bool) {
		ctx, cancel := context.WithCancel(ctx)

		// The channel holds one result for each run, so no read waits for the caller.
		results := make(chan runSectionsResult, len(runs))
		go func() {
			defer close(results)

			var g errgroup.Group
			g.SetLimit(r.m.parallelism)
			for _, run := range runs {
				g.Go(func() error {
					sections, err := r.readRun(ctx, req, run)
					results <- runSectionsResult{runSections: sections, err: err}
					return nil
				})
			}
			_ = g.Wait()
		}()

		yieldRunSections(results, cancel, yield)
	}
}

// readRun reads one run. A panic of the read becomes an error, because the caller cannot recover a
// panic on the goroutine of the read, and the panic would end the process.
func (r localRunSectionsReader) readRun(ctx context.Context, req SectionsRequest, run indexRun) (_ runSections, err error) {
	defer func() {
		if panicked := recover(); panicked != nil {
			serverutil.RecordPanic()
			level.Error(utillog.WithContext(ctx, r.m.logger)).Log(
				"msg", "panic reading the sections of an index object",
				"index", run.String(),
				"panic", panicked,
				"stack", string(debug.Stack()),
			)
			err = fmt.Errorf("reading the sections of %s: %v", run, panicked)
		}
	}()

	sections, readRows, err := r.m.readIndexSections(ctx, req, run)
	if err != nil {
		return runSections{}, err
	}
	return runSections{run: run, sections: sections, readRows: readRows}, nil
}

// yieldRunSections yields the results of a channel until it closes or a result carries an error. It
// cancels the reads and drains the channel before it returns, so every read has ended by then.
func yieldRunSections(results <-chan runSectionsResult, cancel context.CancelFunc, yield func(runSections, error) bool) {
	defer func() {
		cancel()
		for range results {
		}
	}()

	for result := range results {
		if result.err != nil {
			yield(runSections{}, result.err)
			return
		}
		if !yield(result.runSections, nil) {
			return
		}
	}
}

// remoteRunSectionsReader resolves the runs through a [RemoteRunReader], and reads the runs that it
// cannot resolve.
type remoteRunSectionsReader struct {
	local  localRunSectionsReader
	remote RemoteRunReader

	// fallbackSlots caps the local reads across all requests. It is nil when no cap applies.
	fallbackSlots *semaphore.Weighted
}

func (r *remoteRunSectionsReader) readRuns(ctx context.Context, req SectionsRequest, runs []indexRun) iter.Seq2[runSections, error] {
	return func(yield func(runSections, error) bool) {
		ctx, cancel := context.WithCancel(ctx)

		// The channel holds one result for each run. An error adds a result, and then a send waits for
		// the caller, which drains the channel.
		results := make(chan runSectionsResult, len(runs))
		var reads sync.WaitGroup
		reads.Go(func() {
			// The caller cannot recover a panic of the remote reader on this goroutine, and the panic would
			// end the process.
			defer func() {
				if panicked := recover(); panicked != nil {
					serverutil.RecordPanic()
					level.Error(utillog.WithContext(ctx, r.local.m.logger)).Log(
						"msg", "panic resolving index runs through the resolver",
						"panic", panicked,
						"stack", string(debug.Stack()),
					)
					results <- runSectionsResult{err: fmt.Errorf("resolving index runs through the resolver: %v", panicked)}
				}
			}()
			r.resolveRuns(ctx, req, runs, results, &reads)
		})
		go func() {
			reads.Wait()
			close(results)
		}()

		yieldRunSections(results, cancel, yield)
	}
}

// resolveRuns sends the result of each run to results. It starts a local read for a run that the
// resolver component does not resolve, and adds that read to reads. It sends an error when ctx ends
// before every run has a result, so a canceled request never looks like a complete one.
func (r *remoteRunSectionsReader) resolveRuns(ctx context.Context, req SectionsRequest, runs []indexRun, results chan<- runSectionsResult, reads *sync.WaitGroup) {
	entries := make([][]IndexEntry, len(runs))
	for i, run := range runs {
		entries[i] = run.entries
	}

	// A request reads as many runs itself at the same time as the local reader does.
	requestSlots := semaphore.NewWeighted(int64(max(r.local.m.parallelism, 1)))
	answered := make([]bool, len(runs))
	readLocally := func(i int) {
		reads.Go(func() { results <- r.readRunLocally(ctx, requestSlots, req, runs[i]) })
	}

	for result, err := range r.remote.ResolveRuns(ctx, req, entries) {
		if err != nil {
			results <- runSectionsResult{err: err}
			return
		}
		if err := result.validate(len(runs)); err != nil {
			results <- runSectionsResult{err: err}
			return
		}
		i := result.RunIndex
		if answered[i] {
			results <- runSectionsResult{err: fmt.Errorf("the resolver answered twice for run %d", i)}
			return
		}
		answered[i] = true

		if result.Fallback {
			readLocally(i)
			continue
		}
		results <- runSectionsResult{runSections: runSections{
			run:      runs[i],
			sections: descriptorsOf(result.Sections, runs[i].String(), result.FromCache),
			readRows: result.ReadRows,
		}}
	}

	unanswered := 0
	for _, ok := range answered {
		if !ok {
			unanswered++
		}
	}
	if unanswered > 0 && ctx.Err() != nil {
		results <- runSectionsResult{err: fmt.Errorf("the resolver answered %d of %d index runs: %w", len(runs)-unanswered, len(runs), context.Cause(ctx))}
		return
	}
	if unanswered > 0 {
		level.Warn(utillog.WithContext(ctx, r.local.m.logger)).Log("msg", "the resolver ended without an answer for some runs, so the metastore reads them itself", "runs", unanswered)
	}

	// The sequence ended without an answer for some runs.
	for i := range runs {
		if !answered[i] {
			readLocally(i)
		}
	}
}

// readRunLocally reads one run itself, after it waits for a free slot of the request and of the
// metastore.
func (r *remoteRunSectionsReader) readRunLocally(ctx context.Context, requestSlots *semaphore.Weighted, req SectionsRequest, run indexRun) runSectionsResult {
	if err := requestSlots.Acquire(ctx, 1); err != nil {
		return runSectionsResult{err: fmt.Errorf("waiting for a slot to read a run of the request: %w", context.Cause(ctx))}
	}
	defer requestSlots.Release(1)

	if r.fallbackSlots != nil {
		if err := r.fallbackSlots.Acquire(ctx, 1); err != nil {
			return runSectionsResult{err: fmt.Errorf("waiting for a slot to read a run itself, because the resolver component did not answer it: %w", context.Cause(ctx))}
		}
		defer r.fallbackSlots.Release(1)
	}

	sections, err := r.local.readRun(ctx, req, run)
	return runSectionsResult{runSections: sections, err: err}
}

// descriptorsOf converts the sections that the resolver component returned to descriptors. The
// local read path builds the same descriptor from the rows of a section: it lists one row for each
// stream, and merges the rows into one descriptor. A section without a stream has no row there, so it
// has no descriptor. fromCache says whether the component answered from the entries of its cache.
func descriptorsOf(sections []SectionStreams, runDescription string, fromCache bool) []DataobjSectionDescriptorWithIndex {
	descriptors := make([]DataobjSectionDescriptorWithIndex, 0, len(sections))
	for _, section := range sections {
		streamIDs := streamBitset(section.StreamBitmap).ids()
		if len(streamIDs) == 0 {
			continue
		}
		descriptors = append(descriptors, DataobjSectionDescriptorWithIndex{
			DataobjSectionDescriptor: &DataobjSectionDescriptor{
				SectionKey:          SectionKey{ObjectPath: section.Section.ObjectPath, SectionIdx: section.Section.SectionIndex},
				StreamIDs:           streamIDs,
				Start:               time.Unix(0, section.MinTimestamp),
				End:                 time.Unix(0, section.MaxTimestamp),
				AmbiguousPredicates: dedupeStringSlice(section.AmbiguousNames),
			},
			IndexRun: runDescription,
			bucketed: fromCache,
		})
	}
	return descriptors
}
