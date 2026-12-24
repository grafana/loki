package dataobjread

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
)

const (
	// planBufferSize is how many planned tasks the planner may queue ahead of the reader.
	planBufferSize = 2 * DefaultMaxConcurrency
)

// objectStream is one admitted stream's decoded identity within an object.
type objectStream struct {
	// streamLabels are the log stream's own labels as the object stored them, without anything
	// a query pipeline derives.
	streamLabels labels.Labels

	// streamHash is labels.StableHash of streamLabels, a hash guaranteed not to change over
	// time.
	streamHash uint64
}

// objectStreams is the decoded identity of the streams that one planObject call reads from a
// data object.
//
// The tasks of that call share one instance. newObjectStreams fills it and nothing writes to it
// afterwards, so the concurrent scans need no lock and the planner does not copy a label map per
// section. It does pin one label set per admitted stream while a task of that call is alive.
//
// Two index objects can list sections of one data object. planObject then runs once for each of
// them, and a stream that both list has two copies of its labels.
//
// A dropped stream keeps its ID and loses its labels, which is what bounds that cost for a
// query whose access-control policy denies most of its streams. Its ID is still needed, because
// the planner has to tell a stream a filter dropped from a stream the object does not hold: the
// first is expected, the second is a broken invariant.
type objectStreams struct {
	// admittedByID holds the streams the read returned and the filters kept, by stream ID.
	admittedByID map[int64]objectStream

	// notAdmittedByID holds the IDs of the streams the filters dropped, without their labels.
	// It is disjoint from admittedByID.
	notAdmittedByID map[int64]struct{}
}

// newObjectStreams records the decoded streams, keeping the identity of the ones admit accepts
// and only the ID of the rest. It is the only way to build an objectStreams, so a stream can
// never carry a stream hash without its labels.
func newObjectStreams(decoded map[int64]labels.Labels, admit func(labels.Labels, uint64) bool) *objectStreams {
	streams := &objectStreams{
		admittedByID:    make(map[int64]objectStream, len(decoded)),
		notAdmittedByID: make(map[int64]struct{}),
	}
	for id, streamLabels := range decoded {
		streamHash := labels.StableHash(streamLabels)
		if !admit(streamLabels, streamHash) {
			streams.notAdmittedByID[id] = struct{}{}
			continue
		}
		streams.admittedByID[id] = objectStream{
			streamLabels: streamLabels,
			streamHash:   streamHash,
		}
	}
	return streams
}

func (s *objectStreams) admits(id int64) bool {
	_, ok := s.admittedByID[id]
	return ok
}

// decoded reports whether the streams read returned the stream at all, admitted or not.
func (s *objectStreams) decoded(id int64) bool {
	if s.admits(id) {
		return true
	}
	_, ok := s.notAdmittedByID[id]
	return ok
}

// ReadTask is the plan for reading one logs section.
type ReadTask struct {
	// object is the opened object that holds the section. The tasks of one planObject call share
	// it. The garbage collector frees it once no task references it.
	object *openObject

	// sectionIdx is the section's index among the logs sections of every tenant in the object,
	// not only this tenant's, so a tenant's sections are not numbered from zero. That is the
	// numbering the metastore's section descriptors use.
	sectionIdx int

	// streamIDs are the streams to read, after filtering.
	streamIDs []int64

	// streamRowRanges are the rows of those streams in the section, sorted by row. The reader reads
	// these rows and does not read the stream-ID column. It is nil when the streams section of the
	// object has no start_row column, and the reader then matches streamIDs instead.
	streamRowRanges logs.StreamRowRanges

	// streams is shared with the other tasks of the same planObject call.
	streams *objectStreams

	columns       []logs.ColumnType
	metadataNames []string
	predicates    []logs.RowPredicate

	// needReturningLine is true when the returned rows should carry the line.
	needReturningLine bool

	start, end time.Time
}

