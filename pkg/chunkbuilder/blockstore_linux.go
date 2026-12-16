package chunkbuilder

import "syscall"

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
