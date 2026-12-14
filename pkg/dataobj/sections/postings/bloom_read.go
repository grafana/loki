package postings

import (
	"encoding/binary"
	"fmt"

	"github.com/bits-and-blooms/bloom/v3"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
)

// BloomReadMode selects how a [Scanner] reads the bloom rows of its equality predicates.
type BloomReadMode int

const (
	// BloomReadEager tests each filter inside the reader, with a function predicate on the
	// filter column. A function predicate gives no page statistics. The reader downloads the pages
	// of the filter column when it opens. It skips only the pages that the statistics of the name
	// column prune. This is the default.
	BloomReadEager BloomReadMode = iota

	// BloomReadLazy selects the bloom rows of the predicate names first, and downloads the
	// filter pages of those rows only. The scanner then tests the filters. It downloads fewer
	// pages than [BloomReadEager] when a page of the name column holds several names. It
	// downloads the filter pages when the scan runs, and not when the readers open.
	//
	// This read needs the object path column and the section index column. When the section lacks
	// one of them, [NewScannerReaders] returns an error. This applies only when the scan has an
	// equality predicate and the section has a bloom column.
	BloomReadLazy
)

// ScannerReadersOption customizes [NewScannerReaders].
type ScannerReadersOption func(*ScannerReaders)

// WithBloomReadMode sets how the scanner reads bloom rows. The default is [BloomReadEager].
func WithBloomReadMode(mode BloomReadMode) ScannerReadersOption {
	return func(r *ScannerReaders) { r.bloomMode = mode }
}

// WithLabelNamesStats sets the tracker of the reader that lists the predicate names that occur as
// a stream label. The reader has no tracker by default.
func WithLabelNamesStats(tracker RowReaderStatsTracker) ScannerReadersOption {
	return func(r *ScannerReaders) { r.labelNamesStats = tracker }
}

// lazyBloomColumns returns the columns that a lazy bloom read projects. It returns an error when
// sec lacks one of them.
//
// The predicate of the read uses the kind and the name column. The object path, the section index
// and the filter column are secondary. The reader downloads their pages for the selected rows
// only.
func lazyBloomColumns(sec *Section) ([]*Column, error) {
	types := []ColumnType{ColumnTypeObjectPath, ColumnTypeSectionIndex, ColumnTypeColumnName, ColumnTypeBloomFilter}

	out := make([]*Column, 0, len(types))
	for _, t := range types {
		col := sectionColumn(sec, t)
		if col == nil {
			return nil, fmt.Errorf("postings section has no %s column, which the lazy bloom read needs", t)
		}
		out = append(out, col)
	}
	return out, nil
}

// bloomNamePredicate selects the bloom rows of the names of matchers. It reads the kind and the
// name column only.
func bloomNamePredicate(kindCol, nameCol *Column, matchers []*labels.Matcher) Predicate {
	names := make([]dataset.Value, 0, len(matchers))
	for _, p := range matchers {
		names = append(names, dataset.BinaryValue([]byte(p.Name)))
	}
	return AndPredicate{
		Left:  EqualPredicate{Column: kindCol, Value: dataset.Int64Value(int64(KindBloom))},
		Right: InPredicate{Column: nameCol, Values: names},
	}
}

const (
	// bloomFilterHeaderBytes is the size of the header of a marshaled filter. The header holds the
	// numbers m and k, and the bit length of the bit set.
	bloomFilterHeaderBytes = 24

	// maxBloomHashes bounds the k of a filter that bloomFilterContains tests. The pass-all filter
	// uses a k of 1, and the other filters of the index use 7 or 8. A k above the bound means a
	// damaged header. The bound stops an allocation of k locations.
	maxBloomHashes = 255
)

// bloomFilterContains reports whether a marshaled bloom filter may hold value.
//
// It returns false when a location of value is not set, or is not below the bit length. A filter
// with a k of zero returns true, like [bloom.BloomFilter.Test].
//
// It returns false for every value when the filter is damaged. A filter is damaged when:
//   - it is shorter than its header;
//   - it has an m of zero and a k above zero;
//   - it has a k above [maxBloomHashes];
//   - it has fewer words than its bit length needs.
//
// A cut filter gets the verdict of the eager read, which rejects a row whose filter does not
// unmarshal. The eager read differs for some damaged headers. With an m of zero and a k above zero
// it panics. With a k above the bound it still tests k locations. With a bit length that is too
// large for the memory it fails to allocate.
func bloomFilterContains(filter, value []byte) bool {
	// Read only the words that the k locations touch. [bloom.BloomFilter.UnmarshalBinary] copies
	// the whole bit set, and the copy grows with the number of distinct values.
	//
	// The marshaled form is m, k, the bit length of the bit set, and the words of the bit set. All
	// are big-endian. UnmarshalBinary needs one word for each 64 bits of the bit length. The check
	// of the word count gives a cut filter the same verdict for every value.
	if len(filter) < bloomFilterHeaderBytes {
		return false
	}
	m := binary.BigEndian.Uint64(filter[0:8])
	k := binary.BigEndian.Uint64(filter[8:16])
	bits := binary.BigEndian.Uint64(filter[16:24])
	if k > maxBloomHashes || (m == 0 && k > 0) {
		return false
	}

	words := filter[bloomFilterHeaderBytes:]
	wordsNeeded := bits/64 + min(bits%64, 1)
	if uint64(len(words))/8 < wordsNeeded {
		return false
	}

	for _, location := range bloom.Locations(value, uint(k)) {
		position := location % m
		if position >= bits {
			return false
		}
		if binary.BigEndian.Uint64(words[(position>>6)*8:])&(1<<(position&63)) == 0 {
			return false
		}
	}
	return true
}
