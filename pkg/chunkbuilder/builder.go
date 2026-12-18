package chunkbuilder

import (
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	dslog "github.com/grafana/dskit/log"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/ingester"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util/constants"

	"github.com/grafana/loki/pkg/push"
)

// The rate of logs of failures that repeat for every entry or record, such as
// a topic in another format. The metrics count them all.
const (
	failureLogsPerSecond = 1
	failureLogsBurst     = 5
)

// An enqueueFunc queues a flush of the finalized chunks of the stream with fp,
// whose oldest finalized chunk starts at from.
type enqueueFunc func(tenant string, fp model.Fingerprint, from model.Time)

// A builder groups the entries of a partition into one open chunk per stream.
// It finalizes a chunk when an entry does not fit, would make it span more than
// the max chunk age or belongs to another schema period, and when the sweep
// finds it idle. It queues finalized chunks for the flush workers. It is safe
// for concurrent use, with the locks of the ingester's instance and stream:
// tenantsMtx, then a tenant's consistencyMtx, then a stream's chunkMtx, then
// retiredMtx.
//
// It is a slimmed-down version of the ingester's instance and stream: no
// limits, no tailers and no reads.
type builder struct {
	cfg       Config
	schemaCfg config.SchemaConfig

	tenantsMtx sync.RWMutex
	tenants    map[string]*tenant

	// enqueue queues the flush of a stream. The service sets it to the
	// flusher's.
	enqueue enqueueFunc
	// shipped returns the newest generation of the TSDB head that shipped.
	// The service sets it to the indexer's. Until then every head counts as
	// shipped, as when nothing indexes.
	shipped func() uint64
	// consumed returns the next offset that the consumers push, so the sweep
	// keeps a restored stream until they passed the records it holds. The
	// service sets it. Until then, or if it is nil, nothing holds a stream.
	consumed func() int64

	// retired holds the position after the last entry of every stream that
	// was removed once all of its chunks were durable, by stream key, until
	// the low watermark passes it. A restart at W skips the stream's records
	// with it.
	retiredMtx sync.Mutex
	retired    map[uint64]position
	// skips holds the durable positions that the start resumed with, until
	// the low watermark passes them, or nil.
	skips atomic.Pointer[skipMap]
	// blockStores gives each chunk a store that keeps its cut blocks off the
	// heap until it is flushed, or is nil. Every chunk that leaves the
	// builder releases its blocks and closes its store.
	blockStores blockStores

	metrics *metrics
	logger  log.Logger
	// failureLogger logs append failures at a limited rate.
	failureLogger log.Logger
}

// A tenant holds the streams of one tenant.
type tenant struct {
	id string

	// consistencyMtx guards streams, and so the mapper, which reads them. It
	// is read-locked to look a stream up and write-locked to create or remove
	// one, as the ingester's streamsMap.
	consistencyMtx sync.RWMutex
	streams        map[model.Fingerprint]*stream
	// mapper resolves fingerprint collisions among the streams in memory, as
	// the ingester's. Nothing keeps the labels of removed streams, so memory
	// follows the streams of the replays in progress, not every stream that a
	// partition ever had.
	mapper *ingester.FpMapper
}

// A stream holds the chunks of one stream and the state that decides what the
// next entry does.
type stream struct {
	fp     model.Fingerprint
	labels labels.Labels
	// key names the stream in the positions, across processes.
	key uint64
	// metric is the stream labels plus the metric name of chunks.
	metric   labels.Labels
	backfill bool
	tenant   *tenant

	// chunkMtx guards the fields below. Pushes hold it for a whole record, as
	// the ingester's chunkMtx.
	chunkMtx sync.Mutex
	// chunks holds the finalized chunks that wait to be flushed, oldest first,
	// then at most one open chunk.
	chunks []*chunkDesc
	// pending holds the flushed chunks whose TSDB head has not shipped yet,
	// oldest first. They are older than every chunk in chunks.
	pending []pendingRef
	// next is the position after the last entry of the stream that the
	// builder saw, stored or not.
	next position
	// held is the position before which a stream that a start restored from
	// a checkpoint holds its entries already, so pushes skip them, or the
	// zero position.
	held position
	// last is the last entry appended to the stream, to skip an equal entry.
	last lastEntry
	// highest is the newest timestamp of the stream's entries.
	highest time.Time
	// notOwned reports that the partition ring routes the stream to another
	// partition, so the sweep finalizes its open chunk, as ingesters flush
	// the streams they do not own. A new stream is owned until the next
	// check, as in ingesters.
	notOwned bool
}

