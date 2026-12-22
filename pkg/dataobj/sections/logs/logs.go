// Package logs defines types used for the data object logs section. The logs
// section holds a list of log records across multiple streams.
package logs

import (
	"context"
	"errors"
	"fmt"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/dataset"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	datasetmd_v2 "github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/internal/columnar"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
)

// RegionRead is the xcap region name that holds the statistics of reading
// rows from a logs section.
var RegionRead = "logs.Reader.Read"

// legacySchemaSortVersion is the section version that older writers gave to
// logs sections in schema sort order. Those sections have format version 2.
// Writers no longer write it, and readers still accept it.
const legacySchemaSortVersion uint32 = 3

var sectionType = dataobj.SectionType{
	Namespace: format.SectionNamespace,
	Kind:      format.LogsSectionKind,
	Version:   columnar.DefaultFormatVersion,
}

// formatVersionOf returns the format version of a logs section with the given
// section version.
func formatVersionOf(sectionVersion uint32) uint32 {
	if sectionVersion == legacySchemaSortVersion {
		return columnar.FormatVersionDescriptorChecksum
	}
	return sectionVersion
}

// CheckSection returns true if section is a logs section.
func CheckSection(section *dataobj.Section) bool { return sectionType.Equals(section.Type) }

// Section represents an opened logs section.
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
	}

	formatVersion := formatVersionOf(section.Type.Version)
	if !columnar.IsSupportedVersion(formatVersion) {
		return nil, fmt.Errorf("unsupported section version: got=%d", section.Type.Version)
	}

	dec, err := columnar.NewDecoder(section.Reader, formatVersion)
	if err != nil {
		return nil, fmt.Errorf("creating decoder: %w", err)
	}

	columnarSection, err := columnar.Open(ctx, section.Tenant, dec)
	if err != nil {
		return nil, fmt.Errorf("opening columnar section: %w", err)
	}

	sec := &Section{inner: columnarSection}
	if err := sec.init(); err != nil {
		return nil, fmt.Errorf("intializing section: %w", err)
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
// sections must not be mutated.
//
// Unrecognized columns (e.g., when running older code against newer sterams
// sections) are skipped.
func (s *Section) Columns() []*Column { return s.columns }

// NumRows returns the number of rows in the section.
func (s *Section) NumRows() int {
	if len(s.columns) == 0 {
		return 0
	}
	return int(s.columns[0].inner.Metadata().RowsCount)
}

// PrimarySortOrder returns the primary sort order information of the section
// as a tuple of [ColumnType] and [SortDirection].
func (s *Section) PrimarySortOrder() (ColumnType, SortDirection, error) {
	ty, protoDir, err := s.inner.PrimarySortOrder()
	if err != nil {
		return ColumnTypeInvalid, SortDirectionUnspecified, err
	}

	dir, ok := convertSortDirection(protoDir)
	if !ok {
		return ColumnTypeInvalid, SortDirectionUnspecified, fmt.Errorf("invalid sort direction %d in sort info", protoDir)
	}

	colType, err := ParseColumnType(ty.Logical)
	if err != nil {
		return ColumnTypeInvalid, SortDirectionUnspecified, err
	}
	return colType, dir, nil
}

// StreamIDInfo holds the row count and the stream ID range of a logs section.
type StreamIDInfo struct {
	Rows     int64 // Number of rows in the section.
	Min, Max int64 // Smallest and largest stream ID in the section. Both are inclusive.
}

// StreamIDInfo returns the rows and the stream ID range of the section. It reads the section
// metadata only. It returns an error when the section has no stream-ID column, no row, or no usable
// range.
func (s *Section) StreamIDInfo() (StreamIDInfo, error) {
	for _, col := range s.columns {
		if col.Type != ColumnTypeStreamID {
			continue
		}

		desc := col.inner.Metadata()
		if desc.RowsCount == 0 || desc.Statistics == nil {
			return StreamIDInfo{}, errors.New("the stream-ID column has no rows or no statistics")
		}

		var minValue, maxValue dataset.Value
		if err := minValue.UnmarshalBinary(desc.Statistics.MinValue); err != nil {
			return StreamIDInfo{}, fmt.Errorf("decoding the minimum of the stream-ID statistics: %w", err)
		}
		if err := maxValue.UnmarshalBinary(desc.Statistics.MaxValue); err != nil {
			return StreamIDInfo{}, fmt.Errorf("decoding the maximum of the stream-ID statistics: %w", err)
		}
		if minValue.IsNil() || maxValue.IsNil() || minValue.Type() != datasetmd_v2.PHYSICAL_TYPE_INT64 || maxValue.Type() != datasetmd_v2.PHYSICAL_TYPE_INT64 {
			return StreamIDInfo{}, errors.New("the stream-ID statistics are not int64 values")
		}
		return StreamIDInfo{Rows: int64(desc.RowsCount), Min: minValue.Int64(), Max: maxValue.Int64()}, nil
	}
	return StreamIDInfo{}, errors.New("the section has no stream-ID column")
}

// LegacyLayout returns the stream layout that the section recorded in its own
// sort info. Writers recorded it there before the streams section did. ok is
// false if the section records no such layout, or one that is not stable hash
// ordered with the default shard layout, because no writer produced another.
//
// Readers use LegacyLayout only for objects whose streams section records no
// layout.
func (s *Section) LegacyLayout() (layout streams.Layout, ok bool) {
	si := s.inner.SortInfo()
	if si == nil || si.StreamOrder != datasetmd_v2.STREAM_ORDER_STABLE_HASH_V1 {
		return streams.Layout{}, false
	}
	if si.ShardCount != streams.DefaultShardLayout().Buckets() {
		return streams.Layout{}, false
	}
	return streams.NewLayout(streams.DefaultShardLayout(), si.SchemaLabels), true
}

// LegacyLayoutOf returns the layout that every non-nil section of sections
// records with [Section.LegacyLayout]. Readers use it for objects whose
// streams section records no layout. It returns an error if a section records
// no legacy layout, if the sections disagree, or if no section is non-nil.
func LegacyLayoutOf(ctx context.Context, sections []*dataobj.Section) (streams.Layout, error) {
	var (
		layout streams.Layout
		found  bool
	)
	for _, section := range sections {
		if section == nil {
			continue
		}
		opened, err := Open(ctx, section)
		if err != nil {
			return streams.Layout{}, fmt.Errorf("opening logs section: %w", err)
		}
		got, ok := opened.LegacyLayout()
		if !ok {
			return streams.Layout{}, errors.New("streams section records no layout, and a logs section records no legacy layout")
		}
		if found && !got.Equal(layout) {
			return streams.Layout{}, errors.New("logs sections record different legacy layouts")
		}
		layout, found = got, true
	}
	if !found {
		return streams.Layout{}, errors.New("streams section records no layout")
	}
	return layout, nil
}

// A Column represents one of the columns in the logs section. Valid columns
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
	ColumnTypeInvalid   ColumnType = iota // ColumnTypeInvalid is an invalid column.
	ColumnTypeStreamID                    // ColumnTypeStreamID is a column that contains stream IDs.
	ColumnTypeTimestamp                   // ColumnTypeTimestamp is a column that contains timestamps per log record.

	// ColumnTypeMetadata is a column containing a sequence of structured
	// metadata values per log record. There will be one ColumnTypeMetadata per
	// structured metadata key; the name of the structured metadata key is stored
	// as the column name.
	ColumnTypeMetadata

	ColumnTypeMessage // ColumnTypeMessage is a column that contains log messages.
)

