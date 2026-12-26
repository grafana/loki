// Package maxminddb reads MaxMind DB (.mmdb) files, from MaxMind and from
// other publishers.
//
// Open a database with [Open] or [OpenBytes]. Then call [Reader.Lookup] with
// a netip.Addr and decode the record with [Result.Decode], or one value of
// it with [Result.DecodePath]. [Result.Found] reports whether the database
// has a record for the address:
//
//	db, err := maxminddb.Open("GeoLite2-City.mmdb")
//	if err != nil {
//		log.Fatal(err)
//	}
//	defer db.Close()
//
//	var record struct {
//		Country struct {
//			ISOCode string `maxminddb:"iso_code"`
//		} `maxminddb:"country"`
//	}
//
//	result := db.Lookup(netip.MustParseAddr("81.2.69.142"))
//	if err := result.Decode(&record); err != nil {
//		log.Fatal(err)
//	}
//	if !result.Found() {
//		fmt.Println("no record")
//		return
//	}
//	fmt.Println(record.Country.ISOCode)
//
// [Reader.Networks] and [Reader.NetworksWithin] iterate over the networks of
// a database. By default, they skip networks without a record and the
// aliases of the IPv4 networks in an IPv6 database.
//
// # Decoding records
//
// The decoder fills exported struct fields. A field uses its Go name as the
// key unless a maxminddb tag gives another one:
//
//	type City struct {
//		Subdivisions []Subdivision `maxminddb:"subdivisions,maxsize:32"`
//		Internal     string        `maxminddb:"-"`
//	}
//
// The tag "-" makes the decoder ignore the field. Options follow the name,
// separated by commas. Quote a name that contains a comma, as in
// `maxminddb:"'city,name'"`. The maxsize:N option returns an error for a map
// or array with more than N entries, or a string or bytes value with more
// than N bytes. The check comes before the decoder changes the field or
// calls a custom unmarshaler for it.
//
// An embedded struct with a name tag gets only the value of that key. An
// anonymous struct that gets a custom unmarshaler from an embedded field is
// decoded by that method as a whole. To decode the other fields of such a
// struct, give the field a name.
//
// A field or map key that the record does not have keeps its value. To start
// empty, decode into a new value. A nil any gets a map[string]any for a map,
// a []any for an array and a *big.Int for a uint128. A uintptr field gets
// the offset of the value, which [Reader.LookupOffset] accepts.
//
// # Custom decoding
//
// The maxminddb-gen command in this module generates decoding methods that
// do not use reflection. A type can also implement
// [mmdbdata.CursorUnmarshaler] by hand. The older [mmdbdata.Unmarshaler]
// interface is deprecated and planned for removal in v3. When a type has
// both methods, the decoder calls the cursor method.
//
// # Concurrent use and untrusted databases
//
// Reader lookup, decode, and iteration methods are safe to call concurrently.
// Close must not be called concurrently with other Reader or Result methods,
// or with use of Reader-backed cursors or cursor-derived traversal handles.
//
// Lookups do not validate the parts of a database that they do not read.
// Call [Reader.Verify] once on a database from a source that you do not
// trust, before the first lookup. Without Verify, the number of networks that
// [Reader.Networks] and [Reader.NetworksWithin] yield has no practical limit.
package maxminddb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/oschwald/maxminddb-golang/v2/internal/decoder"
	"github.com/oschwald/maxminddb-golang/v2/internal/mmdberrors"
)

const dataSectionSeparatorSize = 16

var metadataStartMarker = []byte("\xAB\xCD\xEFMaxMind.com")

var errInvalidIPAddress = errors.New("invalid IP address")

// A package variable keeps LookupOffset within the inlining budget.
var errLookupOffsetRange = errors.New("offset passed to LookupOffset is outside the data section")

// mmapCleanup holds the data needed to safely cleanup memory-mapped files.
type mmapCleanup struct {
	hasMapped *atomic.Bool
	data      []byte
}

// Reader holds the data corresponding to the MaxMind DB file. Its only public
// field is Metadata. Treat Metadata and its maps and slices as read-only,
// because the Reader uses them for lookups.
//
// Reader lookup, decode, and iteration methods are safe to call concurrently.
// Close must not be called concurrently with other Reader or Result methods,
// or with use of Reader-backed cursors or cursor-derived traversal handles.
type Reader struct {
	hasMappedFile     *atomic.Bool
	decoder           decoder.ReflectionDecoder
	buffer            []byte
	Metadata          Metadata
	ipv4Start         uint
	nodeOffsetMult    uint
	dataSectionSize   uint
	ipv4StartBitDepth int
}