// head returns the open chunk of s, or nil.
func (s *stream) head() *chunkDesc {
	if n := len(s.chunks); n > 0 && !s.chunks[n-1].closed {
		return s.chunks[n-1]
	}
	return nil
}

// oldestFrom returns the start of the oldest chunk of s, which has one.
func (s *stream) oldestFrom() model.Time {
	return model.TimeFromUnixNano(s.chunks[0].from.UnixNano())
}

// hasUnflushed reports whether s has a finalized chunk that is not flushed.
func (s *stream) hasUnflushed() bool {
	return len(s.chunks) > 0 && s.chunks[0].closed
}

// lastEntry is a copy of an entry: its line and structured metadata are in
// buf, which set reuses, since the entries that it copies may point into the
// records that they were decoded from (see viewDecoder), which the stream
// must not keep alive.
type lastEntry struct {
	ts       time.Time
	line     string
	metadata push.LabelsAdapter
	buf      []byte
}

// lastEntryShrink is the size of a lastEntry's buffer above which set gives it
// a smaller one for an entry that takes less than a quarter of it, so a stream
// does not keep the buffer of a large line it saw once.
const lastEntryShrink = 4 << 10

func (l *lastEntry) equal(e *logproto.Entry) bool {
	if !e.Timestamp.Equal(l.ts) || e.Line != l.line || len(e.StructuredMetadata) != len(l.metadata) {
		return false
	}
	for i := range l.metadata {
		if e.StructuredMetadata[i] != l.metadata[i] {
			return false
		}
	}
	return true
}

// set makes l a copy of e. The strings of the previous copy are written over,
// so nothing may keep them.
func (l *lastEntry) set(e *logproto.Entry) {
	n := len(e.Line)
	for _, m := range e.StructuredMetadata {
		n += len(m.Name) + len(m.Value)
	}
	if cap(l.buf) < n || (cap(l.buf) > lastEntryShrink && cap(l.buf) > 4*n) {
		l.buf = make([]byte, 0, n)
	}
	// buf has room for all of e, so the appends never move it, and the views
	// stay valid.
	buf := append(l.buf[:0], e.Line...)
	l.line = viewOf(buf)
	l.metadata = l.metadata[:0]
	for _, m := range e.StructuredMetadata {
		start := len(buf)
		buf = append(buf, m.Name...)
		name := viewOf(buf[start:])
		start = len(buf)
		buf = append(buf, m.Value...)
		l.metadata = append(l.metadata, push.LabelAdapter{Name: name, Value: viewOf(buf[start:])})
	}
	l.ts, l.buf = e.Timestamp, buf
}

func newBuilder(cfg Config, schemaCfg config.SchemaConfig, metrics *metrics, logger log.Logger) *builder {
	return &builder{
		cfg:           cfg,
		schemaCfg:     schemaCfg,
		tenants:       map[string]*tenant{},
		enqueue:       func(string, model.Fingerprint, model.Time) {},
		shipped:       func() uint64 { return math.MaxUint64 },
		retired:       map[uint64]position{},
		metrics:       metrics,
		logger:        logger,
		failureLogger: dslog.NewRateLimitedLogger(logger, failureLogsPerSecond, failureLogsBurst, nil),
	}
}

// push appends the entries of a decoded stream of tenantID. offset and
// recordTime are the offset and the Kafka timestamp of the record, and now the
// time it is applied. buf is the hash buffer of the caller. It must be called
// before the record's decoder decodes again, since the decoder reuses its
// entries.
func (b *builder) push(tenantID string, entries []push.Entry, ls labels.Labels, offset int64, recordTime, now time.Time, buf *[]byte) {
	b.pushFrom(tenantID, entries, 0, ls, offset, recordTime, now, buf)
}

