package bucket

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-kit/log"
	"github.com/minio/minio-go/v7"
	pkgerrors "github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	thanosfs "github.com/thanos-io/objstore/providers/filesystem"
)

func TestGetAndReplace(t *testing.T) {
	t.Run("creates the object and gives replace nil when no object is stored", func(t *testing.T) {
		bkt := objstore.NewInMemBucket()

		var gotExisting bool
		err := GetAndReplace(t.Context(), bkt, "obj", func(existing io.ReadCloser) (io.ReadCloser, error) {
			gotExisting = existing != nil
			return objstore.NopCloserWithSize(strings.NewReader("new")), nil
		})
		require.NoError(t, err)
		require.False(t, gotExisting)
		require.Equal(t, "new", readObject(t, bkt, "obj"))
	})

	t.Run("gives replace the stored object and stores the replacement", func(t *testing.T) {
		bkt := objstore.NewInMemBucket()
		require.NoError(t, bkt.Upload(t.Context(), "obj", strings.NewReader("old")))

		err := GetAndReplace(t.Context(), bkt, "obj", appendSuffix("+new"))
		require.NoError(t, err)
		require.Equal(t, "old+new", readObject(t, bkt, "obj"))
	})

	t.Run("returns a conflict and keeps the other write when another writer replaces the object during replace", func(t *testing.T) {
		bkt := objstore.NewInMemBucket()
		require.NoError(t, bkt.Upload(t.Context(), "obj", strings.NewReader("old")))

		err := GetAndReplace(t.Context(), bkt, "obj", func(existing io.ReadCloser) (io.ReadCloser, error) {
			require.NoError(t, bkt.Upload(t.Context(), "obj", strings.NewReader("other")))
			return appendSuffix("+new")(existing)
		})
		require.True(t, IsConditionalWriteConflict(err), "got error %v", err)
		require.Equal(t, "other", readObject(t, bkt, "obj"))
	})

	t.Run("returns a conflict and keeps the other write when another writer creates the object during replace", func(t *testing.T) {
		bkt := objstore.NewInMemBucket()

		err := GetAndReplace(t.Context(), bkt, "obj", func(io.ReadCloser) (io.ReadCloser, error) {
			require.NoError(t, bkt.Upload(t.Context(), "obj", strings.NewReader("other")))
			return objstore.NopCloserWithSize(strings.NewReader("new")), nil
		})
		require.True(t, IsConditionalWriteConflict(err), "got error %v", err)
		require.Equal(t, "other", readObject(t, bkt, "obj"))
	})

	t.Run("returns a conflict when another writer replaces the object between the version read and the object read", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		require.NoError(t, inner.Upload(t.Context(), "obj", strings.NewReader("old")))
		bkt := &beforeGetBucket{Bucket: inner, hook: func() {
			require.NoError(t, inner.Upload(t.Context(), "obj", strings.NewReader("other")))
		}}

		err := GetAndReplace(t.Context(), bkt, "obj", appendSuffix("+new"))
		require.True(t, IsConditionalWriteConflict(err), "got error %v", err)
		require.Equal(t, "other", readObject(t, inner, "obj"))
	})

	t.Run("returns a conflict without calling replace when another writer deletes the object between the version read and the object read", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		require.NoError(t, inner.Upload(t.Context(), "obj", strings.NewReader("old")))
		bkt := &beforeGetBucket{Bucket: inner, hook: func() {
			require.NoError(t, inner.Delete(t.Context(), "obj"))
		}}

		err := GetAndReplace(t.Context(), bkt, "obj", failIfCalled(t))
		require.True(t, IsConditionalWriteConflict(err), "got error %v", err)
	})

	t.Run("returns the Get error without calling replace or writing when reading the object fails", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		require.NoError(t, inner.Upload(t.Context(), "obj", strings.NewReader("old")))
		readErr := errors.New("read failed")
		bkt := &failingGetBucket{Bucket: inner, err: readErr}

		err := GetAndReplace(t.Context(), bkt, "obj", failIfCalled(t))
		require.ErrorIs(t, err, readErr)
		require.False(t, IsConditionalWriteConflict(err))
		require.Equal(t, "old", readObject(t, inner, "obj"))
	})

	t.Run("returns ErrConditionalWriteUnsupported without calling replace or writing when a bucket other than the filesystem bucket keeps no version", func(t *testing.T) {
		inner := objstore.NewInMemBucket()
		require.NoError(t, inner.Upload(t.Context(), "obj", strings.NewReader("old")))
		bkt := &unversionedBucket{Bucket: inner}

		err := GetAndReplace(t.Context(), bkt, "obj", failIfCalled(t))
		require.ErrorIs(t, err, ErrConditionalWriteUnsupported)
		require.Equal(t, "old", readObject(t, inner, "obj"))
	})

	t.Run("does not count a missing object or a lost conditional write as a bucket failure through prefixed buckets", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		inner := objstore.NewInMemBucket()
		bkt := NewPrefixedBucket(NewPrefixedBucket(objstore.WrapWithMetrics(inner, reg, "test"), "data"), "index")

		require.NoError(t, GetAndReplace(t.Context(), bkt, "obj", func(io.ReadCloser) (io.ReadCloser, error) {
			return objstore.NopCloserWithSize(strings.NewReader("old")), nil
		}))
		err := GetAndReplace(t.Context(), bkt, "obj", func(existing io.ReadCloser) (io.ReadCloser, error) {
			require.NoError(t, inner.Upload(t.Context(), "data/index/obj", strings.NewReader("other")))
			return appendSuffix("+new")(existing)
		})
		require.True(t, IsConditionalWriteConflict(err), "got error %v", err)
		require.Zero(t, sumMetric(t, reg, "objstore_bucket_operation_failures_total"))
		require.Positive(t, sumMetric(t, reg, "objstore_bucket_operations_total"))
	})

	t.Run("returns a conflict and does not count it as a bucket failure when S3 rejects the write with ConditionalRequestConflict", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		inner := objstore.NewInMemBucket()
		require.NoError(t, inner.Upload(t.Context(), "obj", strings.NewReader("old")))
		s3Conflict := pkgerrors.Wrap(minio.ErrorResponse{Code: "ConditionalRequestConflict", StatusCode: http.StatusConflict}, "upload s3 object")
		bkt := objstore.WrapWithMetrics(&failingUploadBucket{Bucket: inner, err: s3Conflict}, reg, "test")

		err := GetAndReplace(t.Context(), bkt, "obj", appendSuffix("+new"))
		require.ErrorIs(t, err, errObjectChanged)
		require.True(t, IsConditionalWriteConflict(err), "got error %v", err)
		require.Zero(t, sumMetric(t, reg, "objstore_bucket_operation_failures_total"))
		require.Equal(t, "old", readObject(t, inner, "obj"))
	})

	t.Run("counts a read error as a bucket failure", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		inner := objstore.NewInMemBucket()
		require.NoError(t, inner.Upload(t.Context(), "obj", strings.NewReader("old")))
		bkt := objstore.WrapWithMetrics(&failingGetBucket{Bucket: inner, err: errors.New("read failed")}, reg, "test")

		require.Error(t, GetAndReplace(t.Context(), bkt, "obj", failIfCalled(t)))
		require.Equal(t, float64(1), sumMetric(t, reg, "objstore_bucket_operation_failures_total"))
	})

	t.Run("returns the replace error without a write", func(t *testing.T) {
		bkt := objstore.NewInMemBucket()
		replaceErr := errors.New("replace failed")

		err := GetAndReplace(t.Context(), bkt, "obj", func(io.ReadCloser) (io.ReadCloser, error) {
			return nil, replaceErr
		})
		require.ErrorIs(t, err, replaceErr)
		require.False(t, IsConditionalWriteConflict(err))
		exists, err := bkt.Exists(t.Context(), "obj")
		require.NoError(t, err)
		require.False(t, exists)
	})

	t.Run("returns an error without a write when replace returns no object", func(t *testing.T) {
		bkt := objstore.NewInMemBucket()

		err := GetAndReplace(t.Context(), bkt, "obj", func(io.ReadCloser) (io.ReadCloser, error) {
			return nil, nil
		})
		require.ErrorContains(t, err, "replace returned no object")
		exists, err := bkt.Exists(t.Context(), "obj")
		require.NoError(t, err)
		require.False(t, exists)
	})

	t.Run("returns ErrConditionalWriteUnsupported without calling replace when the bucket has no conditional writes", func(t *testing.T) {
		bkt := &unconditionalBucket{Bucket: objstore.NewInMemBucket()}

		err := GetAndReplace(t.Context(), bkt, "obj", failIfCalled(t))
		require.ErrorIs(t, err, ErrConditionalWriteUnsupported)
	})

	t.Run("returns an error without a write when the replacement does not report its size", func(t *testing.T) {
		bkt := objstore.NewInMemBucket()

		err := GetAndReplace(t.Context(), bkt, "obj", func(io.ReadCloser) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("content")), nil
		})
		require.ErrorContains(t, err, "replacement does not report its size")
		require.False(t, IsConditionalWriteConflict(err))
		exists, err := bkt.Exists(t.Context(), "obj")
		require.NoError(t, err)
		require.False(t, exists)
	})

	t.Run("returns a conflict on a filesystem bucket when another writer replaces the object during replace", func(t *testing.T) {
		bkt, _ := newFilesystemBucket(t)
		require.NoError(t, bkt.Upload(t.Context(), "dir/obj", strings.NewReader("old")))

		err := GetAndReplace(t.Context(), bkt, "dir/obj", func(existing io.ReadCloser) (io.ReadCloser, error) {
			require.NoError(t, bkt.Upload(t.Context(), "dir/obj", strings.NewReader("other")))
			return appendSuffix("+new")(existing)
		})
		require.True(t, IsConditionalWriteConflict(err), "got error %v", err)
		require.Equal(t, "other", readObject(t, bkt, "dir/obj"))
	})

	t.Run("replaces the object and returns a conflict through the prefixed client stack that production builds", func(t *testing.T) {
		root := t.TempDir()
		var cfg Config
		cfg.StoragePrefix = "p"
		cfg.Filesystem.Directory = root
		client, err := NewClient(t.Context(), Filesystem, cfg, "test", log.NewNopLogger(), nil)
		require.NoError(t, err)
		if len(client.SupportedObjectUploadOptions()) == 0 {
			t.Skip("the filesystem has no extended attributes, so the filesystem bucket has no conditional writes")
		}
		bkt := NewPrefixedBucket(NewPrefixedBucket(client, "data"), "index/v0")
		direct, err := thanosfs.NewBucket(root)
		require.NoError(t, err)
		const fullName = "p/data/index/v0/obj"

		require.NoError(t, GetAndReplace(t.Context(), bkt, "obj", func(io.ReadCloser) (io.ReadCloser, error) {
			return objstore.NopCloserWithSize(strings.NewReader("old")), nil
		}))
		require.NoError(t, GetAndReplace(t.Context(), bkt, "obj", appendSuffix("+new")))
		require.Equal(t, "old+new", readObject(t, direct, fullName))

		err = GetAndReplace(t.Context(), bkt, "obj", func(existing io.ReadCloser) (io.ReadCloser, error) {
			require.NoError(t, direct.Upload(t.Context(), fullName, strings.NewReader("other")))
			return appendSuffix("+lost")(existing)
		})
		require.True(t, IsConditionalWriteConflict(err), "got error %v", err)
		require.Equal(t, "other", readObject(t, direct, fullName))
	})

	t.Run("returns an error that is not a conflict when a crashed filesystem upload left its swap file", func(t *testing.T) {
		bkt, root := newFilesystemBucket(t)
		require.NoError(t, bkt.Upload(t.Context(), "dir/obj", strings.NewReader("old")))
		require.NoError(t, os.WriteFile(filepath.Join(root, "dir", "obj.swap"), nil, 0o600))

		err := GetAndReplace(t.Context(), bkt, "dir/obj", appendSuffix("+new"))
		require.ErrorIs(t, err, fs.ErrExist)
		require.False(t, IsConditionalWriteConflict(err))
		require.Equal(t, "old", readObject(t, bkt, "dir/obj"))
	})

	t.Run("replaces a filesystem object that has no version", func(t *testing.T) {
		bkt, root := newFilesystemBucket(t)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "dir"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(root, "dir", "obj"), []byte("old"), 0o600))

		err := GetAndReplace(t.Context(), bkt, "dir/obj", appendSuffix("+new"))
		require.NoError(t, err)
		require.Equal(t, "old+new", readObject(t, bkt, "dir/obj"))
	})

	t.Run("returns a conflict and keeps the other write when another writer replaces a filesystem object that had no version during replace", func(t *testing.T) {
		bkt, root := newFilesystemBucket(t)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "dir"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(root, "dir", "obj"), []byte("old"), 0o600))

		err := GetAndReplace(t.Context(), bkt, "dir/obj", func(existing io.ReadCloser) (io.ReadCloser, error) {
			require.NoError(t, GetAndReplace(t.Context(), bkt, "dir/obj", appendSuffix("+other")))
			return appendSuffix("+new")(existing)
		})
		require.True(t, IsConditionalWriteConflict(err), "got error %v", err)
		require.Equal(t, "old+other", readObject(t, bkt, "dir/obj"))
	})
}

