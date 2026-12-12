// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otlp // import "go.opentelemetry.io/collector/pdata/internal/otlp"

import (
	"errors"
	"fmt"

	"go.opentelemetry.io/collector/pdata/internal"
)

var errProfilesStringIndexNotInitialized = errors.New("profiles dictionary string index is not initialized")

// EnsureProfilesDictionaryZeroEntries adds the zero value at index 0 of every
// empty dictionary table, so that the dictionary carries every table as
// required by profiles.proto. Appending to an empty table shifts no index.
func EnsureProfilesDictionaryZeroEntries(dict *internal.ProfilesDictionary) {
	if len(dict.MappingTable) == 0 {
		dict.MappingTable = append(dict.MappingTable, internal.NewMapping())
	}
	if len(dict.LocationTable) == 0 {
		dict.LocationTable = append(dict.LocationTable, internal.NewLocation())
	}
	if len(dict.FunctionTable) == 0 {
		dict.FunctionTable = append(dict.FunctionTable, internal.NewFunction())
	}
	if len(dict.LinkTable) == 0 {
		dict.LinkTable = append(dict.LinkTable, internal.NewLink())
	}
	if len(dict.StringTable) == 0 {
		dict.StringTable = append(dict.StringTable, "")
	}
	if len(dict.AttributeTable) == 0 {
		dict.AttributeTable = append(dict.AttributeTable, internal.NewKeyValueAndUnit())
	}
	if len(dict.StackTable) == 0 {
		dict.StackTable = append(dict.StackTable, internal.NewStack())
	}
}

// ConvertProfilesToReferences interns resource and scope attribute strings in
// the profiles dictionary. The request must be mutable.
func ConvertProfilesToReferences(request *internal.ExportProfilesServiceRequest) error {
	EnsureProfilesDictionaryZeroEntries(&request.Dictionary)
	stringTable := &request.Dictionary.StringTable

	stringIndex := make(map[string]int32, len(*stringTable))
	for i, value := range *stringTable {
		if i == 0 && value != "" {
			// Preserve existing dictionary indices without using the reserved
			// zero index for a new attribute key.
			continue
		}
		// Keep the first occurrence so the required empty string resolves to
		// the canonical index 0 even if the table already contains duplicates.
		if _, ok := stringIndex[value]; !ok {
			stringIndex[value] = int32(i)
		}
	}

	getStringIndex := func(s string) (int32, error) {
		if stringIndex == nil {
			return 0, errProfilesStringIndexNotInitialized
		}
		if index, ok := stringIndex[s]; ok {
			return index, nil
		}
		index := int32(len(*stringTable))
		*stringTable = append(*stringTable, s)
		stringIndex[s] = index
		return index, nil
	}

	for resourceIndex, resourceProfiles := range request.ResourceProfiles {
		if err := ConvertProfilesKeyValuesToReferences(getStringIndex, resourceProfiles.Resource.Attributes); err != nil {
			return fmt.Errorf("resource profiles %d resource attributes: %w", resourceIndex, err)
		}
		for scopeIndex, scopeProfiles := range resourceProfiles.ScopeProfiles {
			if err := ConvertProfilesKeyValuesToReferences(getStringIndex, scopeProfiles.Scope.Attributes); err != nil {
				return fmt.Errorf("resource profiles %d scope profiles %d attributes: %w", resourceIndex, scopeIndex, err)
			}
		}
	}
	return nil
}

// ResolveProfilesReferences resolves resource, scope and attribute table string-table
// references so pdata consumers can access the attributes transparently, and
// rejects requests with dictionary indices that are out of range.
func ResolveProfilesReferences(request *internal.ExportProfilesServiceRequest) error {
	if err := validateProfilesIndices(request); err != nil {
		return err
	}
	stringTable := request.Dictionary.StringTable
	for resourceIndex, resourceProfiles := range request.ResourceProfiles {
		if err := ResolveProfilesKeyValueReferences(stringTable, resourceProfiles.Resource.Attributes); err != nil {
			return fmt.Errorf("resource profiles %d resource attributes: %w", resourceIndex, err)
		}
		for scopeIndex, scopeProfiles := range resourceProfiles.ScopeProfiles {
			if err := ResolveProfilesKeyValueReferences(stringTable, scopeProfiles.Scope.Attributes); err != nil {
				return fmt.Errorf("resource profiles %d scope profiles %d attributes: %w", resourceIndex, scopeIndex, err)
			}
		}
	}
	// Attribute table values are not rewritten when profiles are merged, so a
	// string reference left in one would resolve against another request's table.
	for i, attr := range request.Dictionary.AttributeTable {
		if err := ResolveProfilesAnyValueReference(stringTable, &attr.Value); err != nil {
			return fmt.Errorf("attribute table %d value: %w", i, err)
		}
	}
	return nil
}

