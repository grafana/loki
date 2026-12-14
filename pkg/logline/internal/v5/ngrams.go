package v5

import (
	"encoding/binary"
	"slices"
	"unsafe"

	"github.com/grafana/loki/pkg/push"
)

// v4 shares the v3 on-disk format byte-for-byte. The only difference is n-gram
// extraction: an all-digit gram is NumericNgramLength digits long instead of n,
// so that integer queries can narrow.
//
// A 6-digit all-digit gram lives in a 10^6 space, which is too small at
// production ingest rates: every value occurs in every document, so the writer's
// density filter stores it as a MatchesAll sentinel and an integer query
// decomposes into saturated grams whose AND narrows nothing. At 9 digits the
// space is 10^9, sparse enough for the term to carry real postings.

// Indexable punctuation characters that get normalized to '.' (period).
const normalizedPunct = '.'

// NumericNgramLength is the digit count of a numeric n-gram. See the package
// comment for why it is 9. Changing it changes the emitted n-gram set and so
// requires a new index version.
const NumericNgramLength = 9

// numericTag marks a packed numeric key. It must be a byte that can never
// appear in a text gram, so that numeric and text terms occupy disjoint regions
// of the shared term dictionary. Text grams only ever contain the transformed
// alphabet (space, '.', '0'-'9', 'A'-'Z'), so any byte below 0x20 is safe.
// 0x00 is deliberately left unused as an "empty key" sentinel.
const numericTag = 0x01

// transformTable maps each byte to its transformed value:
// - lowercase a-z -> uppercase A-Z
// - indexable punctuation (_-/:@%?) -> '.'
// - everything else unchanged
var transformTable [256]byte

// Byte classification for the v5 token scanner:
//   - 0 (byteToken): indexable ASCII byte (letters, digits, space, ._-/:@%?).
//   - 1 (byteSeparator): ASCII separator or non-ASCII byte that cannot start a fold rune.
//   - 2 (byteFoldLead): UTF-8 lead byte (0xC4, 0xC5, 0xE2) of a rune that may
//     case-fold or case-map to an ASCII letter (U+0130, U+0131, U+017F, U+212A).
//
// Bit 0 is set only for ordinary separators (compiled to TBNZ in the separator
// scan), value 0 identifies token bytes (compiled to CBZ in the token scan),
// and bit 1 identifies potential fold lead bytes on scan exit.
const (
	byteToken     uint8 = 0
	byteSeparator uint8 = 1
	byteFoldLead  uint8 = 2
	byteFoldCont  uint8 = 4 // set alongside byteSeparator on 0x84, 0xB0, 0xB1, 0xBF
)

var byteClass [256]uint8

func init() {
	for i := range transformTable {
		transformTable[i] = byte(i)
	}
	for c := byte('a'); c <= 'z'; c++ {
		transformTable[c] = c - ('a' - 'A')
	}
	for _, c := range []byte("_-/:@%?") {
		transformTable[c] = normalizedPunct
	}
	transformTable['.'] = '.'

	for i := range byteClass {
		byteClass[i] = byteSeparator
	}
	for c := byte('A'); c <= 'Z'; c++ {
		byteClass[c] = byteToken
	}
	for c := byte('a'); c <= 'z'; c++ {
		byteClass[c] = byteToken
	}
	for c := byte('0'); c <= '9'; c++ {
		byteClass[c] = byteToken
	}
	byteClass[' '] = byteToken
	for _, c := range []byte("._-/:@%?") {
		byteClass[c] = byteToken
	}
	byteClass[0xC4] = byteFoldLead // U+0130 (C4 B0), U+0131 (C4 B1)
	byteClass[0xC5] = byteFoldLead // U+017F (C5 BF)
	byteClass[0xE2] = byteFoldLead // U+212A (E2 84 AA)
	for _, b := range []byte{0x84, 0xB0, 0xB1, 0xBF} {
		byteClass[b] |= byteFoldCont
	}
}

// ExtractFeatures performs the v5 feature extraction pipeline in a single pass:
//  1. Fold the four non-ASCII Unicode runes that case-fold or case-map to ASCII
//     letters (U+0130, U+0131 -> 'I'; U+017F -> 'S'; U+212A -> 'K') and split
//     into tokens at all other separators
//  2. Emit text n-grams of length n, skipping any whose bytes are all digits
//  3. Emit one packed numeric key per window of NumericNgramLength digits
//
// The input string is not modified. Duplicates are preserved in the output;
// callers can deduplicate when needed.
func ExtractFeatures(n int, line string, structuredMetadata push.LabelsAdapter, labelValues []string, ngrams [][8]byte) [][8]byte {
	ngrams = extractFromText(n, line, ngrams)
	for _, lbl := range structuredMetadata {
		ngrams = extractFromText(n, lbl.Value, ngrams)
	}
	for _, value := range labelValues {
		ngrams = extractFromText(n, value, ngrams)
	}
	return ngrams
}