// newFilesystemBucket returns a filesystem bucket and its root directory. It
// skips the test if the filesystem has no extended attributes, because the
// bucket then has no conditional writes.
func newFilesystemBucket(t *testing.T) (*thanosfs.Bucket, string) {
	t.Helper()
	root := t.TempDir()
	bkt, err := thanosfs.NewBucket(root)
	require.NoError(t, err)
	if len(bkt.SupportedObjectUploadOptions()) == 0 {
		t.Skip("the filesystem has no extended attributes, so the filesystem bucket has no conditional writes")
	}
	return bkt, root
}

// sumMetric returns the sum of all series of the counter name in reg.
func sumMetric(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	var sum float64
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			sum += metric.GetCounter().GetValue()
		}
	}
	return sum
}

func appendSuffix(suffix string) func(io.ReadCloser) (io.ReadCloser, error) {
	return func(existing io.ReadCloser) (io.ReadCloser, error) {
		defer existing.Close()
		data, err := io.ReadAll(existing)
		if err != nil {
			return nil, err
		}
		return objstore.NopCloserWithSize(strings.NewReader(string(data) + suffix)), nil
	}
}

func failIfCalled(t *testing.T) func(io.ReadCloser) (io.ReadCloser, error) {
	return func(io.ReadCloser) (io.ReadCloser, error) {
		t.Fatal("replace must not be called")
		return nil, nil
	}
}

