//go:build !linux

package chunkbuilder

import "os"

// adviseCold does nothing outside Linux.
func adviseCold([]byte) {}

// reserve allocates nothing outside Linux, where the block store serves
// development only: a write through a mapping to a full disk faults there.
func reserve(*os.File, int64, int64) error { return nil }

// syncFS finds nothing outside Linux, which has no syncfs; each chunk file's
// own sync still reports its failed writes.
func syncFS(*os.File) error { return nil }

// copyOnWriteFS finds no filesystem outside Linux, which reserves nothing.
func copyOnWriteFS(string) (string, bool) { return "", false }

// punch frees nothing outside Linux.
func punch(*os.File, int64, int64) error { return nil }