// pushFrom is push for the entries from index from on: a start skips the
// entries before it, which are durable. The positions of the entries are
// still their indexes among all of the record's entries.
func (b *builder) pushFrom(tenantID string, entries []push.Entry, from int, ls labels.Labels, offset int64, recordTime, now time.Time, buf *[]byte) {
	t := b.tenant(tenantID)
	var s *stream
	skipped := 0
	defer func() {
		if s != nil {
			// A restored stream may see a record again that it holds.
			if end := recordEnd(offset, len(entries)); s.next.before(end) {
				s.next = end
			}
			s.chunkMtx.Unlock()
		}
		if skipped > 0 {
			b.metrics.replaySkippedEntries.Add(float64(skipped))
		}
	}()
	for i := from; i < len(entries); i++ {
		e := &entries[i]
		period, err := b.schemaCfg.SchemaForTime(model.TimeFromUnixNano(e.Timestamp.UnixNano()))
		if err != nil {
			// The entry is older than the first schema period, so no store can
			// hold it.
			b.metrics.discardedEntries.WithLabelValues(discardBeforeFirstPeriod).Inc()
			continue
		}
		if s == nil {
			s = b.lockStream(t, ls, buf)
		}
		if pos := (position{offset: offset, index: i}); pos.before(s.held) {
			skipped++
			continue
		}
		// Skip an entry equal to the one before it, as ingesters do.
		if s.last.equal(e) {
			b.metrics.discardedEntries.WithLabelValues(discardDuplicate).Inc()
			continue
		}
		// Ingesters reject an entry this far behind. The chunk-builder enforces
		// no limits, so it keeps the entry and counts it.
		late := !s.highest.IsZero() && e.Timestamp.Before(s.highest.Add(-b.cfg.MaxChunkAge/2))
		if b.append(s, period, e, position{offset: offset, index: i}, recordTime, now) && late {
			b.metrics.lateEntries.Inc()
		}
	}
}

// append appends e, at pos, to the open chunk of s, which must be locked. It
// first finalizes the chunk if e belongs to another schema period, would make
// the chunk span more than the max chunk age, or does not fit. It returns false
// if e was not stored: the chunk already held an equal entry, or the append
// failed.
func (b *builder) append(s *stream, period config.PeriodConfig, e *logproto.Entry, pos position, recordTime, now time.Time) bool {
	c := s.head()
	if c != nil {
		reason := ""
		switch {
		case c.period != period.From:
			reason = finalizeSchemaPeriod
		case c.spanWith(e.Timestamp) > b.cfg.MaxChunkAge:
			reason = finalizeMaxAge
		case !c.mc.SpaceFor(e):
			reason = finalizeFull
		}
		if reason != "" {
			b.finalize(s, c, reason)
			c = nil
		}
	}
	created := c == nil
	if created {
		var err error
		if c, err = newChunkDesc(period, b.cfg, b.blockStores, s.key); err != nil {
			b.appendFailed(s, e, err)
			return false
		}
		c.start, c.startRecord = pos, recordTime
	}

	if b.cfg.ZeroCopyDecoding && !c.mc.HeadInStore() {
		// A head on the heap keeps the line, which may point into the record
		// that it was decoded from, so it gets a copy (see viewDecoder). A
		// head in a store copies the line itself.
		copied := *e
		copied.Line = strings.Clone(e.Line)
		e = &copied
	}
	// Append drops the structured metadata of chunks before V4, so check first.
	dropsMetadata := c.format < chunkenc.ChunkFormatV4 && len(e.StructuredMetadata) > 0
	entries, bytes := c.entries, c.bytes
	dup, err := c.append(e, recordTime)
	if err != nil {
		// A new chunk joins the stream only with an entry, so the sweep never
		// finalizes an empty chunk.
		if created {
			c.release()
		}
		b.appendFailed(s, e, err)
		return false
	}
	if dup {
		b.metrics.discardedEntries.WithLabelValues(discardDuplicate).Inc()
		return false
	}
	if created {
		s.chunks = append(s.chunks, c)
		b.metrics.openChunks.Inc()
	}
	if dropsMetadata {
		b.metrics.structuredMetadataDropped.Inc()
	}
	b.metrics.openEntries.Add(float64(c.entries - entries))
	b.metrics.openBytes.Add(float64(c.bytes - bytes))
	c.lastUpdated = now

	s.last.set(e)
	if e.Timestamp.After(s.highest) {
		s.highest = e.Timestamp
	}
	return true
}

