package s3

import (
	"context"
	"errors"
	"hash/fnv"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/thanos-io/objstore"
)

// multiBucket presents identically configured S3 buckets as one logical bucket.
type multiBucket struct {
	objstore.Bucket
	buckets []objstore.Bucket
}

var _ objstore.Bucket = (*multiBucket)(nil)

func (b *multiBucket) bucketFor(name string) objstore.Bucket {
	// Preserve the legacy S3 client's bucketFromKey mapping.
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return b.buckets[h.Sum32()%uint32(len(b.buckets))]
}

func (b *multiBucket) Name() string {
	names := make([]string, 0, len(b.buckets))
	for _, bucket := range b.buckets {
		names = append(names, bucket.Name())
	}
	return strings.Join(names, ",")
}

func (b *multiBucket) Close() error {
	var err error
	for _, bucket := range b.buckets {
		err = errors.Join(err, bucket.Close())
	}
	return err
}

func (b *multiBucket) Upload(ctx context.Context, name string, r io.Reader, opts ...objstore.ObjectUploadOption) error {
	return b.bucketFor(name).Upload(ctx, name, r, opts...)
}

func (b *multiBucket) GetAndReplace(ctx context.Context, name string, f func(io.ReadCloser) (io.ReadCloser, error)) error {
	return b.bucketFor(name).GetAndReplace(ctx, name, f)
}

func (b *multiBucket) Delete(ctx context.Context, name string) error {
	return b.bucketFor(name).Delete(ctx, name)
}

func (b *multiBucket) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	return b.bucketFor(name).Get(ctx, name)
}

func (b *multiBucket) GetRange(ctx context.Context, name string, off, length int64) (io.ReadCloser, error) {
	return b.bucketFor(name).GetRange(ctx, name, off, length)
}

func (b *multiBucket) Exists(ctx context.Context, name string) (bool, error) {
	return b.bucketFor(name).Exists(ctx, name)
}

func (b *multiBucket) Attributes(ctx context.Context, name string) (objstore.ObjectAttributes, error) {
	return b.bucketFor(name).Attributes(ctx, name)
}

func (b *multiBucket) Iter(ctx context.Context, dir string, f func(string) error, options ...objstore.IterOption) error {
	return b.iter(ctx, func(bucket objstore.Bucket, add func(objstore.IterObjectAttributes) error) error {
		return bucket.Iter(ctx, dir, func(name string) error {
			return add(objstore.IterObjectAttributes{Name: name})
		}, options...)
	}, func(attrs objstore.IterObjectAttributes) error { return f(attrs.Name) })
}

func (b *multiBucket) IterWithAttributes(ctx context.Context, dir string, f func(objstore.IterObjectAttributes) error, options ...objstore.IterOption) error {
	return b.iter(ctx, func(bucket objstore.Bucket, add func(objstore.IterObjectAttributes) error) error {
		return bucket.IterWithAttributes(ctx, dir, add, options...)
	}, f)
}

func (b *multiBucket) iter(ctx context.Context, collect func(objstore.Bucket, func(objstore.IterObjectAttributes) error) error, f func(objstore.IterObjectAttributes) error) error {
	entries := make(map[string]objstore.IterObjectAttributes)
	for _, bucket := range b.buckets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := collect(bucket, func(attrs objstore.IterObjectAttributes) error {
			// Shared directory prefixes must be reported once (see #11317).
			if _, exists := entries[attrs.Name]; !exists {
				entries[attrs.Name] = attrs
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := f(entries[name]); err != nil {
			return err
		}
	}
	return nil
}