func readObject(t *testing.T, bkt objstore.BucketReader, name string) string {
	t.Helper()
	rc, err := bkt.Get(t.Context(), name)
	require.NoError(t, err)
	defer rc.Close()
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	return string(data)
}

// beforeGetBucket runs hook before each Get call.
type beforeGetBucket struct {
	objstore.Bucket
	hook func()
}

func (b *beforeGetBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	b.hook()
	return b.Bucket.Get(ctx, name)
}

// failingGetBucket returns err from every Get call.
type failingGetBucket struct {
	objstore.Bucket
	err error
}

func (b *failingGetBucket) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, b.err
}

// failingUploadBucket returns err from every Upload call without a write.
type failingUploadBucket struct {
	objstore.Bucket
	err error
}

func (b *failingUploadBucket) Upload(context.Context, string, io.Reader, ...objstore.ObjectUploadOption) error {
	return b.err
}

// unversionedBucket returns object attributes without a version.
type unversionedBucket struct {
	objstore.Bucket
}

func (b *unversionedBucket) Attributes(ctx context.Context, name string) (objstore.ObjectAttributes, error) {
	attrs, err := b.Bucket.Attributes(ctx, name)
	attrs.Version = nil
	return attrs, err
}

// unconditionalBucket supports no conditional upload option.
type unconditionalBucket struct {
	objstore.Bucket
}

func (*unconditionalBucket) SupportedObjectUploadOptions() []objstore.ObjectUploadOptionType {
	return []objstore.ObjectUploadOptionType{objstore.ContentType}
}
