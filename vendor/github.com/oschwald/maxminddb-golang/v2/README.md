# MaxMind DB Reader for Go

[![Go Reference](https://pkg.go.dev/badge/github.com/oschwald/maxminddb-golang/v2.svg)](https://pkg.go.dev/github.com/oschwald/maxminddb-golang/v2)

This Go package reads MaxMind DB (`.mmdb`) files, from MaxMind and from other
publishers. It supports version 2 of the format with a record size of 24, 28
or 32 bits.

For [GeoLite2](https://dev.maxmind.com/geoip/geolite2-free-geolocation-data)
and [GeoIP2](https://www.maxmind.com/en/geoip2-databases) databases,
[geoip2](https://github.com/oschwald/geoip2-golang) has typed records and is
built on this package.

This is not an official MaxMind API.

## Installation

The package requires Go 1.26 or later.

```bash
go get github.com/oschwald/maxminddb-golang/v2
```

If you upgrade from v1, see [MIGRATION.md](MIGRATION.md).

The examples below use `GeoLite2-City.mmdb`. You can download it for free from
[MaxMind's GeoLite page](https://dev.maxmind.com/geoip/geolite2-free-geolocation-data).

## Quick Start

```go
package main

import (
	"fmt"
	"log"
	"net/netip"

	"github.com/oschwald/maxminddb-golang/v2"
)

func main() {
	db, err := maxminddb.Open("GeoLite2-City.mmdb")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ip, err := netip.ParseAddr("81.2.69.142")
	if err != nil {
		log.Fatal(err)
	}

	var record struct {
		Country struct {
			ISOCode string            `maxminddb:"iso_code"`
			Names   map[string]string `maxminddb:"names"`
		} `maxminddb:"country"`
		City struct {
			Names map[string]string `maxminddb:"names"`
		} `maxminddb:"city"`
	}

	result := db.Lookup(ip)
	if err := result.Decode(&record); err != nil {
		log.Fatal(err)
	}
	if !result.Found() {
		fmt.Println("No record for", ip)
		return
	}

	fmt.Printf("Country: %s (%s)\n", record.Country.Names["en"], record.Country.ISOCode)
	fmt.Printf("City: %s\n", record.City.Names["en"])
}
```

When the database has no record for the address, `Decode` returns no error
and leaves `record` unchanged. `Found` reports whether there was a record.

## Using a Reader

Open one `Reader` and share it. Lookups, decoding and iteration are safe to
run from many goroutines at the same time.

Call `Close` only when every lookup, `Result` and cursor from the `Reader` is
no longer in use. `Close` must not run at the same time as any of them.

Do not change the file, or the slice passed to `OpenBytes`, while the `Reader`
is in use. To use a new version of a database, open a new `Reader`.

`Result.Offset` identifies a record in one database, so you can use it as a
cache key for decoded records. Discard the cache when you open a new version
of the database.

### Untrusted Databases

`Open` checks only the metadata and the size of the search tree. Decoding
reads only the values it needs, and it does not validate the values that it
skips. For a database from a source you do not trust, call `Verify` after
you open it and before the first lookup:

```go
if err := db.Verify(); err != nil {
	log.Fatal(err)
}
```

`Verify` reads the whole database, so it can be slow for a large file. It is
stricter than the format specification and rejects some databases that
lookups can read.

Reflection decoding also limits how much one record can expand. The
documentation of
[`Result.Decode`](https://pkg.go.dev/github.com/oschwald/maxminddb-golang/v2#Result.Decode)
has the limits.

## Decoding Records

`Decode` fills exported struct fields. A field uses its Go name as the key
unless a `maxminddb` tag gives another one. Declare only the fields you need.
The decoder skips the rest of the record.

```go
type City struct {
	Country struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
	Subdivisions []struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"subdivisions,maxsize:32"`
	Internal string `maxminddb:"-"`
}

var city City
err = db.Lookup(ip).Decode(&city)
```

- `maxminddb:"iso_code"` selects the key `iso_code`.
- `maxminddb:"-"` makes the decoder ignore the field.
- `maxsize:32` returns an error for a map or array with more than 32
  entries. For a string or bytes, the limit counts bytes.
- Options follow the name, separated by commas. Quote a name that contains a
  comma, as in `maxminddb:"'city,name'"`.

To look at a record without declaring its fields, decode into `any`.

To read one value, use `DecodePath` with the map keys and array indexes that
lead to it:

```go
var city *string
err = db.Lookup(ip).DecodePath(&city, "city", "names", "en")
if err != nil {
	log.Fatal(err)
}
if city == nil {
	fmt.Println("No English city name")
} else {
	fmt.Println(*city)
}
```

`DecodePath` leaves the destination unchanged when the record or the path
does not exist. A pointer that starts as nil shows the difference between a
missing value and an empty string.

## Iterating over Networks

`Networks` yields each network that has a record. `NetworksWithin` yields the
networks inside a prefix:

```go
prefix := netip.MustParsePrefix("81.2.69.0/24")
for result := range db.NetworksWithin(prefix) {
	var record struct {
		Country struct {
			ISOCode string `maxminddb:"iso_code"`
		} `maxminddb:"country"`
	}
	if err := result.Decode(&record); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s: %s\n", result.Prefix(), record.Country.ISOCode)
}
```

If the prefix is inside a larger network of the database, the iterator
yields that larger network.

By default, the iterators skip networks without a record and the aliases of
the IPv4 networks in an IPv6 database. `IncludeNetworksWithoutData` and
`IncludeAliasedNetworks` change this. `SkipEmptyValues` also skips records
that are an empty map or an empty array.

A small malicious database can describe an almost unlimited number of
networks. Call `Verify` before you iterate over a database that you do not
trust. `Verify` limits the number of networks, but not the time to decode the
record of each network. Also limit the number of results or the time. See
[Untrusted Databases](#untrusted-databases).

## Custom Decoding

Reflection decoding is the default and needs no setup. Two alternatives decode
without reflection:

- [`maxminddb-gen`](maxminddb-gen/README.md) generates decoding methods for
  the named structs in your package.
- A type can implement
  [`mmdbdata.CursorUnmarshaler`](https://pkg.go.dev/github.com/oschwald/maxminddb-golang/v2/mmdbdata#CursorUnmarshaler)
  by hand. The package documentation has an example.

The older `mmdbdata.Unmarshaler` interface is deprecated. It works in all of
v2 and is planned for removal in v3. See
[GitHub #224](https://github.com/oschwald/maxminddb-golang/issues/224). When
a type has both methods, the decoder calls the cursor method.

Custom decoders are not covered by the limits of reflection decoding. They
must limit their own work and memory when the database is not trusted.

## Documentation

- [Go Reference](https://pkg.go.dev/github.com/oschwald/maxminddb-golang/v2)
- [MaxMind DB File Format Specification](https://maxmind.github.io/MaxMind-DB/)

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

This is free software, licensed under the ISC License.
