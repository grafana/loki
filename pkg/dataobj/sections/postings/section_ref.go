package postings

// SectionRef references one section: a (data object, section index) pair.
//
// A label row holds the SectionRef of the logs section that it indexes. A single physical postings
// section interleaves rows for many logs sections, and a stream-ID bit is only meaningful within
// one of them, so SectionRef is the key under which matching streams are accumulated.
//
// [Section.Ref] holds the SectionRef of the postings section itself.
type SectionRef struct {
	ObjectPath   string
	SectionIndex int64
}
