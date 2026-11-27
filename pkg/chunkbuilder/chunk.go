package chunkbuilder

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util"
)

// The metric name of every chunk, as ingesters set it. TSDB does not need it,
// but older index stores do.
const (
	nameLabel = "__name__"
	logsValue = "logs"
)

// An openChunk is the chunk of a stream that receives its entries. A stream has
// at most one.
type openChunk struct {
	mc *chunkenc.MemChunk
	// period is the start of the schema period of the chunk's entries. A chunk
	// holds entries of one period only.
	period config.DayTime
	format byte

	// from and through are the oldest and newest timestamps of the entries.
	from, through time.Time
	// newestRecord is the newest Kafka record timestamp of the entries.
	newestRecord time.Time

	// entries and bytes are what the chunk adds to the open entries and open
	// bytes gauges.
	entries int
	bytes   int
}

// newOpenChunk returns an empty chunk in the format of period.
func newOpenChunk(period config.PeriodConfig, cfg Config) (*openChunk, error) {
	format, headFmt, err := period.ChunkFormat()
	if err != nil {
		return nil, err
	}
	return &openChunk{
		mc:     chunkenc.NewMemChunk(format, cfg.codec, headFmt, cfg.BlockSize, cfg.TargetChunkSize),
		period: period.From,
		format: format,
	}, nil
}

// spanWith returns the span of data time of the chunk with an entry at ts.
func (c *openChunk) spanWith(ts time.Time) time.Duration {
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
func (c *openChunk) append(e *logproto.Entry, recordTime time.Time) (dup bool, err error) {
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
// which ingesters tolerate.
func (c *openChunk) encode(tenant string, s *stream, cfg Config, schemaCfg config.SchemaConfig, logger log.Logger) (ch chunk.Chunk, decodeFailed bool, err error) {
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
	buf := bytes.NewBuffer(make([]byte, 0, c.mc.BytesSize()+4<<10))
	if err := ch.EncodeTo(buf, logger); err != nil {
		if !errors.Is(err, chunk.ErrChunkDecode) {
			return chunk.Chunk{}, false, fmt.Errorf("failed to encode chunk: %w", err)
		}
		decodeFailed = true
	}
	return ch, decodeFailed, nil
}

// ingestedAt returns the IngestedAt of the chunk, as ingesters set it: the
// newest Kafka record timestamp of its entries, only for backfill streams and
// only in schema periods that store it.
//
// TODO(chunk-builders): Revisit together with how retention treats backfilled
// data.
func (c *openChunk) ingestedAt(s *stream, from model.Time, schemaCfg config.SchemaConfig) model.Time {
	if !s.backfill || !schemaCfg.SupportsIngestedAtForTime(from) {
		return 0
	}
	// Records without a timestamp have a zero time or Kafka's NoTimestamp (-1).
	if c.newestRecord.UnixMilli() <= 0 {
		return 0
	}
	return model.Time(c.newestRecord.UnixMilli())
}
