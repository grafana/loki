//go:build !linux

package chunkbuilder

// adviseCold does nothing outside Linux.
func adviseCold([]byte) {}
