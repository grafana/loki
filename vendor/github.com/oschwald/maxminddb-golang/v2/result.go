package maxminddb

import (
	"errors"
	"math"
	"net/netip"
	"runtime"
)

const notFound uint = math.MaxUint

// Result holds the result of the database lookup. Get one from
// [Reader.Lookup], [Reader.LookupOffset], [Reader.Networks] or
// [Reader.NetworksWithin]. The zero value is not a valid Result. Its Found
// method returns true, so it cannot stand for a lookup that found nothing.
type Result struct {
	ip        netip.Addr
	err       error
	reader    *Reader
	offset    uint
	prefixLen uint8
}

// Decode decodes the record into the value that v points to. The package
// documentation describes how struct fields get their values.
//
// Decode returns the lookup error, if there was one. If the lookup found no
// record, Decode returns nil and leaves v unchanged. For a record, v must be
// a non-nil pointer.
//
// Decode returns an UnmarshalTypeError when a value of the record does not
// fit the Go type. It returns an InvalidDatabaseError when the data is
// malformed or goes over a limit, such as a maxsize tag option.
//
// Reflection decoding limits each call to 32,768 map and array children,
// where a map entry counts as two. It also limits the strings, byte slices
// and map keys that one call decodes to 2 MiB in total. A map key that a
// custom unmarshaler gets counts with its full size. Data that several
// database pointers lead to counts each time. The limits do not apply to a
// single scalar that is decoded into a typed destination. The decoder also
// returns an error when it must follow more than 100 Go pointers to reach
// the destination of one value.
//
// Custom unmarshalers control their own work and memory, and must limit
// them. Call [Reader.Verify] before you use a database that you do not trust
// with custom or low-level decoding, and do not change the file or slice
// while the Reader is in use.
func (r Result) Decode(v any) error {
	if r.err != nil {
		return r.err
	}
	if r.offset == notFound {
		return nil
	}
	if r.reader == nil || r.reader.buffer == nil {
		return errors.New("cannot call Decode on a closed database")
	}

	err := r.reader.decoder.Decode(r.offset, v)
	runtime.KeepAlive(r.reader)
	return err
}

// DecodePath decodes one value of the record into the value that v points
// to. The path leads to the value: a string selects a map key and an int
// selects an array index. A negative index counts from the end of the array,
// so -1 is the last element. An empty path selects the whole record.
//
//	var geonameID int
//	err := result.DecodePath(&geonameID, "subdivisions", 0, "geoname_id")
//
// DecodePath returns the lookup error, if there was one. It returns nil and
// leaves v unchanged if the lookup found no record, if a map does not have
// the key, or if the index is outside the array. For a record, v must be a
// non-nil pointer. A path element of the wrong type for the value, such as a
// string for an array, gives an error. The errors of [Result.Decode] apply
// to the selected value.
//
// To tell a missing value from an empty one, decode into a nil pointer:
//
//	var city *string
//	if err := result.DecodePath(&city, "city", "names", "en"); err != nil {
//		// Handle the error.
//	}
//	if city == nil {
//		// The record has no such value.
//	}
//
// The limits of [Result.Decode] cover the walk along a path that is not
// empty and the selected value together. Each map key that the walk compares
// counts with its full size.
func (r Result) DecodePath(v any, path ...any) error {
	if r.err != nil {
		return r.err
	}
	if r.offset == notFound {
		return nil
	}
	if r.reader == nil || r.reader.buffer == nil {
		return errors.New("cannot call DecodePath on a closed database")
	}
	err := r.reader.decoder.DecodePath(r.offset, path, v)
	runtime.KeepAlive(r.reader)
	return err
}

// Err provides a way to check whether there was an error during the lookup
// without calling Result.Decode. If there was an error, it will also be
// returned from Result.Decode.
func (r Result) Err() error {
	return r.err
}

// Found reports whether the Result has a record and no lookup error. It
// returns false both when the lookup found no record and when it failed, so
// check Err to tell these apart. Decoding can still fail when Found returns
// true.
func (r Result) Found() bool {
	return r.err == nil && r.offset != notFound
}

// Offset returns the offset of the record in the database. This can be
// passed to (*Reader).LookupOffset. It can also be used as a unique
// identifier for the data record in the particular database to cache the data
// record across lookups. Note that while the offset uniquely identifies the
// data record, other data in Result may differ between lookups. The offset
// is only valid for the current database version. If you update the database
// file, you must invalidate any cache associated with the previous version.
func (r Result) Offset() uintptr {
	return uintptr(r.offset)
}

// Prefix returns the netip.Prefix representing the network associated with
// the data record in the database.
func (r Result) Prefix() netip.Prefix {
	ip := r.ip
	prefixLen := int(r.prefixLen)

	if ip.Is4() {
		var isIPv4 bool
		prefixLen, isIPv4 = r.ipv4PrefixLen(prefixLen)
		if !isIPv4 {
			return netip.PrefixFrom(zeroIP, prefixLen)
		}
	}

	prefix, _ := ip.Prefix(prefixLen)
	return prefix
}

func (r Result) ipv4PrefixLen(prefixLen int) (int, bool) {
	if r.reader != nil && r.reader.hasIPv4Subtree() {
		if prefixLen < r.reader.ipv4StartBitDepth {
			return prefixLen, false
		}
		return prefixLen - r.reader.ipv4StartBitDepth, true
	}

	if prefixLen < 96 {
		return prefixLen, false
	}

	return prefixLen - 96, true
}
