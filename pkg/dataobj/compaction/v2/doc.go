// Package compactionv2 plans K-way compaction from sections with inclusive
// ordering-key bounds. CalculateRuns keeps units, by default physical objects,
// intact while forming strict merge inputs. SizeLeveledStrategy groups runs of
// one size level into merges of K runs, and Plan batches runs into tasks that
// each produce one output sequence.
package compactionv2
