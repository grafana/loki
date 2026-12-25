package metastore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/watermarks"
	"github.com/grafana/loki/v3/pkg/storage/bucket"
	"github.com/grafana/loki/v3/pkg/util"
)

// DefaultTocBuilderConfig is the builder config for ToC objects. Its sizes are
// smaller than those for logs objects, because a ToC holds index pointers and a few watermark rows.
var DefaultTocBuilderConfig = logsobj.BuilderBaseConfig{
	TargetObjectSize:  32 * 1024 * 1024,
	TargetPageSize:    4 * 1024 * 1024,
	TargetSectionSize: 4 * 1024 * 1024, // object size / 8
}

// DefaultTocWriterBackoffConfig is the retry policy of a ToC change. It makes
// at most 10 attempts.
var DefaultTocWriterBackoffConfig = backoff.Config{
	MinBackoff: 50 * time.Millisecond,
	MaxBackoff: 10 * time.Second,
	MaxRetries: 10,
}

// errUnrecoverable marks a ToC error that retrying can't fix, for example a
// ToC that holds a section of another tenant.
var errUnrecoverable = errors.New("unrecoverable ToC error")

// rebuildToc returns these errors to cancel the conditional write of a ToC
// that gets no write from this call. applyChange returns them to its caller.
var (
	// errChangeAlreadyApplied means the ToC already holds the change.
	errChangeAlreadyApplied = errors.New("ToC already holds the change")
	// errChangeSuperseded means another writer removed a path to remove first.
	errChangeSuperseded = errors.New("ToC is missing paths to remove")
)

// errPartialRun means a change removes some index objects of a run and keeps
// the others. A query reads the index objects of a run as one index, so the
// kept index objects would miss the postings of the removed ones.
var errPartialRun = fmt.Errorf("%w: change removes only some index objects of a run", errUnrecoverable)

// errRunPathInToC means a new run of more than one entry holds the path of a
// pointer that the ToC keeps. The ToC holds one pointer for each path, so the
// kept pointer would keep its own run ID and the new run would miss it.
var errRunPathInToC = fmt.Errorf("%w: ToC already holds an index object of a new run", errUnrecoverable)

// ErrWatermarkMismatch means the watermark in a ToC differs from the one the
// caller expected.
var ErrWatermarkMismatch = errors.New("ToC watermark differs from the expected value")

// checkTenant returns an error that wraps errUnrecoverable unless tenant is
// the only tenant of tocObject.
func checkTenant(tocObject *dataobj.Object, tenant string) error {
	tocObjTenant, err := tocObject.Tenant()
	if err != nil {
		return fmt.Errorf("%w: %w", errUnrecoverable, err)
	}
	if tenant != tocObjTenant {
		return fmt.Errorf("%w: ToC holds tenant %q, want %q", errUnrecoverable, tocObjTenant, tenant)
	}

	return nil
}

// TableOfContentsEntry describes an index-pointer row to add to a tenant's ToC.
type TableOfContentsEntry struct {
	// Path is the object-storage path of the index object.
	Path string
	// StartTime and EndTime bound the time range covered by the index. Both
	// bounds are inclusive. StartTime must be after the Unix epoch.
	StartTime time.Time
	EndTime   time.Time

	// ShardBuckets is the shard layout of the tenant in the index object. It
	// must equal [indexobj.TenantShardBuckets] of the object, because readers
	// trust it.
	ShardBuckets indexpointers.ShardBuckets

	// PostingKeys bounds the posting keys of the index object. Queries skip
	// an index object whose bounds hold no column that they read, so the
	// bounds must hold every posting key of the object. The zero value means
	// the bounds are unknown.
	PostingKeys postings.KeyRange
}

// IndexRunEntries holds the entries of the index objects of one run. A
// query reads the index objects of a run as one index. A run is never empty.
// The entries of a run of more than one entry share one time range, and each
// has posting key bounds.
type IndexRunEntries []TableOfContentsEntry

// WatermarkUpdate raises the watermark of a Kafka topic and partition in a
// ToC, if the ToC holds the watermark the caller expects.
type WatermarkUpdate struct {
	Topic     string
	Partition int32
	// EndOffset is the highest offset of the entry's records, not the next
	// offset to read. It must not be lower than Expected.
	EndOffset int64
	// Expected is the watermark the caller expects the ToC to hold. Nil means
	// the caller expects the ToC to hold no watermark for the topic and
	// partition.
	Expected *int64
}

