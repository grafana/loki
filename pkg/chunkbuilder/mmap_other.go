//go:build !unix

package chunkbuilder

import (
	"errors"
	"os"
)

var errNoMmap = errors.New("the chunk-builder's block store needs the memory-mapped files of a unix system")

func mapFile(*os.File, int) ([]byte, error) { return nil, errNoMmap }

func unmapFile([]byte) error { return nil }

// mmapSupported reports whether the block store can map files here.
func mmapSupported() error { return errNoMmap }
