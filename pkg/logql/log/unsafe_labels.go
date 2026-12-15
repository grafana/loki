package log

import "github.com/prometheus/prometheus/model/labels"

// UnsafeLabels is a set of labels that the code does not own. When a call that gets them returns,
// the owner can reuse or overwrite their memory. If the call also returns a line, the owner must
// wait until the owner has finished with that line. The line can alias the labels.
//
// A callee must not use UnsafeData after the call returns. The same rule covers a label name or
// value of it, and any string that aliases UnsafeData. The callee must copy what it needs later.
// SafeCopy copies the whole set.
//
// With the slicelabels build, the owner can overwrite the slice of labels. The owner must not
// overwrite the bytes of a name or value string. A callee can copy or return labels that share
// those strings.
//
// The zero value holds no labels.
//
// UnsafeLabels is a struct, not a type alias for labels.Labels. A type alias is the same type,
// so the compiler does not tell them apart. Code can then pass the labels to any function that
// takes labels.Labels, or store them. Nothing in the code shows that.
//
// A defined type over labels.Labels needs a conversion to reach such a function. With
// slicelabels, code can still range over it, index it and take its length without any marker.
// A struct allows none of that. Each read of the labels needs UnsafeData, so every use of the
// raw labels is explicit and searchable.
type UnsafeLabels struct {
	// UnsafeData holds the labels. The name repeats the warning at each use, so a reader sees that
	// the code touches memory that it does not own.
	UnsafeData labels.Labels
}

// SafeCopy returns a copy of the labels. With the stringlabels build, the copy shares no memory
// with the original. It stays valid after the owner overwrites the original.
//
// With the slicelabels build, the copy has its own slice. It shares the name and value strings
// with the original.
func (u UnsafeLabels) SafeCopy() labels.Labels {
	return u.UnsafeData.Copy()
}
