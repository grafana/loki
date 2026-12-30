package maxminddb

import "github.com/oschwald/maxminddb-golang/v2/internal/mmdberrors"

type (
	// InvalidDatabaseError is returned when database data is malformed or is
	// rejected by decoder structural, resource, or schema validation.
	InvalidDatabaseError = mmdberrors.InvalidDatabaseError

	// UnmarshalTypeError is returned when the value in the database cannot be
	// assigned to the specified data type. It has these fields:
	//
	//	Type  reflect.Type // type of the Go destination
	//	Value string       // kind name or value from the database, for messages
	//
	// A Value of more than 1,024 bytes is shortened. Use errors.AsType or
	// errors.As to find the error behind wrappers.
	UnmarshalTypeError = mmdberrors.UnmarshalTypeError
)
