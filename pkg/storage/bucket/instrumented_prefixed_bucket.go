package bucket

import (
	"github.com/thanos-io/objstore"
)

// NewPrefixedBucket returns bkt scoped to prefix, with the object names of
// objstore.NewPrefixedBucket.
//
// objstore.NewPrefixedBucket hides the WithExpectedErrs method of bkt, so a
// caller cannot mark expected errors on its metrics. If bkt implements
// objstore.InstrumentedBucket, the returned bucket implements it too.
//
// NewPrefixedBucketClient builds other object names: it keeps slashes at the
// ends of prefix, and it also prefixes an empty name.
func NewPrefixedBucket(bkt objstore.Bucket, prefix string) objstore.Bucket {
	instrumented, ok := bkt.(objstore.InstrumentedBucket)
	if !ok {
		return objstore.NewPrefixedBucket(bkt, prefix)
	}
	return &instrumentedPrefixedBucket{
		Bucket:       objstore.NewPrefixedBucket(bkt, prefix),
		instrumented: instrumented,
		prefix:       prefix,
	}
}

// instrumentedPrefixedBucket is an objstore.PrefixedBucket that forwards
// WithExpectedErrs to the bucket that it wraps.
type instrumentedPrefixedBucket struct {
	objstore.Bucket
	instrumented objstore.InstrumentedBucket
	prefix       string
}

func (b *instrumentedPrefixedBucket) WithExpectedErrs(fn objstore.IsOpFailureExpectedFunc) objstore.Bucket {
	return NewPrefixedBucket(b.instrumented.WithExpectedErrs(fn), b.prefix)
}

func (b *instrumentedPrefixedBucket) ReaderWithExpectedErrs(fn objstore.IsOpFailureExpectedFunc) objstore.BucketReader {
	return b.WithExpectedErrs(fn)
}