func (u WatermarkUpdate) validate() error {
	switch {
	case u.Topic == "":
		return errors.New("watermark update has no topic")
	case u.Partition < 0:
		return fmt.Errorf("watermark update has negative partition %d", u.Partition)
	case u.EndOffset < 0:
		return fmt.Errorf("watermark update has negative end offset %d", u.EndOffset)
	case u.Expected != nil && *u.Expected < 0:
		return fmt.Errorf("watermark update has negative expected value %d", *u.Expected)
	case u.Expected != nil && *u.Expected > u.EndOffset:
		return fmt.Errorf("watermark update has end offset %d below expected value %d", u.EndOffset, *u.Expected)
	}
	return nil
}

// TimeWindow returns the time of the time window this entry belongs to.
func (e TableOfContentsEntry) TimeWindow() (time.Time, error) {
	// The ToC writer fails to read back a row with a timestamp of 0, so a row
	// that starts at the Unix epoch would block every later write to its ToC.
	if !e.StartTime.After(time.Unix(0, 0)) {
		return time.Time{}, fmt.Errorf("ToC entry %s starts at %s, not after the Unix epoch", e.Path, e.StartTime)
	}

	if e.EndTime.Before(e.StartTime) {
		return time.Time{}, fmt.Errorf("ToC entry %s ends at %s, before its start at %s", e.Path, e.EndTime, e.StartTime)
	}

	window := e.StartTime.UTC().Truncate(MetastoreWindowSize)
	if endWindow := e.EndTime.UTC().Truncate(MetastoreWindowSize); !endWindow.Equal(window) {
		return time.Time{}, fmt.Errorf("entry %s spans more than one ToC window: %s to %s", e.Path, window.Format(time.RFC3339), endWindow.Format(time.RFC3339))
	}

	return window, nil
}

// TableOfContentsWriter (ToC writer) manages the metastore's Table of Contents files, which are a list of other
// index data objects in storage for a particular tenant and time range.
//
// TableOfContentsWriter is safe for concurrent use.
type TableOfContentsWriter struct {
	bucket         objstore.Bucket
	backoffCfg     backoff.Config
	builderCfg     logsobj.BuilderBaseConfig
	logger         log.Logger
	metrics        *TocWriterMetrics
	builderMetrics *indexobj.BuilderMetrics
}

// NewTableOfContentsWriter returns a ToC writer for bucket. It retries a failed
// change with backoffCfg and builds ToC objects with builderCfg. metrics must
// not be nil.
func NewTableOfContentsWriter(
	bucket objstore.Bucket,
	backoffCfg backoff.Config,
	builderCfg logsobj.BuilderBaseConfig,
	logger log.Logger,
	metrics *TocWriterMetrics,
	builderMetrics *indexobj.BuilderMetrics,
) *TableOfContentsWriter {
	return &TableOfContentsWriter{
		bucket:         bucket,
		backoffCfg:     backoffCfg,
		builderCfg:     builderCfg,
		logger:         logger,
		metrics:        metrics,
		builderMetrics: builderMetrics,
	}
}

// WriteEntry adds entry to the tenant's ToC of the window that holds entry.
//
// WriteEntry leaves the ToC unchanged if it already holds a pointer with
// entry.Path. It compares the path only: the path of an index object is a
// hash of its content, so the same path means the same pointer.
//
// WriteEntry keeps the watermarks of the ToC.
//
// WriteEntry retries a failed write with the backoff config of the writer, and
// returns an error after the last attempt or once ctx is done. It returns an
// error without retrying if entry fails validation, entry spans more than one
// window, or the ToC holds a section of another tenant.
func (m *TableOfContentsWriter) WriteEntry(ctx context.Context, tenant string, entry TableOfContentsEntry) error {
	return m.writeEntry(ctx, tenant, entry, nil)
}

// WriteEntryWithWatermark does what [TableOfContentsWriter.WriteEntriesWithWatermark]
// does for one entry.
func (m *TableOfContentsWriter) WriteEntryWithWatermark(ctx context.Context, tenant string, entry TableOfContentsEntry, update WatermarkUpdate) error {
	return m.WriteEntriesWithWatermark(ctx, tenant, []TableOfContentsEntry{entry}, update)
}

