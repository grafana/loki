package mmdbdata

import (
	"reflect"

	"github.com/oschwald/maxminddb-golang/v2/internal/mmdberrors"
)

// InvalidDatabaseError is returned when database data is malformed or is
// rejected by decoder structural, resource, or schema validation. Schema
// policy failures such as maxsize and duplicate recognized fields use this
// category even when the rest of the database is otherwise readable.
type InvalidDatabaseError = mmdberrors.InvalidDatabaseError

// NewInvalidDatabaseError creates an [InvalidDatabaseError] using the
// provided format and format arguments. It is intended for generated and
// handwritten decoders that validate database structure.
func NewInvalidDatabaseError(format string, args ...any) InvalidDatabaseError {
	return mmdberrors.NewInvalidDatabaseError(format, args...)
}

// NewUnmarshalTypeError reports that value cannot be represented by T. It is
// intended for generated and handwritten decoders that perform conversions.
//
// The error holds a string or a byte slice of more than 1,024 bytes in a
// short form: the start of the value, at most 64 bytes, and the length of the
// whole value. This includes a value of a named string or byte slice type. A
// value that implements fmt.Formatter, error or fmt.Stringer stays whole.
func NewUnmarshalTypeError[T any](value any) error {
	return mmdberrors.NewUnmarshalTypeError(value, reflect.TypeFor[T]())
}

// NormalizeUnmarshalError converts a direct cursor kind mismatch to the same
// maxminddb.UnmarshalTypeError that reflection decoding into T returns. It
// preserves direct offset context and leaves nested error chains unchanged.
func NormalizeUnmarshalError[T any](err error) error {
	switch direct := err.(type) { //nolint:errorlint // Only direct mismatches are normalized.
	case UnexpectedKindError:
		return mmdberrors.NewUnmarshalTypeStrError(direct.Actual.String(), reflect.TypeFor[T]())
	case mmdberrors.ContextualError:
		mismatch, ok := direct.Err.(UnexpectedKindError) //nolint:errorlint // Preserve nested chains.
		if !ok {
			return err
		}
		direct.Err = mmdberrors.NewUnmarshalTypeStrError(
			mismatch.Actual.String(),
			reflect.TypeFor[T](),
		)
		return direct
	default:
		return err
	}
}