var columnTypeNames = map[ColumnType]string{
	ColumnTypeInvalid:   "invalid",
	ColumnTypeStreamID:  format.LogsColumnStreamID,
	ColumnTypeTimestamp: format.LogsColumnTimestamp,
	ColumnTypeMetadata:  format.LogsColumnMetadata,
	ColumnTypeMessage:   format.LogsColumnMessage,
}

// ParseColumnType parses a [ColumnType] from a string. The expected string
// format is the same as the return value of [ColumnType.String].
func ParseColumnType(text string) (ColumnType, error) {
	switch text {
	case "invalid":
		return ColumnTypeInvalid, nil
	case format.LogsColumnStreamID:
		return ColumnTypeStreamID, nil
	case format.LogsColumnTimestamp:
		return ColumnTypeTimestamp, nil
	case format.LogsColumnMetadata:
		return ColumnTypeMetadata, nil
	case format.LogsColumnMessage:
		return ColumnTypeMessage, nil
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

// SortDirection represents sort direction of a column.
type SortDirection int

const (
	SortDirectionUnspecified SortDirection = 0 // Sort direction is unspecified.
	SortDirectionAscending   SortDirection = 1 // SortDirectionAscending represents ascending sort order (smallest values first).
	SortDirectionDescending  SortDirection = 2 // SortDirectionDescending represents descending sort order (largest values first).
)

func convertSortDirection(protoDirection datasetmd_v2.SortDirection) (SortDirection, bool) {
	switch protoDirection {
	case datasetmd_v2.SORT_DIRECTION_UNSPECIFIED:
		return SortDirectionUnspecified, true
	case datasetmd_v2.SORT_DIRECTION_ASCENDING:
		return SortDirectionAscending, true
	case datasetmd_v2.SORT_DIRECTION_DESCENDING:
		return SortDirectionDescending, true
	}

	return SortDirectionUnspecified, false
}