// WriteEntriesWithWatermark does what [TableOfContentsWriter.WriteEntry] does
// for several entries, and in the same conditional write raises a watermark of
// the ToC. A reader of the ToC sees all entries and the watermark, or none.
//
// The caller must pass every entry that its records produced for the ToC. If
// it wrote the entries one by one, a crash after the first write would leave a
// watermark that covers records whose index is not in the ToC yet. A restart
// would then drop those records as already written.
//
// Each entry becomes one index run. All entries must lie in the same
// window, and entries is not empty. Entries with the same path count once.
//
// The write applies only if the watermark of the ToC equals update.Expected.
// Otherwise it writes nothing and returns [ErrWatermarkMismatch], without
// retrying. A watermark belongs to one ToC, so update.Expected must come from
// the ToC of this tenant and window.
//
// If the ToC already holds every entry and a watermark at or above
// update.EndOffset, the call writes nothing and returns nil. A nil return does
// not show that this call wrote the watermark.
//
// A lost response can lead to a mismatch error although the write succeeded. If
// an earlier attempt wrote the entries and a replace then removed their
// pointers, the ToC holds update.EndOffset instead of update.Expected.
func (m *TableOfContentsWriter) WriteEntriesWithWatermark(ctx context.Context, tenant string, entries []TableOfContentsEntry, update WatermarkUpdate) error {
	if err := update.validate(); err != nil {
		return fmt.Errorf("ToC entries: %w", err)
	}
	return m.writeEntries(ctx, tenant, entries, &update)
}

func (m *TableOfContentsWriter) writeEntry(ctx context.Context, tenant string, entry TableOfContentsEntry, watermark *WatermarkUpdate) error {
	return m.writeEntries(ctx, tenant, []TableOfContentsEntry{entry}, watermark)
}

func (m *TableOfContentsWriter) writeEntries(ctx context.Context, tenant string, entries []TableOfContentsEntry, watermark *WatermarkUpdate) error {
	if len(entries) == 0 {
		return errors.New("no ToC entries to write")
	}

	var window time.Time
	runs := make([]IndexRunEntries, 0, len(entries))
	for i, entry := range entries {
		w, err := entry.TimeWindow()
		if err != nil {
			return err
		}
		if i > 0 && !w.Equal(window) {
			return fmt.Errorf("ToC entries %s and %s lie in different windows: %s and %s", entries[0].Path, entry.Path, window.Format(time.RFC3339), w.Format(time.RFC3339))
		}
		window = w
		runs = append(runs, IndexRunEntries{entry})
	}

	err := m.applyChange(ctx, opWriteEntry, tenant, window, tocChange{
		add:       runs,
		watermark: watermark,
	})
	if errors.Is(err, errChangeAlreadyApplied) {
		return nil
	}
	return err
}

// ReplaceIndexPointers removes the pointers whose path is in oldPaths from
// the tenant's ToC of window, and adds the entries of newRuns, in one
// conditional write.
//
// The swap applies only if the ToC holds every path in oldPaths. Otherwise it
// writes nothing, so the ToC never points to the same data twice.
//
// Each run of more than one entry gets a new run ID, and its pointers record
// the length of the run. The writer picks the ID inside the conditional write,
// so concurrent writers never share one. A run of one entry gets no run ID,
// and the call skips it if the ToC already holds its path. Paths are content
// hashes, so the same path means the same pointer.
//
// A path can be in oldPaths and in newRuns, for example when a merge writes a
// copy of one of its sources. The swap replaces the old pointer of that path
// with the pointer of its new entry. A retry after a lost response still sees
// the swap as applied.
//
// It returns true if it wrote the swap. It returns false and no error if
// oldPaths and newRuns are both empty, or if the ToC already holds the swap,
// for example after a lost response.
//
// A query filters the entries of a ToC by time. If every entry of a run has
// the same time range, the time filter keeps all entries of the run or none.
//
// It returns an error without retrying if:
//   - the arguments are not valid: exactly one of oldPaths and newRuns is
//     empty, a run is empty or too long, an entry lies outside window, the
//     entries of a run of more than one entry have different time ranges, an
//     entry of such a run has no posting key bounds, or a path of such a run
//     appears twice in newRuns,
//   - the ToC does not exist, holds another tenant, or lacks a path in
//     oldPaths,
//   - the change removes only some index objects of a run,
//   - the ToC keeps a path of a run of more than one entry.
//
// It retries other errors until its backoff ends or ctx is done.
func (m *TableOfContentsWriter) ReplaceIndexPointers(
	ctx context.Context,
	window time.Time,
	tenant string,
	oldPaths []string,
	newRuns []IndexRunEntries,
) (bool, error) {
	switch {
	case len(oldPaths) == 0 && len(newRuns) == 0:
		return false, nil
	case len(oldPaths) == 0:
		return false, errors.New("replace-index-pointers: no old entries")
	case len(newRuns) == 0:
		return false, errors.New("replace-index-pointers: no new runs")
	}

	window = window.Truncate(MetastoreWindowSize).UTC()
	if err := validateNewRuns(window, newRuns); err != nil {
		return false, err
	}

	remove := make(map[string]struct{}, len(oldPaths))
	for _, p := range oldPaths {
		remove[p] = struct{}{}
	}

	err := m.applyChange(ctx, opReplace, tenant, window, tocChange{
		remove: remove,
		add:    newRuns,
	})
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errChangeAlreadyApplied):
		return false, nil
	default:
		return false, err
	}
}