// ConvertProfilesKeyValuesToReferences converts attribute strings to dictionary references.
func ConvertProfilesKeyValuesToReferences(getStringIndex func(string) (int32, error), keyValues []internal.KeyValue) error {
	for i := range keyValues {
		keyValue := &keyValues[i]
		if keyValue.Key != "" && keyValue.KeyStrindex != 0 {
			return fmt.Errorf("attribute %d has both key and key_strindex set", i)
		}
		if keyValue.Key != "" {
			index, err := getStringIndex(keyValue.Key)
			if err != nil {
				return err
			}
			keyValue.KeyStrindex = index
			keyValue.Key = ""
		}
		if err := ConvertProfilesAnyValueToReference(getStringIndex, &keyValue.Value); err != nil {
			return err
		}
	}
	return nil
}

// ConvertProfilesAnyValueToReference converts strings recursively in an attribute value.
func ConvertProfilesAnyValueToReference(getStringIndex func(string) (int32, error), value *internal.AnyValue) error {
	switch original := value.Value.(type) {
	case *internal.AnyValue_StringValueStrindex:
		return nil
	case *internal.AnyValue_StringValue:
		index, err := getStringIndex(original.StringValue)
		if err != nil {
			return err
		}
		reference := internal.NewAnyValue_StringValueStrindex()
		reference.StringValueStrindex = index
		value.Value = reference
	case *internal.AnyValue_KvlistValue:
		if original.KvlistValue != nil {
			return ConvertProfilesKeyValuesToReferences(getStringIndex, original.KvlistValue.Values)
		}
	case *internal.AnyValue_ArrayValue:
		if original.ArrayValue != nil {
			for i := range original.ArrayValue.Values {
				if err := ConvertProfilesAnyValueToReference(getStringIndex, &original.ArrayValue.Values[i]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ResolveProfilesKeyValueReferences resolves attribute dictionary references.
func ResolveProfilesKeyValueReferences(stringTable []string, keyValues []internal.KeyValue) error {
	for i := range keyValues {
		keyValue := &keyValues[i]
		if keyValue.Key != "" && keyValue.KeyStrindex != 0 {
			return fmt.Errorf("attribute %d has both key and key_strindex set", i)
		}
		if keyValue.KeyStrindex < 0 || (keyValue.KeyStrindex > 0 && int(keyValue.KeyStrindex) >= len(stringTable)) {
			return fmt.Errorf("attribute %d has invalid key_strindex %d", i, keyValue.KeyStrindex)
		}
		if keyValue.KeyStrindex > 0 {
			keyValue.Key = stringTable[keyValue.KeyStrindex]
			keyValue.KeyStrindex = 0
		}
		if err := ResolveProfilesAnyValueReference(stringTable, &keyValue.Value); err != nil {
			return fmt.Errorf("attribute %d value: %w", i, err)
		}
	}
	return nil
}

// ResolveProfilesAnyValueReference resolves string references recursively in an attribute value.
func ResolveProfilesAnyValueReference(stringTable []string, value *internal.AnyValue) error {
	switch original := value.Value.(type) {
	case *internal.AnyValue_StringValueStrindex:
		if original.StringValueStrindex < 0 || int(original.StringValueStrindex) >= len(stringTable) {
			return fmt.Errorf("invalid string_value_strindex %d", original.StringValueStrindex)
		}
		resolved := internal.NewAnyValue_StringValue()
		resolved.StringValue = stringTable[original.StringValueStrindex]
		value.Value = resolved
	case *internal.AnyValue_KvlistValue:
		if original.KvlistValue != nil {
			return ResolveProfilesKeyValueReferences(stringTable, original.KvlistValue.Values)
		}
	case *internal.AnyValue_ArrayValue:
		if original.ArrayValue != nil {
			for i := range original.ArrayValue.Values {
				if err := ResolveProfilesAnyValueReference(stringTable, &original.ArrayValue.Values[i]); err != nil {
					return fmt.Errorf("array value %d: %w", i, err)
				}
			}
		}
	}
	return nil
}
