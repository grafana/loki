package chunkbuilder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb"
)

// maxRotationCheckPeriod is how often the rotation loop checks whether a new
// rotation period started, as the ingester's defaultRotationCheckPeriod. A
// shorter rotation period is checked as often as it lasts.
const maxRotationCheckPeriod = time.Minute

// shutdownStagingRetryPeriod is how long a stop after prepare-shutdown waits to
// stage the head again after a failure.
const shutdownStagingRetryPeriod = time.Second

// An indexer keeps the TSDB index of the uploaded chunks, as the ingester's
// HeadManager without the WAL: the flushers add their refs to the head, and
// rotations turn the head into one multi-tenant file per daily table in the
// staging prefix.
type indexer struct {
	head   *head
	stager *stager
	// period is the rotation period. A rotation is due once a new period
	// started since the head's start, on the wall clock, as in ingesters.
	period  time.Duration
	metrics *metrics
	logger  log.Logger

	// rotateMtx serializes rotations, so a rotation from outside the loop
	// never races the loop's.
	rotateMtx sync.Mutex
	// pending is a rotated head whose files are not all staged, or nil.
	pending *rotatedHead
}

func newIndexer(cfg Config, schemaCfg config.SchemaConfig, clients map[config.DayTime]client.ObjectClient, nodeName string, metrics *metrics, logger log.Logger) (*indexer, error) {
	if err := validateStagingPrefix(cfg.TSDBStagingPathPrefix, schemaCfg); err != nil {
		return nil, err
	}
	s, err := newStager(cfg.TSDBStagingPathPrefix, nodeName, cfg.FlushOpTimeout, schemaCfg, clients, metrics)
	if err != nil {
		return nil, err
	}
	h, err := newHead(schemaCfg, metrics, logger)
	if err != nil {
		return nil, err
	}
	return &indexer{
		head:    h,
		stager:  s,
		period:  cfg.TSDBRotationPeriod,
		metrics: metrics,
		logger:  logger,
	}, nil
}

// validateStagingPrefix returns an error if staged files could land in the live
// index of a schema period: if prefix is a period's index path prefix, or one
// holds the other. A staging prefix under the live one would be listed as a
// live table.
func validateStagingPrefix(prefix string, schemaCfg config.SchemaConfig) error {
	for _, p := range schemaCfg.Configs {
		for _, live := range []string{p.IndexTables.PathPrefix, p.IndexTables.ShardedPathPrefix} {
			if live == "" {
				continue
			}
			if strings.HasPrefix(prefix, live) || strings.HasPrefix(live, prefix) {
				return fmt.Errorf("the TSDB staging path prefix %s overlaps the index path prefix %s of the schema period from %s", prefix, live, p.From)
			}
		}
	}
	return nil
}

// rotate stages the files of the head and starts a new one, if force or once a
// new rotation period started since the head's start. It first stages the
// files of an earlier rotation whose staging failed, and does not rotate while
// they fail, as the ingester's HeadManager.rotateAndBuild. So at most one
// rotated head waits, and the head keeps growing meanwhile. It returns the
// keys of the files it staged.
func (ix *indexer) rotate(ctx context.Context, now time.Time, force bool) ([]string, error) {
	ix.rotateMtx.Lock()
	defer ix.rotateMtx.Unlock()

	var staged []string
	if ix.pending != nil {
		keys, err := ix.stagePending(ctx)
		staged = append(staged, keys...)
		if err != nil {
			return staged, fmt.Errorf("failed to stage the head of an earlier rotation: %w", err)
		}
	}
	if !force && !ix.due(now) {
		return staged, nil
	}

	ix.pending = ix.head.rotate(now)
	ix.metrics.tsdbHeadRotations.Inc()
	ix.metrics.tsdbPendingChunks.Set(float64(ix.pending.chunks))
	keys, err := ix.stagePending(ctx)
	staged = append(staged, keys...)
	if err != nil {
		return staged, fmt.Errorf("failed to stage the rotated head: %w", err)
	}
	return staged, nil
}

// due reports whether a new rotation period started since the head's start,
// as the ingester's period.PeriodFor.
func (ix *indexer) due(now time.Time) bool {
	return now.UnixNano()/int64(ix.period) > ix.head.startTime().UnixNano()/int64(ix.period)
}

// stagePending stages the files of the pending head that are not staged yet.
// It must be called with rotateMtx held.
func (ix *indexer) stagePending(ctx context.Context) ([]string, error) {
	keys, err := ix.stager.stage(ctx, ix.pending)
	if err != nil {
		ix.metrics.tsdbStagingFailures.Inc()
		return keys, err
	}
	ix.pending = nil
	ix.metrics.tsdbPendingChunks.Set(0)
	ix.metrics.tsdbLastStaged.SetToCurrentTime()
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
				level.Error(ix.logger).Log("msg", "failed to rotate the TSDB head, the next check tries again", "staged", len(keys), "err", err)
				continue
			}
			if len(keys) > 0 {
				level.Info(ix.logger).Log("msg", "staged TSDB files", "files", len(keys))
			}
		case <-ctx.Done():
			return
		}
	}
}

