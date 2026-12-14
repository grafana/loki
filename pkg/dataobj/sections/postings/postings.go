// Package postings defines types for the data object postings section. The
// postings section holds posting lists (Bloom-filter and label-based) for
// data objects referenced in an index object.
package postings

import (
	"context"
	"fmt"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
)

// sectionType identifies postings sections in a data object.
var sectionType = dataobj.SectionType{
	Namespace: format.SectionNamespace,
	Kind:      format.PostingsSectionKind,
	Version:   columnar.DefaultFormatVersion,
}

// ColumnType identifies the type of a column in the postings section.
type ColumnType int

const (
	ColumnTypeInvalid          ColumnType = iota // ColumnTypeInvalid is an invalid column type.
	ColumnTypeKind                               // "kind"
	ColumnTypeObjectPath                         // "object_path"
	ColumnTypeShardBuckets                       // "shard_buckets"
	ColumnTypeSectionIndex                       // "section_index"
	ColumnTypeColumnName                         // "column_name"
	ColumnTypeLabelValue                         // "label_value"
	ColumnTypeBloomFilter                        // "bloom_filter"
	ColumnTypeStreamIDBitmap                     // "stream_id_bitmap"
	ColumnTypeUncompressedSize                   // "uncompressed_size"
	ColumnTypeMinTimestamp                       // "min_timestamp"
	ColumnTypeMaxTimestamp                       // "max_timestamp"
	ColumnTypeMinShardBucket                     // "min_shard_bucket"
	ColumnTypeMaxShardBucket                     // "max_shard_bucket"
)

var columnTypeNames = map[ColumnType]string{
	ColumnTypeInvalid:          "invalid",
	ColumnTypeKind:             "kind",
	ColumnTypeObjectPath:       "object_path",
	ColumnTypeShardBuckets:     "shard_buckets",
	ColumnTypeSectionIndex:     "section_index",
	ColumnTypeColumnName:       "column_name",
	ColumnTypeLabelValue:       "label_value",
	ColumnTypeBloomFilter:      "bloom_filter",
	ColumnTypeStreamIDBitmap:   "stream_id_bitmap",
	ColumnTypeUncompressedSize: "uncompressed_size",
	ColumnTypeMinTimestamp:     "min_timestamp",
	ColumnTypeMaxTimestamp:     "max_timestamp",
	ColumnTypeMinShardBucket:   "min_shard_bucket",
	ColumnTypeMaxShardBucket:   "max_shard_bucket",
}

// ParseColumnType parses a [ColumnType] from a string. The expected string
// format is the same as what's returned by [ColumnType.String].
func ParseColumnType(text string) (ColumnType, error) {
	switch text {
	case "invalid":
		return ColumnTypeInvalid, nil
	case "kind":
		return ColumnTypeKind, nil
	case "object_path":
		return ColumnTypeObjectPath, nil
	case "shard_buckets":
		return ColumnTypeShardBuckets, nil
	case "section_index":
		return ColumnTypeSectionIndex, nil
	case "column_name":
		return ColumnTypeColumnName, nil
	case "label_value":
		return ColumnTypeLabelValue, nil
	case "bloom_filter":
		return ColumnTypeBloomFilter, nil
	case "stream_id_bitmap":
		return ColumnTypeStreamIDBitmap, nil
	case "uncompressed_size":
		return ColumnTypeUncompressedSize, nil
	case "min_timestamp":
		return ColumnTypeMinTimestamp, nil
	case "max_timestamp":
		return ColumnTypeMaxTimestamp, nil
	case "min_shard_bucket":
		return ColumnTypeMinShardBucket, nil
	case "max_shard_bucket":
		return ColumnTypeMaxShardBucket, nil
	}
	return ColumnTypeInvalid, fmt.Errorf("invalid column type %q", text)
}

// String returns the human-readable name of [ct].
func (ct ColumnType) String() string {
	text, ok := columnTypeNames[ct]
	if !ok {
		return fmt.Sprintf("ColumnType(%d)", ct)
	}
	return text
}

// CheckSection returns true if the section is a postings section.
func CheckSection(section *dataobj.Section) bool {
	return sectionType.Equals(section.Type)
}

// PostingKind identifies the kind of posting entry.
type PostingKind int64

const (
	// KindBloom identifies a Bloom-filter posting entry.
	KindBloom PostingKind = 0

	// KindLabel identifies a label-based posting entry.
	KindLabel PostingKind = 1
)

// LabelEntry represents an aggregated label posting entry that can be
// appended directly to a Builder without going through the per-observation
// aggregation path.
type LabelEntry struct {
	// ObjectPath is the path of the data object that originated this posting.
	ObjectPath string
	// ShardBuckets is the number of shard buckets used by ObjectPath.
	ShardBuckets int64
	// SectionIndex is the index of the logs section within ObjectPath.
	SectionIndex int64
	// ColumnName is the name of the labels column being indexed.
	ColumnName string
	// LabelValue is the value of the label.
	LabelValue string
	// StreamIDBitmap is the raw bytes of the stream ID bitmap (LSB-encoded).
	StreamIDBitmap []byte
	// MinTimestamp is the minimum timestamp of the records in this posting (unix nanoseconds since epoch).
	MinTimestamp int64
	// MaxTimestamp is the maximum timestamp of the records in this posting (unix nanoseconds since epoch).
	MaxTimestamp int64
	// UncompressedSize is the total uncompressed size in bytes.
	UncompressedSize int64
	// MinShardBucket is the minimum shard bucket observed within ObjectPath & SectionIndex.
	MinShardBucket uint32
	// MaxShardBucket is the maximum shard bucket observed within ObjectPath & SectionIndex.
	MaxShardBucket uint32
}