// Metadata holds the metadata decoded from the MaxMind DB file. The MaxMind
// DB specification describes each field:
// https://maxmind.github.io/MaxMind-DB/
type Metadata struct {
	// Description contains localized database descriptions.
	// Keys are language codes (e.g., "en", "zh-CN"), values are UTF-8 descriptions.
	Description map[string]string `maxminddb:"description"`

	// DatabaseType indicates the structure of data records associated with IP addresses.
	// Names starting with "GeoIP" are reserved for MaxMind databases.
	DatabaseType string `maxminddb:"database_type"`

	// Languages lists locale codes for which this database may contain localized data.
	// Records should not contain localized data for locales not in this array.
	Languages []string `maxminddb:"languages"`

	// BinaryFormatMajorVersion is the major version of the MaxMind DB binary format.
	// Current supported version is 2.
	BinaryFormatMajorVersion uint `maxminddb:"binary_format_major_version"`

	// BinaryFormatMinorVersion is the minor version of the MaxMind DB binary format.
	// Current supported version is 0.
	BinaryFormatMinorVersion uint `maxminddb:"binary_format_minor_version"`

	// BuildEpoch contains the database build timestamp as Unix epoch seconds.
	// Use BuildTime() method for a time.Time representation.
	BuildEpoch uint `maxminddb:"build_epoch"`

	// IPVersion indicates the IP version support:
	//   4: IPv4 addresses only
	//   6: Both IPv4 and IPv6 addresses
	IPVersion uint `maxminddb:"ip_version"`

	// NodeCount is the number of nodes in the search tree.
	NodeCount uint `maxminddb:"node_count"`

	// RecordSize is the size in bits of each record in the search tree.
	// This reader supports 24, 28 and 32.
	RecordSize uint `maxminddb:"record_size"`
}

// BuildTime returns the database build time as a time.Time.
// This is a convenience method that converts the BuildEpoch field
// from Unix epoch seconds to a time.Time value.
func (m Metadata) BuildTime() time.Time {
	return time.Unix(int64(m.BuildEpoch), 0)
}

type readerOptions struct {
	disableStringCache bool
}

// ReaderOption configures [Open] and [OpenBytes].
type ReaderOption func(*readerOptions)

// DisableStringCache disables caching of repeatedly decoded strings. This
// avoids the 72 KiB cache table on 64-bit systems and storage for cached strings.
// The table is otherwise allocated on the first cache-eligible string decode.
// Disabling caching may increase allocations when records are decoded repeatedly.
func DisableStringCache() ReaderOption {
	return func(options *readerOptions) {
		options.disableStringCache = true
	}
}

// Open takes a string path to a MaxMind DB file and any options. It returns a
// Reader structure or an error. The database file is opened using a memory
// map on supported platforms. On platforms without memory map support, such
// as WebAssembly or Google App Engine, or if the memory map attempt fails
// due to lack of support from the filesystem, the database is loaded into memory.
// Do not rewrite or truncate the opened file in place while the Reader is in
// use; memory-mapped changes may become visible to it. Open a new Reader for an
// updated database.
// Open rejects invalid metadata in the same way as OpenBytes.
// Use the Close method on the Reader object to return the resources to the system.
func Open(file string, options ...ReaderOption) (*Reader, error) {
	mapFile, err := os.Open(file) // #nosec G703 -- The caller chooses the database file to open.
	if err != nil {
		return nil, err
	}
	defer mapFile.Close() //nolint:errcheck // error is generally not relevant

	stats, err := mapFile.Stat()
	if err != nil {
		return nil, err
	}

	size64 := stats.Size()
	// mmapping an empty file returns -EINVAL on Unix platforms,
	// and ERROR_FILE_INVALID on Windows.
	if size64 == 0 {
		return nil, errors.New("file is empty")
	}

	size := int(size64)
	// Check for overflow.
	if int64(size) != size64 {
		return nil, errors.New("file too large")
	}

	data, err := openMmap(mapFile, size)
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			data, err = openFallback(mapFile, size)
			if err != nil {
				return nil, err
			}
			return OpenBytes(data, options...)
		}
		return nil, err
	}

	reader, err := OpenBytes(data, options...)
	if err != nil {
		_ = munmap(data)
		return nil, err
	}

	reader.hasMappedFile.Store(true)
	cleanup := &mmapCleanup{
		data:      data,
		hasMapped: reader.hasMappedFile,
	}
	runtime.AddCleanup(reader, func(mc *mmapCleanup) {
		if mc.hasMapped.CompareAndSwap(true, false) {
			_ = munmap(mc.data)
		}
	}, cleanup)
	return reader, nil
}

