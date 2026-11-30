package chunkbuilder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/common/model"

	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb"
)

// An indexer keeps the TSDB index of the uploaded chunks, as the ingester's
// HeadManager without the WAL: the flushers add their refs to the head, and
// each checkpoint rotates the head into one multi-tenant file per daily table
// in the staging prefix. The checkpointer serializes its rotations.
type indexer struct {
	head   *head
	stager *stager
	// period is the checkpoint interval. A checkpoint is due once a new period
	// started since the head's start, on the wall clock, as the ingester's
	// head rotation.
	period  time.Duration
	metrics *metrics
	logger  log.Logger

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
		period:  cfg.CheckpointInterval,
		metrics: metrics,
		logger:  logger,
	}, nil
}

// validateStagingPrefix returns an error if staged files could land in the live
// index of a schema period: if prefix is a period's index path prefix, or one
// holds the other. A staging prefix under the live one would be listed as a
// live table.
func validateStagingPrefix(prefix string, schemaCfg config.SchemaConfig) error {
	return validatePrefixOutsideIndex("TSDB staging", prefix, schemaCfg)
}

// validatePrefixOutsideIndex returns an error if prefix is the index path
// prefix of a schema period, or if one holds the other.
func validatePrefixOutsideIndex(name, prefix string, schemaCfg config.SchemaConfig) error {
	for _, p := range schemaCfg.Configs {
		for _, live := range []string{p.IndexTables.PathPrefix, p.IndexTables.ShardedPathPrefix} {
			if live == "" {
				continue
			}
			if strings.HasPrefix(prefix, live) || strings.HasPrefix(live, prefix) {
				return fmt.Errorf("the %s path prefix %s overlaps the index path prefix %s of the schema period from %s", name, prefix, live, p.From)
			}
		}
	}
	return nil
}

// swap swaps in an empty head that starts at now, and makes the old one the
// pending head. A checkpoint calls it in its cut, while no chunk is indexed,
// and only once no head is pending, so at most one rotated head waits, as in
// the ingester's HeadManager.rotateAndBuild.
func (ix *indexer) swap(now time.Time) {
	ix.pending = ix.head.rotate(now)
	ix.metrics.tsdbHeadRotations.Inc()
	ix.metrics.tsdbPendingChunks.Set(float64(ix.pending.chunks))
}

// stagePending stages the files of the pending head that are not staged yet,
// if a head is pending. It returns the files that it staged, also when it
// fails on a later one.
func (ix *indexer) stagePending(ctx context.Context) ([]stagedFile, error) {
	if ix.pending == nil {
		return nil, nil
	}
	staged, err := ix.stager.stage(ctx, ix.pending)
	if err != nil {
		ix.metrics.tsdbStagingFailures.Inc()
		return staged, err
	}
	ix.pending = nil
	ix.metrics.tsdbPendingChunks.Set(0)
	ix.metrics.tsdbLastStaged.SetToCurrentTime()
	return staged, nil
}

// due reports whether a new checkpoint period started since the head's start,
// as the ingester's period.PeriodFor.
func (ix *indexer) due(now time.Time) bool {
	return now.UnixNano()/int64(ix.period) > ix.head.startTime().UnixNano()/int64(ix.period)
}

// discard drops the head and the pending rotated head, and returns the number
// of chunks they held. It must be called once nothing appends or rotates.
func (ix *indexer) discard() (head, pending int) {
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
// tables, so it stages nothing, as in ingesters. It returns the files it
// staged, with their object keys, staging prefix included.
func (s *stager) stage(ctx context.Context, r *rotatedHead) ([]stagedFile, error) {
	names := make([]string, 0, len(r.tables))
	for name := range r.tables {
		names = append(names, name)
	}
	sort.Strings(names)

	var staged []stagedFile
	for _, name := range names {
		tableCtx, cancel := context.WithTimeout(ctx, s.timeout)
		key, err := s.stageTable(tableCtx, r.start, r.tables[name])
		cancel()
		if err != nil {
			return staged, fmt.Errorf("failed to stage the TSDB file of table %s: %w", name, err)
		}
		delete(r.tables, name)
		staged = append(staged, stagedFile{Key: s.prefix + key, Table: name})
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
