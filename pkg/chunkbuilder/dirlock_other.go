//go:build !unix

package chunkbuilder

// lockDirectory locks nothing outside unix systems, where the block store
// does not run.
func lockDirectory(string) (func(), error) { return func() {}, nil }
