// Package symbolizer provides string interning to reduce memory usage by
// reusing identical strings.
//
// A [Symbolizer] maintains a cache of strings and returns the same instance
// when the same string is requested multiple times. This reduces memory usage
// when dealing with repeated strings, such as label names, label values or
// object paths. A [LastString] is cheaper when equal values are next to each
// other, as in a column that a section sorts by.
//
// Neither type is thread safe.
package symbolizer

import (
	"strings"
)

// New creates a new Symbolizer with the given initial capacity and maximum size.
// A maximum size of zero or less means that the cache has no limit.
//
// When the cache exceeds the maximum size, a small percentage of entries are
// randomly discarded to keep memory usage under control.
func New(initialCapacity int, maxSize int) *Symbolizer {
	return &Symbolizer{
		symbols: make(map[string]string, initialCapacity),
		maxSize: maxSize,
	}
}

// Symbolizer interns strings. The zero Symbolizer is ready to use and has no
// size limit.
type Symbolizer struct {
	symbols map[string]string
	maxSize int
}

// GetString returns a string from the symbolizer. If the string is not in the
// cache, a clone is inserted into the cache and returned.
//
// GetString may delete some values from the cache prior to inserting a new
// value if the maximum size is exceeded.
func (s *Symbolizer) GetString(name string) string {
	if value, ok := s.symbols[name]; ok {
		return value
	}
	return s.insert(strings.Clone(name))
}

// GetStringUnsafe returns a string from the symbolizer. If the string is not in
// the cache, name itself is inserted into the cache and returned. This saves
// the clone that [Symbolizer.GetString] makes.
//
// The caller must pass a string that owns its memory and that no code changes
// later. A string that views a reused buffer corrupts the cache.
//
// GetStringUnsafe may delete some values from the cache prior to inserting a
// new value if the maximum size is exceeded.
func (s *Symbolizer) GetStringUnsafe(name string) string {
	if value, ok := s.symbols[name]; ok {
		return value
	}
	return s.insert(name)
}

// GetBytes returns the string that equals name. It allocates only when the
// cache does not hold the string yet, and never keeps name.
//
// GetBytes may delete some values from the cache prior to inserting a new value
// if the maximum size is exceeded.
func (s *Symbolizer) GetBytes(name []byte) string {
	// The compiler does not copy name to look it up. Only the insert copies.
	if value, ok := s.symbols[string(name)]; ok {
		return value
	}
	return s.insert(string(name))
}

// insert adds value, which must own its memory, to the cache and returns it.
func (s *Symbolizer) insert(value string) string {
	if s.symbols == nil {
		s.symbols = make(map[string]string)
	}
	// Control maximum memory use by discarding a random 1% of symbols if the map gets too big.
	// We rely on Golang's unspecified map ordering to choose what to discard.
	if s.maxSize > 0 && len(s.symbols) > s.maxSize {
		i := 0
		for k := range s.symbols {
			if i > s.maxSize/100 {
				break
			}
			delete(s.symbols, k)
			i++
		}
	}
	s.symbols[value] = value
	return value
}

// Reset clears the cache and resets the Symbolizer to its initial state,
// maintaining the existing maxSize.
func (s *Symbolizer) Reset() {
	clear(s.symbols)
}

// LastString converts bytes to strings. It keeps only the last string and
// returns it again while the bytes stay equal, so it allocates only when the
// value changes. It does not hash, so it costs less than a [Symbolizer] for
// values that repeat in a row. The zero LastString is ready to use.
type LastString struct{ last string }

// GetBytes returns the string that equals b. It returns the previous string
// when b is equal to it, and never keeps b.
func (l *LastString) GetBytes(b []byte) string {
	// The compiler does not copy b to compare it. Only the assignment copies.
	if l.last != string(b) {
		l.last = string(b)
	}
	return l.last
}
