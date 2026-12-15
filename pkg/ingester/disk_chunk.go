package ingester

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/go-kit/log/level"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/iter"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

// The reasons a chunk file can't be read, for chunkFileReadFailures.
const (
	chunkFileMissing  = "missing"
	chunkFileCorrupt  = "corrupt"
	chunkFileMismatch = "mismatch"
)

// errChunkFileMismatch is returned for a chunk file whose chunk doesn't hold
// the entries its descriptor expects.
var errChunkFileMismatch = errors.New("chunk file doesn't match its chunk")

// A diskChunk is what stays in memory of a closed chunk whose data is in a
// local chunk file.
type diskChunk struct {
	path string
	// fileSize is the size of the file.
	fileSize         int64
	from, through    time.Time
	entries          int
	uncompressedSize int
	compressedSize   int
}

// newDiskChunk returns the diskChunk of the chunk file at path, of fileSize
// bytes, with header h.
func newDiskChunk(path string, fileSize int64, h chunkFileHeader) *diskChunk {
	return &diskChunk{
		path:             path,
		fileSize:         fileSize,
		from:             h.from,
		through:          h.through,
		entries:          h.entries,
		uncompressedSize: h.uncompressedSize,
		compressedSize:   h.dataSize,
	}
}

// load reads the chunk from its file.
func (d *diskChunk) load(blockSize, targetSize int, metrics *ingesterMetrics) (*chunkenc.MemChunk, error) {
	start := time.Now()
	_, data, err := readChunkFile(d.path)
	if err != nil {
		return nil, err
	}
	metrics.chunkFileReadDuration.Observe(time.Since(start).Seconds())
	metrics.chunkFileReadBytes.Add(float64(d.fileSize))
	c, err := chunkenc.NewByteChunk(data, blockSize, targetSize)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errCorruptChunkFile, err)
	}
	if n := c.Size(); n != d.entries {
		return nil, fmt.Errorf("%w: it holds %d entries, want %d", errChunkFileMismatch, n, d.entries)
	}
	return c, nil
}

// inMemory reports whether the chunk's data is in memory, not in a file.
func (c *chunkDesc) inMemory() bool {
	return c.disk == nil
}

// bounds returns the timestamps of the chunk's first and last entries.
func (c *chunkDesc) bounds() (from, through time.Time) {
	if c.disk != nil {
		return c.disk.from, c.disk.through
	}
	return c.chunk.Bounds()
}

// sizes returns the number of entries of the chunk, and their uncompressed
// size.
func (c *chunkDesc) sizes() (entries, uncompressedSize int) {
	if c.disk != nil {
		return c.disk.entries, c.disk.uncompressedSize
	}
	return c.chunk.Size(), c.chunk.UncompressedSize()
}

// chunkIterator returns an iterator over the entries of c. If c's data is in a
// file, the iterator reads it on its first Next, so no file is read under
// chunkMtx.
func (s *stream) chunkIterator(ctx context.Context, c *chunkDesc, from, through time.Time, direction logproto.Direction, pipeline log.StreamPipeline) (iter.EntryIterator, error) {
	if c.inMemory() {
		return c.chunk.Iterator(ctx, from, through, direction, pipeline)
	}
	d := c.disk
	return &lazyIterator[logproto.Entry]{open: func() (iter.StreamIterator[logproto.Entry], error) {
		chk, err := s.loadDiskChunk(d)
		if chk == nil || err != nil {
			return nil, err
		}
		return chk.Iterator(ctx, from, through, direction, pipeline)
	}}, nil
}

// chunkSampleIterator returns an iterator over the samples of c, which reads
// c's file on its first Next as chunkIterator does.
func (s *stream) chunkSampleIterator(ctx context.Context, c *chunkDesc, from, through time.Time, extractor log.StreamSampleExtractor) iter.SampleIterator {
	if c.inMemory() {
		return c.chunk.SampleIterator(ctx, from, through, extractor)
	}
	d := c.disk
	return &lazyIterator[logproto.Sample]{open: func() (iter.StreamIterator[logproto.Sample], error) {
		chk, err := s.loadDiskChunk(d)
		if chk == nil || err != nil {
			return nil, err
		}
		return chk.SampleIterator(ctx, from, through, extractor), nil
	}}
}

// loadDiskChunk reads the chunk of d from its file. It returns no chunk and no
// error for a file that is missing, which eviction can remove during a query,
// or that is corrupt, and counts it.
func (s *stream) loadDiskChunk(d *diskChunk) (*chunkenc.MemChunk, error) {
	chk, err := d.load(s.cfg.BlockSize, s.cfg.TargetChunkSize, s.metrics)
	var reason string
	switch {
	case err == nil:
		return chk, nil
	case errors.Is(err, fs.ErrNotExist):
		reason = chunkFileMissing
	case errors.Is(err, errCorruptChunkFile):
		reason = chunkFileCorrupt
	case errors.Is(err, errChunkFileMismatch):
		reason = chunkFileMismatch
	default:
		return nil, fmt.Errorf("reading chunk file %s: %w", d.path, err)
	}
	s.metrics.chunkFileReadFailures.WithLabelValues(reason).Inc()
	l := level.Warn(util_log.Logger)
	if reason == chunkFileMissing {
		l = level.Debug(util_log.Logger)
	}
	l.Log("msg", "skipping a chunk whose file can't be read", "path", d.path, "reason", reason, "err", err)
	return nil, nil
}

// A lazyIterator opens its iterator on its first Next. An open func that
// returns no iterator and no error makes it empty.
type lazyIterator[T logproto.Entry | logproto.Sample] struct {
	open   func() (iter.StreamIterator[T], error)
	it     iter.StreamIterator[T]
	opened bool
	err    error
}

func (l *lazyIterator[T]) Next() bool {
	if !l.opened {
		l.opened = true
		l.it, l.err = l.open()
		l.open = nil
	}
	return l.it != nil && l.it.Next()
}

func (l *lazyIterator[T]) At() T {
	return l.it.At()
}

func (l *lazyIterator[T]) Labels() string {
	if l.it == nil {
		return ""
	}
	return l.it.Labels()
}

func (l *lazyIterator[T]) StreamHash() uint64 {
	if l.it == nil {
		return 0
	}
	return l.it.StreamHash()
}

func (l *lazyIterator[T]) Err() error {
	if l.err != nil {
		return l.err
	}
	if l.it != nil {
		return l.it.Err()
	}
	return nil
}

// Close closes the iterator, if it's open, and drops the chunk it read.
func (l *lazyIterator[T]) Close() error {
	l.opened, l.open = true, nil
	if l.it == nil {
		return nil
	}
	err := l.it.Close()
	l.it = nil
	return err
}
