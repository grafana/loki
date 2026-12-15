package retention

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
)

var (
	window0 = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	window1 = window0.Add(metastore.MetastoreWindowSize)
	window2 = window1.Add(metastore.MetastoreWindowSize)
	window3 = window2.Add(metastore.MetastoreWindowSize)
)

func putToC(t *testing.T, bucket objstore.Bucket, tenant string, window time.Time) {
	t.Helper()
	require.NoError(t, bucket.Upload(t.Context(), metastore.TableOfContentsPath(tenant, window), bytes.NewReader([]byte("toc"))))
}

func requireToCExists(t *testing.T, bucket objstore.Bucket, tenant string, window time.Time, want bool) {
	t.Helper()
	ok, err := bucket.Exists(t.Context(), metastore.TableOfContentsPath(tenant, window))
	require.NoError(t, err)
	require.Equal(t, want, ok, "ToC of %s for window %s", tenant, window)
}

func TestFindExpired(t *testing.T) {
	t.Run("returns the windows of the tenant that end at or before the cutoff, oldest first", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		for _, window := range []time.Time{window2, window0, window1, window3} {
			putToC(t, bucket, "a", window)
		}

		expired, err := FindExpired(t.Context(), bucket, "a", window2)
		require.NoError(t, err)
		require.Equal(t, []time.Time{window0, window1}, expired.Windows())
	})

	t.Run("does not return the window that holds the cutoff", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		putToC(t, bucket, "a", window0)

		expired, err := FindExpired(t.Context(), bucket, "a", window1.Add(-time.Nanosecond))
		require.NoError(t, err)
		require.Empty(t, expired.Windows())
	})

	t.Run("skips the expired windows that hold only ToCs of other tenants", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		putToC(t, bucket, "a", window1)
		putToC(t, bucket, "b", window0)
		putToC(t, bucket, "b", window1)

		expired, err := FindExpired(t.Context(), bucket, "a", window3)
		require.NoError(t, err)
		require.Equal(t, []time.Time{window1}, expired.Windows())
	})

	t.Run("returns no windows when the bucket has no ToCs", func(t *testing.T) {
		expired, err := FindExpired(t.Context(), objstore.NewInMemBucket(), "a", window3)
		require.NoError(t, err)
		require.Empty(t, expired.Windows())
	})

	t.Run("returns an error when a ToC directory is not a window", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		require.NoError(t, bucket.Upload(t.Context(), metastore.TocPrefix+"not-a-window/a/toc.toc", bytes.NewReader([]byte("toc"))))

		_, err := FindExpired(t.Context(), bucket, "a", window3)
		require.ErrorContains(t, err, "is not a window")
	})

	t.Run("returns an error when the listing fails", func(t *testing.T) {
		bucket := &failingBucket{Bucket: objstore.NewInMemBucket(), failIterDir: metastore.TocPrefix}
		putToC(t, bucket, "a", window0)

		_, err := FindExpired(t.Context(), bucket, "a", window3)
		require.ErrorContains(t, err, "listing ToCs")
		require.ErrorIs(t, err, errInjected)
	})

	t.Run("skips the ToCs of tenants whose names start with the tenant", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		putToC(t, bucket, "ab", window0)
		putToC(t, bucket, "a-b", window0)
		putToC(t, bucket, "a", window1)

		expired, err := FindExpired(t.Context(), bucket, "a", window3)
		require.NoError(t, err)
		require.Equal(t, []time.Time{window1}, expired.Windows())
	})

	t.Run("returns an error when a ToC directory after the cutoff is not a window", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		putToC(t, bucket, "a", window0)
		require.NoError(t, bucket.Upload(t.Context(), metastore.TocPrefix+"not-a-window/a/toc.toc", bytes.NewReader([]byte("toc"))))

		_, err := FindExpired(t.Context(), bucket, "a", window1)
		require.ErrorContains(t, err, "is not a window")
	})

	t.Run("skips a file directly under the ToC prefix", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		putToC(t, bucket, "a", window0)
		require.NoError(t, bucket.Upload(t.Context(), metastore.TocPrefix+"2025-01-01T00_00_00Z.toc", bytes.NewReader([]byte("toc"))))

		expired, err := FindExpired(t.Context(), bucket, "a", window3)
		require.NoError(t, err)
		require.Equal(t, []time.Time{window0}, expired.Windows())
	})

	t.Run("skips a ToC nested below the directory of the tenant", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		require.NoError(t, bucket.Upload(t.Context(), metastore.TableOfContentsWindowPrefix(window0)+"a/sub/toc.toc", bytes.NewReader([]byte("toc"))))

		expired, err := FindExpired(t.Context(), bucket, "a", window3)
		require.NoError(t, err)
		require.Empty(t, expired.Windows())
	})

	t.Run("skips the other files in the directory of the tenant", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		putToC(t, bucket, "a", window0)
		require.NoError(t, bucket.Upload(t.Context(), metastore.TableOfContentsWindowPrefix(window1)+"a/other.file", bytes.NewReader([]byte("x"))))

		expired, err := FindExpired(t.Context(), bucket, "a", window3)
		require.NoError(t, err)
		require.Equal(t, []time.Time{window0}, expired.Windows())
	})

	t.Run("returns the context error when the context is done before the listing", func(t *testing.T) {
		bucket := &contextBucket{Bucket: objstore.NewInMemBucket()}
		putToC(t, bucket, "a", window0)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		expired, err := FindExpired(ctx, bucket, "a", window3)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, expired.Windows())
	})

	t.Run("returns an error for an empty tenant", func(t *testing.T) {
		_, err := FindExpired(t.Context(), objstore.NewInMemBucket(), "", window3)
		require.ErrorContains(t, err, "tenant must not be empty")
	})

	t.Run("returns an error for a tenant with a slash", func(t *testing.T) {
		_, err := FindExpired(t.Context(), objstore.NewInMemBucket(), "a/b", window3)
		require.ErrorContains(t, err, `invalid tenant "a/b"`)
	})
}