func openMmap(f *os.File, size int) (data []byte, err error) {
	rawConn, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}

	cerr := rawConn.Control(func(fd uintptr) {
		data, err = mmap(int(fd), size)
	})
	if cerr != nil {
		return nil, cerr
	}

	return data, err
}

func openFallback(f *os.File, size int) (data []byte, err error) {
	data = make([]byte, size)
	_, err = io.ReadFull(f, data)
	return data, err
}

// Close returns the resources used by the database to the system. Finish
// the use of results, cursors and iterators from the Reader before you call
// Close, and do not call it concurrently with them.
func (r *Reader) Close() error {
	var err error
	// hasMappedFile is nil on a zero-value Reader.
	if r.hasMappedFile != nil && r.hasMappedFile.CompareAndSwap(true, false) {
		err = munmap(r.buffer)
	}
	r.buffer = nil
	r.decoder = decoder.ReflectionDecoder{}
	r.dataSectionSize = 0
	return err
}

// OpenBytes takes a byte slice corresponding to a MaxMind DB file and any
// options. It returns a Reader structure or an error. The Reader retains the
// provided slice; callers must not modify it while the Reader is in use. Copy
// the slice before calling OpenBytes if another component may modify it.
// OpenBytes returns an InvalidDatabaseError if the metadata has an unsupported
// binary format major version, IP version or record size, a node count too
// large for the buffer, or a repeated key in the metadata map or its
// description map.
func OpenBytes(buffer []byte, options ...ReaderOption) (*Reader, error) {
	var opts readerOptions
	for _, option := range options {
		option(&opts)
	}

	metadataStart := bytes.LastIndex(buffer, metadataStartMarker)

	if metadataStart == -1 {
		return nil, mmdberrors.NewInvalidDatabaseError(
			"error opening database: invalid MaxMind DB file",
		)
	}

	metadataStart += len(metadataStartMarker)
	reader := &Reader{
		decoder: decoder.NewWithoutStringCache(buffer[metadataStart:]),
	}
	err := reader.decoder.DecodeWithBudget(0, &reader.Metadata)
	if err != nil {
		return nil, err
	}

	err = reader.decoder.RejectRepeatedMetadataKeys(len(reader.Metadata.Description))
	if err != nil {
		return nil, err
	}

	err = validateMetadata(&reader.Metadata)
	if err != nil {
		return nil, err
	}

	// The search tree and the data section separator must fit before the
	// metadata marker. Compare by division so a large node_count cannot wrap
	// the offset arithmetic below. validateMetadata ensures nodeOffsetMult is
	// 6, 7 or 8.
	dataSectionEnd := uint(metadataStart - len(metadataStartMarker))
	nodeOffsetMult := reader.Metadata.RecordSize / 4
	if dataSectionEnd < dataSectionSeparatorSize ||
		reader.Metadata.NodeCount > (dataSectionEnd-dataSectionSeparatorSize)/nodeOffsetMult {
		return nil, mmdberrors.NewInvalidDatabaseError("the MaxMind DB contains invalid metadata")
	}

	searchTreeSize := searchTreeSizeBytes(reader.Metadata.NodeCount, reader.Metadata.RecordSize)
	dataSectionStart := searchTreeSize + dataSectionSeparatorSize
	dataSection := buffer[dataSectionStart:dataSectionEnd]
	var d decoder.ReflectionDecoder
	if opts.disableStringCache {
		d = decoder.NewWithoutStringCache(dataSection)
	} else {
		d = decoder.New(dataSection)
	}

	reader.buffer = buffer
	reader.dataSectionSize = dataSectionEnd - dataSectionStart
	reader.decoder = d
	reader.decoder.PrepareForConcurrentUse()
	reader.nodeOffsetMult = nodeOffsetMult
	reader.hasMappedFile = &atomic.Bool{}

	err = reader.setIPv4Start()
	if err != nil {
		return nil, err
	}

	return reader, nil
}