// rowPredicates returns the predicates the reader applies: the half-open window [start, end)
// first, then the pushed-down metadata predicates and the message predicate.
//
// The window is half-open to match the chunk path, which drops a record whose timestamp is
// below start or at or above end. The engine compensates for that by adding a nanosecond to
// its own end, because its range-vector iterator treats the end as inclusive.
func (t ReadTask) rowPredicates() []logs.RowPredicate {
	predicates := make([]logs.RowPredicate, 0, 1+len(t.predicates))
	predicates = append(predicates, logs.TimeRangeRowPredicate{
		StartTime:    t.start,
		EndTime:      t.end,
		IncludeStart: true,
		IncludeEnd:   false,
	})
	return append(predicates, t.predicates...)
}

// TaskIterator streams read tasks from the planner to the reader. The planner fills it from a
// background goroutine as the metastore yields sections, and the reader consumes tasks as they
// arrive. Err returns any metastore or planning error once Next has returned false. The reader
// sees it the same way as a scan failure.
//
// Next, At and Waited are for the single consumer goroutine only. Err, setErr and Abort are
// safe for concurrent use: the reader may Abort while the planner still runs.
type TaskIterator struct {
	tasks <-chan ReadTask
	curr  ReadTask

	// waited accumulates the time each receive took. A receive that does not block still adds
	// a clock read's worth, so it is near zero rather than zero.
	waited time.Duration

	// cancel stops the background planner; done closes once that goroutine has exited.
	cancel context.CancelFunc
	done   chan struct{}

	errStoppedMu sync.Mutex
	err          error
	stopped      bool // the planner was cancelled deliberately, rather than failing
}

// newTaskIterator returns an iterator over tasks whose background planner cancel stops.
// It panics when tasks is nil, which is a programming error Next would otherwise turn into a
// deadlock.
func newTaskIterator(tasks <-chan ReadTask, cancel context.CancelFunc) *TaskIterator {
	if tasks == nil {
		panic("newTaskIterator: tasks channel must not be nil")
	}
	return &TaskIterator{
		tasks:  tasks,
		cancel: cancel,
		done:   make(chan struct{}),
	}
}

func (it *TaskIterator) Next() bool {
	// Clear the previous task first. The iterator then references no opened object while it waits
	// for the next task, or after the last one.
	it.curr = ReadTask{}

	// An error from the metastore or from planning is terminal.
	if it.Err() != nil {
		return false
	}

	start := time.Now()
	task, ok := <-it.tasks
	it.waited += time.Since(start)
	if !ok {
		return false
	}
	it.curr = task
	return true
}

func (it *TaskIterator) At() ReadTask { return it.curr }

// drain clears the current task and discards the tasks that the planner queued. It blocks until
// the planner closes the task channel, so without a prior Abort it waits for the whole plan.
//
// drain must not run at the same time as Next.
func (it *TaskIterator) drain() {
	it.curr = ReadTask{}
	for range it.tasks {
	}
}

// Waited returns how long Next blocked waiting for the planner. Call it once the iterator is
// drained.
func (it *TaskIterator) Waited() time.Duration { return it.waited }

func (it *TaskIterator) Err() error {
	it.errStoppedMu.Lock()
	defer it.errStoppedMu.Unlock()
	return it.err
}

func (it *TaskIterator) setErr(err error) {
	it.errStoppedMu.Lock()
	defer it.errStoppedMu.Unlock()
	if it.stopped && errors.Is(err, context.Canceled) {
		// Abort cancelled the planner, so this is the cancellation it was given rather than a
		// query failure. A cancellation recorded before Abort is kept: the caller's context
		// died on its own and the query did fail.
		return
	}
	if it.err == nil {
		it.err = err
	}
}

// Abort records err when non-nil, stops the background planner, and waits for it to exit. After
// Abort returns, the planner opens no more objects and sends no more tasks. Abort is idempotent
// and safe to call after a normal drain, where cancel does nothing and done is already closed.
//
// A nil err means reading finished or stopped early rather than failed, so the cancellation
// this triggers in the planner is not reported. See [TaskIterator.Err].
func (it *TaskIterator) Abort(err error) {
	// Record before stopping. setErr drops a cancellation once stopped is set, and an explicit
	// argument is the caller reporting a failure, so it has to win over that guard.
	if err != nil {
		it.setErr(err)
	}

	it.errStoppedMu.Lock()
	it.stopped = true
	it.errStoppedMu.Unlock()

	it.cancel()
	<-it.done
}