func TestExpired_Delete(t *testing.T) {
	find := func(t *testing.T, bucket objstore.Bucket, tenant string, cutoff time.Time) Expired {
		t.Helper()
		expired, err := FindExpired(t.Context(), bucket, tenant, cutoff)
		require.NoError(t, err)
		return expired
	}

	t.Run("deletes the expired ToCs of the tenant, keeps the other ToCs, and returns the deleted paths", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		putToC(t, bucket, "a", window0)
		putToC(t, bucket, "a", window1)
		putToC(t, bucket, "a", window2)
		putToC(t, bucket, "b", window0)
		expired := find(t, bucket, "a", window2)

		deleted, err := expired.Delete(t.Context(), bucket)
		require.NoError(t, err)
		require.Equal(t, []string{metastore.TableOfContentsPath("a", window0), metastore.TableOfContentsPath("a", window1)}, deleted)

		requireToCExists(t, bucket, "a", window0, false)
		requireToCExists(t, bucket, "a", window1, false)
		requireToCExists(t, bucket, "a", window2, true)
		requireToCExists(t, bucket, "b", window0, true)
	})

	t.Run("counts a ToC that is already gone as deleted", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		putToC(t, bucket, "a", window0)
		expired := find(t, bucket, "a", window1)
		require.NoError(t, bucket.Delete(t.Context(), metastore.TableOfContentsPath("a", window0)))

		deleted, err := expired.Delete(t.Context(), bucket)
		require.NoError(t, err)
		require.Equal(t, []string{metastore.TableOfContentsPath("a", window0)}, deleted)
	})

	t.Run("deletes the other ToCs and returns an error when a delete fails", func(t *testing.T) {
		bucket := &failingBucket{Bucket: objstore.NewInMemBucket(), failDelete: metastore.TableOfContentsPath("a", window0)}
		putToC(t, bucket, "a", window0)
		putToC(t, bucket, "a", window1)
		expired := find(t, bucket, "a", window2)

		deleted, err := expired.Delete(t.Context(), bucket)
		require.ErrorContains(t, err, "deleting ToC "+bucket.failDelete)
		require.Equal(t, []string{metastore.TableOfContentsPath("a", window1)}, deleted)
		requireToCExists(t, bucket, "a", window0, true)
		requireToCExists(t, bucket, "a", window1, false)
	})

	t.Run("returns the context error and deletes nothing when the context is done", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		putToC(t, bucket, "a", window0)
		expired := find(t, bucket, "a", window1)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		deleted, err := expired.Delete(ctx, bucket)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, deleted)
		requireToCExists(t, bucket, "a", window0, true)
	})

	t.Run("reports the context error once when the context ends during a delete", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		bucket := &cancelingBucket{Bucket: objstore.NewInMemBucket(), cancel: cancel}
		putToC(t, bucket, "a", window0)
		expired := find(t, bucket, "a", window1)

		_, err := expired.Delete(ctx, bucket)
		require.ErrorIs(t, err, context.Canceled)
		require.NotContains(t, err.Error(), "deleting ToC")
	})
}

// cancelingBucket cancels the context of a delete and fails the delete with
// the context error.
type cancelingBucket struct {
	objstore.Bucket
	cancel context.CancelFunc
}

func (b *cancelingBucket) Delete(ctx context.Context, _ string) error {
	b.cancel()
	return ctx.Err()
}

// failingBucket fails every listing of the directory failIterDir, and every
// delete of the path failDelete.
type failingBucket struct {
	objstore.Bucket
	failIterDir string
	failDelete  string
}

var errInjected = errors.New("injected failure")

func (b *failingBucket) Iter(ctx context.Context, dir string, f func(string) error, options ...objstore.IterOption) error {
	if dir == b.failIterDir {
		return errInjected
	}
	return b.Bucket.Iter(ctx, dir, f, options...)
}

func (b *failingBucket) Delete(ctx context.Context, name string) error {
	if name == b.failDelete {
		return errInjected
	}
	return b.Bucket.Delete(ctx, name)
}

// contextBucket fails every listing with the context error once the context
// is done.
type contextBucket struct {
	objstore.Bucket
}

func (b *contextBucket) Iter(ctx context.Context, dir string, f func(string) error, options ...objstore.IterOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.Bucket.Iter(ctx, dir, f, options...)
}