// validateMetadata rejects metadata that this reader cannot use to read the
// database.
func validateMetadata(metadata *Metadata) error {
	if metadata.BinaryFormatMajorVersion != 2 {
		return mmdberrors.NewInvalidDatabaseError(
			"unsupported binary format major version: %d",
			metadata.BinaryFormatMajorVersion,
		)
	}
	if metadata.IPVersion != 4 && metadata.IPVersion != 6 {
		return mmdberrors.NewInvalidDatabaseError(
			"unsupported IP version: %d",
			metadata.IPVersion,
		)
	}
	switch metadata.RecordSize {
	case 24, 28, 32:
	default:
		return unsupportedRecordSizeError(metadata.RecordSize)
	}
	return nil
}

func searchTreeSizeBytes(nodeCount, recordSize uint) uint {
	return nodeCount * (recordSize / 4)
}

// Lookup retrieves the database record for ip and returns a Result, which can
// be used to decode the data. A lookup error is in the Result:
// [Result.Err], [Result.Decode] and [Result.DecodePath] return it.
//
// Any zone identifier in ip is ignored and has no effect on the lookup result.
func (r *Reader) Lookup(ip netip.Addr) Result {
	if r.buffer == nil {
		return Result{err: errors.New("cannot call Lookup on a closed database")}
	}
	pointer, prefixLen, err := r.lookupPointer(ip)
	if err != nil {
		runtime.KeepAlive(r)
		return Result{
			ip:        ip,
			prefixLen: uint8(prefixLen),
			err:       err,
		}
	}
	if pointer == 0 {
		runtime.KeepAlive(r)
		return Result{
			ip:        ip,
			prefixLen: uint8(prefixLen),
			offset:    notFound,
		}
	}
	offset, err := r.resolveDataPointer(pointer)
	runtime.KeepAlive(r)
	return Result{
		reader:    r,
		ip:        ip,
		offset:    uint(offset),
		prefixLen: uint8(prefixLen),
		err:       err,
	}
}

// LookupOffset returns the Result for a data section offset of this
// database, such as a value from [Result.Offset] or from a uintptr field. The
// Result has no IP address, so [Result.Prefix] returns an invalid prefix.
//
// The Result has an error if the offset is outside the data section. The
// offset of a Result that was not found gives a Result that is not found.
// LookupOffset does not check that an offset inside the data section is the
// start of a value.
func (r *Reader) LookupOffset(offset uintptr) Result {
	if r.buffer == nil {
		return Result{err: errors.New("cannot call LookupOffset on a closed database")}
	}
	if uint(offset) >= r.dataSectionSize && uint(offset) != notFound {
		return Result{err: errLookupOffsetRange}
	}

	return Result{reader: r, offset: uint(offset)}
}

func (r *Reader) setIPv4Start() error {
	if r.Metadata.IPVersion != 6 {
		r.ipv4StartBitDepth = 96
		return nil
	}

	node, i, err := r.traverseTree(zeroIP, 0, 96)
	if err != nil {
		return err
	}
	r.ipv4Start = node
	r.ipv4StartBitDepth = i

	return nil
}

func (r *Reader) hasIPv4Subtree() bool {
	return r.Metadata.IPVersion == 4 || r.ipv4Start < r.Metadata.NodeCount
}

const (
	// minSearchTreeVisitLimit keeps small trees that share many nodes valid.
	// A walk of this many nodes takes milliseconds.
	minSearchTreeVisitLimit = 1 << 20
	// searchTreeVisitsPerNode is far above the ratio in known databases. The
	// ratio is below 4 with all IPv4 aliases, or up to about 18 if the
	// database stores identical subtrees once.
	searchTreeVisitsPerNode = 128
)

// searchTreeVisitLimit returns how many nodes a walk of all paths in the
// search tree can visit. Paths can share nodes, so without a limit the number
// of visits can grow exponentially with the depth of the tree.
func (r *Reader) searchTreeVisitLimit() uint64 {
	return max(minSearchTreeVisitLimit, searchTreeVisitsPerNode*uint64(r.Metadata.NodeCount))
}

var zeroIP = netip.MustParseAddr("::")

