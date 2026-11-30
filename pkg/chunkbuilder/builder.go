package chunkbuilder

import (
	"container/list"
	"fmt"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/ingester"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util/constants"

	"github.com/grafana/loki/pkg/push"
)

// A builder groups the entries of a partition into one open chunk per stream,
// and finalizes chunks by rules that depend only on the consumed data: so the
// same records always produce the same chunks. It is not safe for concurrent
// use.
//
// It is a slimmed-down version of the ingester's instance and stream: no
// limits, no tailers and no wall clock.
type builder struct {
	cfg       Config
	schemaCfg config.SchemaConfig
	tenants   map[string]*tenant

	// consumed is the total size of the record values that the partition
	// consumed. Idleness is measured with it.
	consumed uint64
	// byLastAppend holds the streams in the order of their last append, oldest
	// first, so the idle streams are at the front.
	byLastAppend *list.List

	// finalized holds the chunks finalized since the last takeFinalized.
	finalized []chunk.Chunk

	metrics *metrics
	logger  log.Logger
}

// A tenant holds the streams of one tenant.
type tenant struct {
	id      string
	streams map[model.Fingerprint]*stream
	// labelsByFP holds the labels of every stream the tenant had, by
	// fingerprint. It outlives the streams, so that the mapper keeps giving a
	// stream the same fingerprint after the stream was idle.
	//
	// TODO(chunk-builders 04): Snapshot it with the mapper, so a restart gives
	// colliding streams the same fingerprints.
	labelsByFP map[model.Fingerprint]labels.Labels
	mapper     *ingester.FpMapper
	buf        []byte
}

// A stream holds the open chunk of one stream and the state that decides
// what the next entry does.
type stream struct {
	fp model.Fingerprint
	// metric is the stream labels plus the metric name of chunks.
	metric   labels.Labels
	backfill bool

	chunk *openChunk

	// last is the last entry appended to the stream, to skip an equal entry.
	last lastEntry
	// highest is the newest timestamp of the stream's entries.
	highest time.Time

	// lastAppend is the value of builder.consumed at the last append.
	lastAppend uint64
	// elem is the stream's element in builder.byLastAppend.
	elem   *list.Element
	tenant *tenant
}

// lastEntry is a copy of an entry, since the decoder reuses its entries.
type lastEntry struct {
	ts       time.Time
	line     string
	metadata push.LabelsAdapter
}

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

func (l *lastEntry) set(e *logproto.Entry) {
	l.ts, l.line = e.Timestamp, e.Line
	l.metadata = append(l.metadata[:0], e.StructuredMetadata...)
}

func newBuilder(cfg Config, schemaCfg config.SchemaConfig, metrics *metrics, logger log.Logger) *builder {
	return &builder{
		cfg:          cfg,
		schemaCfg:    schemaCfg,
		tenants:      map[string]*tenant{},
		byLastAppend: list.New(),
		metrics:      metrics,
		logger:       logger,
	}
}

// advance accounts for a consumed record of n bytes, then finalizes the chunks
// of the streams that had no entry for the idle bytes. Call it for every
// record, including records that fail to decode, before push.
func (b *builder) advance(n uint64) error {
	b.consumed += n
	for e := b.byLastAppend.Front(); e != nil; e = b.byLastAppend.Front() {
		s := e.Value.(*stream)
		if b.consumed-s.lastAppend < uint64(b.cfg.IdleBytes) {
			return nil
		}
		if err := b.finalize(s, finalizeIdle); err != nil {
			return err
		}
		// An idle stream is dropped, as ingesters drop inactive streams. Its
		// labels stay in labelsByFP for the mapper.
		b.byLastAppend.Remove(e)
		delete(s.tenant.streams, s.fp)
	}
	return nil
}

// push appends the entries of a decoded stream of tenantID. recordTime is the
// Kafka timestamp of the record. It must be called right after the record is
// decoded, since the decoder reuses its entries.
func (b *builder) push(tenantID string, entries []push.Entry, ls labels.Labels, recordTime time.Time) error {
	t := b.tenant(tenantID)
	var s *stream
	for i := range entries {
		e := &entries[i]
		period, err := b.schemaCfg.SchemaForTime(model.TimeFromUnixNano(e.Timestamp.UnixNano()))
		if err != nil {
			// The entry is older than the first schema period, so no store can
			// hold it.
			b.metrics.discardedEntries.WithLabelValues(discardBeforeFirstPeriod).Inc()
			continue
		}
		if s == nil {
			s = b.stream(t, ls)
		}
		// Skip an entry equal to the one before it, as ingesters do.
		if s.last.equal(e) {
			b.metrics.discardedEntries.WithLabelValues(discardDuplicate).Inc()
			continue
		}
		// Ingesters reject an entry this far behind. The chunk-builder enforces
		// no limits, so it keeps the entry and counts it.
		late := !s.highest.IsZero() && e.Timestamp.Before(s.highest.Add(-b.cfg.MaxChunkAge/2))
		stored, err := b.append(s, period, e, recordTime)
		if err != nil {
			return err
		}
		if stored && late {
			b.metrics.lateEntries.Inc()
		}
	}
	return nil
}

