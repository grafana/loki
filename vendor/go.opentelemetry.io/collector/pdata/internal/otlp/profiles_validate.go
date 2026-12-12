// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otlp // import "go.opentelemetry.io/collector/pdata/internal/otlp"

import (
	"fmt"

	"go.opentelemetry.io/collector/pdata/internal"
)

// validateProfilesIndices checks that the request's dictionary and every index
// referencing it conform to the rules of ProfilesDictionary in profiles.proto:
//
//   - every dictionary table MUST be present and its element at index 0 MUST
//     be the zero value of the table's element type, and
//   - every index MUST point to an element of the table it references.
//
// Merging profiles only remaps the indices of the merged-in side and leaves a
// 0 ("not set") index untouched. A request violating either rule would make
// its indices resolve to another request's entries once it is merged with it.
func validateProfilesIndices(request *internal.ExportProfilesServiceRequest) error {
	dict := &request.Dictionary
	lens, err := validateDictionaryZeroEntries(dict)
	if err != nil {
		return fmt.Errorf("dictionary: %w", err)
	}
	if err := validateDictionaryIndices(dict, lens); err != nil {
		return fmt.Errorf("dictionary: %w", err)
	}
	for resourceIndex, resourceProfiles := range request.ResourceProfiles {
		for scopeIndex, scopeProfiles := range resourceProfiles.ScopeProfiles {
			for profileIndex, profile := range scopeProfiles.Profiles {
				if err := validateProfileIndices(lens, profile); err != nil {
					return fmt.Errorf("resource profiles %d scope profiles %d profile %d: %w", resourceIndex, scopeIndex, profileIndex, err)
				}
			}
		}
	}
	return nil
}

// tableLens holds the lengths of the dictionary tables. It is only returned
// by validateDictionaryZeroEntries, so every length is at least 1 and index 0
// ("not set") is in range for every table.
type tableLens struct {
	mapping, location, function, link, str, attribute, stack int
}

// validateDictionaryZeroEntries checks that every table is present and holds
// the zero value of its element type at index 0, and returns the table lengths.
func validateDictionaryZeroEntries(dict *internal.ProfilesDictionary) (tableLens, error) {
	for _, err := range []error{
		validateZeroEntry("mapping_table", dict.MappingTable, isZeroMapping),
		validateZeroEntry("location_table", dict.LocationTable, isZeroLocation),
		validateZeroEntry("function_table", dict.FunctionTable, isZeroFunction),
		validateZeroEntry("link_table", dict.LinkTable, isZeroLink),
		validateZeroEntry("string_table", dict.StringTable, func(s string) bool { return s == "" }),
		validateZeroEntry("attribute_table", dict.AttributeTable, isZeroKeyValueAndUnit),
		validateZeroEntry("stack_table", dict.StackTable, isZeroStack),
	} {
		if err != nil {
			return tableLens{}, err
		}
	}
	return tableLens{
		mapping:   len(dict.MappingTable),
		location:  len(dict.LocationTable),
		function:  len(dict.FunctionTable),
		link:      len(dict.LinkTable),
		str:       len(dict.StringTable),
		attribute: len(dict.AttributeTable),
		stack:     len(dict.StackTable),
	}, nil
}

func validateZeroEntry[T any](name string, table []T, isZero func(T) bool) error {
	if len(table) == 0 {
		return fmt.Errorf("%s[0] must be present", name)
	}
	if !isZero(table[0]) {
		return fmt.Errorf("%s[0] must be the zero value", name)
	}
	return nil
}

func isZeroMapping(m *internal.Mapping) bool {
	return len(m.AttributeIndices) == 0 && m.MemoryStart == 0 && m.MemoryLimit == 0 &&
		m.FileOffset == 0 && m.FilenameStrindex == 0
}

func isZeroLocation(l *internal.Location) bool {
	return len(l.Lines) == 0 && len(l.AttributeIndices) == 0 && l.Address == 0 && l.MappingIndex == 0
}

func isZeroFunction(f *internal.Function) bool {
	return *f == internal.Function{}
}

