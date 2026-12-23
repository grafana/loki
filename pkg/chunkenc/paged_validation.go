package chunkenc

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
)

// validateDirectory checks every compressed region before a decoder can borrow
// memory, and verifies independently restartable unit/page/body spans.
func (c *PagedChunk) validateDirectory(directoryOffset int) error {
	end := 25
	used := make([]int, len(c.sections))
	for _, s := range c.sections {
		if s.Offset != end || s.RawLength > maxLineLength {
			return fmt.Errorf("invalid paged section layout")
		}
		data := c.data[s.Offset : s.Offset+s.Length]
		if crc32.Checksum(data, pcCRC) != binary.LittleEndian.Uint32(c.data[s.Offset+s.Length:]) {
			return ErrInvalidChecksum
		}
		end = s.Offset + s.Length + 4
	}
	if end != directoryOffset {
		return fmt.Errorf("unreferenced paged payload")
	}
	pageRows := 0
	for i, u := range c.units {
		if i == 0 || u.Refs[pcCore].ID != c.units[i-1].Refs[pcCore].ID {
			pageRows = 0
		}
		pageRows += u.N
		if pageRows > c.pageRowLimit() {
			return fmt.Errorf("oversized page")
		}
		if u.Refs[pcIdentity].Len != u.N*8 || u.Refs[pcCore].Len < u.N*2 || uint64(u.Refs[pcCore].Len) > uint64(u.N)*20 || u.Refs[pcMetadata].Len < u.N {
			return fmt.Errorf("invalid unit column lengths")
		}
		for k, r := range u.Refs {
			if r.Off != used[r.ID] {
				return fmt.Errorf("noncontiguous unit column")
			}
			used[r.ID] += r.Len
			if i > 0 {
				samePage := u.Refs[pcCore].ID == c.units[i-1].Refs[pcCore].ID
				if samePage && (r.ID != c.units[i-1].Refs[k].ID || u.Min < c.units[i-1].Max) {
					return fmt.Errorf("inconsistent or unordered page")
				}
				if !samePage && r.ID == c.units[i-1].Refs[k].ID {
					return fmt.Errorf("column crosses page")
				}
			}
		}
		if u.BodyOff != used[u.Body] {
			return fmt.Errorf("noncontiguous body span")
		}
		used[u.Body] += u.BodyLen
	}
	for i, s := range c.sections {
		if i == c.dictionaryID {
			continue
		}
		if s.Kind == pcDictionary || used[i] != s.RawLength {
			return fmt.Errorf("unreferenced section bytes")
		}
	}
	return nil
}
