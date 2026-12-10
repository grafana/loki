package logs

import (
	"bytes"
	"slices"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/prometheus/prometheus/model/labels"
)

// DuplicateTracker detects & counts duplicate records in a stream of records.
//
// Records must arrive grouped by stream ID and timestamp. The order of records
// within a group does not matter.
//
// Equal stream IDs must mean equal labels. Local IDs from different objects
// are not comparable.
//
// The zero value is ready to use.
type DuplicateTracker struct {
	duplicates int

	groupStreamID  int64
	groupTimestamp time.Time
	groupRecords   []trackedRecord

	// Once the group has indexThreshold records, index maps an index key to
	// the newest position in groupRecords with that key, and prev[i] is the
	// previous position with the key of groupRecords[i], or -1. They cover
	// groupRecords[:len(prev)].
	index map[uint64]int32
	prev  []int32
}

const (
	// indexThreshold is the group size at which seenInGroup stops scanning
	// the group and indexes it by a hash of line and metadata.
	indexThreshold = 16

	// maxRetainedIndex is the largest index, in records, that startGroup keeps
	// for the next group. Maps never shrink, and clearing one costs time in
	// proportion to its size.
	maxRetainedIndex = 4096
)

type trackedRecord struct {
	lineHash uint64
	line     []byte
	metadata labels.Labels
}

// IsDuplicate counts rec if it is a duplicate, and reports whether it is. A record
// is a duplicate if an earlier record has the same stream, timestamp, line,
// and metadata.
//
// IsDuplicate keeps references to rec.Line and rec.Metadata until the group
// changes. The caller must not modify them afterwards.
//
// IsDuplicate compares rec with the earlier distinct records of its group:
// all of them while the group is small, and only those with the same hash of
// line and metadata once the group has indexThreshold records.
func (c *DuplicateTracker) IsDuplicate(rec Record) bool {
	if !c.inCurrentGroup(rec) {
		c.startGroup(rec)
	}

	tracked := newTrackedRecord(rec)
	if c.seenInGroup(tracked) {
		c.duplicates++
		return true
	}
	c.groupRecords = append(c.groupRecords, tracked)
	return false
}

// Duplicates returns the number of duplicate records observed.
func (c *DuplicateTracker) Duplicates() int {
	return c.duplicates
}

// inCurrentGroup reports whether rec has the stream and timestamp of the
// current group.
func (c *DuplicateTracker) inCurrentGroup(rec Record) bool {
	return rec.StreamID == c.groupStreamID && rec.Timestamp.Equal(c.groupTimestamp)
}

// startGroup forgets the records of the current group and starts a new group
// for the stream and timestamp of rec.
func (c *DuplicateTracker) startGroup(rec Record) {
	c.groupRecords = c.groupRecords[:0]
	c.groupStreamID = rec.StreamID
	c.groupTimestamp = rec.Timestamp

	if len(c.prev) > maxRetainedIndex {
		c.index, c.prev = nil, nil
	} else if len(c.prev) > 0 {
		clear(c.index)
		c.prev = c.prev[:0]
	}
}

// seenInGroup reports whether the current group already has a record equal
// to r.
func (c *DuplicateTracker) seenInGroup(r trackedRecord) bool {
	if len(c.groupRecords) < indexThreshold {
		return slices.ContainsFunc(c.groupRecords, r.equal)
	}

	if c.index == nil {
		c.index = make(map[uint64]int32, indexThreshold)
	}
	// Index the records added since the last call.
	for i := len(c.prev); i < len(c.groupRecords); i++ {
		key := c.groupRecords[i].indexKey()
		newest, ok := c.index[key]
		if !ok {
			newest = -1
		}
		c.prev = append(c.prev, newest)
		c.index[key] = int32(i)
	}

	// Different records can share a key, so compare each record with r.
	if i, ok := c.index[r.indexKey()]; ok {
		for ; i >= 0; i = c.prev[i] {
			if c.groupRecords[i].equal(r) {
				return true
			}
		}
	}
	return false
}

func newTrackedRecord(rec Record) trackedRecord {
	return trackedRecord{lineHash: xxhash.Sum64(rec.Line), line: rec.Line, metadata: rec.Metadata}
}

// equal reports whether r and o have the same line and metadata. It compares
// the line hashes first because they differ for almost every pair of records.
func (r trackedRecord) equal(o trackedRecord) bool {
	return r.lineHash == o.lineHash && bytes.Equal(r.line, o.line) && labels.Equal(r.metadata, o.metadata)
}

// indexKey returns the key of r in the group index. Equal records have equal
// keys. The key covers metadata so that one line repeated with many different
// metadata values does not put every record under one key.
func (r trackedRecord) indexKey() uint64 {
	// Multiplying by an odd constant keeps the metadata hash uniform and stops
	// it from cancelling an equal line hash.
	return r.lineHash ^ r.metadata.Hash()*0x9e3779b97f4a7c15
}
