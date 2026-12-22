//go:build !((amd64 || arm64) && gc && !noasm && !nounsafe && !purego)

package lz4block

func (t *hcTables[T]) next(src []byte, seqs *[hcSeqs]hcSeq, from, si, anchor, sn int, depth CompressionLevel, runAt int) (n, pos int) {
	return t.nextGo(src, seqs, from, si, anchor, sn, depth, runAt)
}
