//go:build !race

package chunkbuilder

// raceEnabled reports a build with the race detector, whose sync.Pool drops
// items at random, so allocation checks do not hold.
const raceEnabled = false