// append appends e to the open chunk of s. It first finalizes the chunk if e
// belongs to another schema period, would make the chunk span more than the
// max chunk age, or does not fit. It returns false if the chunk already held
// an equal entry, so e is discarded.
func (b *builder) append(s *stream, period config.PeriodConfig, e *logproto.Entry, recordTime time.Time) (stored bool, err error) {
	if c := s.chunk; c != nil {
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
			if err := b.finalize(s, reason); err != nil {
				return false, err
			}
		}
	}
	if s.chunk == nil {
		c, err := newOpenChunk(period, b.cfg)
		if err != nil {
			return false, err
		}
		s.chunk = c
		b.metrics.openChunks.Inc()
	}

	c := s.chunk
	// Append drops the structured metadata of chunks before V4, so check first.
	dropsMetadata := c.format < chunkenc.ChunkFormatV4 && len(e.StructuredMetadata) > 0
	entries, bytes := c.entries, c.bytes
	dup, err := c.append(e, recordTime)
	if err != nil {
		return false, fmt.Errorf("failed to append entry: %w", err)
	}
	if dup {
		b.metrics.discardedEntries.WithLabelValues(discardDuplicate).Inc()
		return false, nil
	}
	if dropsMetadata {
		b.metrics.structuredMetadataDropped.Inc()
	}
	b.metrics.openEntries.Add(float64(c.entries - entries))
	b.metrics.openBytes.Add(float64(c.bytes - bytes))

	s.last.set(e)
	if e.Timestamp.After(s.highest) {
		s.highest = e.Timestamp
	}
	s.lastAppend = b.consumed
	b.byLastAppend.MoveToBack(s.elem)
	return true, nil
}

// finalize closes and encodes the open chunk of s, and queues it for upload.
func (b *builder) finalize(s *stream, reason string) error {
	c := s.chunk
	s.chunk = nil
	b.metrics.openChunks.Dec()
	b.metrics.openEntries.Sub(float64(c.entries))
	b.metrics.openBytes.Sub(float64(c.bytes))

	ch, decodeFailed, err := c.encode(s.tenant.id, s, b.cfg, b.schemaCfg, b.logger)
	if err != nil {
		return err
	}
	if decodeFailed {
		b.metrics.chunkDecodeFailures.Inc()
	}
	b.metrics.chunksFinalized.WithLabelValues(reason).Inc()
	b.observe(&ch)
	b.finalized = append(b.finalized, ch)
	return nil
}

func (b *builder) observe(ch *chunk.Chunk) {
	encoded, err := ch.Encoded()
	if err != nil {
		level.Warn(b.logger).Log("msg", "failed to get the encoded chunk", "err", err)
		return
	}
	b.metrics.chunkSize.Observe(float64(len(encoded)))
	b.metrics.chunkUtilization.Observe(ch.Data.Utilization())
	b.metrics.chunkEntries.Observe(float64(ch.Data.Entries()))
}

// takeFinalized returns the chunks finalized since the last call.
func (b *builder) takeFinalized() []chunk.Chunk {
	out := b.finalized
	b.finalized = nil
	return out
}

// discard drops every open chunk without finalizing it. Nothing commits the
// consumed offsets yet, so the next start consumes their entries again.
func (b *builder) discard() int {
	n := b.byLastAppend.Len()
	b.tenants = map[string]*tenant{}
	b.byLastAppend.Init()
	b.finalized = nil
	b.metrics.openChunks.Set(0)
	b.metrics.openEntries.Set(0)
	b.metrics.openBytes.Set(0)
	return n
}

func (b *builder) tenant(id string) *tenant {
	t, ok := b.tenants[id]
	if !ok {
		t = &tenant{
			id:         id,
			streams:    map[model.Fingerprint]*stream{},
			labelsByFP: map[model.Fingerprint]labels.Labels{},
			buf:        make([]byte, 0, 1024),
		}
		t.mapper = ingester.NewFPMapper(t.labelsForFP)
		b.tenants[id] = t
	}
	return t
}

// labelsForFP returns the labels of the stream with the fingerprint, or empty
// labels. The mapper uses it to detect collisions.
func (t *tenant) labelsForFP(fp model.Fingerprint) labels.Labels {
	if ls, ok := t.labelsByFP[fp]; ok {
		return ls
	}
	return labels.EmptyLabels()
}

// stream returns the stream of ls, and creates it if needed. Streams are keyed
// by fingerprint rather than by the label string of the record, so that two
// spellings of the same labels never open two chunks.
func (b *builder) stream(t *tenant, ls labels.Labels) *stream {
	var raw uint64
	raw, t.buf = ls.HashWithoutLabels(t.buf)
	fp := t.mapper.MapFP(model.Fingerprint(raw), ls)
	if s, ok := t.streams[fp]; ok {
		return s
	}
	t.labelsByFP[fp] = ls

	metric := labels.NewBuilder(ls)
	metric.Set(nameLabel, logsValue)
	s := &stream{
		fp:         fp,
		metric:     metric.Labels(),
		backfill:   ls.Get(constants.BackfillLabel) == "true",
		lastAppend: b.consumed,
		tenant:     t,
	}
	s.elem = b.byLastAppend.PushBack(s)
	t.streams[fp] = s
	return s
}
