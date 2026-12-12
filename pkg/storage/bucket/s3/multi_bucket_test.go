package s3

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	thanoss3 "github.com/thanos-io/objstore/providers/s3"
)

func TestMultiBucketObjects(t *testing.T) {
	ctx := t.Context()
	buckets := []objstore.Bucket{objstore.NewInMemBucket(), objstore.NewInMemBucket(), objstore.NewInMemBucket()}
	b := &multiBucket{Bucket: buckets[0], buckets: buckets}
	used := make(map[uint32]bool)
	for i := range 100 {
		name := fmt.Sprintf("tenant/chunk:%d", i)
		// Independently reproduce the legacy mapping and seed existing data.
		h := fnv.New32a()
		_, err := h.Write([]byte(name))
		require.NoError(t, err)
		index := h.Sum32() % uint32(len(buckets))
		used[index] = true
		require.NoError(t, buckets[index].Upload(ctx, name, strings.NewReader("legacy")))
		r, err := b.Get(ctx, name)
		require.NoError(t, err)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		require.Equal(t, "legacy", string(data))

		require.NoError(t, b.Upload(ctx, name, strings.NewReader("updated")))
		attrs, err := b.Attributes(ctx, name)
		require.NoError(t, err)
		require.Equal(t, int64(7), attrs.Size)
		r, err = b.GetRange(ctx, name, 1, 3)
		require.NoError(t, err)
		data, err = io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		require.Equal(t, "pda", string(data))
		require.NoError(t, b.GetAndReplace(ctx, name, func(existing io.ReadCloser) (io.ReadCloser, error) {
			require.NotNil(t, existing)
			old, err := io.ReadAll(existing)
			require.NoError(t, err)
			require.NoError(t, existing.Close())
			require.Equal(t, "updated", string(old))
			return io.NopCloser(strings.NewReader("replaced")), nil
		}))
		r, err = buckets[index].Get(ctx, name)
		require.NoError(t, err)
		data, err = io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		require.Equal(t, "replaced", string(data))
		for j, bucket := range buckets {
			exists, err := bucket.Exists(ctx, name)
			require.NoError(t, err)
			require.Equal(t, uint32(j) == index, exists)
		}
		require.NoError(t, b.Delete(ctx, name))
		exists, err := b.Exists(ctx, name)
		require.NoError(t, err)
		require.False(t, exists)
		_, err = b.Get(ctx, name)
		require.True(t, b.IsObjNotFoundErr(err))
	}
	require.Len(t, used, len(buckets))
}

func TestMultiBucketIter(t *testing.T) {
	ctx := t.Context()
	a, c := objstore.NewInMemBucket(), objstore.NewInMemBucket()
	b := &multiBucket{Bucket: a, buckets: []objstore.Bucket{a, c}}
	for _, name := range []string{"table-b/tenant/chunk", "table-a/tenant/one"} {
		require.NoError(t, a.Upload(ctx, name, strings.NewReader("data")))
	}
	for _, name := range []string{"table-c/tenant/chunk", "table-a/tenant/two"} {
		require.NoError(t, c.Upload(ctx, name, strings.NewReader("data")))
	}
	for _, tc := range []struct {
		name string
		dir  string
		opts []objstore.IterOption
		want []string
	}{
		{name: "deduplicate table prefixes", want: []string{"table-a/", "table-b/", "table-c/"}},
		{name: "deduplicate tenant prefixes", dir: "table-a/", want: []string{"table-a/tenant/"}},
		{name: "recursive", opts: []objstore.IterOption{objstore.WithRecursiveIter()}, want: []string{"table-a/tenant/one", "table-a/tenant/two", "table-b/tenant/chunk", "table-c/tenant/chunk"}},
		{name: "empty", dir: "missing/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var names []string
			require.NoError(t, b.Iter(ctx, tc.dir, func(name string) error {
				names = append(names, name)
				return nil
			}, tc.opts...))
			require.Equal(t, tc.want, names)
			names = nil
			require.NoError(t, b.IterWithAttributes(ctx, tc.dir, func(attrs objstore.IterObjectAttributes) error {
				names = append(names, attrs.Name)
				return nil
			}, tc.opts...))
			require.Equal(t, tc.want, names)
		})
	}
	wantErr := errors.New("callback failed")
	require.ErrorIs(t, b.Iter(ctx, "", func(string) error { return wantErr }), wantErr)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, b.Iter(canceled, "", func(string) error { t.Fatal("unexpected callback"); return nil }), context.Canceled)
}

func TestMultiBucketConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		want []string
	}{
		{name: "single", cfg: Config{BucketName: "one"}, want: []string{"one"}},
		{name: "multiple", cfg: Config{BucketNames: "two,one"}, want: []string{"two", "one"}},
		{name: "conflict", cfg: Config{BucketName: "one", BucketNames: "two"}},
		{name: "empty entry", cfg: Config{BucketNames: "one,,two"}},
		{name: "trailing comma", cfg: Config{BucketNames: "one,"}},
		{name: "duplicate", cfg: Config{BucketNames: "one,one"}},
		{name: "whitespace", cfg: Config{BucketNames: "one, two"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names, err := tc.cfg.bucketNames()
			if tc.want == nil {
				require.Error(t, err)
				require.Error(t, tc.cfg.Validate())
				_, err = NewBucketClient(tc.cfg, "test", log.NewNopLogger(), nil)
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, names)
		})
	}
	require.Error(t, (&Config{BucketNames: "one,two", Endpoint: "two.s3.example.com"}).Validate())
}

func TestNewMultiBucketClient(t *testing.T) {
	var cfg Config
	f := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg.RegisterFlagsWithPrefix("test.", f)
	require.NoError(t, f.Parse([]string{"-test.s3.bucket-names=second,first", "-test.s3.region=us-east-1", "-test.s3.endpoint=s3.example.com"}))
	require.NoError(t, cfg.Validate())
	bucket, err := NewBucketClient(cfg, "test", log.NewNopLogger(), nil)
	require.NoError(t, err)
	multi, ok := bucket.(*multiBucket)
	require.True(t, ok)
	require.Equal(t, "second,first", multi.Name())
	require.NoError(t, multi.Close())
	reader, err := NewBucketReaderClient(cfg, "test", log.NewNopLogger(), nil)
	require.NoError(t, err)
	readMulti, ok := reader.(*multiBucket)
	require.True(t, ok)
	require.NoError(t, readMulti.Close())
	cfg.BucketNames = ""
	cfg.BucketName = "single"
	bucket, err = NewBucketClient(cfg, "test", log.NewNopLogger(), nil)
	require.NoError(t, err)
	_, ok = bucket.(*multiBucket)
	require.False(t, ok)
	require.Equal(t, "single", bucket.Name())
	require.NoError(t, bucket.Close())
}

func TestMultiBucketStorageClass(t *testing.T) {
	requests := make(chan http.Header, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		requests <- r.Header.Clone()
		w.Header().Set("ETag", `"test-etag"`)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	var cfg Config
	cfg.RegisterFlags(flag.NewFlagSet("test", flag.ContinueOnError))
	cfg.Endpoint = strings.TrimPrefix(server.URL, "http://")
	cfg.Insecure = true
	cfg.Region = "us-east-1"
	cfg.AccessKeyID = "test-access-key"
	require.NoError(t, cfg.SecretAccessKey.Set("test-secret-key"))
	cfg.BucketNames = "first,second,third"
	cfg.BucketLookupType = thanoss3.PathLookup
	cfg.StorageClass = "STANDARD_IA"
	bucket, err := NewBucketClient(cfg, "test", log.NewNopLogger(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	// Exercise each real Thanos client: its constructor consumes the metadata
	// header and its uploader must retain the resulting storage class.
	for _, member := range bucket.(*multiBucket).buckets {
		t.Run(member.Name(), func(t *testing.T) {
			require.NoError(t, member.Upload(t.Context(), "object", strings.NewReader("data")))
			require.Equal(t, cfg.StorageClass, (<-requests).Get(awsStorageClassHeader))
		})
	}
}

type failingBucket struct {
	objstore.Bucket
	err    error
	closed bool
}

func (b *failingBucket) Iter(context.Context, string, func(string) error, ...objstore.IterOption) error {
	return b.err
}

func (b *failingBucket) IterWithAttributes(context.Context, string, func(objstore.IterObjectAttributes) error, ...objstore.IterOption) error {
	return b.err
}

func (b *failingBucket) Close() error {
	b.closed = true
	return b.err
}

func TestMultiBucketFailures(t *testing.T) {
	a := &failingBucket{Bucket: objstore.NewInMemBucket(), err: errors.New("first bucket failed")}
	c := &failingBucket{Bucket: objstore.NewInMemBucket(), err: errors.New("second bucket failed")}
	b := &multiBucket{Bucket: a, buckets: []objstore.Bucket{a, c}}
	require.ErrorIs(t, b.Iter(t.Context(), "", func(string) error { t.Fatal("unexpected callback"); return nil }), a.err)
	require.ErrorIs(t, b.IterWithAttributes(t.Context(), "", func(objstore.IterObjectAttributes) error { t.Fatal("unexpected callback"); return nil }), a.err)
	err := b.Close()
	require.ErrorIs(t, err, a.err)
	require.ErrorIs(t, err, c.err)
	require.True(t, a.closed)
	require.True(t, c.closed)
}