func (r *Reader) lookupPointer(ip netip.Addr) (uint, int, error) {
	if !ip.IsValid() {
		return 0, 0, errInvalidIPAddress
	}
	if r.Metadata.IPVersion == 4 && ip.Is6() {
		return 0, 0, fmt.Errorf(
			"error looking up '%s': you attempted to look up an IPv6 address in an IPv4-only database",
			ip.String(),
		)
	}

	node, prefixLength, err := r.traverseTree(ip, 0, 128)
	if err != nil {
		return 0, 0, err
	}

	nodeCount := r.Metadata.NodeCount
	if node > nodeCount {
		return node, prefixLength, nil
	}
	if node == nodeCount {
		// Record is empty
		return 0, prefixLength, nil
	}

	return 0, prefixLength, mmdberrors.NewInvalidDatabaseError("invalid node in search tree")
}

// readNodePairBySize reads both left (bit=0) and right (bit=1) child pointers
// for a node at the given base offset according to the record size. This reduces
// duplicate bound checks and byte fetches when both children are needed.
func readNodePairBySize(buffer []byte, baseOffset, recordSize uint) (left, right uint, err error) {
	bufferLen := uint(len(buffer))
	switch recordSize {
	case 24:
		// Each child is 3 bytes; total 6 bytes starting at baseOffset
		if !hasBufferRange(bufferLen, baseOffset, 6) {
			return 0, 0, mmdberrors.NewInvalidDatabaseError(
				"bounds check failed: insufficient buffer for 24-bit node pair read",
			)
		}
		o := baseOffset
		left = (uint(buffer[o]) << 16) | (uint(buffer[o+1]) << 8) | uint(buffer[o+2])
		o += 3
		right = (uint(buffer[o]) << 16) | (uint(buffer[o+1]) << 8) | uint(buffer[o+2])
		return left, right, nil
	case 28:
		// Left uses high nibble of shared byte, right uses low nibble.
		// Layout: [A B C S][D E F] where S provides 4 shared bits for each child
		if !hasBufferRange(bufferLen, baseOffset, 7) {
			return 0, 0, mmdberrors.NewInvalidDatabaseError(
				"bounds check failed: insufficient buffer for 28-bit node pair read",
			)
		}
		// Left child (bit=0): uses high nibble of shared byte
		shared := uint(buffer[baseOffset+3])
		left = ((shared & 0xF0) << 20) |
			(uint(buffer[baseOffset]) << 16) |
			(uint(buffer[baseOffset+1]) << 8) |
			uint(buffer[baseOffset+2])
		// Right child (bit=1): uses low nibble of shared byte, next 3 bytes
		right = ((shared & 0x0F) << 24) |
			(uint(buffer[baseOffset+4]) << 16) |
			(uint(buffer[baseOffset+5]) << 8) |
			uint(buffer[baseOffset+6])
		return left, right, nil
	case 32:
		// Each child is 4 bytes; total 8 bytes
		if !hasBufferRange(bufferLen, baseOffset, 8) {
			return 0, 0, mmdberrors.NewInvalidDatabaseError(
				"bounds check failed: insufficient buffer for 32-bit node pair read",
			)
		}
		o := baseOffset
		left = (uint(buffer[o]) << 24) |
			(uint(buffer[o+1]) << 16) |
			(uint(buffer[o+2]) << 8) |
			uint(buffer[o+3])
		o += 4
		right = (uint(buffer[o]) << 24) |
			(uint(buffer[o+1]) << 16) |
			(uint(buffer[o+2]) << 8) |
			uint(buffer[o+3])
		return left, right, nil
	default:
		return 0, 0, mmdberrors.NewInvalidDatabaseError("unsupported record size")
	}
}

func (r *Reader) traverseTree(ip netip.Addr, node uint, stopBit int) (uint, int, error) {
	switch r.Metadata.RecordSize {
	case 24:
		return r.traverseTree24(ip, node, stopBit)
	case 28:
		return r.traverseTree28(ip, node, stopBit)
	case 32:
		return r.traverseTree32(ip, node, stopBit)
	default:
		return 0, 0, unsupportedRecordSizeError(r.Metadata.RecordSize)
	}
}

