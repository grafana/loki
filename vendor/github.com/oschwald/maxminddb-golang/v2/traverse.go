package maxminddb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"net/netip"
	"runtime"

	"github.com/oschwald/maxminddb-golang/v2/internal/mmdberrors"
)

// Internal structure used to keep track of nodes we still need to visit.
type netNode struct {
	ip      netip.Addr
	bit     uint
	pointer uint
}

type networkOptions struct {
	includeAliasedNetworks bool
	includeEmptyNetworks   bool
	skipEmptyValues        bool
}

var (
	allIPv4 = netip.MustParsePrefix("0.0.0.0/0")
	allIPv6 = netip.MustParsePrefix("::/0")
)

// NetworksOption configures [Reader.Networks] and [Reader.NetworksWithin].
type NetworksOption func(*networkOptions)

// IncludeAliasedNetworks is an option for Networks and NetworksWithin
// that makes them iterate over aliases of the IPv4 subtree in an IPv6
// database, e.g., ::ffff:0:0/96, 2001::/32, and 2002::/16.
func IncludeAliasedNetworks() NetworksOption {
	return func(networks *networkOptions) {
		networks.includeAliasedNetworks = true
	}
}

// IncludeNetworksWithoutData is an option for Networks and NetworksWithin
// that makes them include networks without any data in the iteration.
func IncludeNetworksWithoutData() NetworksOption {
	return func(networks *networkOptions) {
		networks.includeEmptyNetworks = true
	}
}

// SkipEmptyValues is an option for Networks and NetworksWithin that makes
// them skip networks whose data is an empty map or empty array.
func SkipEmptyValues() NetworksOption {
	return func(networks *networkOptions) {
		networks.skipEmptyValues = true
	}
}

// Networks returns an iterator that can be used to traverse the networks in
// the database.
//
// Please note that a MaxMind DB may map IPv4 networks into several locations
// in an IPv6 database. This iterator will only iterate over these once by
// default. To iterate over all the IPv4 network locations, use the
// [IncludeAliasedNetworks] option.
//
// Networks without data are excluded by default. To include them, use
// [IncludeNetworksWithoutData].
//
// The number of networks has no practical limit if the search tree is
// malicious. Call [Reader.Verify] first on a database that you do not trust.
// Verify does not limit the time to decode the records of all networks, so
// also limit the number of results or the time. The iterator yields an error
// if it visits too many nodes after the last result. It does not limit the
// total number of visits. The limit grows with the number of nodes. Even a
// malicious file of tens of megabytes can block for a long time before the next
// result or the error. A check in the loop body does not run during that time.
//
// Check each Result for an error. A closed or zero-value Reader yields one
// Result with an error.
func (r *Reader) Networks(options ...NetworksOption) iter.Seq[Result] {
	if r.Metadata.IPVersion == 6 {
		return r.NetworksWithin(allIPv6, options...)
	}
	return r.NetworksWithin(allIPv4, options...)
}

// NetworksWithin returns an iterator that can be used to traverse the networks
// in the database which are contained in a given prefix.
//
// Please note that a MaxMind DB may map IPv4 networks into several locations
// in an IPv6 database. This iterator will only iterate over these once by
// default. To iterate over all the IPv4 network locations, use the
// [IncludeAliasedNetworks] option.
//
// If the provided prefix is contained within a network in the database, the
// iterator will iterate over exactly one network, the containing network, if
// the options do not exclude that network.
// A prefix inside an alias of the IPv4 subtree is an exception. For such a
// prefix, the iterator has no networks unless [IncludeAliasedNetworks] is set.
//
// Networks without data are excluded by default. To include them, use
// [IncludeNetworksWithoutData].
//
// The number of networks has no practical limit if the search tree is
// malicious. Call [Reader.Verify] first on a database that you do not trust.
// Verify does not limit the time to decode the records of all networks, so
// also limit the number of results or the time. The iterator yields an error
// if it visits too many nodes after the last result. It does not limit the
// total number of visits. The limit grows with the number of nodes. Even a
// malicious file of tens of megabytes can block for a long time before the next
// result or the error. A check in the loop body does not run during that time.
//
// Check each Result for an error. A closed or zero-value Reader and an
// invalid prefix yield one Result with an error.
func (r *Reader) NetworksWithin(prefix netip.Prefix, options ...NetworksOption) iter.Seq[Result] {
	return r.networksWithin(prefix, r.searchTreeVisitLimit(), options)
}