// runLength returns the number of entries of run, as the run_length column of
// its pointers records it. It returns an error if run is empty, or if its
// length does not fit in an int32.
func runLength(run IndexRunEntries) (int32, error) {
	return runLengthOf(len(run))
}

func runLengthOf(entries int) (int32, error) {
	switch {
	case entries == 0:
		return 0, errors.New("replace-index-pointers: empty new run")
	case int64(entries) > math.MaxInt32:
		return 0, fmt.Errorf("replace-index-pointers: new run of %d entries is too long", entries)
	}
	return int32(entries), nil
}

// validateNewRuns returns an error if a run of newRuns is empty or too long,
// or if an entry has no valid time range or lies in another window. For a run
// of more than one entry, it also returns an error if the entries have
// different time ranges, if an entry has no posting key bounds, or if the path
// of an entry appears twice in newRuns.
//
// A run splits its postings by posting key, and queries read only the index
// objects whose key bounds hold the columns that they need. An entry without
// bounds shows that the writer of the run did not record where it split.
//
// It does not compare newRuns with the paths that the change removes, because
// a new run can reuse one of them.
func validateNewRuns(window time.Time, newRuns []IndexRunEntries) error {
	pathCounts := make(map[string]int)
	for _, run := range newRuns {
		if _, err := runLength(run); err != nil {
			return err
		}
		for _, entry := range run[1:] {
			if !entry.StartTime.Equal(run[0].StartTime) || !entry.EndTime.Equal(run[0].EndTime) {
				return fmt.Errorf("replace-index-pointers: entry %s of a new run spans %s to %s, but entry %s spans %s to %s",
					entry.Path, entry.StartTime, entry.EndTime, run[0].Path, run[0].StartTime, run[0].EndTime)
			}
		}
		if len(run) > 1 {
			for _, entry := range run {
				if entry.PostingKeys.IsZero() {
					return fmt.Errorf("replace-index-pointers: entry %s of a new run has no posting key bounds", entry.Path)
				}
			}
		}
		for _, entry := range run {
			entryWindow, err := entry.TimeWindow()
			if err != nil {
				return err
			}
			// An entry outside the window would put a pointer in a ToC whose
			// window does not hold the entry's data.
			if !entryWindow.Equal(window) {
				return fmt.Errorf(
					"want window: %s, got ToC entry %s at %s",
					window.Format(time.RFC3339),
					entry.Path,
					entryWindow.Format(time.RFC3339),
				)
			}
			pathCounts[entry.Path]++
		}
	}
	for _, run := range newRuns {
		if len(run) == 1 {
			continue
		}
		for _, entry := range run {
			if pathCounts[entry.Path] > 1 {
				return fmt.Errorf("replace-index-pointers: path %s of a new run appears more than once", entry.Path)
			}
		}
	}
	return nil
}

// tocChange is one change to a tenant's ToC. It removes the pointers whose
// path is in remove, then adds the runs of add. It gives each run of more than
// one entry a new run ID, and fails if the ToC keeps a path of such a run. It
// adds a run of one entry only if the ToC does not hold its path.
//
// If remove is not empty, the change applies only if the ToC holds every path
// in remove. Otherwise it writes nothing. If a ToC doesn't exist yet and
// remove is not empty, the change does not create it.
//
// If watermark is set, the change also raises a watermark. It applies only if
// the ToC holds the expected watermark.
type tocChange struct {
	remove    map[string]struct{}
	add       []IndexRunEntries
	watermark *WatermarkUpdate
}

