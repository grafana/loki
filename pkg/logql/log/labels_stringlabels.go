//go:build !slicelabels && !dedupelabels

package log

import (
	"github.com/cespare/xxhash/v2"
	"github.com/prometheus/prometheus/model/labels"
)

// hashBufferSize is the size in bytes of the buffer that HashSorted encodes labels into.
//
// A label encodes to len(name)+len(value)+2 bytes. A label set that encodes to
// hashBufferSize bytes or more goes through the Write API of xxhash instead.
// This changes the speed, not the hash.
const hashBufferSize = 1024

// hashesOnStack is the number of HashSorted calls per hasher that hash in a stack array.
// The next call allocates the scratch buffer.
//
// The allocation costs about as much as zeroing a stack array hashesOnStack times.
// A hasher that is called at most hashesOnStack times never allocates.
const hashesOnStack = 8

// hashSep matches the separator byte labels.StableHash uses internally
// (vendor/github.com/prometheus/prometheus/model/labels/labels_common.go's
// sep = '\xff') - duplicated here because it's not public.
const hashSep = 0xff

// hasher computes hashes for label sets.
//
// A hasher is not safe for concurrent use.
//
// The zero value is ready to use.
type hasher struct {
	// scratch is the buffer that HashSorted uses from call hashesOnStack+1 on.
	// It is nil before that call. Reuse skips the zeroing that a stack array needs.
	scratch []byte
	// hashes counts the calls that hashed in a stack array. It stops at hashesOnStack.
	hashes uint8
}

// newHasher returns a hasher that is ready to use.
func newHasher() hasher {
	return hasher{}
}

// Hash computes a hash of lbs.
// It is not guaranteed to be stable across different Loki processes or versions.
func (h *hasher) Hash(lbs labels.Labels) uint64 {
	// We use Hash() here because there's no performance advantage to using HashWithoutLabels() with stringlabels.
	// The results from Hash(l) and HashWithoutLabels(l, []string{}) are different with stringlabels, so using Hash
	// here also simplifies our tests.
	return labels.StableHash(lbs)
}

// HashSorted hashes buf in the order that it is given. If buf is sorted by
// Name, the result is the same as Hash(labels.New(buf...)). For any other
// order, the result is only good as a cache key.
func (h *hasher) HashSorted(buf []labels.Label) uint64 {
	if h.scratch == nil {
		if h.hashes < hashesOnStack {
			h.hashes++
			var stackBuf [hashBufferSize]byte
			return hashSortedInto(stackBuf[:0], buf)
		}
		h.scratch = make([]byte, 0, hashBufferSize)
	}
	return hashSortedInto(h.scratch[:0], buf)
}

// hashSortedInto returns the hash of buf, a label slice sorted by Name.
//
// It encodes buf into b, which must have length zero. The capacity of b sets the size
// at which hashing switches to the Write API of xxhash.
//
// hashSortedInto does not let b escape, so the caller can pass a stack array.
// It never grows b, so it does not allocate.
func hashSortedInto(b []byte, buf []labels.Label) uint64 {
	for i, v := range buf {
		if len(b)+len(v.Name)+len(v.Value)+2 >= cap(b) {
			// The next entry would reach cap(b). Hash the rest through the Write API,
			// so that append never grows b.
			d := xxhash.New()
			_, _ = d.Write(b)
			for _, v := range buf[i:] {
				_, _ = d.WriteString(v.Name)
				_, _ = d.Write([]byte{hashSep})
				_, _ = d.WriteString(v.Value)
				_, _ = d.Write([]byte{hashSep})
			}
			return d.Sum64()
		}
		b = append(b, v.Name...)
		b = append(b, hashSep)
		b = append(b, v.Value...)
		b = append(b, hashSep)
	}
	return xxhash.Sum64(b)
}
