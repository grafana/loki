//go:build arm64 && !purego && !tinygo

package xxh3

import "unsafe"

const (
	hasAVX2   = false
	hasSSE2   = false
	hasAVX512 = false
	hasNEON   = true
)

//go:noescape
func accumNEON(acc *[8]u64, data, key unsafe.Pointer, len u64)

//go:noescape
func accumBlockNEON(acc *[8]u64, data, key unsafe.Pointer)

// accumBlocksNEON accumulates and scrambles blocks of _block bytes, at least one.
//
//go:noescape
func accumBlocksNEON(acc *[8]u64, data, key unsafe.Pointer, blocks u64)

func accumAVX2(acc *[8]u64, data, key unsafe.Pointer, len u64)   { panic("unreachable") }
func accumSSE(acc *[8]u64, data, key unsafe.Pointer, len u64)    { panic("unreachable") }
func accumBlockAVX2(acc *[8]u64, data, key unsafe.Pointer)       { panic("unreachable") }
func accumBlockSSE(acc *[8]u64, data, key unsafe.Pointer)        { panic("unreachable") }
func accumAVX512(acc *[8]u64, data, key unsafe.Pointer, len u64) { panic("unreachable") }
func accumBlockAVX512(acc *[8]u64, data, key unsafe.Pointer)     { panic("unreachable") }

func accumBlocksAVX2(acc *[8]u64, data, key unsafe.Pointer, blocks u64)   { panic("unreachable") }
func accumBlocksAVX512(acc *[8]u64, data, key unsafe.Pointer, blocks u64) { panic("unreachable") }
func accumBlocksSSE(acc *[8]u64, data, key unsafe.Pointer, blocks u64)    { panic("unreachable") }

func withAVX512(cb func())  { cb() }
func withAVX2(cb func())    { cb() }
func withSSE2(cb func())    { cb() }
func withGeneric(cb func()) { cb() }
