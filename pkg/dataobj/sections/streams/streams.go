// Package streams defines types used for the data object streams section. The
// streams section holds a list of streams present in the data object.
package streams

import (
	"context"
	"fmt"
	"slices"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
)

var sectionType = dataobj.SectionType{
	Namespace: format.SectionNamespace,
	Kind:      format.StreamsSectionKind,
	Version:   columnar.DefaultFormatVersion,
}

// SectionType returns the type of streams sections.
func SectionType() dataobj.SectionType { return sectionType }

// CheckSection returns true if section is a streams section.
func CheckSection(section *dataobj.Section) bool { return sectionType.Equals(section.Type) }

// Section represents an opened streams section.
type Section struct {
	inner   *columnar.Section
	columns []*Column
}

// Open opens a Section from an underlying [dataobj.Section]. Open returns an
// error if the section metadata could not be read or if the provided ctx is
// canceled.
func Open(ctx context.Context, section *dataobj.Section) (*Section, error) {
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

	sec := &Section{inner: columnarSection}
	if err := sec.init(ctx); err != nil {
		return nil, fmt.Errorf("intializing section: %w", err)
	}
	return sec, nil
}

func (s *Section) init(ctx context.Context) error {
	for _, col := range s.inner.Columns() {
		colType, err := ParseColumnType(col.Type.Logical)
		if err != nil {
			// Skip over unrecognized columns; probably come from a newer
			// version of the code.
			continue
		}

		if colType == ColumnTypeStartRow && ctx.Value(ignoreStartRowKey{}) == true {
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
// sections must not be mutated.
//
// Unrecognized columns (e.g., when running older code against newer streams
// sections) are skipped.
func (s *Section) Columns() []*Column { return s.columns }

// NumRows returns the number of rows in the section.
func (s *Section) NumRows() int {
	if len(s.columns) == 0 {
		return 0
	}
	return int(s.columns[0].inner.Metadata().RowsCount)
}

// Layout returns the layout that the section records. ok is false if the
// section records no layout.
//
// Layout returns an error if the recorded layout is not one that
// [NewLayout] can produce: the shard count is not a valid shard layout, the
// stream order is not [StreamOrderStableHashV1], or the section has column
// sorts.
func (s *Section) Layout() (layout Layout, ok bool, err error) {
	si := s.inner.SortInfo()
	if si == nil {
		return Layout{}, false, nil
	}
	// A streams section writes SortInfo only to record a layout, so any other
	// SortInfo is invalid.
	if len(si.ColumnSorts) > 0 {
		return Layout{}, false, fmt.Errorf("streams section has %d column sorts, want none", len(si.ColumnSorts))
	}
	layout, ok, err = LayoutFromSortInfo(si)
	if err != nil {
		return Layout{}, false, err
	}
	if !ok {
		return Layout{}, false, fmt.Errorf("unsupported stream order %s", si.StreamOrder)
	}
	return layout, true, nil
}

// A Column represents one of the columns in the streams section. Valid columns
// can only be retrieved by calling [Section.Columns].
//
// Data in columns can be read by using a [RowReader].
type Column struct {
	Section *Section   // Section that contains the column.
	Name    string     // Optional name of the column.
	Type    ColumnType // Type of data in the column.

	inner *columnar.Column
}

// ColumnType represents the kind of information stored in a [Column].
type ColumnType int

const (
	ColumnTypeInvalid      ColumnType = iota // ColumnTypeInvalid is an invalid column.
	ColumnTypeStreamID                       // ColumnTypeStreamID is a column containing a set of stream IDs.
	ColumnTypeShardBucket                    // ColumnTypeShardBucket contains the shard bucket derived from labels.StableHash(labels).
	ColumnTypeMinTimestamp                   // ColumnTypeMinTimestamp is a column containing minimum timestamps per stream.
	ColumnTypeMaxTimestamp                   // ColumnTypeMaxTimestamp is a column containing maximum timestamps per stream.

	// ColumnTypeLabel is a column containing a sequence of label values per
	// stream. There will be one ColumnTypeLabels per label name; the name of the
	// label is stored as the column name.
	ColumnTypeLabel

	ColumnTypeRows             // ColumnTypeRows is a column containing row counts per stream.
	ColumnTypeUncompressedSize // ColumnTypeUncompressedSize is a column containing uncompressed size per stream.

	// ColumnTypeStartRow is a column containing the first row of each stream in
	// the row sequence of the object. That sequence is the rows of all logs
	// sections, one section after the other.
	//
	// A section may not have this column. Use [Section.HasColumn] to check.
	ColumnTypeStartRow
)

var columnTypeNames = map[ColumnType]string{
	ColumnTypeInvalid:          "invalid",
	ColumnTypeStreamID:         "stream_id",
	ColumnTypeShardBucket:      "__shard_bucket__",
	ColumnTypeMinTimestamp:     "min_timestamp",
	ColumnTypeMaxTimestamp:     "max_timestamp",
	ColumnTypeLabel:            "label",
	ColumnTypeRows:             "rows",
	ColumnTypeUncompressedSize: "uncompressed_size",
	ColumnTypeStartRow:         "start_row",
}

// ParseColumnType parses a [ColumnType] from a string. The expected string
// format is the same as what's returned by [ColumnType.String].
func ParseColumnType(text string) (ColumnType, error) {
	switch text {
	case "invalid":
		return ColumnTypeInvalid, nil
	case "stream_id":
		return ColumnTypeStreamID, nil
	case "__shard_bucket__":
		return ColumnTypeShardBucket, nil
	case "min_timestamp":
		return ColumnTypeMinTimestamp, nil
	case "max_timestamp":
		return ColumnTypeMaxTimestamp, nil
	case "label":
		return ColumnTypeLabel, nil
	case "rows":
		return ColumnTypeRows, nil
	case "uncompressed_size":
		return ColumnTypeUncompressedSize, nil
	case "start_row":
		return ColumnTypeStartRow, nil
	}

	return ColumnTypeInvalid, fmt.Errorf("invalid column type %q", text)
}

// String returns the human-readable name of ct.
func (ct ColumnType) String() string {
	text, ok := columnTypeNames[ct]
	if !ok {
		return fmt.Sprintf("ColumnType(%d)", ct)
	}
	return text
}

// HasColumn reports whether the section holds a column of the given type.
func (s *Section) HasColumn(typ ColumnType) bool {
	return slices.ContainsFunc(s.columns, func(column *Column) bool { return column.Type == typ })
}