// appendFailed logs and counts an entry that failed to append. The entry is
// skipped, as ingesters skip a push that fails.
func (b *builder) appendFailed(s *stream, e *logproto.Entry, err error) {
	b.metrics.appendFailures.Inc()
	level.Warn(b.failureLogger).Log("msg", "skipping an entry that failed to append", "tenant", s.tenant.id, "stream", s.labels.String(), "timestamp", e.Timestamp, "err", err)
}

// finalize closes c, the open chunk of s, which must be locked, and queues the
// flush of s. No append touches c again.
func (b *builder) finalize(s *stream, c *chunkDesc, reason string) {
	b.closeChunk(c, reason)
	b.enqueue(s.tenant.id, s.fp, s.oldestFrom())
}

// closeChunk closes c, the open chunk of a locked stream, without queueing the
// flush of the stream. No append touches c again.
func (b *builder) closeChunk(c *chunkDesc, reason string) {
	c.closed = true
	c.reason = reason
	b.metrics.openChunks.Dec()
	b.metrics.openEntries.Sub(float64(c.entries))
	b.metrics.openBytes.Sub(float64(c.bytes))
	b.metrics.unflushedChunks.Inc()
	b.metrics.unflushedBytes.Add(float64(c.bytes))
	b.metrics.chunksFinalized.WithLabelValues(reason).Inc()
}

// sweep finalizes the open chunks that had no append for the chunk idle period
// at now, and those of the streams that the partition ring routes to another
// partition. It queues the flush of the streams that still hold finalized
// chunks, and removes the streams without chunks whose TSDB heads shipped, as
// the ingester's sweepUsers removes the streams without chunks.
func (b *builder) sweep(now time.Time) {
	shipped := b.shipped()
	for _, t := range b.tenantList() {
		for _, s := range t.streamList() {
			s.chunkMtx.Lock()
			c := s.head()
			switch {
			case c != nil && now.Sub(c.lastUpdated) > b.cfg.ChunkIdlePeriod:
				// Idleness comes first, as in ingesters.
				b.finalize(s, c, finalizeIdle)
			case c != nil && s.notOwned:
				b.finalize(s, c, finalizeNotOwned)
			case s.hasUnflushed():
				// A flush that failed after all its retries left its chunks
				// here.
				b.enqueue(t.id, s.fp, s.oldestFrom())
			}
			// A stream whose chunks are not all durable stays, since it holds
			// back the low watermark.
			_, _, pin := s.durable(shipped)
			s.chunkMtx.Unlock()
			if pin == "" {
				b.removeIfDurable(t, s, shipped)
			}
		}
	}
}

// finalizeAll finalizes every open chunk as forced, and calls enqueue for
// every stream with finalized chunks, as the ingester's sweep for a flush on
// shutdown. It queues no other flush, so a prepared stop, whose enqueue is
// immediate, queues only immediate flushes, as that sweep does: a worker could
// take a normal flush before enqueue makes it immediate, and drop it if the
// store fails. It must be called after the consumer and the sweep stopped.
func (b *builder) finalizeAll(enqueue enqueueFunc) {
	for _, t := range b.tenantList() {
		for _, s := range t.streamList() {
			s.chunkMtx.Lock()
			if c := s.head(); c != nil {
				b.closeChunk(c, finalizeForced)
			}
			if s.hasUnflushed() {
				enqueue(t.id, s.fp, s.oldestFrom())
			}
			s.chunkMtx.Unlock()
		}
	}
}

// unflushed returns the finalized chunks of s that are not flushed.
func (b *builder) unflushed(s *stream) []*chunkDesc {
	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	var out []*chunkDesc
	for _, c := range s.chunks {
		if c.closed && !c.flushed {
			out = append(out, c)
		}
	}
	return out
}

