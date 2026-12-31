package chunkenc

import "go.uber.org/atomic"

// earlyLineFilter is a temporary switch for a staged rollout.
var earlyLineFilter atomic.Bool

// SetEarlyLineFilter sets whether iterators over the blocks of a chunk run the leading line filters
// of a query before they resolve the structured metadata of a line. It applies to the whole
// process, and to the iterators that are created after the call. It is off by default.
func SetEarlyLineFilter(enabled bool) {
	earlyLineFilter.Store(enabled)
}