func (r *Reader) traverseTree24(ip netip.Addr, node uint, stopBit int) (uint, int, error) {
	// Verify upfront that the buffer covers every possible record offset, so
	// the inner loops can omit per-iteration hasBufferRange calls and rely on
	// Go's implicit slice bounds checks (which can't be hit because of this
	// guard). OpenBytes/Open already enforces this condition, so the check is
	// only reachable when a Reader is constructed directly (e.g. by tests);
	// do not remove it as "redundant" — it is the precondition that makes the
	// inner loops safe.
	if uint(len(r.buffer)) < r.Metadata.NodeCount*6 {
		return 0, 0, mmdberrors.NewInvalidDatabaseError("bounds check failed during tree traversal")
	}
	i := 0
	if ip.Is4() {
		i = r.ipv4StartBitDepth
		node = r.ipv4Start

		if stopBit <= i {
			return node, i, nil
		}

		nodeCount := r.Metadata.NodeCount
		buffer := r.buffer
		ip4 := ip.As4()
		ipBits := binary.BigEndian.Uint32(ip4[:])
		remainingBits := min(stopBit-i, 32)

		j := 0
		for ; j < remainingBits && node < nodeCount; j++ {
			baseOffset := node * 6
			bit := uint((ipBits >> 31) & 1)
			ipBits <<= 1
			offset := baseOffset + bit*3

			node = (uint(buffer[offset]) << 16) |
				(uint(buffer[offset+1]) << 8) |
				uint(buffer[offset+2])
		}

		return node, i + j, nil
	}
	nodeCount := r.Metadata.NodeCount
	buffer := r.buffer
	ip16 := ip.As16()

	for i < stopBit && node < nodeCount {
		// Extract bits in 32-bit chunks to reduce shift/mask operations in the
		// inner loop. Because i starts at 0 and each completed chunk advances
		// by 32, i is always 32-bit aligned at the start of an iteration.
		chunk := i >> 5
		ipBits := binary.BigEndian.Uint32(ip16[chunk*4:])

		bitsToProcess := min(32, stopBit-i)
		j := 0
		for ; j < bitsToProcess && node < nodeCount; j++ {
			bit := uint((ipBits >> 31) & 1)
			ipBits <<= 1

			baseOffset := node * 6
			offset := baseOffset + bit*3

			node = (uint(buffer[offset]) << 16) |
				(uint(buffer[offset+1]) << 8) |
				uint(buffer[offset+2])
		}
		i += j
	}

	return node, i, nil
}

func (r *Reader) traverseTree28(ip netip.Addr, node uint, stopBit int) (uint, int, error) {
	// Verify upfront that the buffer covers every possible record offset, so
	// the inner loops can omit per-iteration hasBufferRange calls and rely on
	// Go's implicit slice bounds checks (which can't be hit because of this
	// guard). OpenBytes/Open already enforces this condition, so the check is
	// only reachable when a Reader is constructed directly (e.g. by tests);
	// do not remove it as "redundant" — it is the precondition that makes the
	// inner loops safe.
	if uint(len(r.buffer)) < r.Metadata.NodeCount*7 {
		return 0, 0, mmdberrors.NewInvalidDatabaseError("bounds check failed during tree traversal")
	}
	i := 0
	if ip.Is4() {
		// Fast path: skip the IPv6 prefix bits by jumping directly to the
		// IPv4 subtree root. The 32 IPv4 bits are packed into a uint32
		// (ipBits) so we can extract each next bit with a single shift,
		// avoiding the byteIdx/bitPos arithmetic the generic IPv6 path
		// needs.
		i = r.ipv4StartBitDepth
		node = r.ipv4Start

		if stopBit <= i {
			return node, i, nil
		}

		nodeCount := r.Metadata.NodeCount
		buffer := r.buffer
		ip4 := ip.As4()
		ipBits := binary.BigEndian.Uint32(ip4[:])
		// stopBit comes from the shared traverseTree signature (max 128),
		// but ipBits only holds 32 bits, so clamp before iterating.
		remainingBits := min(stopBit-i, 32)

		j := 0
		for ; j < remainingBits && node < nodeCount; j++ {
			baseOffset := node * 7
			bit := uint((ipBits >> 31) & 1)
			ipBits <<= 1
			node = readNode28(buffer, baseOffset, bit)
		}

		return node, i + j, nil
	}
	nodeCount := r.Metadata.NodeCount
	buffer := r.buffer
	ip16 := ip.As16()

	for i < stopBit && node < nodeCount {
		// Extract bits in 32-bit chunks to reduce shift/mask operations in the
		// inner loop. Because i starts at 0 and each completed chunk advances
		// by 32, i is always 32-bit aligned at the start of an iteration.
		chunk := i >> 5
		ipBits := binary.BigEndian.Uint32(ip16[chunk*4:])

		bitsToProcess := min(32, stopBit-i)
		j := 0
		for ; j < bitsToProcess && node < nodeCount; j++ {
			bit := uint((ipBits >> 31) & 1)
			ipBits <<= 1

			baseOffset := node * 7
			node = readNode28(buffer, baseOffset, bit)
		}
		i += j
	}

	return node, i, nil
}

