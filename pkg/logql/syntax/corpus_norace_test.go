//go:build !race

package syntax

// raceEnabled reports whether the race detector is on. It inflates allocation
// counts, so absolute allocation budgets do not hold under it.
const raceEnabled = false
