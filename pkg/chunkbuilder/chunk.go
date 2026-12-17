package chunkbuilder

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/util"
)

// The metric name of every chunk, as ingesters set it. TSDB does not need it,
// but older index stores do.
const (
	nameLabel = "__name__"
	logsValue = "logs"
)

// A chunkDesc is a chunk of a stream, as in ingesters. A stream has at most one
// open chunk, which receives its entries, and the finalized chunks that wait to
// be flushed. A finalized chunk is never appended to again.
type chunkDesc struct {
	mc *chunkenc.MemChunk
	// store keeps the chunk's cut blocks off the heap, from its first block
	// until it is flushed or discarded, or is nil.
	store chunkBlockStore
	// period is the start of the schema period of the chunk's entries. A chunk
	// holds entries of one period only.
	period config.DayTime
	format byte

	// from and through are the oldest and newest timestamps of the entries.
	from, through time.Time
	// newestRecord is the newest Kafka record timestamp of the entries.
	newestRecord time.Time
	// start is the position of the chunk's first entry, and startRecord the
	// Kafka timestamp of its record. A restart that skips the stream's entries
	// before start builds the chunk again from its first entry.
	start       position
	startRecord time.Time
	// lastUpdated is the wall-clock time of the last append. The sweep
	// finalizes the chunk once it is older than the chunk idle period.
	lastUpdated time.Time

	// entries and bytes are what the chunk adds to the open, then unflushed,
	// entries and bytes gauges.
	entries int
	bytes   int

	// closed means the chunk is finalized, for reason. Only the stream's lock
	// guards closed, reason and flushed.
	closed  bool
	reason  string
	flushed bool

	// encoded is the chunk as uploaded. The flush worker sets it the first
	// time, so a retry uploads the same bytes without encoding them again,
	// with meta, its index entry, and utilization, both read from mc right
	// after encoding. encodeMtx guards them, and mc while the worker encodes
	// it: encoding closes mc, which changes it, outside the stream's lock, and
	// so does a checkpoint, which holds it too. So once mc is finalized, the
	// worker reads it only under encodeMtx.
	encodeMtx   sync.Mutex
	encoded     *chunk.Chunk
	meta        index.ChunkMeta
	utilization float64
}

// newChunkDesc returns an empty chunk in the format of period for the stream
// with key, whose cut blocks a store of stores keeps until it is flushed, or
// the heap if stores is nil or gives it none.
func newChunkDesc(period config.PeriodConfig, cfg Config, stores blockStores, key uint64) (*chunkDesc, error) {
	format, headFmt, err := period.ChunkFormat()
	if err != nil {
		return nil, err
	}
	c := &chunkDesc{
		mc:     chunkenc.NewMemChunk(format, cfg.codec, headFmt, cfg.BlockSize, cfg.TargetChunkSize),
		period: period.From,
		format: format,
	}
	c.setStore(stores, key)
	return c, nil
}

// setStore makes a store of stores keep the cut blocks of c, a chunk of the
// stream with key: those it has and those it cuts from now on. It does
// nothing if stores is nil or gives it none.
func (c *chunkDesc) setStore(stores blockStores, key uint64) {
	if stores == nil {
		return
	}
	if store := stores.forChunk(key); store != nil {
		c.store = store
		c.mc.SetBlockStore(store)
	}
}

// release releases the chunk's blocks and closes its store. Nothing may read
// the chunk after it.
func (c *chunkDesc) release() {
	c.mc.Release()
	if c.store != nil {
		c.store.close()
	}
}

// spanWith returns the span of data time of the chunk with an entry at ts.
func (c *chunkDesc) spanWith(ts time.Time) time.Duration {
	from, through := c.from, c.through
	if ts.Before(from) {
		from = ts
	}
	if ts.After(through) {
		through = ts
	}
	return through.Sub(from)
}

// append appends e to the chunk. It returns true if the chunk already held an
// equal entry and dropped e.
func (c *chunkDesc) append(e *logproto.Entry, recordTime time.Time) (dup bool, err error) {
	before := c.mc.UncompressedSize()
	dup, err = c.mc.Append(e)
	if err != nil || dup {
		return dup, err
	}
	c.bytes += c.mc.UncompressedSize() - before
	c.entries++
	if c.entries == 1 || e.Timestamp.Before(c.from) {
		c.from = e.Timestamp
	}
	if c.entries == 1 || e.Timestamp.After(c.through) {
		c.through = e.Timestamp
	}
	if recordTime.After(c.newestRecord) {
		c.newestRecord = recordTime
	}
	return false, nil
}

// encode closes the chunk, which orders its entries, and encodes it for
// upload. decodeFailed reports that the encoded chunk failed to decode again,
// which ingesters tolerate. It must be called only on a finalized chunk, which
// no append touches again, so it needs no lock.
func (c *chunkDesc) encode(tenant string, s *stream, cfg Config, schemaCfg config.SchemaConfig, logger log.Logger) (ch chunk.Chunk, decodeFailed bool, err error) {
	// A chunk whose file lost what was written to it is never uploaded.
	if c.store != nil {
		if err := c.store.verify(true); err != nil {
			return chunk.Chunk{}, false, err
		}
	}
	if err := c.mc.Close(); err != nil {
		return chunk.Chunk{}, false, fmt.Errorf("failed to close chunk: %w", err)
	}
	from, through := util.RoundToMilliseconds(c.mc.Bounds())
	ch = chunk.NewChunk(
		tenant, s.fp, s.metric,
		chunkenc.NewFacade(c.mc, cfg.BlockSize, cfg.TargetChunkSize),
		from, through,
		c.ingestedAt(s, from, schemaCfg),
	)
	// The size plus 4KiB leaves room for the chunk header, as in ingesters.
	// With a block store, the chunk is encoded into its file, so it uploads
	// from there and nothing of it is on the heap while it waits for a retry.
	size := c.mc.BytesSize() + 4<<10
	var area []byte
	if c.store != nil {
		area = c.store.encodeArea(size)
	}
	buf := bytes.NewBuffer(area[:0])
	if area == nil {
		buf = bytes.NewBuffer(make([]byte, 0, size))
	}
	if err := ch.EncodeTo(buf, logger); err != nil {
		if !errors.Is(err, chunk.ErrChunkDecode) {
			return chunk.Chunk{}, false, fmt.Errorf("failed to encode chunk: %w", err)
		}
		decodeFailed = true
	}
	// A chunk that outgrew its area moved to the heap, as bytes.Buffer
	// grows.
	if encoded := buf.Bytes(); area != nil && (len(encoded) == 0 || &encoded[0] != &area[0]) {
		c.store.encodedOnHeap()
	}
	return ch, decodeFailed, nil
}

// ingestedAt returns the IngestedAt of the chunk, as ingesters set it: the
// newest Kafka record timestamp of its entries, only for backfill streams and
// only in schema periods that store it.
//
// TODO(chunk-builders): Revisit together with how retention treats backfilled
// data.
func (c *chunkDesc) ingestedAt(s *stream, from model.Time, schemaCfg config.SchemaConfig) model.Time {
	if !s.backfill || !schemaCfg.SupportsIngestedAtForTime(from) {
		return 0
	}
	// Records without a timestamp have a zero time or Kafka's NoTimestamp (-1).
	if c.newestRecord.UnixMilli() <= 0 {
		return 0
	}
	return model.Time(c.newestRecord.UnixMilli())
}