// rotateUntilStaged rotates the head and stages its files, and those of an
// earlier rotation whose staging failed. It tries again every
// shutdownStagingRetryPeriod until it succeeds, as the flush on shutdown
// retries its flushes. A stop after prepare-shutdown calls it, as the ingester
// builds and ships its head on stop: the chunk-builder is not expected to run
// again, so nothing else would index the chunks it flushed.
func (ix *indexer) rotateUntilStaged() {
	for {
		keys, err := ix.rotate(context.Background(), time.Now(), true)
		if err == nil {
			level.Info(ix.logger).Log("msg", "staged the TSDB head on shutdown", "files", len(keys))
			return
		}
		level.Warn(ix.logger).Log("msg", "failed to stage the TSDB head on shutdown, trying again", "staged", len(keys), "err", err)
		time.Sleep(shutdownStagingRetryPeriod)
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

// A stager builds the files of a rotated head and uploads them to the staging
// prefix, with the object client of each table's schema period.
type stager struct {
	// prefix is the staging prefix.
	prefix string
	// nodeName names the files, as the uploader name of an ingester.
	nodeName string
	// timeout bounds the build and upload of each file, as the flush op
	// timeout bounds each flush attempt, so an upload that stalls fails and
	// is tried again instead of blocking every later rotation.
	timeout time.Duration
	// clients holds the client of each schema period, by the start of the
	// period. Each is prefixed with the staging prefix.
	clients map[config.DayTime]client.ObjectClient
	metrics *metrics
}

// newStager returns a stager that uploads under prefix with the client in
// clients of each period of schemaCfg, each file within timeout. Every period
// needs a client.
func newStager(prefix, nodeName string, timeout time.Duration, schemaCfg config.SchemaConfig, clients map[config.DayTime]client.ObjectClient, metrics *metrics) (*stager, error) {
	s := &stager{
		prefix:   prefix,
		nodeName: nodeName,
		timeout:  timeout,
		clients:  make(map[config.DayTime]client.ObjectClient, len(schemaCfg.Configs)),
		metrics:  metrics,
	}
	for _, p := range schemaCfg.Configs {
		c, ok := clients[p.From]
		if !ok {
			return nil, fmt.Errorf("no index object client for the schema period from %s", p.From)
		}
		s.clients[p.From] = client.NewPrefixedObjectClient(c, prefix)
	}
	return s, nil
}

// stage builds and uploads the file of every table of r that is not staged
// yet, each within the stager's timeout, and drops each table from r once it
// is staged, so a retry uploads only the others. A head without chunks has no
// tables, so it stages nothing, as in ingesters. It returns the object keys of
// the files it staged, staging prefix included.
func (s *stager) stage(ctx context.Context, r *rotatedHead) ([]string, error) {
	names := make([]string, 0, len(r.tables))
	for name := range r.tables {
		names = append(names, name)
	}
	sort.Strings(names)

	var staged []string
	for _, name := range names {
		tableCtx, cancel := context.WithTimeout(ctx, s.timeout)
		key, err := s.stageTable(tableCtx, r.start, r.tables[name])
		cancel()
		if err != nil {
			return staged, fmt.Errorf("failed to stage the TSDB file of table %s: %w", name, err)
		}
		delete(r.tables, name)
		staged = append(staged, s.prefix+key)
	}
	return staged, nil
}

// stageTable builds the file of t in memory, as the block-builder did, so
// nothing is written to disk, gzips it, as the index shipper uploads files,
// and uploads it.
func (s *stager) stageTable(ctx context.Context, start time.Time, t *headTable) (string, error) {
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
	key := stagedKey(t.table.Name, id)
	size := buf.Len()
	// A body that can seek lets the object client retry, as for chunks: S3's
	// client does not retry one that cannot.
	if err := c.PutObject(ctx, key, bytes.NewReader(buf.Bytes())); err != nil {
		return "", fmt.Errorf("failed to upload: %w", err)
	}
	s.metrics.tsdbStagedFiles.Inc()
	s.metrics.tsdbStagedBytes.Add(float64(size))
	return key, nil
}

// stop stops the client of every period.
func (s *stager) stop() {
	for _, c := range s.clients {
		c.Stop()
	}
}

// stagedKey returns the key of the file of table below the staging prefix:
// <table>/<unix-seconds>-<node>.tsdb.gz, as ingesters name the files they
// upload below the index path prefix.
func stagedKey(table string, id tsdb.MultitenantTSDBIdentifier) string {
	return path.Join(table, id.Name()) + ".gz"
}
