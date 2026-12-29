//go:build !((amd64 || arm64) && gc && !noasm && !nounsafe && !purego)

package lz4block

func compressBlockCore(dst, src []byte, table *[htSize]uint16, inUse *[htSize / 32]uint32) (di, anchor int) {
	return compressBlockCoreGo(dst, src, table, inUse)
}