// flushed drops c, a finalized chunk of s, once it is uploaded and its ref is
// in the TSDB head of generation gen. Nothing reads chunks, so a flushed chunk
// is dropped at once, and a pending ref keeps its position until the head
// ships.
func (b *builder) flushed(s *stream, c *chunkDesc, gen uint64) {
	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	c.flushed = true
	if i := slices.Index(s.chunks, c); i >= 0 {
		// Delete zeroes the slot it vacates, so the backing array of the slice
		// does not keep a flushed chunk in memory.
		s.chunks = slices.Delete(s.chunks, i, i+1)
		s.pending = append(s.pending, pendingRef{start: c.start, startRecord: c.startRecord, gen: gen, meta: c.meta})
	}
	// Nothing reads the chunk again, so its blocks are released and its file
	// removed. Forgetting it, and its encoded form, whose facade wraps it,
	// makes a later read fail plainly instead of reading released blocks.
	c.release()
	c.mc, c.encoded = nil, nil
	b.metrics.unflushedChunks.Dec()
	b.metrics.unflushedBytes.Sub(float64(c.bytes))
}

// discard drops every open and unflushed chunk. Nothing commits the consumed
// offsets yet, so the next start consumes their entries again. It must be
// called after the consumer, the sweep and the flush workers stopped.
func (b *builder) discard() (open, unflushed int) {
	b.tenantsMtx.Lock()
	defer b.tenantsMtx.Unlock()
	for _, t := range b.tenants {
		for _, s := range t.streams {
			for _, c := range s.chunks {
				if c.closed {
					unflushed++
				} else {
					open++
				}
				c.release()
			}
		}
	}
	b.tenants = map[string]*tenant{}
	b.retiredMtx.Lock()
	b.retired = map[uint64]position{}
	b.retiredMtx.Unlock()
	b.metrics.retiredStreams.Set(0)
	b.metrics.openChunks.Set(0)
	b.metrics.openEntries.Set(0)
	b.metrics.openBytes.Set(0)
	b.metrics.unflushedChunks.Set(0)
	b.metrics.unflushedBytes.Set(0)
	b.metrics.notOwnedStreams.Set(0)
	return open, unflushed
}

// tenant returns the tenant with id, and creates it if needed. Tenants are
// never removed, as ingester instances.
func (b *builder) tenant(id string) *tenant {
	b.tenantsMtx.RLock()
	t, ok := b.tenants[id]
	b.tenantsMtx.RUnlock()
	if ok {
		return t
	}

	b.tenantsMtx.Lock()
	defer b.tenantsMtx.Unlock()
	if t, ok := b.tenants[id]; ok {
		return t
	}
	t = &tenant{
		id:      id,
		streams: map[model.Fingerprint]*stream{},
	}
	t.mapper = ingester.NewFPMapper(t.labelsForFP)
	b.tenants[id] = t
	return t
}

// tenantList returns the tenants.
func (b *builder) tenantList() []*tenant {
	b.tenantsMtx.RLock()
	defer b.tenantsMtx.RUnlock()
	out := make([]*tenant, 0, len(b.tenants))
	for _, t := range b.tenants {
		out = append(out, t)
	}
	return out
}

// streamFor returns the stream of tenantID with fp, or nil.
func (b *builder) streamFor(tenantID string, fp model.Fingerprint) *stream {
	b.tenantsMtx.RLock()
	t, ok := b.tenants[tenantID]
	b.tenantsMtx.RUnlock()
	if !ok {
		return nil
	}
	t.consistencyMtx.RLock()
	defer t.consistencyMtx.RUnlock()
	return t.streams[fp]
}

// streamList returns the streams of t.
func (t *tenant) streamList() []*stream {
	t.consistencyMtx.RLock()
	defer t.consistencyMtx.RUnlock()
	out := make([]*stream, 0, len(t.streams))
	for _, s := range t.streams {
		out = append(out, s)
	}
	return out
}