// networksWithin implements NetworksWithin. The iterator yields an error if it
// must visit more than visitLimit nodes to find the next result or the end.
func (r *Reader) networksWithin(
	prefix netip.Prefix,
	visitLimit uint64,
	options []NetworksOption,
) iter.Seq[Result] {
	return func(yield func(Result) bool) {
		if r.buffer == nil {
			yield(Result{
				err: errors.New("cannot call NetworksWithin on a closed database"),
			})
			return
		}
		if !prefix.IsValid() {
			yield(Result{
				err: errors.New("invalid prefix"),
			})
			return
		}
		if r.Metadata.IPVersion == 4 && prefix.Addr().Is6() {
			yield(Result{
				err: fmt.Errorf(
					"error getting networks with '%s': you attempted to use an IPv6 network in an IPv4-only database",
					prefix,
				),
			})
			return
		}

		var n networkOptions
		for _, option := range options {
			option(&n)
		}

		ip := prefix.Addr()
		netIP := ip
		stopBit := prefix.Bits()
		if ip.Is4() {
			netIP = v4ToV16(ip)
			stopBit += 96
		}

		pointer, bit, err := r.startNode(ip, stopBit, n.includeAliasedNetworks)
		if err != nil {
			yield(Result{
				ip:  ip,
				err: err,
			})
			return
		}

		networkPrefix, err := netIP.Prefix(bit)
		if err != nil {
			yield(Result{
				ip:        ip,
				prefixLen: uint8(bit),
				err:       fmt.Errorf("prefixing %s with %d: %w", netIP, bit, err),
			})
			return
		}

		nodes := make([]netNode, 0, 64)
		nodes = append(nodes,
			netNode{
				ip:      networkPrefix.Addr(),
				bit:     uint(bit),
				pointer: pointer,
			},
		)

		// If the iterator yields nothing, the caller cannot stop it. This counts
		// the node visits since the last yield, which visitLimit limits. Verify
		// applies the same limit to the whole tree, so a database that passes
		// Verify never goes above it.
		visits := uint64(0)

		for len(nodes) > 0 {
			node := nodes[len(nodes)-1]
			nodes = nodes[:len(nodes)-1]

			for {
				if node.pointer == r.Metadata.NodeCount {
					if n.includeEmptyNetworks {
						ok := yield(Result{
							ip:        mappedIP(node.ip),
							offset:    notFound,
							prefixLen: uint8(node.bit),
						})
						if !ok {
							return
						}
						visits = 0
					}
					break
				}
				// This skips IPv4 aliases without hardcoding the networks that the writer
				// currently aliases. A shared data record is not an aliased subtree.
				if !n.includeAliasedNetworks && node.pointer == r.ipv4Start &&
					r.canHaveIPv4Aliases() && !isInIPv4Subtree(node.ip) {
					break
				}

				if node.pointer > r.Metadata.NodeCount {
					offset, err := r.resolveDataPointer(node.pointer)

					// Check if we should skip empty values (only if no error)
					if err == nil && n.skipEmptyValues {
						var isEmpty bool
						isEmpty, err = r.decoder.IsEmptyValueAt(uint(offset))
						if err == nil && isEmpty {
							// Skip this empty value
							break
						}
					}

					ok := yield(Result{
						reader:    r,
						ip:        mappedIP(node.ip),
						offset:    uint(offset),
						prefixLen: uint8(node.bit),
						err:       err,
					})
					if !ok {
						return
					}
					visits = 0
					break
				}
				ipRight := node.ip.As16()
				if len(ipRight) <= int(node.bit>>3) {
					res := Result{
						ip:        mappedIP(node.ip),
						prefixLen: uint8(node.bit),
					}
					res.err = mmdberrors.NewInvalidDatabaseError(
						"invalid search tree at %s", res.Prefix(),
					)

					yield(res)

					return
				}
				ipRight[node.bit>>3] |= 1 << (7 - (node.bit % 8))

				if visits == visitLimit {
					yield(Result{
						ip:        mappedIP(node.ip),
						prefixLen: uint8(node.bit),
						err: mmdberrors.NewInvalidDatabaseError(
							"invalid search tree: no result after %d node visits",
							visitLimit,
						),
					})
					return
				}
				visits++

				baseOffset := node.pointer * r.nodeOffsetMult
				leftPointer, rightPointer, err := readNodePairBySize(
					r.buffer,
					baseOffset,
					r.Metadata.RecordSize,
				)
				if err != nil {
					yield(Result{
						ip:        mappedIP(node.ip),
						prefixLen: uint8(node.bit),
						err:       err,
					})
					return
				}

				node.bit++
				// Do not put an empty network on the stack only to skip it later.
				if rightPointer != r.Metadata.NodeCount || n.includeEmptyNetworks {
					nodes = append(nodes, netNode{
						pointer: rightPointer,
						ip:      netip.AddrFrom16(ipRight),
						bit:     node.bit,
					})
				}

				node.pointer = leftPointer
			}
		}
		runtime.KeepAlive(r)
	}
}

