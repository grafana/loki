// Package mmdberrors is an internal package for the errors used in
// this module.
package mmdberrors

import (
	"fmt"
	"reflect"
	"unicode/utf8"
)

// InvalidDatabaseError is returned when database data is malformed or is
// rejected by decoder structural, resource, or schema validation.
type InvalidDatabaseError struct {
	message string
}

// NewOffsetError creates an [InvalidDatabaseError] indicating that an offset
// pointed beyond the end of the database.
func NewOffsetError() InvalidDatabaseError {
	return InvalidDatabaseError{"unexpected end of database"}
}

// NewInvalidDatabaseError creates an [InvalidDatabaseError] using the
// provided format and format arguments.
func NewInvalidDatabaseError(format string, args ...any) InvalidDatabaseError {
	return InvalidDatabaseError{fmt.Sprintf(format, args...)}
}

func (e InvalidDatabaseError) Error() string {
	return e.message
}

// UnmarshalTypeError is returned when the value in the database cannot be
// assigned to the specified data type.
type UnmarshalTypeError struct {
	Type  reflect.Type
	Value string
}

// NewUnmarshalTypeStrError creates an [UnmarshalTypeError] when the string
// value cannot be assigned to a value of rType.
func NewUnmarshalTypeStrError(value string, rType reflect.Type) UnmarshalTypeError {
	return UnmarshalTypeError{
		Type:  rType,
		Value: value,
	}
}

// NewUnmarshalTypeError creates an [UnmarshalTypeError] when the value
// cannot be assigned to a value of rType.
//
// The error holds a string or a byte slice of more than 1,024 bytes in a
// short form. This includes a value of a named string or byte slice type.
// Such a value comes from the database and can be megabytes long. A value
// that implements fmt.Formatter, error or fmt.Stringer stays whole, because
// fmt calls its method.
func NewUnmarshalTypeError(value any, rType reflect.Type) UnmarshalTypeError {
	return NewUnmarshalTypeStrError(fmt.Sprintf("%v (%T)", shortenValue(value), value), rType)
}

// shortenValue returns the form of value that NewUnmarshalTypeError shows.
func shortenValue(value any) any {
	switch value.(type) {
	case fmt.Formatter, error, fmt.Stringer:
		// The method must get the whole value. A part of the value could
		// make it fail, and the plain text could show what it hides.
		return value
	default:
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.String:
		if v.Len() > maxErrorTextLen {
			return ShortenText(v.String())
		}
	case reflect.Slice:
		// A slice of a defined uint8 type is not a byte slice.
		if v.Type().Elem() == byteType && v.Len() > maxErrorTextLen {
			return fmt.Sprintf("%v...(%d bytes)", v.Bytes()[:shortenedLen], v.Len())
		}
	default:
		// The error holds any other value whole.
	}
	return value
}

var byteType = reflect.TypeFor[byte]()

const (
	maxErrorTextLen = 1024
	shortenedLen    = 64
	shortenedForm   = "%s...(%d bytes)"
)

// ShortenText returns the text of a database string for an error. For more
// than 1,024 bytes, it returns the start of the text and the length.
func ShortenText[K string | []byte](text K) string {
	if len(text) <= maxErrorTextLen {
		return string(text)
	}
	// Do not end the start of the text inside a UTF-8 sequence.
	n := shortenedLen
	for n > shortenedLen-utf8.UTFMax && !utf8.RuneStart(text[n]) {
		n--
	}
	return fmt.Sprintf(shortenedForm, text[:n], len(text))
}

func (e UnmarshalTypeError) Error() string {
	return fmt.Sprintf("maxminddb: cannot unmarshal %s into type %s", e.Value, e.Type)
}
