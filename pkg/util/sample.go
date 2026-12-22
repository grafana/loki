package util //nolint:revive

import (
	"context"
	"encoding/binary"
	"github.com/cespare/xxhash/v2"
)

// sampleHashBufferSize is the largest labels+line pair that SampleHasher copies into its inline
// buffer. Below it, hashing one contiguous slice beats feeding xxhash in three writes. Above it
// the copy costs more than it saves and the streaming path is faster.
//
// BenchmarkSampleHashThreshold measures the two against each other, so the value can be checked
// again on other hardware. The crossover moves with the CPU, so this is one machine's answer
// rather than a universal one: it sat near 800 bytes on an Apple M3 Pro. Being off by a little
// only picks the slower of two paths that are within a few percent of each other there, so the
// value does not need to be exact.
const sampleHashBufferSize = 768

// SampleHasher computes sample deduplication hashes without allocating.
// The zero value is ready to use. A SampleHasher is not safe for concurrent use.
type SampleHasher struct {
	// Because the streaming path handles everything larger, the buffer never has to grow: a
	// SampleHasher keeps a fixed size no matter how long the lines are.
	buf     [sampleHashBufferSize]byte
	digest  xxhash.Digest
	version uint8
}

const (
	// SampleHashLegacy is the existing labels-and-line wire identity.
	SampleHashLegacy uint8 = 1
	// SampleHashV2 permits hashing from a stored body fingerprint. All sources
	// merged by a query must explicitly agree on this identity version.
	SampleHashV2 uint8 = 2
)

type sampleHashContextKey struct{}

// WithSampleHashVersion selects an internal identity contract for this query.
func WithSampleHashVersion(ctx context.Context, version uint8) context.Context {
	return context.WithValue(ctx, sampleHashContextKey{}, version)
}

// SampleHashVersionFromContext defaults to the original wire identity.
func SampleHashVersionFromContext(ctx context.Context) uint8 {
	if version, ok := ctx.Value(sampleHashContextKey{}).(uint8); ok && version == SampleHashV2 {
		return version
	}
	return SampleHashLegacy
}

// NewSampleHasher uses the explicitly negotiated query identity. Its zero value
// and UniqueSampleHash retain their original behavior for existing callers.
func NewSampleHasher(ctx context.Context) SampleHasher {
	return SampleHasher{version: SampleHashVersionFromContext(ctx)}
}

// Hash returns the deduplication hash of the sample that lblString and line identify.
func (h *SampleHasher) Hash(lblString string, line []byte) uint64 {
	if h.version == SampleHashV2 {
		return h.HashFromBodyHash(lblString, xxhash.Sum64(line))
	}
	if len(lblString)+1+len(line) <= len(h.buf) {
		b := append(h.buf[:0], lblString...)
		b = append(b, ':')
		b = append(b, line...)
		return xxhash.Sum64(b)
	}

	h.digest.Reset()
	_, _ = h.digest.WriteString(lblString)
	_, _ = h.digest.WriteString(":")
	_, _ = h.digest.Write(line)
	return h.digest.Sum64()
}

// HashFromBodyHash computes the V2 identity from a stored body fingerprint.
// Callers must negotiate V2 before merging this result with other sources.
func (h *SampleHasher) HashFromBodyHash(lblString string, bodyHash uint64) uint64 {
	if len(lblString)+9 <= len(h.buf) {
		b := append(h.buf[:0], lblString...)
		b = append(b, ':')
		b = binary.LittleEndian.AppendUint64(b, bodyHash)
		return xxhash.Sum64(b)
	}
	var fingerprint [8]byte
	binary.LittleEndian.PutUint64(fingerprint[:], bodyHash)
	h.digest.Reset()
	_, _ = h.digest.WriteString(lblString)
	_, _ = h.digest.WriteString(":")
	_, _ = h.digest.Write(fingerprint[:])
	return h.digest.Sum64()
}

// UniqueSampleHash returns the deduplication hash of the sample that lblString and line
// identify. Callers on a hot path should hold a SampleHasher and reuse it.
func UniqueSampleHash(lblString string, line []byte) uint64 {
	var h SampleHasher
	return h.Hash(lblString, line)
}
