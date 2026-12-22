package bucket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"

	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/util"
)

// ErrConditionalWriteUnsupported means that GetAndReplace cannot detect a
// concurrent writer for the object. Either the bucket lacks the IfMatch or the
// IfNotExists upload option, or it keeps no version for the object.
var ErrConditionalWriteUnsupported = errors.New("bucket does not support conditional writes")

// errObjectChanged marks an error of GetAndReplace that means another writer
// changed the object after GetAndReplace read it.
var errObjectChanged = errors.New("object changed after it was read")

// GetAndReplace replaces the object at name with the object that replace
// returns.
//
// GetAndReplace calls replace with the stored object, or with nil if no object
// is stored. replace must close a non-nil existing reader. GetAndReplace
// closes the reader that replace returns.
//
// The write succeeds only if no other writer changed the object after
// GetAndReplace read it. Otherwise GetAndReplace writes nothing and returns an
// error for which IsConditionalWriteConflict reports true. The caller can then
// call GetAndReplace again. If bkt does not support conditional writes,
// GetAndReplace returns an error that wraps ErrConditionalWriteUnsupported and
// does not call replace.
//
// On the filesystem bucket, a write that overlaps another upload of the same
// object fails with an error that is not a conflict. The caller can retry it
// like any other error.
//
// GetAndReplace reads the version of the object before the object itself. A
// write between the two reads then makes the conditional write fail, so the
// write never drops a change that replace did not see.
//
// S3 and the filesystem bucket have one exception, because they derive the
// version from the content. If another writer changes the object between the
// two reads and then stores the first content again before the write, the
// write succeeds. It drops the change that restored the first content.
//
// To prevent this, a caller must make the content of the object differ after
// every write. For example, it can store a value that increases on every
// write, such as a counter or a creation time that must always grow.
//
// The filesystem bucket stores the version of an object as a checksum in an
// extended attribute. Some objects lack that attribute. The first write to
// such an object succeeds and stores the checksum. A concurrent write that
// read the object before that first write then fails as a conflict. On other
// buckets, an object without a version makes GetAndReplace return an error
// that wraps ErrConditionalWriteUnsupported. GetAndReplace then does not call
// replace.
//
// The replacement must report its size to objstore.TryToGetSize. Otherwise
// GetAndReplace returns an error and writes nothing. The S3 bucket needs the
// size, because it sends a conditional write as a single PutObject. The check
// applies to every bucket, so a caller that omits the size fails in tests on
// the in-memory or filesystem bucket too, not only on S3.
func GetAndReplace(ctx context.Context, bkt objstore.Bucket, name string, replace func(existing io.ReadCloser) (io.ReadCloser, error)) (err error) {
	supported := bkt.SupportedObjectUploadOptions()
	if !slices.Contains(supported, objstore.IfMatch) || !slices.Contains(supported, objstore.IfNotExists) {
		return fmt.Errorf("%w: provider %s", ErrConditionalWriteUnsupported, bkt.Provider())
	}

	// A missing object and a lost conditional write are normal results of a
	// replace, so they must not count as failures in the bucket metrics.
	if instrumented, ok := bkt.(objstore.InstrumentedBucket); ok {
		bkt = instrumented.WithExpectedErrs(func(err error) bool {
			return instrumented.IsObjNotFoundErr(err) || isConditionNotMet(instrumented, err)
		})
	}

	existing, condition, err := readForReplace(ctx, bkt, name)
	if err != nil {
		return err
	}

	replacement, err := replace(existing)
	if err != nil {
		return err
	}
	if replacement == nil {
		return fmt.Errorf("replacing %s: replace returned no object", name)
	}
	defer util.CloseAndHandleError(replacement, &err)

	if _, err := objstore.TryToGetSize(replacement); err != nil {
		return fmt.Errorf("replacing %s: replacement does not report its size: %w", name, err)
	}

	err = bkt.Upload(ctx, name, replacement, condition...)
	if isConditionNotMet(bkt, err) {
		return fmt.Errorf("%w: %w", errObjectChanged, err)
	}
	return err
}

// isConditionNotMet reports whether err is an upload that bkt rejected
// because its condition did not hold. It also accepts the conflict errors of
// the S3 client that the IsConditionNotMetErr method of bkt misses.
//
// The filesystem bucket also reports fs.ErrExist as a failed condition. It
// returns that error when the swap file of another upload exists. A crashed
// upload leaves that file behind, and every later upload fails until an
// operator removes it. That error must not look like a conflict, so that
// callers log its cause.
func isConditionNotMet(bkt objstore.Bucket, err error) bool {
	return err != nil && !errors.Is(err, fs.ErrExist) && (bkt.IsConditionNotMetErr(err) || isStoreConflict(err))
}

// readForReplace returns the stored object at name, or nil if no object is
// stored. It also returns the upload options that make a later write succeed
// only if the object stays as read.
func readForReplace(ctx context.Context, bkt objstore.Bucket, name string) (io.ReadCloser, []objstore.ObjectUploadOption, error) {
	attrs, err := bkt.Attributes(ctx, name)
	if err != nil {
		if bkt.IsObjNotFoundErr(err) {
			return nil, []objstore.ObjectUploadOption{objstore.WithIfNotExists()}, nil
		}
		return nil, nil, err
	}
	if attrs.Version == nil && bkt.Provider() != objstore.FILESYSTEM {
		return nil, nil, fmt.Errorf("%w: provider %s keeps no version for %s", ErrConditionalWriteUnsupported, bkt.Provider(), name)
	}

	existing, err := bkt.Get(ctx, name)
	if err != nil {
		if bkt.IsObjNotFoundErr(err) {
			return nil, nil, fmt.Errorf("%w: deleted: %w", errObjectChanged, err)
		}
		return nil, nil, err
	}

	if attrs.Version == nil {
		// The filesystem bucket accepts any ETag condition for an object
		// without a stored checksum, and it stores one on each write. An empty
		// ETag never equals a stored checksum. So the write succeeds only if no
		// other writer stored a checksum after the read.
		return existing, []objstore.ObjectUploadOption{objstore.WithIfMatch(&objstore.ObjectVersion{Type: objstore.ETag, Value: ""})}, nil
	}
	return existing, []objstore.ObjectUploadOption{objstore.WithIfMatch(attrs.Version)}, nil
}