// BloomEntry represents an aggregated bloom posting entry that can be
// appended directly to a Builder without going through the per-observation
// aggregation path.
type BloomEntry struct {
	// ObjectPath is the path of the data object that originated this posting.
	ObjectPath string
	// ShardBuckets is the number of shard buckets used by ObjectPath.
	ShardBuckets int64
	// SectionIndex is the index of the logs section within ObjectPath.
	SectionIndex int64
	// ColumnName is the name of the metadata column being indexed.
	ColumnName string
	// BloomFilter is the marshaled bloom filter bytes.
	BloomFilter []byte
	// StreamIDBitmap is the raw bytes of the stream ID bitmap (LSB-encoded).
	StreamIDBitmap []byte
	// MinTimestamp is the minimum timestamp of the records in this posting (unix nanoseconds since epoch).
	MinTimestamp int64
	// MaxTimestamp is the maximum timestamp of the records in this posting (unix nanoseconds since epoch).
	MaxTimestamp int64
	// UncompressedSize is the total uncompressed size in bytes.
	UncompressedSize int64
}

// Section represents an opened postings section.
type Section struct {
	inner   *columnar.Section
	columns []*Column
	ref     SectionRef
}

// Ref returns the reference that Open received: the path of the object that holds the section, and
// the index of the section in that object. It is the zero value when the caller passed none.
func (s *Section) Ref() SectionRef { return s.ref }

// Open opens a [Section] from an underlying [dataobj.Section]. Open returns an
// error if the section metadata could not be read or if the provided ctx is
// canceled.
//
// ref names the section for [Section.Ref]. Open does not check it, and the zero value is valid.
func Open(ctx context.Context, section *dataobj.Section, ref SectionRef) (*Section, error) {
	if !CheckSection(section) {
		return nil, fmt.Errorf("section type mismatch: got=%s want=%s", section.Type, sectionType)
	} else if !columnar.IsSupportedVersion(section.Type.Version) {
		return nil, fmt.Errorf("unsupported section version: got=%d", section.Type.Version)
	}

	dec, err := columnar.NewDecoder(section.Reader, section.Type.Version)
	if err != nil {
		return nil, fmt.Errorf("creating decoder: %w", err)
	}

	columnarSection, err := columnar.Open(ctx, section.Tenant, dec)
	if err != nil {
		return nil, fmt.Errorf("opening columnar section: %w", err)
	}

	sec := &Section{inner: columnarSection, ref: ref}
	if err := sec.init(); err != nil {
		return nil, fmt.Errorf("initializing section: %w", err)
	}
	return sec, nil
}

func (s *Section) init() error {
	for _, col := range s.inner.Columns() {
		colType, err := ParseColumnType(col.Type.Logical)
		if err != nil {
			// Skip over unrecognized columns; probably come from a newer
			// version of the code.
			continue
		}

		s.columns = append(s.columns, &Column{
			Section: s,
			Name:    col.Tag,
			Type:    colType,

			inner: col,
		})
	}

	return nil
}

// Columns returns the set of Columns in the section. The slice of returned
// columns must not be mutated.
//
// Unrecognized columns (e.g., when running older code against newer postings
// sections) are skipped.
func (s *Section) Columns() []*Column { return s.columns }

// UncompressedSize returns the uncompressed size of all columns of the
// section, from the section metadata. It reads no pages.
func (s *Section) UncompressedSize() uint64 {
	var size uint64
	for _, column := range s.inner.Columns() {
		size += column.Metadata().UncompressedSize
	}
	return size
}

// BloomLayout describes the bloom filters of a postings section.
type BloomLayout struct {
	// BloomRows is the number of rows that hold a bloom filter. A section of label rows has none.
	BloomRows int64

	// FilterBytes is the stored size of the filter column. The column uses no page compression.
	FilterBytes int64

	// FilterPages is the number of pages of the filter column.
	FilterPages int64

	// NamePages is the number of pages of the name column. It is zero for a section with no name
	// column. A query prunes the bloom rows with the statistics of these pages. A section with few
	// name pages prunes coarsely.
	NamePages int64
}

// BloomLayout returns the bloom layout of the section, from the section metadata. It reads no
// page.
func (s *Section) BloomLayout() BloomLayout {
	var layout BloomLayout
	for _, column := range s.columns {
		md := column.inner.Metadata()
		switch column.Type {
		case ColumnTypeColumnName:
			layout.NamePages = int64(md.PagesCount)
		case ColumnTypeBloomFilter:
			layout.BloomRows = int64(md.ValuesCount)
			layout.FilterBytes = int64(md.CompressedSize)
			layout.FilterPages = int64(md.PagesCount)
		}
	}
	return layout
}

// A Column represents one of the columns in the postings section. Valid columns
// can only be retrieved by calling [Section.Columns].
//
// Data in columns can be read by using a [Reader].
type Column struct {
	Section *Section   // Section that contains the column.
	Name    string     // Optional name of the column.
	Type    ColumnType // Type of data in the column.

	inner *columnar.Column
}