// isZeroLink accepts both the empty and the all-zero bytes encodings of the
// trace and span IDs, which decode to the same value.
func isZeroLink(l *internal.Link) bool {
	return l.TraceId == internal.TraceID{} && l.SpanId == internal.SpanID{}
}

func isZeroKeyValueAndUnit(kv *internal.KeyValueAndUnit) bool {
	return kv.KeyStrindex == 0 && kv.UnitStrindex == 0 && kv.Value.Value == nil
}

func isZeroStack(s *internal.Stack) bool {
	return len(s.LocationIndices) == 0
}

// validateDictionaryIndices checks the indices held by dictionary entries.
// The zero entries were already validated and hold no index besides 0.
func validateDictionaryIndices(dict *internal.ProfilesDictionary, lens tableLens) error {
	for i, attr := range dict.AttributeTable {
		if err := validateIndex(lens.str, attr.KeyStrindex, attr.UnitStrindex); err != nil {
			return fmt.Errorf("attribute table %d: string %w", i, err)
		}
	}
	for i, fn := range dict.FunctionTable {
		if err := validateIndex(lens.str, fn.NameStrindex, fn.SystemNameStrindex, fn.FilenameStrindex); err != nil {
			return fmt.Errorf("function table %d: string %w", i, err)
		}
	}
	for i, mapping := range dict.MappingTable {
		if err := validateIndex(lens.str, mapping.FilenameStrindex); err != nil {
			return fmt.Errorf("mapping table %d: string %w", i, err)
		}
		if err := validateIndex(lens.attribute, mapping.AttributeIndices...); err != nil {
			return fmt.Errorf("mapping table %d: attribute %w", i, err)
		}
	}
	for i, location := range dict.LocationTable {
		if err := validateIndex(lens.mapping, location.MappingIndex); err != nil {
			return fmt.Errorf("location table %d: mapping %w", i, err)
		}
		if err := validateIndex(lens.attribute, location.AttributeIndices...); err != nil {
			return fmt.Errorf("location table %d: attribute %w", i, err)
		}
		for j, line := range location.Lines {
			if err := validateIndex(lens.function, line.FunctionIndex); err != nil {
				return fmt.Errorf("location table %d: line %d: function %w", i, j, err)
			}
		}
	}
	for i, stack := range dict.StackTable {
		if err := validateIndex(lens.location, stack.LocationIndices...); err != nil {
			return fmt.Errorf("stack table %d: location %w", i, err)
		}
	}
	return nil
}

func validateProfileIndices(lens tableLens, profile *internal.Profile) error {
	if err := validateIndex(lens.str, profile.SampleType.TypeStrindex, profile.SampleType.UnitStrindex); err != nil {
		return fmt.Errorf("sample type: string %w", err)
	}
	if err := validateIndex(lens.str, profile.PeriodType.TypeStrindex, profile.PeriodType.UnitStrindex); err != nil {
		return fmt.Errorf("period type: string %w", err)
	}
	if err := validateIndex(lens.attribute, profile.AttributeIndices...); err != nil {
		return fmt.Errorf("attribute %w", err)
	}
	for i, sample := range profile.Samples {
		if err := validateIndex(lens.stack, sample.StackIndex); err != nil {
			return fmt.Errorf("sample %d: stack %w", i, err)
		}
		if err := validateIndex(lens.link, sample.LinkIndex); err != nil {
			return fmt.Errorf("sample %d: link %w", i, err)
		}
		if err := validateIndex(lens.attribute, sample.AttributeIndices...); err != nil {
			return fmt.Errorf("sample %d: attribute %w", i, err)
		}
	}
	return nil
}

// validateIndex checks that every index names an element of a table of
// length tableLen. Singular and repeated index fields share the same rule:
// since every table holds its zero value at index 0, a 0 ("not set") index is
// always in range. A negative index wraps to a large uint32, so a single
// comparison covers both bounds. tableLen cannot exceed the int32 index range
// of a decoded table.
func validateIndex(tableLen int, indices ...int32) error {
	for _, index := range indices {
		if uint32(index) >= uint32(tableLen) {
			return fmt.Errorf("index %d out of bounds [0, %d)", index, tableLen)
		}
	}
	return nil
}
