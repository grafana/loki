// Package mmdbdata decodes individual MaxMind DB values. Use maxminddb.Reader
// for IP lookups. This package is for the custom decoding of a type.
//
// # Custom unmarshalers
//
// A type with custom decoding implements CursorUnmarshaler:
//
//	type Label string
//
//	func (label *Label) UnmarshalMaxMindDBCursor(
//		cursor mmdbdata.Cursor,
//	) (mmdbdata.Cursor, error) {
//		value, next, err := cursor.ReadString()
//		if err != nil {
//			return mmdbdata.Cursor{}, mmdbdata.NormalizeUnmarshalError[Label](err)
//		}
//		*label = Label(value)
//		return next, nil
//	}
//
// maxminddb.Reader calls the method instead of reflection decoding. The older
// Unmarshaler interface remains supported throughout v2 but is deprecated and
// planned for removal in v3. When a type implements both interfaces,
// CursorUnmarshaler takes precedence.
//
// Each cursor read returns the cursor just after the value that it read. The
// method returns the cursor after the whole value, so that the caller can go
// on without reading the value a second time. The Cursor, MapReader,
// MapCursor and SliceCursor types also support the code that the
// maxminddb-gen command generates. For a struct, generate the method with
// that command instead of writing it by hand.
//
// # Direct Decoder usage
//
// A Decoder reads values from a buffer of encoded MaxMind DB data. Offsets
// start at the first byte of the buffer:
//
//	func readString(buffer []byte, offset uint) (string, error) {
//		return mmdbdata.NewDecoder(buffer, offset).ReadString()
//	}
package mmdbdata
