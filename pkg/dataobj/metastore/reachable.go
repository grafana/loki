package metastore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/thanos-io/objstore"
	"golang.org/x/sync/errgroup"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/stats"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/watermarks"
	"github.com/grafana/loki/v3/pkg/memory"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

// ListTableOfContentsWindows returns the windows that have a ToC directory in
// bucket, sorted. bucket is the index storage, as [NewIndexBucket] returns it.
//
// It skips entries that are not directories.
//
// It returns an error for a directory name that is not the name of a window,
// in the form that [TableOfContentsWindowPrefix] writes. A caller looks up the
// ToCs of a window under that form, so it would skip the ToCs of a directory
// with another name, and miss the objects that they reference.
func ListTableOfContentsWindows(ctx context.Context, bucket objstore.BucketReader) ([]time.Time, error) {
	var windows []time.Time
	err := bucket.Iter(ctx, TocPrefix, func(name string) error {
		if !strings.HasSuffix(name, objstore.DirDelim) {
			return nil
		}
		window, err := ParseTableOfContentsWindowPrefix(name)
		if err != nil {
			return err
		}
		windows = append(windows, window)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing ToC windows: %w", err)
	}
	slices.SortFunc(windows, time.Time.Compare)
	return windows, nil
}

// ParseTableOfContentsWindowPrefix returns the window of a ToC directory.
// prefix must have the form that [TableOfContentsWindowPrefix] writes, such as
// "tocs/2026-11-04T12_00_00Z/". It returns an error for any other form.
func ParseTableOfContentsWindowPrefix(prefix string) (time.Time, error) {
	dir, ok := strings.CutSuffix(strings.TrimPrefix(prefix, TocPrefix), objstore.DirDelim)
	if !ok {
		return time.Time{}, fmt.Errorf("ToC directory %s is not a window", prefix)
	}
	window, err := time.Parse(time.RFC3339, strings.ReplaceAll(dir, "_", ":"))
	if err != nil {
		return time.Time{}, fmt.Errorf("ToC directory %s is not a window: %w", prefix, err)
	}
	window = window.UTC()
	if want := TableOfContentsWindowPrefix(window); prefix != want {
		return time.Time{}, fmt.Errorf("ToC directory %s is not a window: the window %s has the directory %s", prefix, window.Format(time.RFC3339), want)
	}
	return window, nil
}

// ReachableObjects returns the sorted paths of the objects that the ToCs of
// tenant make reachable. The paths are relative to bucket, which is the root
// of the data object storage. The objects are:
//
//   - The index objects that a ToC of tenant points to, in any window.
//   - The log objects that those index objects reference.
//
// The result can hold objects of other tenants that share an index object.
// It is a superset of the reachable objects of tenant, so compare it only
// against the objects of tenant.
//
// No query can read an object that ReachableObjects does not return. That
// does not make the object garbage: a new log object stays unreachable until
// an index object references it.
//
// A missing ToC is not an error. A missing index object that a ToC points to
// is not an error either. The index builder stores an index object before it
// adds it to a ToC, so a process outside Loki removed it. No query can read
// the objects that it referenced. ReachableObjects returns
// the index object itself as reachable, and counts it in the stats.
//
// ReachableObjects reads only the stats sections of an index object. It
// skips the postings sections, and the streams and pointers sections of old
// index objects. Queries read the postings sections only, and the index
// builder computes the postings and the stats from the same rows. So these
// sections reference no log object that a query can read.
//
// ReachableObjects returns an error, and no paths, if it cannot read a ToC or
// an index object for another reason. It also returns an error for any
// content that it cannot interpret, for example a section of an unknown
// type, a ToC of another tenant, or a path that is not clean and relative. A
// partial result would make reachable objects look unreachable.
//
// maxOpenFiles limits the index objects that ReachableObjects opens at the
// same time. It must be at least 1.
//
// If progressFn is not nil, ReachableObjects calls it every
// reachabilityProgressInterval with the number of reachable paths found so
// far. It calls progressFn from another goroutine.
//
// The result is not a consistent snapshot. ReachableObjects reads each ToC at
// a different time, and index builders and compaction change the ToCs during
// the call. An object can become reachable or unreachable during or after the
// call.
func ReachableObjects(ctx context.Context, bucket objstore.Bucket, tenantID string, maxOpenFiles int, progressFn func(int)) ([]string, ReachabilityStats, error) {
	if err := dataobj.ValidateTenantID(tenantID); err != nil {
		return nil, ReachabilityStats{}, err
	}
	if maxOpenFiles < 1 {
		return nil, ReachabilityStats{}, fmt.Errorf("max open files must be at least 1, got %d", maxOpenFiles)
	}
	indexBucket := NewIndexBucket(bucket)

	windows, err := ListTableOfContentsWindows(ctx, indexBucket)
	if err != nil {
		return nil, ReachabilityStats{}, err
	}

	walk := &reachabilityWalk{
		indexBucket:  indexBucket,
		rangesReader: rangeio.DefaultRangesReader(),
		tenant:       tenantID,
		reachable:    make(map[string]struct{}),
		progressFn:   progressFn,
	}
	return walk.run(ctx, windows, maxOpenFiles)
}

// ReachabilityStats counts the index objects that ReachableObjects skipped.
type ReachabilityStats struct {
	// MissingIndexObjects is the number of index objects that a ToC points
	// to, but that do not exist.
	MissingIndexObjects int
}

// legacyPointersSectionType is the type of the pointers sections of old index
// objects. Loki no longer reads or writes them. [dataobj.SectionType.Equals]
// ignores the version, so it matches pointers sections of every version.
var legacyPointersSectionType = dataobj.SectionType{
	Namespace: "github.com/grafana/loki",
	Kind:      "pointers",
	Version:   2,
}

// reachabilityWalk holds the state of one ReachableObjects call. The index
// goroutines add paths and update the stats, so reachableMu guards reachable
// and stats. Call run at most once.
type reachabilityWalk struct {
	indexBucket objstore.BucketReader
	// rangesReader reads every ToC and index object of the walk. It has no
	// buffer pool.
	rangesReader *rangeio.RangesReader
	tenant       string
	progressFn   func(int)

	reachableMu sync.Mutex

	// reachable holds only paths that checkObjectPath accepts, so addBatchPaths
	// skips the check for a path that it holds.
	reachable map[string]struct{}
	stats     ReachabilityStats
}

// run reads the ToC of the tenant in each window, and the index objects that
// it points to. It opens each index object once, and at most maxOpenFiles of
// them at the same time. It returns the sorted reachable paths and the stats.
func (w *reachabilityWalk) run(ctx context.Context, windows []time.Time, maxOpenFiles int) ([]string, ReachabilityStats, error) {
	progressCtx, progressCancel := context.WithCancel(ctx)
	defer progressCancel()
	go w.monitor(progressCtx)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxOpenFiles)
	opened := make(map[string]struct{})
	for _, window := range windows {
		indexPaths, err := w.tocIndexPaths(gctx, window)
		if err != nil {
			// A failed index read cancels gctx, so the ToC read can fail with a
			// context error. Return the error of the index read first, because
			// it is the cause.
			if waitErr := g.Wait(); waitErr != nil {
				return nil, ReachabilityStats{}, waitErr
			}
			return nil, ReachabilityStats{}, err
		}
		for _, indexPath := range indexPaths {
			if _, ok := opened[indexPath]; ok {
				continue
			}
			opened[indexPath] = struct{}{}
			w.add(IndexStoragePrefix + "/" + indexPath)
			g.Go(func() error { return w.addReferencedObjects(gctx, indexPath) })
		}
	}
	if err := g.Wait(); err != nil {
		return nil, ReachabilityStats{}, err
	}

	paths := make([]string, 0, len(w.reachable))
	for p := range w.reachable {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	return paths, w.stats, nil
}

// reachabilityProgressInterval is the time between two calls of the progress
// function of ReachableObjects.
const reachabilityProgressInterval = 10 * time.Second

func (w *reachabilityWalk) monitor(ctx context.Context) {
	if w.progressFn == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(reachabilityProgressInterval):
			w.reachableMu.Lock()
			discovered := len(w.reachable)
			w.reachableMu.Unlock()
			w.progressFn(discovered)
		}
	}
}