// readNode28 reads either half of a seven-byte node with one four-byte load.
// The left half ends in the shared nibble byte; the right half starts there.
func readNode28(buffer []byte, baseOffset, bit uint) uint {
	offset := baseOffset + bit*3
	word := binary.BigEndian.Uint32(buffer[offset : offset+4])
	left := 1 - bit
	return uint((word>>(left*8))&0x00FFFFFF | (word<<(left*20))&0x0F000000)
}

func (r *Reader) traverseTree32(ip netip.Addr, node uint, stopBit int) (uint, int, error) {
	// Verify upfront that the buffer covers every possible record offset, so
	// the inner loops can omit per-iteration hasBufferRange calls and rely on
	// Go's implicit slice bounds checks (which can't be hit because of this
	// guard). OpenBytes/Open already enforces this condition, so the check is
	// only reachable when a Reader is constructed directly (e.g. by tests);
	// do not remove it as "redundant" — it is the precondition that makes the
	// inner loops safe.
	if uint(len(r.buffer)) < r.Metadata.NodeCount*8 {
		return 0, 0, mmdberrors.NewInvalidDatabaseError("bounds check failed during tree traversal")
	}
	i := 0
	if ip.Is4() {
		i = r.ipv4StartBitDepth
		node = r.ipv4Start

		if stopBit <= i {
			return node, i, nil
		}

		nodeCount := r.Metadata.NodeCount
		buffer := r.buffer
		ip4 := ip.As4()
		ipBits := binary.BigEndian.Uint32(ip4[:])
		remainingBits := min(stopBit-i, 32)

		j := 0
		for ; j < remainingBits && node < nodeCount; j++ {
			baseOffset := node * 8
			bit := uint((ipBits >> 31) & 1)
			ipBits <<= 1
			offset := baseOffset + bit*4

			node = (uint(buffer[offset]) << 24) |
				(uint(buffer[offset+1]) << 16) |
				(uint(buffer[offset+2]) << 8) |
				uint(buffer[offset+3])
		}

		return node, i + j, nil
	}
	nodeCount := r.Metadata.NodeCount
	buffer := r.buffer
	ip16 := ip.As16()

	for i < stopBit && node < nodeCount {
		// Extract bits in 32-bit chunks to reduce shift/mask operations in the
		// inner loop. Because i starts at 0 and each completed chunk advances
		// by 32, i is always 32-bit aligned at the start of an iteration.
		chunk := i >> 5
		ipBits := binary.BigEndian.Uint32(ip16[chunk*4:])

		bitsToProcess := min(32, stopBit-i)
		j := 0
		for ; j < bitsToProcess && node < nodeCount; j++ {
			bit := uint((ipBits >> 31) & 1)
			ipBits <<= 1

			baseOffset := node * 8
			offset := baseOffset + bit*4

			node = (uint(buffer[offset]) << 24) |
				(uint(buffer[offset+1]) << 16) |
				(uint(buffer[offset+2]) << 8) |
				uint(buffer[offset+3])
		}
		i += j
	}

	return node, i, nil
}

//go:noinline
func unsupportedRecordSizeError(recordSize uint) error {
	return mmdberrors.NewInvalidDatabaseError(
		"unsupported record size: %d",
		recordSize,
	)
}

func hasBufferRange(bufferLen, offset, size uint) bool {
	return size <= bufferLen && offset <= bufferLen-size
}

func (r *Reader) resolveDataPointer(pointer uint) (uintptr, error) {
	// Check for integer underflow: pointer must be greater than nodeCount + separator
	minPointer := r.Metadata.NodeCount + dataSectionSeparatorSize
	if pointer < minPointer {
		return 0, searchTreeCorruptError()
	}

	resolved := pointer - minPointer
	if resolved >= r.dataSectionSize {
		return 0, searchTreeCorruptError()
	}
	return uintptr(resolved), nil
}

//go:noinline
func searchTreeCorruptError() error {
	return mmdberrors.NewInvalidDatabaseError("the MaxMind DB file's search tree is corrupt")
}
