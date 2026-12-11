package ingester

// A position is where an entry is in its Kafka partition: the offset of its
// record, and its index among the entries of the record. Distributors write
// one stream per record (see kafka.Encode), and chunks can be cut within a
// record, so an offset alone can't tell where a chunk starts. The index counts
// every entry of the record, discarded ones included, so it's the same
// whenever the record is read again.
//
// Only instances that track positions (see instance.trackPositions) keep them.
type position struct {
	offset int64
	index  int
}

// before reports whether p comes before q.
func (p position) before(q position) bool {
	return p.offset < q.offset || (p.offset == q.offset && p.index < q.index)
}

// recordEnd returns the position after the n entries of the record at offset.
func recordEnd(offset int64, n int) position {
	return position{offset: offset, index: n}
}

// skip returns how many of the first entries of the record at offset, which
// holds n entries, come before p.
func (p position) skip(offset int64, n int) int {
	switch {
	case offset < p.offset:
		return n
	case offset > p.offset:
		return 0
	default:
		return min(p.index, n)
	}
}

// pushPositions maps the entries a push stores to their positions.
type pushPositions struct {
	offset int64
	// first is the index in the record of the push's first entry. The entries
	// before it were skipped.
	first int
	// kept holds, for each entry validateEntries kept, its index among the
	// push's entries.
	kept []int
}

// at returns the position of the i-th entry validateEntries kept.
func (p *pushPositions) at(i int) position {
	return position{offset: p.offset, index: p.first + p.kept[i]}
}