// reusedPaths returns the paths that c removes and adds again. Paths are
// content hashes, so a reused path names the same index object before and
// after the change. A merge reuses a path when it writes a copy of one of its
// source index objects.
func (c tocChange) reusedPaths() map[string]struct{} {
	reused := make(map[string]struct{})
	for _, run := range c.add {
		for _, entry := range run {
			if _, ok := c.remove[entry.Path]; ok {
				reused[entry.Path] = struct{}{}
			}
		}
	}
	return reused
}

// changeResult is the result of one attempt of applyChange, and of the whole
// call. Its values are the result label values of the ToC writer metrics, so
// renaming one changes the metric series.
type changeResult string

const (
	// changeFailed means the attempt or the call failed.
	changeFailed changeResult = "failed"
	// changeWritten means the attempt wrote the change to the ToC.
	changeWritten changeResult = "written"
	// changeAlreadyApplied means the ToC already held the change, so the
	// attempt wrote nothing. An earlier attempt of the same call may have
	// written it.
	changeAlreadyApplied changeResult = "already_applied"
	// changeSuperseded means another writer removed a path to remove first,
	// so the attempt wrote nothing.
	changeSuperseded changeResult = "superseded"
	// changeWatermarkMismatch means the watermark in the ToC differs from the
	// one the caller expected, so the attempt wrote nothing and the call does
	// not retry.
	changeWatermarkMismatch changeResult = "watermark_mismatch"
	// changeConflict means the attempt lost its conditional write to another
	// writer and wrote nothing. Only an attempt has this result.
	changeConflict changeResult = "conflict"
	// changeCancelled means ctx was canceled before the call finished. Only a
	// call has this result.
	changeCancelled changeResult = "cancelled"
)

// applyChange applies change to the tenant's ToC of window with a
// conditional write. It retries a failed write with the backoff config of the
// writer. It returns an error without retrying if the ToC holds a section of
// another tenant, or if the bucket does not support conditional writes. op
// labels the metrics and logs.
//
// It returns nil if it wrote the change. It returns errChangeAlreadyApplied
// or errChangeSuperseded if the ToC needed no write from this call.
func (m *TableOfContentsWriter) applyChange(ctx context.Context, op tocOp, tenant string, window time.Time, change tocChange) error {
	result := changeFailed
	start := time.Now()
	defer func() {
		m.metrics.writeSeconds.WithLabelValues(string(op), string(result)).Observe(time.Since(start).Seconds())
	}()

	tocPath := TableOfContentsPath(tenant, window)
	builder, err := indexobj.NewBuilder(tenant, m.builderCfg, nil, m.builderMetrics, nil, dataobj.Uncompacted)
	if err != nil {
		return err
	}

	var attempts int
	b := backoff.New(ctx, m.backoffCfg)
	for b.Ongoing() {
		attempts++
		attemptStart := time.Now()

		err = bucket.GetAndReplace(ctx, m.bucket, tocPath, func(existing io.ReadCloser) (io.ReadCloser, error) {
			if existing != nil {
				defer existing.Close()
			}
			return m.rebuildToc(ctx, builder, existing, change)
		})

		switch {
		case err == nil:
			result = changeWritten
			level.Info(m.logger).Log("msg", "toc updated", "op", op, "tocPath", tocPath)
			m.reportAttempt(op, result, attemptStart)
			return nil

		case errors.Is(err, errChangeAlreadyApplied):
			result = changeAlreadyApplied
			level.Info(m.logger).Log("msg", "toc update skipped: toc already holds the change", "op", op, "tocPath", tocPath)
			m.reportAttempt(op, result, attemptStart)
			return err

		case errors.Is(err, errChangeSuperseded):
			result = changeSuperseded
			level.Info(m.logger).Log("msg", "toc update skipped: toc is missing paths to remove", "op", op, "tocPath", tocPath, "err", err)
			m.reportAttempt(op, result, attemptStart)
			return err

		case errors.Is(err, ErrWatermarkMismatch):
			result = changeWatermarkMismatch
			level.Warn(m.logger).Log("msg", "toc update skipped: toc watermark differs from the expected value", "op", op, "tocPath", tocPath, "err", err)
			m.reportAttempt(op, result, attemptStart)
			return err

		case errors.Is(err, errUnrecoverable), errors.Is(err, bucket.ErrConditionalWriteUnsupported):
			result = changeFailed
			level.Error(m.logger).Log("msg", "toc update attempt failed unrecoverably", "op", op, "tocPath", tocPath, "attempt", attempts, "err", err)
			m.reportAttempt(op, result, attemptStart)
			return err

		case bucket.IsConditionalWriteConflict(err):
			result = changeConflict
			level.Debug(m.logger).Log("msg", "toc update attempt lost a conditional write", "op", op, "tocPath", tocPath, "attempt", attempts)
			m.reportAttempt(op, result, attemptStart)
			b.Wait()
			continue

		default:
			result = changeFailed
			level.Warn(m.logger).Log("msg", "toc update attempt failed, retrying", "op", op, "tocPath", tocPath, "attempt", attempts, "err", err)
			m.reportAttempt(op, result, attemptStart)
			b.Wait()
			continue
		}
	}

	if errors.Is(b.Err(), context.Canceled) {
		result = changeCancelled
		level.Info(m.logger).Log("msg", "toc update cancelled", "op", op, "tocPath", tocPath, "attempt", attempts, "err", b.Err())
		return b.Err()
	}

	result = changeFailed
	finalErr := fmt.Errorf("gave up after all retries: %w", errors.Join(err, b.Err()))
	level.Error(m.logger).Log("msg", "toc update failed, gave up", "op", op, "tocPath", tocPath, "attempts", attempts, "err", finalErr)
	return finalErr
}

