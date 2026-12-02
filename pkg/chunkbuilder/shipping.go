package chunkbuilder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/common/model"
	"go.uber.org/atomic"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb"
)

// maxRotationCheckPeriod is how often the rotation loop checks whether a new
// rotation period started, as the ingester's defaultRotationCheckPeriod. A
// shorter rotation period is checked as often as it lasts.
const maxRotationCheckPeriod = time.Minute

// shutdownShippingRetryPeriod is how long a stop after prepare-shutdown waits to
// ship the head again after a failure.
const shutdownShippingRetryPeriod = time.Second

// An indexer keeps the TSDB index of the uploaded chunks, as the ingester's
// HeadManager without the WAL: the flushers add their refs to the head, and
// rotations ship the head into the live index as one multi-tenant file per
// daily table, as the ingester's index shipper uploads its files.
type indexer struct {
	head    *head
	shipper *shipper
	// period is the rotation period. A rotation is due once a new period
	// started since the head's start, on the wall clock, as in ingesters.
	period  time.Duration
	metrics *metrics
	logger  log.Logger

	// rotateMtx serializes rotations, so a rotation from outside the loop
	// never races the loop's.
	rotateMtx sync.Mutex
	// pending is a rotated head whose files are not all shipped, or nil.
	pending *rotatedHead
	// shipped is the newest generation of the head whose files all shipped.
	// The heads ship in the order of their generations.
	shipped atomic.Uint64
}

func newIndexer(cfg Config, schemaCfg config.SchemaConfig, clients map[config.DayTime]client.ObjectClient, nodeName string, metrics *metrics, logger log.Logger) (*indexer, error) {
	s, err := newShipper(nodeName, cfg.FlushOpTimeout, schemaCfg, clients, metrics)
	if err != nil {
		return nil, err
	}
	h, err := newHead(schemaCfg, metrics, logger)
	if err != nil {
		return nil, err
	}
	return &indexer{
		head:    h,
		shipper: s,
		period:  cfg.TSDBRotationPeriod,
		metrics: metrics,
		logger:  logger,
	}, nil
}

// rotate ships the files of the head and starts a new one, if force or once a
// new rotation period started since the head's start. It first ships the
// files of an earlier rotation whose shipping failed, and does not rotate
// while they fail, as the ingester's HeadManager.rotateAndBuild. So at most one
// rotated head waits, and the head keeps growing meanwhile. It returns the
// keys of the files it shipped.
func (ix *indexer) rotate(ctx context.Context, now time.Time, force bool) ([]string, error) {
	ix.rotateMtx.Lock()
	defer ix.rotateMtx.Unlock()

	var shipped []string
	if ix.pending != nil {
		keys, err := ix.shipPending(ctx)
		shipped = append(shipped, keys...)
		if err != nil {
			return shipped, fmt.Errorf("failed to ship the head of an earlier rotation: %w", err)
		}
	}
	if !force && !ix.due(now) {
		return shipped, nil
	}

	ix.pending = ix.head.rotate(now)
	ix.metrics.tsdbHeadRotations.Inc()
	ix.metrics.tsdbPendingChunks.Set(float64(ix.pending.chunks))
	keys, err := ix.shipPending(ctx)
	shipped = append(shipped, keys...)
	if err != nil {
		return shipped, fmt.Errorf("failed to ship the rotated head: %w", err)
	}
	return shipped, nil
}

// due reports whether a new rotation period started since the head's start,
// as the ingester's period.PeriodFor.
func (ix *indexer) due(now time.Time) bool {
	return now.UnixNano()/int64(ix.period) > ix.head.startTime().UnixNano()/int64(ix.period)
}

// shipPending ships the files of the pending head that are not shipped yet.
// It must be called with rotateMtx held.
func (ix *indexer) shipPending(ctx context.Context) ([]string, error) {
	keys, err := ix.shipper.ship(ctx, ix.pending)
	if err != nil {
		ix.metrics.tsdbShipFailures.Inc()
		return keys, err
	}
	ix.shipped.Store(ix.pending.gen)
	ix.pending = nil
	ix.metrics.tsdbPendingChunks.Set(0)
	ix.metrics.tsdbLastShipped.SetToCurrentTime()
	return keys, nil
}

// loop rotates the head every rotation period until ctx ends, checking every
// minute, as the ingester's HeadManager.loop. A failure is logged, and the
// next check tries again.
func (ix *indexer) loop(ctx context.Context) {
	ticker := time.NewTicker(min(maxRotationCheckPeriod, ix.period))
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			keys, err := ix.rotate(ctx, time.Now(), false)
			if err != nil {
				if ctx.Err() != nil {
					// The chunk-builder is stopping.
					return
				}
				level.Error(ix.logger).Log("msg", "failed to rotate the TSDB head, the next check tries again", "shipped", len(keys), "err", err)
				continue
			}
			if len(keys) > 0 {
				level.Info(ix.logger).Log("msg", "shipped TSDB files", "files", len(keys))
			}
		case <-ctx.Done():
			return
		}
	}
}

// rotateUntilShipped rotates the head and ships its files, and those of an
// earlier rotation whose shipping failed. It tries again every
// shutdownShippingRetryPeriod until it succeeds, as the flush on shutdown
// retries its flushes. A stop after prepare-shutdown calls it, as the ingester
// builds and ships its head on stop: the chunk-builder is not expected to run
// again, so nothing else would index the chunks it flushed.
func (ix *indexer) rotateUntilShipped() {
	for {
		keys, err := ix.rotate(context.Background(), time.Now(), true)
		if err == nil {
			level.Info(ix.logger).Log("msg", "shipped the TSDB head on shutdown", "files", len(keys))
			return
		}
		level.Warn(ix.logger).Log("msg", "failed to ship the TSDB head on shutdown, trying again", "shipped", len(keys), "err", err)
		time.Sleep(shutdownShippingRetryPeriod)
	}
}

