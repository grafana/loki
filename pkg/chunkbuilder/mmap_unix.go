//go:build unix

package chunkbuilder

import (
	"os"

	"golang.org/x/sys/unix"
)

// mapFile maps the first size bytes of f, which must be open for reading and
// writing, read-write and shared, so writes to the mapping go to the file.
func mapFile(f *os.File, size int) ([]byte, error) {
	return unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
}

// unmapFile unmaps b, a mapping of mapFile. Nothing may read it any more.
func unmapFile(b []byte) error {
	return unix.Munmap(b)
}

// mmapSupported reports whether the block store can map files here.
func mmapSupported() error { return nil }
