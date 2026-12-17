//go:build !linux

package chunkbuilder

import "os"

// adviseCold does nothing outside Linux.
func adviseCold([]byte) {}

// reserve allocates nothing outside Linux, where the block store serves
// development only: a write through a mapping to a full disk faults there.
func reserve(*os.File, int64, int64) error { return nil }

// punch frees nothing outside Linux.
func punch(*os.File, int64, int64) error { return nil }
