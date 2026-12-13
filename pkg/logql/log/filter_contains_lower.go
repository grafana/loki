package log

import (
	"bytes"
	"unicode/utf8"
)

// byteFrequencyOrder lists the bytes in log lines from the most common to the least common. The
// order is an estimate for English text in logfmt, JSON and plain log lines. A letter stands for
// both of its cases, because a case-insensitive search looks for both. The idea comes from the
// byte frequency table of the Rust memchr crate.
//
// A byte that the list does not hold is rarer than every byte that it holds.
const byteFrequencyOrder = " etaoinsr0l1cd2hu:m=\"p.g3-5f4y,b6w89v7k/_x[]{}\t()'@;jqz>+<*#&%?!|$\\^~`\r\n"

// byteRank holds a rank for each byte. A higher rank means a more common byte. A byte that
// byteFrequencyOrder does not hold has rank 0. Upper case letters get the rank of their lower
// case.
var byteRank = func() (r [256]uint8) {
	for i := 0; i < len(byteFrequencyOrder); i++ {
		c := byteFrequencyOrder[i]
		if r[c] != 0 {
			continue // A byte that the list holds twice keeps the rank of its first place.
		}
		rank := uint8(len(byteFrequencyOrder) - i)
		r[c] = rank
		if c >= 'a' && c <= 'z' {
			r[c-'a'+'A'] = rank
		}
	}
	return r
}()

// asciiLower maps each byte to its lower case for ASCII letters, and to itself for every other
// byte.
var asciiLower = func() (t [256]byte) {
	for i := range t {
		c := byte(i)
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		t[i] = c
	}
	return t
}()

// rareByte tells containsLowerFast which byte of a lowercase needle to search for. Compute it
// once per needle with newRareByte.
type rareByte struct {
	// asciiLower is true when every byte of the needle is ASCII and none is an upper case letter.
	// containsLowerFast uses the fast search only for such a needle, because containsLowerUnicode
	// folds each ASCII byte of the line to one of these bytes.
	asciiLower bool
	// foldsI and foldsK are true when the needle holds "i" or "k" after its first byte. Only there so that
	// containsLowerUnicode can match "İ" (U+0130) to "i" and the Kelvin sign (U+212A) to "k".
	foldsI, foldsK bool
	// idx is the index in the needle of the byte that is expected to be the rarest in log lines.
	idx int
	// lower and upper are the two cases of the byte at idx. They are equal when it is not a
	// letter.
	lower, upper byte
}

// needle should be in lowercase.
func newRareByte(needle []byte) rareByte {
	r := rareByte{asciiLower: true}
	for i, c := range needle {
		if c >= utf8.RuneSelf || (c >= 'A' && c <= 'Z') {
			r.asciiLower = false
		}
		if byteRank[c] < byteRank[needle[r.idx]] {
			r.idx = i
		}
		if i > 0 {
			r.foldsI = r.foldsI || c == 'i'
			r.foldsK = r.foldsK || c == 'k'
		}
	}
	if !r.asciiLower || len(needle) == 0 {
		return r
	}
	r.lower = needle[r.idx]
	r.upper = r.lower
	if r.lower >= 'a' && r.lower <= 'z' {
		r.upper = r.lower - ('a' - 'A')
	}
	return r
}

// containsLowerFast has the same behavior as containsLowerUnicode but faster.
//
// The fast path works as follows:
// 1. searches for the rare byte of substr with bytes.IndexByte, which uses SIMD on amd64
// and arm64.
// 2. compare substr around the located idx, ignoring case.
// 3. if it matches, return true. else, jump to next idx for rare byte and repeat
// 4. if fast path finds nothing, almost certainly false (but check a couple of exception cases).
func containsLowerFast(line, substr []byte, rare rareByte) bool {
	if len(substr) == 0 {
		return true
	}
	if len(substr) > len(line) {
		return false
	}

	if !rare.asciiLower {
		return containsLowerUnicode(line, substr)
	}

	if indexLowerASCII(line, substr, rare, firstWindow) {
		return true
	}
	if (rare.foldsI && bytes.Contains(line, capitalIWithDot)) ||
		(rare.foldsK && bytes.Contains(line, kelvinSign)) {
		return containsLowerUnicode(line, substr)
	}
	return false
}

