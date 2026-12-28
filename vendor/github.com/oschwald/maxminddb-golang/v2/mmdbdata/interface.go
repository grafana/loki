package mmdbdata

// Unmarshaler is implemented by types that can unmarshal MaxMind DB data. The
// Decoder and iterators returned by it are valid only for the duration of
// UnmarshalMaxMindDB and must not be retained by the implementation. Cursor
// values returned by Decoder.Cursor and Decoder.CursorAt are the exception;
// they follow the backing lifetime documented for Cursor.
//
// Implementations control their own traversal and allocation. When decoding an
// untrusted database, nested calls should share one aggregate per-record work
// budget covering recursion, collection entries, repeated pointer targets, and
// produced string or byte payloads. The reflection decoder's expansion guard
// is not applied inside this callback.
//
// Deprecated: Implement CursorUnmarshaler instead. Unmarshaler remains
// supported throughout v2 but is planned for removal in v3.
type Unmarshaler interface {
	UnmarshalMaxMindDB(d *Decoder) error
}

// CursorUnmarshaler is implemented by generated and handwritten decoders that
// can unmarshal directly from a Cursor. An implementation must decode the
// complete value and return the cursor just after it. The caller checks that
// the returned cursor belongs to the same decoder and comes from the cursor
// that the method got. It cannot check that the method read the whole value.
// With a MapReader, read exactly Len entries before you call End.
//
// Pass the error of a direct cursor read with the wrong kind to
// NormalizeUnmarshalError before you wrap it, so that maxminddb.Result.Decode
// returns a maxminddb.UnmarshalTypeError. When a type implements both
// CursorUnmarshaler and Unmarshaler, reflection decoding invokes
// CursorUnmarshaler.
//
// Implementations control their own traversal and allocation. When decoding an
// untrusted database, nested calls should share one aggregate per-record work
// budget covering recursion, collection entries, repeated pointer targets, and
// produced string or byte payloads. The reflection decoder's expansion guard
// is not applied inside this callback.
type CursorUnmarshaler interface {
	UnmarshalMaxMindDBCursor(cursor Cursor) (Cursor, error)
}
