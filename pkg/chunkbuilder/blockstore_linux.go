package chunkbuilder

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// madvCold is MADV_COLD, from Linux 5.4, which the syscall package lacks.
const madvCold = 20

// adviseCold marks the pages of b, a part of a mapping, as unlikely to be read
// soon, so the kernel moves them to the inactive list, and the container's
// working set no longer counts them. Older kernels reject the advice, which
// changes nothing.
func adviseCold(b []byte) {
	if len(b) > 0 {
		_ = syscall.Madvise(b, madvCold)
	}
}

// reserve allocates the n bytes of f at off on disk, inside the file's size,
// so a write to them through a mapping never faults when the disk fills up:
// fallocate fails plainly instead.
func reserve(f *os.File, off, n int64) error {
	return unix.Fallocate(int(f.Fd()), 0, off, n)
}

// zfsSuperMagic is the filesystem type of ZFS, which the unix package lacks.
const zfsSuperMagic = 0x2fc12fc1

// copyOnWriteFS names the filesystem of dir if it is copy-on-write: btrfs,
// bcachefs or ZFS.
func copyOnWriteFS(dir string) (string, bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return "", false
	}
	// The type's width varies with the architecture; every magic fits in 32
	// bits.
	switch uint32(st.Type) {
	case unix.BTRFS_SUPER_MAGIC:
		return "btrfs", true
	case unix.BCACHEFS_SUPER_MAGIC:
		return "bcachefs", true
	case zfsSuperMagic:
		return "zfs", true
	}
	return "", false
}

// syncFS syncs the filesystem of dir, which reports a write of any of its
// files that failed since dir was opened or since the last syncFS, once.
func syncFS(dir *os.File) error {
	return unix.Syncfs(int(dir.Fd()))
}

// punch frees the n bytes of f at off on disk, which drops their pages from
// the page cache, and keeps the file's size. They read as zeros afterwards.
func punch(f *os.File, off, n int64) error {
	return unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, n)
}