var (
	// capitalIWithDot is "İ" (U+0130). unicode.ToLower maps it to "i".
	capitalIWithDot = []byte("\u0130")
	// kelvinSign is the Kelvin sign (U+212A). unicode.ToLower maps it to "k".
	kelvinSign = []byte("\u212A")
)

// When the rare byte turns out to be common in a line, a search with bytes.IndexByte stops at
// nearly every byte, and each stop costs more than a plain loop that checks every byte. So after
// prefilterMinHits candidates that did not match, indexLowerASCII stops using bytes.IndexByte if
// it moved forward fewer than prefilterMinAvgSkip bytes for each candidate. The Rust memchr crate
// turns off its prefilter in the same way.
const (
	prefilterMinHits    = 16
	prefilterMinAvgSkip = 16
)

// firstWindow is the number of offsets that indexLowerASCII searches first. Most log lines fit.
const firstWindow = 512

// indexLowerASCII searches the offsets in the first window bytes of line where substr can start,
// and calls itself for the rest of line with a window twice as large. A letter has two cases, and
// a line often holds only one of them. The window keeps a match near the start of a long line
// from a search of the full line for the other case.
func indexLowerASCII(line, substr []byte, rare rareByte, window int) bool {
	n := len(substr)
	// The rare byte of a match at offset i sits at line[i+rare.idx]. So search for it only where a
	// match can start: hay[i] is line[i+rare.idx], for i from 0 to len(line)-n.
	hay := line[rare.idx : len(line)-n+rare.idx+1]

	hits := 0
	if rare.lower == rare.upper {
		for i := 0; i < len(hay); i++ {
			j := bytes.IndexByte(hay[i:], rare.lower)
			if j < 0 {
				return false
			}
			i += j
			if equalLowerASCII(line[i:i+n], substr) {
				return true
			}
			hits++
			if hits >= prefilterMinHits && i+1 < hits*prefilterMinAvgSkip {
				return scanLowerASCII(line, substr, i+1)
			}
		}
		return false
	}

	rest := len(hay) > window
	if rest {
		hay = hay[:window]
	}
	// Keep the next place of each case, so that a miss searches again only for the case that it
	// consumed. -1 means that the case does not occur again.
	nextLower := bytes.IndexByte(hay, rare.lower)
	nextUpper := bytes.IndexByte(hay, rare.upper)
	for nextLower >= 0 || nextUpper >= 0 {
		var i int
		if nextUpper < 0 || (nextLower >= 0 && nextLower < nextUpper) {
			i = nextLower
			nextLower = indexByteFrom(hay, rare.lower, i+1)
		} else {
			i = nextUpper
			nextUpper = indexByteFrom(hay, rare.upper, i+1)
		}
		if equalLowerASCII(line[i:i+n], substr) {
			return true
		}
		hits++
		if hits >= prefilterMinHits && i+1 < hits*prefilterMinAvgSkip {
			return scanLowerASCII(line, substr, i+1)
		}
	}
	return rest && indexLowerASCII(line[window:], substr, rare, 2*window)
}

func indexByteFrom(b []byte, c byte, from int) int {
	j := bytes.IndexByte(b[from:], c)
	if j < 0 {
		return -1
	}
	return from + j
}

// scanLowerASCII checks each offset from from on, without a prefilter.
func scanLowerASCII(line, substr []byte, from int) bool {
	first := substr[0]
	for i := from; i <= len(line)-len(substr); i++ {
		if asciiLower[line[i]] == first && equalLowerASCII(line[i:], substr) {
			return true
		}
	}
	return false
}

func equalLowerASCII(s, lower []byte) bool {
	s = s[:len(lower)]
	for i, c := range lower {
		if asciiLower[s[i]] != c {
			return false
		}
	}
	return true
}
