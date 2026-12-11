package log

import (
	"bytes"
	"encoding/binary"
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

// rareByte tells containsLowerRare which byte of a lowercase needle to search for. Compute it
// once per needle with newRareByte.
type rareByte struct {
	// set is false in the zero value. containsLowerRare then computes the rareByte itself.
	set bool
	// asciiLower is true when every byte of the needle is ASCII and none is an upper case letter.
	// Only such a needle can match an ASCII line, because containsLowerUnicode folds each ASCII
	// byte of the line to one of these bytes.
	asciiLower bool
	// foldsI and foldsK are true when the needle holds "i" or "k" after its first byte. Only there
	// can containsLowerUnicode match a line byte outside ASCII to an ASCII needle byte: "İ"
	// (U+0130) to "i" and the Kelvin sign (U+212A) to "k". unicode.ToLower maps no other rune
	// outside ASCII to ASCII.
	foldsI, foldsK bool
	// idx is the index in the needle of the byte that is expected to be the rarest in log lines.
	idx int
	// lower and upper are the two cases of the byte at idx. They are equal when it is not a
	// letter.
	lower, upper byte
}

// newRareByte returns the rareByte of needle. needle should be in lowercase.
func newRareByte(needle []byte) rareByte {
	r := rareByte{set: true, asciiLower: true}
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

// containsLowerRare reports whether line contains substr, with case insensitive comparison. It
// gives the same result as containsLowerUnicode. substr MUST be in lowercase, and rare should be
// newRareByte(substr). A zero rare works too.
//
// It first searches for the rare byte of substr with bytes.IndexByte, which uses SIMD on amd64
// and arm64, and compares substr with ASCII folding at each place that the byte is found. A match
// that this search finds is also a match for containsLowerUnicode: every byte of the match is
// ASCII, and containsLowerUnicode folds ASCII bytes the same way. So a match is returned at once,
// even when the line holds bytes outside ASCII.
//
// When this search finds no match, containsLowerUnicode can still find one through a rune outside
// ASCII that folds to an ASCII byte of substr: for example a line that holds "MON", the Kelvin
// sign (U+212A) and "EY" matches "monkey". Only "İ" (U+0130) and the Kelvin sign fold this way,
// and only after the first byte of substr. So containsLowerRare returns the result of
// containsLowerUnicode only when substr can fold one of them and the line holds it.
//
// A substr that holds bytes outside ASCII, or an upper case letter, cannot match an ASCII line.
// For other lines, containsLowerRare returns the result of containsLowerUnicode.
func containsLowerRare(line, substr []byte, rare rareByte) bool {
	if len(substr) == 0 {
		return true
	}
	if len(substr) > len(line) {
		return false
	}
	if !rare.set {
		rare = newRareByte(substr)
	}

	if !rare.asciiLower {
		if isASCII(line) {
			return false
		}
		return containsLowerUnicode(line, substr)
	}

	if indexLowerASCII(line, substr, rare) {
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

// indexLowerASCII reports whether line holds substr at some offset, where each byte of line
// folds to the byte of substr with asciiLower. substr must not be empty or longer than line, and
// rare must be newRareByte(substr) with rare.asciiLower true.
func indexLowerASCII(line, substr []byte, rare rareByte) bool {
	n := len(substr)
	// The rare byte of a match at offset i sits at line[i+rare.idx]. So search for it only where a
	// match can start: hay[i] is line[i+rare.idx], for i from 0 to len(line)-n.
	hay := line[rare.idx : len(line)-n+rare.idx+1]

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
		}
		return false
	}

	// Search for both cases. Keep the next place of each, so that a miss searches again only for
	// the case that it consumed. -1 means that the case does not occur again.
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
	}
	return false
}

// indexByteFrom returns the index of the first c in b at or after from, or -1 if there is none.
func indexByteFrom(b []byte, c byte, from int) int {
	j := bytes.IndexByte(b[from:], c)
	if j < 0 {
		return -1
	}
	return from + j
}

// equalLowerASCII reports whether each byte of s folds to the byte of lower at the same index with
// asciiLower. s and lower must have the same length.
func equalLowerASCII(s, lower []byte) bool {
	s = s[:len(lower)]
	for i, c := range lower {
		if asciiLower[s[i]] != c {
			return false
		}
	}
	return true
}

// isASCII reports whether b holds only bytes below 0x80. It tests 16 bytes at a time.
func isASCII(b []byte) bool {
	const highBits = 0x8080808080808080
	for len(b) >= 16 {
		if (binary.LittleEndian.Uint64(b)|binary.LittleEndian.Uint64(b[8:]))&highBits != 0 {
			return false
		}
		b = b[16:]
	}
	if len(b) >= 8 {
		if binary.LittleEndian.Uint64(b)&highBits != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