func (m *TableOfContentsWriter) reportAttempt(op tocOp, result changeResult, since time.Time) {
	m.metrics.writeAttemptSeconds.WithLabelValues(string(op), string(result)).Observe(time.Since(since).Seconds())
}

// rebuildToc returns the ToC that results from applying change to existing,
// which is nil or empty if the ToC does not exist yet. The caller owns the
// returned reader and must close it.
//
// rebuildToc keeps the watermarks of existing, except the one that change
// raises.
func (m *TableOfContentsWriter) rebuildToc(ctx context.Context, builder *indexobj.Builder, existing io.Reader, change tocChange) (io.ReadCloser, error) {
	builder.Reset()

	var buf bytes.Buffer
	if existing != nil {
		if _, err := buf.ReadFrom(existing); err != nil {
			return nil, fmt.Errorf("reading existing ToC: %w", err)
		}
	}

	var (
		// kept maps the path of each kept pointer to its run ID.
		kept = make(map[string]indexpointers.RunID)
		// removed holds the paths of the removed pointers, except the reused
		// paths.
		removed = make(map[string]struct{}, len(change.remove))
		// reused holds the paths that change removes and adds again, and
		// reusedPresent maps each reused path in existing to the run ID of
		// its first pointer.
		//
		// The other old paths show whether an earlier attempt applied the
		// change. A reused path does not show it, because the ToC holds that
		// path before and after the change. If every old path is reused, only
		// the run structure shows it.
		reused        = change.reusedPaths()
		reusedPresent = make(map[string]indexpointers.RunID, len(reused))
		// current is the watermark in existing that change.watermark raises.
		current *int64

		// runs counts the pointers of each run in existing, and the pointers
		// of each run that change removes.
		runs = make(map[indexpointers.RunID]struct{ total, removed int })
		// maxRunID is the largest run ID in existing, removed pointers
		// included. So no run ID in the new ToC also names a removed run.
		maxRunID indexpointers.RunID
	)
	if buf.Len() > 0 {
		tocObject, err := decodeTableOfContents(buf.Bytes())
		if err != nil {
			return nil, fmt.Errorf("parsing existing ToC: %w", err)
		}
		if err := checkTenant(tocObject, builder.Tenant()); err != nil {
			return nil, err
		}
		// A larger revision makes the bytes of the new ToC differ from every
		// earlier ToC, even if the change restores earlier entries. Object
		// storage then gives the new ToC a new version, so a writer that read an
		// earlier ToC cannot overwrite this one.
		builder.SetRevision(tocObject.Revision() + 1)

		err = forEachTocPointer(ctx, tocObject, func(pointer indexpointers.IndexPointer) error {
			_, remove := change.remove[pointer.Path]
			maxRunID = max(maxRunID, pointer.RunID)
			if pointer.RunID != 0 {
				run := runs[pointer.RunID]
				run.total++
				if remove {
					run.removed++
				}
				runs[pointer.RunID] = run
			}
			if remove {
				if _, ok := reused[pointer.Path]; ok {
					if _, seen := reusedPresent[pointer.Path]; !seen {
						reusedPresent[pointer.Path] = pointer.RunID
					}
				} else {
					removed[pointer.Path] = struct{}{}
				}
				return nil
			}
			// Keep one pointer for each path. The ToC can hold repeated paths
			// from before, and they stay until the next change that writes.
			if _, ok := kept[pointer.Path]; ok {
				return nil
			}
			kept[pointer.Path] = pointer.RunID
			if err := builder.AppendIndexPointer(pointer); err != nil {
				return fmt.Errorf("appending existing index pointer: %w", err)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}

		for res := range watermarks.Iter(ctx, tocObject) {
			wm, err := res.Value()
			if err != nil {
				return nil, fmt.Errorf("reading watermarks: %w", err)
			}
			if err := builder.AppendWatermark(wm.Topic, wm.Partition, wm.Watermark); err != nil {
				return nil, fmt.Errorf("%w: appending existing watermark of topic %q partition %d: %w", errUnrecoverable, wm.Topic, wm.Partition, err)
			}
			if u := change.watermark; u != nil && wm.Topic == u.Topic && wm.Partition == u.Partition {
				value := wm.Watermark
				current = &value
			}
		}
	}

	// holdsRunOfOne reports whether existing holds the run of one entry at
	// path, so the change has nothing to write for it.
	//
	// A run of one entry adds no pointer for a path that the ToC keeps, so a
	// kept pointer holds it in any run. The change writes a reused path as a
	// pointer with no run ID, so a reused pointer holds it only without a run
	// ID. A reused pointer with a run ID means that the change did not apply
	// yet, for example when it splits a run into runs of one entry.
	holdsRunOfOne := func(path string) bool {
		if _, ok := kept[path]; ok {
			return true
		}
		runID, ok := reusedPresent[path]
		return ok && runID == 0
	}
	// existingRunID returns the run ID of the kept or reused pointer of path.
	// It returns false if existing holds no such pointer.
	existingRunID := func(path string) (indexpointers.RunID, bool) {
		if runID, ok := kept[path]; ok {
			return runID, true
		}
		runID, ok := reusedPresent[path]
		return runID, ok
	}
	// holdsRunOfSeveral reports whether existing holds run, a run of several
	// entries, as one whole run: every path is kept or reused, all have one
	// run ID, and that run has no other pointers. So a retry after a lost
	// response sees the change as applied, but the same paths in another run
	// structure do not count.
	holdsRunOfSeveral := func(run IndexRunEntries) bool {
		var runID indexpointers.RunID
		for i, entry := range run {
			entryRunID, ok := existingRunID(entry.Path)
			if !ok || (i > 0 && entryRunID != runID) {
				return false
			}
			runID = entryRunID
		}
		return runID != 0 && runs[runID].total == len(run)
	}
	holdsEveryEntry := true
	for _, run := range change.add {
		var held bool
		switch len(run) {
		case 0:
			held = true
		case 1:
			held = holdsRunOfOne(run[0].Path)
		default:
			held = holdsRunOfSeveral(run)
		}
		if !held {
			holdsEveryEntry = false
		}
	}

	// The change applies only if existing holds every old path, reused paths
	// included. A missing path means that another writer removed its pointer
	// first.
	missingOld := len(change.remove) - len(reused) - len(removed)
	missingReused := len(reused) - len(reusedPresent)
	if missingOld > 0 || missingReused > 0 {
		// Write nothing. An earlier attempt may have written the change and
		// lost the response.
		if len(removed) == 0 && holdsEveryEntry {
			return nil, errChangeAlreadyApplied
		}

		return nil, fmt.Errorf("%w: %d of %d", errChangeSuperseded, missingOld+missingReused, len(change.remove))
	}

	if len(removed) == 0 && holdsEveryEntry && change.watermark == nil {
		return nil, errChangeAlreadyApplied
	}

	for runID, run := range runs {
		if run.removed > 0 && run.removed < run.total {
			return nil, fmt.Errorf("%w: run %d: %d of %d index objects", errPartialRun, runID, run.removed, run.total)
		}
	}

	if change.watermark != nil {
		if err := checkWatermarkUpdateAllowed(*change.watermark, current, holdsEveryEntry); err != nil {
			return nil, err
		}
	}

	nextRunID := maxRunID + 1
	for _, run := range change.add {
		var (
			runID  indexpointers.RunID
			length int32
		)
		if len(run) > 1 {
			var err error
			if length, err = runLength(run); err != nil {
				return nil, err
			}
			runID = nextRunID
			nextRunID++
		}
		for _, entry := range run {
			if _, ok := kept[entry.Path]; ok {
				if runID != 0 {
					return nil, fmt.Errorf("%w: %s", errRunPathInToC, entry.Path)
				}
				continue
			}
			kept[entry.Path] = runID
			if err := builder.AppendIndexPointer(indexpointers.IndexPointer{
				Path:         entry.Path,
				StartTs:      entry.StartTime,
				EndTs:        entry.EndTime,
				RunID:        runID,
				RunLength:    length,
				PostingKeys:  entry.PostingKeys,
				ShardBuckets: entry.ShardBuckets,
			}); err != nil {
				return nil, fmt.Errorf("appending index pointer: %w", err)
			}
		}
	}

	if u := change.watermark; u != nil {
		if err := builder.AppendWatermark(u.Topic, u.Partition, u.EndOffset); err != nil {
			return nil, fmt.Errorf("%w: appending watermark: %w", errUnrecoverable, err)
		}
	}
	return flushToc(ctx, builder)
}

// checkWatermarkUpdateAllowed returns nil if the change may raise the
// watermark, given the current watermark in the ToC. It returns
// errChangeAlreadyApplied if the ToC holds the entry and a watermark at or
// above update.EndOffset, and an error that wraps ErrWatermarkMismatch if the
// current watermark differs from update.Expected.
func checkWatermarkUpdateAllowed(update WatermarkUpdate, current *int64, holdsEveryEntry bool) error {
	if holdsEveryEntry && current != nil && *current >= update.EndOffset {
		return errChangeAlreadyApplied
	}

	bothAbsent := current == nil && update.Expected == nil
	bothEqual := current != nil && update.Expected != nil && *current == *update.Expected
	if !bothAbsent && !bothEqual {
		return fmt.Errorf("%w: topic %q partition %d: expected %s, ToC holds %s",
			ErrWatermarkMismatch, update.Topic, update.Partition, formatWatermark(update.Expected), formatWatermark(current))
	}
	return nil
}

func formatWatermark(w *int64) string {
	if w == nil {
		return "none"
	}
	return strconv.FormatInt(*w, 10)
}

// forEachTocPointer calls fn for every pointer of every index pointers
// section of tocObject. It stops at the first error.
func forEachTocPointer(ctx context.Context, tocObject *dataobj.Object, fn func(indexpointers.IndexPointer) error) (err error) {
	var reader indexpointers.RowReader
	defer util.CloseAndHandleError(&reader, &err)

	buf := make([]indexpointers.IndexPointer, 256)
	for _, section := range tocObject.Sections().Filter(indexpointers.CheckSection) {
		sec, err := indexpointers.Open(ctx, section)
		if err != nil {
			return fmt.Errorf("opening section: %w", err)
		}
		reader.Reset(sec)
		if err := reader.Open(ctx); err != nil {
			return fmt.Errorf("opening index pointers reader: %w", err)
		}
		for {
			n, err := reader.Read(ctx, buf)
			if err != nil && !errors.Is(err, io.EOF) {
				return fmt.Errorf("reading index pointers: %w", err)
			}
			for _, pointer := range buf[:n] {
				if err := fn(pointer); err != nil {
					return err
				}
			}
			if errors.Is(err, io.EOF) {
				break
			}
		}
	}
	return nil
}

// flushToc flushes builder. On success the caller owns the returned reader
// and must close it. If an error is returned the reader is nil.
func flushToc(ctx context.Context, builder *indexobj.Builder) (io.ReadCloser, error) {
	obj, closer, err := builder.Flush()
	if err != nil {
		return nil, fmt.Errorf("flushing metastore builder: %w", err)
	}

	reader, err := obj.Reader(ctx)
	if err != nil {
		return nil, errors.Join(err, closer.Close())
	}

	// The body reports its size, because bucket.GetAndReplace requires it.
	return objstore.ObjectSizerReadCloser{
		ReadCloser: &wrappedReadCloser{
			rc: reader,
			OnClose: func() error {
				// We must close our object reader before closing the object
				// itself.
				return errors.Join(reader.Close(), closer.Close())
			},
		},
		Size: func() (int64, error) { return obj.Size(), nil },
	}, nil
}

// wrappedReadCloser calls OnClose on Close if OnClose is set, and closes rc
// otherwise.
type wrappedReadCloser struct {
	rc      io.ReadCloser
	OnClose func() error
}

func (w *wrappedReadCloser) Read(p []byte) (int, error) {
	return w.rc.Read(p)
}

func (w *wrappedReadCloser) Close() error {
	if w.OnClose != nil {
		return w.OnClose()
	}
	return w.rc.Close()
}