// discard drops the head and the pending rotated head, and returns the number
// of chunks they held. It must be called once nothing appends or rotates.
func (ix *indexer) discard() (head, pending int) {
	ix.rotateMtx.Lock()
	defer ix.rotateMtx.Unlock()
	head = ix.head.discard()
	if ix.pending != nil {
		pending = ix.pending.chunks
		ix.pending = nil
	}
	ix.metrics.tsdbPendingChunks.Set(0)
	return head, pending
}

// A shipper builds the files of a rotated head and uploads them into the live
// index of each table's schema period, as the ingester's index shipper does,
// so the compactor merges them with the ingesters' files and queriers read
// them.
type shipper struct {
	// nodeName names the files, as the uploader name of an ingester. It must
	// be unique to the process: readers never download a file name that they
	// know again, and the compactor deletes the files it compacted by name, so
	// a name must never be reused for other contents.
	nodeName string
	// timeout bounds the build and upload of each file, as the flush op
	// timeout bounds each flush attempt, so an upload that stalls fails and
	// is tried again instead of blocking every later rotation.
	timeout time.Duration
	// clients holds the client of each schema period, by the start of the
	// period, each prefixed with the period's index path prefix, and
	// prefixes holds those prefixes.
	clients  map[config.DayTime]client.ObjectClient
	prefixes map[config.DayTime]string
	metrics  *metrics
}

// newShipper returns a shipper that uploads each file within timeout, with the
// client in clients of its table's period of schemaCfg, below the period's
// index path prefix. Every period needs a client.
func newShipper(nodeName string, timeout time.Duration, schemaCfg config.SchemaConfig, clients map[config.DayTime]client.ObjectClient, metrics *metrics) (*shipper, error) {
	s := &shipper{
		nodeName: nodeName,
		timeout:  timeout,
		clients:  make(map[config.DayTime]client.ObjectClient, len(schemaCfg.Configs)),
		prefixes: make(map[config.DayTime]string, len(schemaCfg.Configs)),
		metrics:  metrics,
	}
	for _, p := range schemaCfg.Configs {
		c, ok := clients[p.From]
		if !ok {
			return nil, fmt.Errorf("no index object client for the schema period from %s", p.From)
		}
		// The ingester's TSDB index shipper uploads below the same prefix,
		// not the sharded one.
		s.clients[p.From] = client.NewPrefixedObjectClient(c, p.IndexTables.PathPrefix)
		s.prefixes[p.From] = p.IndexTables.PathPrefix
	}
	return s, nil
}

// ship builds and uploads the file of every table of r that is not shipped
// yet, each within the shipper's timeout, and drops each table from r once it
// is shipped, so a retry uploads only the others. A head without chunks has no
// tables, so it ships nothing, as in ingesters. It returns the object keys of
// the files it shipped, index path prefix included.
func (s *shipper) ship(ctx context.Context, r *rotatedHead) ([]string, error) {
	names := make([]string, 0, len(r.tables))
	for name := range r.tables {
		names = append(names, name)
	}
	sort.Strings(names)

	var shipped []string
	for _, name := range names {
		tableCtx, cancel := context.WithTimeout(ctx, s.timeout)
		key, err := s.shipTable(tableCtx, r.start, r.tables[name])
		cancel()
		if err != nil {
			return shipped, fmt.Errorf("failed to ship the TSDB file of table %s: %w", name, err)
		}
		delete(r.tables, name)
		shipped = append(shipped, key)
	}
	return shipped, nil
}

// shipTable builds the file of t in memory, as the block-builder did, so
// nothing is written to disk, gzips it and uploads it, as the index shipper
// does. It returns the object key of the file, index path prefix included.
func (s *shipper) shipTable(ctx context.Context, start time.Time, t *headTable) (string, error) {
	id := tsdb.MultitenantTSDBIdentifier{NodeName: s.nodeName, Ts: start}
	_, data, err := t.builder.BuildInMemory(ctx, func(model.Time, model.Time, uint32) tsdb.Identifier { return id })
	if err != nil {
		return "", fmt.Errorf("failed to build: %w", err)
	}

	var buf bytes.Buffer
	gzipPool := compression.GetWriterPool(compression.GZIP)
	w := gzipPool.GetWriter(&buf)
	defer gzipPool.PutWriter(w)
	if _, err := w.Write(data); err != nil {
		return "", fmt.Errorf("failed to compress: %w", err)
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("failed to compress: %w", err)
	}

	c, ok := s.clients[t.table.Config.From]
	if !ok {
		// Every TSDB table belongs to a schema period, and every period has
		// a client.
		return "", errors.New("no index object client for the schema period of the table")
	}
	key := shippedKey(t.table.Name, id)
	size := buf.Len()
	// A body that can seek lets the object client retry, as for chunks: S3's
	// client does not retry one that cannot.
	if err := c.PutObject(ctx, key, bytes.NewReader(buf.Bytes())); err != nil {
		return "", fmt.Errorf("failed to upload: %w", err)
	}
	s.metrics.tsdbShippedFiles.Inc()
	s.metrics.tsdbShippedBytes.Add(float64(size))
	return s.prefixes[t.table.Config.From] + key, nil
}

// stop stops the client of every period.
func (s *shipper) stop() {
	for _, c := range s.clients {
		c.Stop()
	}
}

// shippedKey returns the key of the file of table below the index path prefix:
// <table>/<unix-seconds>-<node>.tsdb.gz, as the ingester's index shipper names
// the multi-tenant files it uploads.
func shippedKey(table string, id tsdb.MultitenantTSDBIdentifier) string {
	return path.Join(table, id.Name()) + ".gz"
}