// FormatTerm renders a key produced by ExtractFeatures as the term string to
// look up in the index.
//
// A packed numeric key spreads its value over the dictionary's full six bytes,
// so it is passed whole: slicing it to n would cut off the low value bytes and
// the lookup would miss. Text grams keep v3 behaviour and are sliced to n.
func FormatTerm(key [8]byte, n int) string {
	if isPackedKey(key) {
		return string(key[:])
	}
	return string(key[:n])
}

// isPackedKey reports whether key came from packNumeric rather than from the
// text sliding window. Text grams only ever contain the transformed alphabet
// (space, '.', '0'-'9', 'A'-'Z'), so a leading byte below 0x20 can only be a tag.
func isPackedKey(key [8]byte) bool {
	return key[0] < 0x20
}

func extractFromText(n int, text string, ngrams [][8]byte) [][8]byte {
	if n <= 0 || n > 8 || len(text) < n {
		return ngrams
	}

	// Two tight scans rather than one loop carrying token state: skip separators,
	// then run to the end of the token. Ordinary separators have bit 0 set and
	// token bytes are 0, keeping both inner loops to a single bit/zero branch;
	// only the three potential fold lead bytes (0xC4, 0xC5, 0xE2) exit to check
	// for U+0130, U+0131, U+017F, or U+212A.
	textLen := len(text)

	for i := 0; i < textLen; {
		for i < textLen && byteClass[text[i]]&byteSeparator != 0 {
			i++
		}
		if i >= textLen {
			break
		}
		if byteClass[text[i]] != byteToken {
			if i+1 < textLen && byteClass[text[i+1]]&byteFoldCont != 0 && isFoldRune(text[i:]) {
				return extractFolded(n, text, i, i, ngrams)
			}
			i++
			continue
		}
		start := i
		i++
		for i < textLen && byteClass[text[i]] == byteToken {
			i++
		}
		end := i
		if i < textLen && byteClass[text[i]]&byteFoldLead != 0 {
			if i+1 < textLen && byteClass[text[i+1]]&byteFoldCont != 0 && isFoldRune(text[i:]) {
				return extractFolded(n, text, start, i, ngrams)
			}
			i++
		}
		if end-start >= n {
			ngrams = extractNgramsFromToken(n, text[start:end], ngrams)
		}
	}

	return ngrams
}

// isFoldRune reports whether s starts with the UTF-8 encoding of U+0130
// (C4 B0), U+0131 (C4 B1), U+017F (C5 BF), or U+212A (E2 84 AA). Callers only
// invoke it when s[0] is 0xC4, 0xC5, or 0xE2.
func isFoldRune(s string) bool {
	if len(s) < 2 {
		return false
	}
	switch uint16(s[0])<<8 | uint16(s[1]) {
	case 0xC4B0, 0xC4B1, 0xC5BF:
		return true
	case 0xE284:
		return len(s) >= 3 && s[2] == 0xAA
	}
	return false
}

// foldRune matches the four non-ASCII Unicode runes whose case-folding or
// case-mapping reaches an ASCII letter and returns their uppercase ASCII byte
// and UTF-8 byte length (or 0, 0 if s does not start with one of them).
func foldRune(s string) (byte, int) {
	if len(s) < 2 {
		return 0, 0
	}
	switch uint16(s[0])<<8 | uint16(s[1]) {
	case 0xC4B0, 0xC4B1:
		return 'I', 2
	case 0xC5BF:
		return 'S', 2
	case 0xE284:
		if len(s) >= 3 && s[2] == 0xAA {
			return 'K', 3
		}
	}
	return 0, 0
}