// removeIfDurable removes s, a stream of t, if all of its chunks are durable at
// shipped, and retires it, so a restart skips its records. A push that found s
// holds its lock, so s is checked again under both locks, which also keep an
// ownership check from flagging s while it goes.
//
// A stream that a start restored skips its entries before held, which it
// holds, while the reader reads their records again. It stays until the
// consumers passed them, even once it is all durable: a stream that comes back
// after its removal has no held, so it would append them again, into chunks
// that duplicate the restored ones.
func (b *builder) removeIfDurable(t *tenant, s *stream, shipped uint64) {
	t.consistencyMtx.Lock()
	defer t.consistencyMtx.Unlock()
	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	if _, _, pin := s.durable(shipped); pin != "" || t.streams[s.fp] != s {
		return
	}
	if s.held != (position{}) && b.consumed != nil && b.consumed() <= s.held.offset {
		return
	}
	delete(t.streams, s.fp)
	if s.notOwned {
		b.metrics.notOwnedStreams.Dec()
	}
	b.retiredMtx.Lock()
	addPosition(b.retired, s.key, s.next)
	b.retiredMtx.Unlock()
}

// updateOwnership flags the streams of t that owned reports as routed to
// another partition, as the ingester's updateOwnedStreams. It clears every
// flag first and stops at the first error, so it fails open: the streams that
// it did not reach count as owned. It holds the read lock of the tenant's
// streams for the whole check, as the ingester's.
func (b *builder) updateOwnership(t *tenant, owned func(*stream) (bool, error)) error {
	t.consistencyMtx.RLock()
	defer t.consistencyMtx.RUnlock()
	for _, s := range t.streams {
		b.setNotOwned(s, false)
	}
	for _, s := range t.streams {
		ok, err := owned(s)
		if err != nil {
			return err
		}
		b.setNotOwned(s, !ok)
	}
	return nil
}

// setNotOwned sets the flag of s, which must be in its tenant's streams, and
// the gauge of not owned streams.
func (b *builder) setNotOwned(s *stream, notOwned bool) {
	s.chunkMtx.Lock()
	defer s.chunkMtx.Unlock()
	if s.notOwned == notOwned {
		return
	}
	s.notOwned = notOwned
	if notOwned {
		b.metrics.notOwnedStreams.Inc()
	} else {
		b.metrics.notOwnedStreams.Dec()
	}
}

// labelsForFP returns the labels of the stream in memory with the
// fingerprint, or empty labels, as the ingester's getLabelsFromFingerprint.
// The mapper uses it to detect collisions, under the write lock of
// consistencyMtx, so it takes no lock.
func (t *tenant) labelsForFP(fp model.Fingerprint) labels.Labels {
	if s, ok := t.streams[fp]; ok {
		return s.labels
	}
	return labels.EmptyLabels()
}

// newStream returns an empty stream of t with labels ls, which hash to raw,
// and the fingerprint fp that the mapper gave them.
func newStream(t *tenant, fp model.Fingerprint, raw uint64, ls labels.Labels) *stream {
	metric := labels.NewBuilder(ls)
	metric.Set(nameLabel, logsValue)
	return &stream{
		fp:       fp,
		labels:   ls,
		key:      streamKey(t.id, raw),
		metric:   metric.Labels(),
		backfill: ls.Get(constants.BackfillLabel) == "true",
		tenant:   t,
	}
}

// lockStream returns the stream of ls, locked, and creates it if needed, as
// the ingester's streamsMap.LoadOrStoreNew. buf is the hash buffer of the
// caller. Streams are keyed by fingerprint rather than by the label string of
// the record, so that two spellings of the same labels never open two chunks.
func (b *builder) lockStream(t *tenant, ls labels.Labels, buf *[]byte) *stream {
	var raw uint64
	raw, *buf = ls.HashWithoutLabels(*buf)

	// The stream at the raw fingerprint with the same labels is the one the
	// mapper would return.
	t.consistencyMtx.RLock()
	if s, ok := t.streams[model.Fingerprint(raw)]; ok && labels.Equal(s.labels, ls) {
		s.chunkMtx.Lock()
		t.consistencyMtx.RUnlock()
		return s
	}
	t.consistencyMtx.RUnlock()

	t.consistencyMtx.Lock()
	defer t.consistencyMtx.Unlock()
	fp := t.mapper.MapFP(model.Fingerprint(raw), ls)
	s, ok := t.streams[fp]
	if !ok {
		s = newStream(t, fp, raw, ls)
		t.streams[fp] = s
		// The stream is back, so its own positions replace the retired one.
		b.retiredMtx.Lock()
		delete(b.retired, s.key)
		b.retiredMtx.Unlock()
	}
	s.chunkMtx.Lock()
	return s
}
