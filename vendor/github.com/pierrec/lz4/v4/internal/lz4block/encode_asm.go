//go:build (amd64 || arm64) && gc && !noasm && !nounsafe && !purego

package lz4block

//go:noescape
func compressBlockCore(dst, src []byte, table *[htSize]uint16, inUse *[htSize / 32]uint32) (di, anchor int)