// startNode returns the node and depth where the iteration for a prefix
// starts.
func (r *Reader) startNode(ip netip.Addr, stopBit int, includeAliases bool) (uint, int, error) {
	// Only an IPv6 prefix outside ::/96 can start below the root of an alias.
	if includeAliases || isInIPv4Subtree(ip) || !r.canHaveIPv4Aliases() {
		return r.traverseTree(ip, 0, stopBit)
	}
	return r.startNodeSkippingAliases(ip, stopBit)
}

// canHaveIPv4Aliases returns true if the search tree has an IPv4 subtree
// that other parts of the tree can point to.
func (r *Reader) canHaveIPv4Aliases() bool {
	return r.ipv4Start != 0 && r.hasIPv4Subtree()
}

// startNodeSkippingAliases returns the node and depth where the iteration
// for an IPv6 prefix outside ::/96 starts when the iteration skips aliases.
// The caller must check canHaveIPv4Aliases first.
//
// It walks the tree as traverseTree does, but it also stops at the root of an
// alias of the IPv4 subtree. NetworksWithin skips that node. Without this
// stop, a prefix below the root of an alias starts inside the alias, where
// NetworksWithin cannot identify the alias.
func (r *Reader) startNodeSkippingAliases(ip netip.Addr, stopBit int) (uint, int, error) {
	nodeCount := r.Metadata.NodeCount
	recordSize := r.Metadata.RecordSize
	buffer := r.buffer
	// This check makes the reads in the loop safe, as in traverseTree24.
	if uint(len(buffer)) < nodeCount*(recordSize/4) {
		return 0, 0, mmdberrors.NewInvalidDatabaseError("bounds check failed during tree traversal")
	}
	ip16 := ip.As16()
	hi := binary.BigEndian.Uint64(ip16[:8])
	lo := binary.BigEndian.Uint64(ip16[8:])
	node := uint(0)
	i := 0
	for i < stopBit && node < nodeCount && node != r.ipv4Start {
		// The next bit of the address is always the top bit of hi.
		bit := uint(hi >> 63)
		hi = hi<<1 | lo>>63
		lo <<= 1
		switch recordSize {
		case 24:
			offset := node*6 + bit*3
			node = uint(buffer[offset])<<16 | uint(buffer[offset+1])<<8 | uint(buffer[offset+2])
		case 28:
			node = readNode28(buffer, node*7, bit)
		case 32:
			offset := node*8 + bit*4
			node = uint(binary.BigEndian.Uint32(buffer[offset:]))
		default:
			return 0, 0, unsupportedRecordSizeError(recordSize)
		}
		i++
	}
	return node, i, nil
}

var ipv4SubtreeBoundary = netip.MustParseAddr("::255.255.255.255").Next()

func mappedIP(ip netip.Addr) netip.Addr {
	if isInIPv4Subtree(ip) {
		return v6ToV4(ip)
	}
	return ip
}

// isInIPv4Subtree returns true if the IP is in the database's IPv4 subtree.
func isInIPv4Subtree(ip netip.Addr) bool {
	return ip.Is4() || ip.Less(ipv4SubtreeBoundary)
}

// We store IPv4 addresses at ::/96 for unclear reasons.
func v4ToV16(ip netip.Addr) netip.Addr {
	b4 := ip.As4()
	return netip.AddrFrom16([16]byte{12: b4[0], 13: b4[1], 14: b4[2], 15: b4[3]})
}

// Converts an IPv4 address embedded in IPv6 to IPv4.
func v6ToV4(ip netip.Addr) netip.Addr {
	b := ip.As16()
	return netip.AddrFrom4([4]byte(b[12:]))
}
