package executor

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	v2 "github.com/grafana/loki/v3/pkg/dataobj/compaction/v2"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/engine/internal/planner/physical"
	"github.com/grafana/loki/v3/pkg/engine/internal/util/dag"
	"github.com/grafana/loki/v3/pkg/util/rangeio"
)

func TestExecuteRetention(t *testing.T) {
	runLogged := func(t *testing.T, cfg Config, node *physical.Retention, logger log.Logger) (v2.ResultArtifact, error) {
		var graph dag.Graph[physical.Node]
		graph.Add(node)
		cfg.RangesReader = rangeio.DefaultRangesReader()
		pipeline := Run(t.Context(), cfg, physical.FromGraph(graph), logger)
		defer pipeline.Close()
		if err := pipeline.Open(t.Context()); err != nil {
			return v2.ResultArtifact{}, err
		}
		rec, err := pipeline.Read(t.Context())
		if err != nil {
			return v2.ResultArtifact{}, err
		}
		return oneArtifact(t)(v2.DecodeResultArtifacts(rec))
	}
	run := func(t *testing.T, cfg Config, node *physical.Retention) (v2.ResultArtifact, error) {
		return runLogged(t, cfg, node, log.NewNopLogger())
	}

	expired := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	retained := expired.Add(metastore.MetastoreWindowSize)
	cutoff := retained
	newBucket := func(t *testing.T) objstore.Bucket {
		t.Helper()
		bucket := objstore.NewInMemBucket()
		for _, window := range []time.Time{expired, retained} {
			require.NoError(t, bucket.Upload(t.Context(), metastore.TableOfContentsPath("t1", window), bytes.NewReader([]byte("toc"))))
		}
		return bucket
	}
	requireExists := func(t *testing.T, bucket objstore.Bucket, window time.Time, want bool) {
		t.Helper()
		ok, err := bucket.Exists(t.Context(), metastore.TableOfContentsPath("t1", window))
		require.NoError(t, err)
		require.Equal(t, want, ok)
	}

	t.Run("deletes the expired ToCs of the tenant, logs each deleted ToC, and reports the ToC directory", func(t *testing.T) {
		bucket := newBucket(t)
		var logs bytes.Buffer

		artifact, err := runLogged(t, Config{IndexBucket: bucket}, &physical.Retention{Tenant: "t1", Cutoff: cutoff, Delete: true}, log.NewLogfmtLogger(&logs))
		require.NoError(t, err)
		require.Equal(t, v2.ResultArtifact{Path: metastore.TocPrefix}, artifact)
		requireExists(t, bucket, expired, false)
		requireExists(t, bucket, retained, true)
		require.Contains(t, logs.String(), `tenant=t1 msg="deleted expired ToC" path=`+metastore.TableOfContentsPath("t1", expired))
		require.Contains(t, logs.String(), `msg="retention task finished" dry_run=false cutoff=2026-11-01T12:00:00Z expired_tocs=1 deleted_tocs=1`)
	})

	t.Run("deletes nothing and logs a summary of the expired ToCs in a dry run", func(t *testing.T) {
		bucket := newBucket(t)
		var logs bytes.Buffer

		_, err := runLogged(t, Config{IndexBucket: bucket}, &physical.Retention{Tenant: "t1", Cutoff: cutoff}, log.NewLogfmtLogger(&logs))
		require.NoError(t, err)
		requireExists(t, bucket, expired, true)
		require.Contains(t, logs.String(), `msg="retention task finished" dry_run=true cutoff=2026-11-01T12:00:00Z expired_tocs=1 deleted_tocs=0`)
		require.Contains(t, logs.String(), "oldest_window=2026-11-01T00:00:00Z newest_window=2026-11-01T00:00:00Z")
	})

	t.Run("fails and logs a summary when the delete of an expired ToC fails", func(t *testing.T) {
		bucket := &failingIndexBucket{Bucket: newBucket(t), failDelete: metastore.TableOfContentsPath("t1", expired)}
		var logs bytes.Buffer

		_, err := runLogged(t, Config{IndexBucket: bucket}, &physical.Retention{Tenant: "t1", Cutoff: cutoff, Delete: true}, log.NewLogfmtLogger(&logs))
		require.ErrorContains(t, err, "deleting ToC "+bucket.failDelete)
		require.Contains(t, logs.String(), `msg="retention task finished" dry_run=false cutoff=2026-11-01T12:00:00Z expired_tocs=1 deleted_tocs=0`)
	})

	t.Run("logs each deleted ToC and the error when another delete fails", func(t *testing.T) {
		older := expired.Add(-metastore.MetastoreWindowSize)
		inner := newBucket(t)
		require.NoError(t, inner.Upload(t.Context(), metastore.TableOfContentsPath("t1", older), bytes.NewReader([]byte("toc"))))
		bucket := &failingIndexBucket{Bucket: inner, failDelete: metastore.TableOfContentsPath("t1", older)}
		var logs bytes.Buffer

		_, err := runLogged(t, Config{IndexBucket: bucket}, &physical.Retention{Tenant: "t1", Cutoff: cutoff, Delete: true}, log.NewLogfmtLogger(&logs))
		require.ErrorContains(t, err, "deleting ToC "+bucket.failDelete)
		require.Contains(t, logs.String(), `msg="deleted expired ToC" path=`+metastore.TableOfContentsPath("t1", expired))
		require.Contains(t, logs.String(), "expired_tocs=2 deleted_tocs=1")
		require.Contains(t, logs.String(), `err="deleting ToC `+bucket.failDelete)
		requireExists(t, bucket, older, true)
		requireExists(t, bucket, expired, false)
	})

	t.Run("fails and logs a warning when the listing of the ToCs fails", func(t *testing.T) {
		bucket := &failingIndexBucket{Bucket: newBucket(t), failIterDir: metastore.TocPrefix}
		var logs bytes.Buffer

		_, err := runLogged(t, Config{IndexBucket: bucket}, &physical.Retention{Tenant: "t1", Cutoff: cutoff}, log.NewLogfmtLogger(&logs))
		require.ErrorContains(t, err, "retention: listing ToCs: injected failure")
		require.Contains(t, logs.String(), `tenant=t1 msg="retention task failed to find the expired ToCs" dry_run=true`)
	})

	t.Run("fails a plan with a cutoff in the future as malformed and deletes nothing", func(t *testing.T) {
		bucket := newBucket(t)

		_, err := run(t, Config{IndexBucket: bucket}, &physical.Retention{Tenant: "t1", Cutoff: time.Now().Add(time.Hour), Delete: true})
		require.ErrorContains(t, err, "retention: malformed plan: cutoff")
		requireExists(t, bucket, expired, true)
		requireExists(t, bucket, retained, true)
	})

	t.Run("fails a plan without a tenant as malformed", func(t *testing.T) {
		_, err := run(t, Config{IndexBucket: newBucket(t)}, &physical.Retention{Cutoff: cutoff})
		require.ErrorContains(t, err, "retention: malformed plan: empty tenant")
	})

	t.Run("fails a plan without a cutoff as malformed", func(t *testing.T) {
		_, err := run(t, Config{IndexBucket: newBucket(t)}, &physical.Retention{Tenant: "t1"})
		require.ErrorContains(t, err, "retention: malformed plan: no cutoff")
	})

	t.Run("fails when no index bucket is configured", func(t *testing.T) {
		_, err := run(t, Config{}, &physical.Retention{Tenant: "t1", Cutoff: cutoff, Delete: true})
		require.ErrorContains(t, err, "retention: no index bucket configured")
	})
}

// failingIndexBucket fails every listing of the directory failIterDir, and
// every delete of the path failDelete.
type failingIndexBucket struct {
	objstore.Bucket
	failIterDir string
	failDelete  string
}

func (b *failingIndexBucket) Iter(ctx context.Context, dir string, f func(string) error, options ...objstore.IterOption) error {
	if dir == b.failIterDir {
		return errors.New("injected failure")
	}
	return b.Bucket.Iter(ctx, dir, f, options...)
}

func (b *failingIndexBucket) Delete(ctx context.Context, name string) error {
	if name == b.failDelete {
		return errors.New("injected failure")
	}
	return b.Bucket.Delete(ctx, name)
}
