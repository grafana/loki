//go:build (amd64 || arm64) && gc && !noasm && !nounsafe && !purego

package lz4block

import "unsafe"

//go:noescape
func hcNext16(src *byte, hash, chain *[htSize]uint16, seqs *[hcSeqs]hcSeq, from, si, anchor, sn, depth, runAt int) (size, pos int)

//go:noescape
func hcNext32(src *byte, hash, chain *[htSize]uint32, seqs *[hcSeqs]hcSeq, from, si, anchor, sn, depth, runAt int) (size, pos int)

// next is nextGo in assembly.
func (t *hcTables[T]) next(src []byte, seqs *[hcSeqs]hcSeq, from, si, anchor, sn int, depth CompressionLevel, runAt int) (n, pos int) {
	hash, chain := unsafe.Pointer(&t.hashTable), unsafe.Pointer(&t.chainTable)
	var size int
	// The size of T is a constant in each instantiation.
	if unsafe.Sizeof(T(0)) == 2 {
		size, pos = hcNext16(&src[0], (*[htSize]uint16)(hash), (*[winSize]uint16)(chain), seqs, from, si, anchor, sn, int(depth), runAt)
	} else {
		size, pos = hcNext32(&src[0], (*[htSize]uint32)(hash), (*[winSize]uint32)(chain), seqs, from, si, anchor, sn, int(depth), runAt)
	}
	return size / int(unsafe.Sizeof(hcSeq{})), pos
}