// add stores p in the reachable set. checkObjectPath must accept p.
func (w *reachabilityWalk) add(p string) {
	w.reachableMu.Lock()
	defer w.reachableMu.Unlock()
	w.reachable[p] = struct{}{}
}

// tocIndexPaths returns the index object paths in the ToC of the tenant for
// window. The paths are relative to the index storage. A missing ToC has no
// paths.
//
// It reads the whole ToC with one request, and does not use
// [dataobj.FromBucket]. A ToC is rewritten in place. FromBucket reads the
// metadata first and the sections later, and a section read after a rewrite
// would come from another version of the ToC.
func (w *reachabilityWalk) tocIndexPaths(ctx context.Context, window time.Time) ([]string, error) {
	tocPath := TableOfContentsPath(w.tenant, window)
	data, found, err := w.readToC(ctx, tocPath)
	if err != nil || !found {
		return nil, err
	}
	toc, err := dataobj.FromReaderAt(bytes.NewReader(data), int64(len(data)), w.rangesReader)
	if err != nil {
		return nil, fmt.Errorf("decoding ToC %s: %w", tocPath, err)
	}
	if err := checkTenant(toc, w.tenant); err != nil {
		return nil, fmt.Errorf("ToC %s: %w", tocPath, err)
	}

	// forEachTocPointer reads only the index pointers sections. Check that
	// the ToC holds no other section that could point to index objects.
	for i, section := range toc.Sections() {
		if !indexpointers.CheckSection(section) && !watermarks.CheckSection(section) {
			return nil, fmt.Errorf("ToC %s: section %d has unknown type %s, so the index objects that it points to are unknown", tocPath, i, section.Type)
		}
	}

	var paths []string
	err = forEachTocPointer(ctx, toc, func(pointer indexpointers.IndexPointer) error {
		if err := checkObjectPath(pointer.Path); err != nil {
			return err
		}
		// Every index object is below indexes/. A pointer elsewhere, for
		// example one that holds IndexStoragePrefix, would get the prefix
		// twice and match no object key.
		if !strings.HasPrefix(pointer.Path, dataobj.IndexDirectory.Prefix()) {
			return fmt.Errorf("index pointer %q is not in %s", pointer.Path, dataobj.IndexDirectory.Prefix())
		}
		paths = append(paths, pointer.Path)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading index pointers of ToC %s: %w", tocPath, err)
	}
	return paths, nil
}

// readToC returns the content of the ToC at tocPath. found is false if the ToC
// does not exist.
func (w *reachabilityWalk) readToC(ctx context.Context, tocPath string) (data []byte, found bool, err error) {
	r, err := w.indexBucket.Get(ctx, tocPath)
	if err != nil {
		if w.indexBucket.IsObjNotFoundErr(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("reading ToC %s: %w", tocPath, err)
	}
	defer util.CloseAndHandleError(r, &err)
	data, err = io.ReadAll(r)
	if err != nil {
		return nil, false, fmt.Errorf("reading ToC %s: %w", tocPath, err)
	}
	return data, true, nil
}

// addReferencedObjects adds the log objects that the index object at
// indexPath references.
//
// It reads the object paths of the stats sections only. The index builder
// computes the stats and the postings of a log section from the same rows,
// so the postings reference no log object that the stats do not.
//
// It reads the sections of every tenant, and sections without a tenant. An
// index object can hold sections of several tenants, and a legacy section
// can have no tenant. A filter by tenant could drop paths that the tenant can
// read. The paths of other tenants only make the result larger.
//
// It skips postings sections, and the streams and pointers sections of old
// index objects. It returns an error for a section of any other type. A new
// section type could reference log objects, and skipping it would make them
// look unreachable.
//
// It counts a missing index object, and adds nothing for it. It asks the
// bucket with Exists instead of checking the open error. That error wraps the
// bucket error with fmt.Errorf, and some buckets detect a missing object only
// in an unwrapped error.
func (w *reachabilityWalk) addReferencedObjects(ctx context.Context, indexPath string) error {
	obj, err := dataobj.FromBucket(ctx, w.indexBucket, indexPath, indexPrefetchBytes, w.rangesReader)
	if err != nil {
		exists, existsErr := w.indexBucket.Exists(ctx, indexPath)
		if existsErr != nil {
			return fmt.Errorf("opening index object %s: %w", indexPath, errors.Join(err, existsErr))
		}
		if exists {
			return fmt.Errorf("opening index object %s: %w", indexPath, err)
		}
		w.reachableMu.Lock()
		defer w.reachableMu.Unlock()
		w.stats.MissingIndexObjects++
		return nil
	}

	for i, section := range obj.Sections() {
		switch {
		case stats.CheckSection(section):
			if err := w.addStatsObjectPaths(ctx, section); err != nil {
				return fmt.Errorf("reading object paths of section %d of index object %s: %w", i, indexPath, err)
			}
		case postings.CheckSection(section), streams.CheckSection(section), legacyPointersSectionType.Equals(section.Type):
		default:
			return fmt.Errorf("index object %s: section %d has unknown type %s, so the log objects that it references are unknown", indexPath, i, section.Type)
		}
	}
	return nil
}

// addStatsObjectPaths adds the object paths of a stats section. It adds
// nothing for an empty section, which has no rows. It returns an error for any
// other section that has no object_path column or more than one, because a
// missed object path makes its log object look unreachable.
func (w *reachabilityWalk) addStatsObjectPaths(ctx context.Context, section *dataobj.Section) (err error) {
	sec, err := stats.Open(ctx, section)
	if err != nil {
		return err
	}
	column, ok, err := sec.ObjectPathColumn()
	if err != nil {
		return err
	}
	if !ok {
		// An empty section records only the layout of an index object of a
		// run that holds no stats rows. It references no log objects.
		return nil
	}
	reader := stats.NewReader(stats.ReaderOptions{ProjectedColumns: []*stats.Column{column}})
	defer util.CloseAndHandleError(reader, &err)
	if err := reader.Open(ctx); err != nil {
		return err
	}
	return w.addObjectPaths(ctx, reader)
}

// addObjectPaths adds the paths that reader reads, until the end of the section.
// The reader must project the object_path column.
func (w *reachabilityWalk) addObjectPaths(ctx context.Context, reader *stats.Reader) error {
	const batchSize = 1024
	alloc := memory.NewAllocator(nil)
	defer alloc.Free()
	for {
		alloc.Reclaim()
		batch, err := reader.ReadRecordBatch(ctx, alloc, batchSize)
		if errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if err := w.addBatchPaths(batch); err != nil {
			return err
		}
	}
}

// addBatchPaths adds the paths of the object_path column of batch.
//
// It returns an error for a null or empty value, and for a path that is not
// clean and relative. Writers never store either, so such a value means a
// corrupt section or a reader bug. Skipping it could drop a reachable object.
func (w *reachabilityWalk) addBatchPaths(batch *stats.RecordBatch) error {
	column := batch.ObjectPath
	if column == nil {
		return errors.New("object_path batch has no object_path column")
	}

	w.reachableMu.Lock()
	defer w.reachableMu.Unlock()
	for i := range batch.Rows {
		if column.IsNull(i) || len(column.Get(i)) == 0 {
			return errors.New("object_path column holds a null or empty value")
		}

		// Many rows reference the same log object. The check gives the same result
		// for the same path, so run it once for each distinct path. The lookup does
		// not allocate.
		if _, ok := w.reachable[string(column.Get(i))]; ok {
			continue
		}

		// The allocator reuses the memory of the value after Reclaim, so the set
		// stores a copy.
		p := string(column.Get(i))
		if err := checkObjectPath(p); err != nil {
			return err
		}
		w.reachable[p] = struct{}{}
	}
	return nil
}

// checkObjectPath returns an error unless p is a clean, relative path. Callers
// of ReachableObjects compare its paths with object keys as strings, so a path
// such as "/objects/x" or "objects//x" would never match the key of its
// object.
func checkObjectPath(p string) error {
	if p != path.Clean(p) || strings.HasPrefix(p, "/") || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return fmt.Errorf("object path %q is not a clean relative path", p)
	}
	return nil
}