// extractFolded is the cold fallback invoked when extractFromText encounters a
// fold rune at text[firstFold:]. It rewrites text[start:] with all four fold
// runes replaced by uppercase ASCII bytes (leaving every other byte untouched)
// and extracts n-grams from the folded suffix. Because replacement bytes are
// ASCII (< 0x80), non-adjacent high bytes in malformed UTF-8 never coalesce
// into a new fold sequence, so extractFromText will not re-enter extractFolded.
func extractFolded(n int, text string, start, firstFold int, ngrams [][8]byte) [][8]byte {
	var stackBuf [256]byte
	var buf []byte
	if rem := len(text) - start; rem <= len(stackBuf) {
		buf = stackBuf[:0]
	} else {
		buf = make([]byte, 0, rem)
	}
	buf = append(buf, text[start:firstFold]...)
	for j := firstFold; j < len(text); {
		if byteClass[text[j]] == byteFoldLead {
			if folded, width := foldRune(text[j:]); width > 0 {
				buf = append(buf, folded)
				j += width
				continue
			}
		}
		buf = append(buf, text[j])
		j++
	}
	// Safe: extractFromText only packs transformed bytes into [8]byte values
	// and never retains substrings of its input after returning.
	foldedText := unsafe.String(unsafe.SliceData(buf), len(buf)) // #nosec G103 -- buf is not mutated after this point -- nosemgrep: use-of-unsafe-block
	return extractFromText(n, foldedText, ngrams)
}

func extractNgramsFromToken(n int, token string, ngrams [][8]byte) [][8]byte {
	tokenLen := len(token)

	// Text grams: the v3 sliding window, minus the all-digit ones.
	//
	// Consecutive windows overlap by n-1 bytes, so rescanning each window from
	// scratch transforms and digit-tests every byte n times. The window is kept
	// incrementally instead: w holds the transformed bytes packed big-endian in
	// its top n bytes, and digits counts how many of them are ASCII digits, so
	// each byte of the token is transformed and tested exactly once.
	// longestRun is the longest digit run anywhere in the token. The window walk
	// below visits every byte exactly once, so tracking it there is free, and it
	// lets the numeric pass be skipped outright for the large majority of tokens
	// whose longest run is too short to produce a key.
	longestRun, run := 0, 0

	if tokenLen >= n {
		shift := uint(64 - 8*n)

		// Grow once for the token's worst case rather than testing capacity on
		// every emit. Writing through a pre-sized window turns each emit into a
		// store plus an index bump.
		base := len(ngrams)
		maxText := tokenLen - n + 1
		ngrams = slices.Grow(ngrams, maxText)
		dst := ngrams[base : base+maxText]
		out := 0

		var w uint64
		digits := 0
		for k := 0; k < n; k++ {
			c := token[k]
			w = w<<8 | uint64(transformTable[c])
			if isDigit(c) {
				digits++
				run++
				if run > longestRun {
					longestRun = run
				}
			} else {
				run = 0
			}
		}
		w <<= shift

		for j := 0; ; j++ {
			if digits < n {
				// An all-digit window is covered by the numeric grams below, at a
				// length that is actually selective. Emitting it here would only
				// add a saturated term.
				binary.BigEndian.PutUint64(dst[out][:], w)
				out++
			}

			next := j + n
			if next >= tokenLen {
				break
			}
			if isDigit(token[j]) {
				digits--
			}
			c := token[next]
			if isDigit(c) {
				digits++
				run++
				if run > longestRun {
					longestRun = run
				}
			} else {
				run = 0
			}
			w = w<<8 | uint64(transformTable[c])<<shift
		}

		ngrams = ngrams[:base+out]
	}

	// Numeric grams: one packed key per window of NumericNgramLength digits.
	if longestRun < NumericNgramLength {
		return ngrams
	}
	for j := 0; j < tokenLen; {
		if !isDigit(token[j]) {
			j++
			continue
		}
		runEnd := j
		for runEnd < tokenLen && isDigit(token[runEnd]) {
			runEnd++
		}
		for s := j; s+NumericNgramLength <= runEnd; s++ {
			ngrams = append(ngrams, packNumeric(token[s:s+NumericNgramLength]))
		}
		j = runEnd
	}

	return ngrams
}

// packNumeric encodes a run of decimal digits as a term key.
//
// Layout, in the 6 bytes the term dictionary and radix sort actually use:
//
//	byte 0   numericTag
//	byte 1-5 value, 40-bit big-endian
//
// Bytes 6-7 stay zero because radixSortByNgram only orders bytes 0-5 and
// assumes the rest are zero.
//
// Digits are packed as a base-10 integer rather than stored as ASCII: 9 ASCII
// digits would need 9 bytes and cannot fit, while the same value needs only 30
// bits. Digit strings of a fixed length map one-to-one onto integers, so leading
// zeros are preserved and two different runs can never share a key.
func packNumeric(digits string) [8]byte {
	var v uint64
	for i := 0; i < len(digits); i++ {
		v = v*10 + uint64(digits[i]-'0')
	}
	var key [8]byte
	key[0] = numericTag
	key[1] = byte(v >> 32)
	key[2] = byte(v >> 24)
	key[3] = byte(v >> 16)
	key[4] = byte(v >> 8)
	key[5] = byte(v)
	return key
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }
