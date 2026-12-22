// Package labelencoding selects the encoding of stream labels and structured metadata.
package labelencoding

import (
	"fmt"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
)

// Encoding selects a policy for one object. The zero value is [Plain].
type Encoding int

const (
	// Plain stores the values as plain values compressed with Zstd.
	Plain Encoding = iota

	// Dictionary stores the values of a low-cardinality column as a
	// dictionary of distinct values and one index per value, compressed with
	// Zstd. Other columns stay [Plain].
	Dictionary

	// DictionaryUncompressed is [Dictionary] without compression.
	DictionaryUncompressed
)

const (
	plainName                  = "plain"
	dictionaryName             = "dictionary"
	dictionaryUncompressedName = "dictionary_uncompressed"
)

// Parse accepts the configuration names that [Encoding.String] returns.
func Parse(name string) (Encoding, error) {
	switch name {
	case plainName:
		return Plain, nil
	case dictionaryName:
		return Dictionary, nil
	case dictionaryUncompressedName:
		return DictionaryUncompressed, nil
	default:
		return Plain, fmt.Errorf("unknown label encoding %q, must be %q, %q or %q", name, plainName, dictionaryName, dictionaryUncompressedName)
	}
}

// String returns the configuration name of e.
func (e Encoding) String() string {
	switch e {
	case Plain:
		return plainName
	case Dictionary:
		return dictionaryName
	case DictionaryUncompressed:
		return dictionaryUncompressedName
	default:
		return fmt.Sprintf("Encoding(%d)", int(e))
	}
}

const (
	// Keep each index within two bytes.
	maxDictionarySize = 1 << 16

	// A dictionary adds an index per row. Require enough repeats to offset that cost.
	minRepeats = 4
)

func maxDistinct(populated int) int {
	return min(maxDictionarySize, populated/minRepeats)
}

func (e Encoding) columnOptions(distinct, populated int) (datasetmd.EncodingType, datasetmd.CompressionType) {
	if e == Plain || distinct == 0 || distinct > maxDistinct(populated) {
		return datasetmd.ENCODING_TYPE_PLAIN, datasetmd.COMPRESSION_TYPE_ZSTD
	}
	if e == DictionaryUncompressed {
		return datasetmd.ENCODING_TYPE_DICTIONARY, datasetmd.COMPRESSION_TYPE_NONE
	}
	return datasetmd.ENCODING_TYPE_DICTIONARY, datasetmd.COMPRESSION_TYPE_ZSTD
}

// Cardinality tracks the distinct non-null values of one column.
type Cardinality struct {
	limit     int
	populated int
	values    map[string]struct{}
}

// NewCardinality sets an upper bound from the row count, including nulls.
func NewCardinality(rows int) *Cardinality {
	return &Cardinality{limit: maxDistinct(rows), values: make(map[string]struct{})}
}

// Add returns false when the column must stay plain. No later value can
// change that decision, so the caller can stop counting.
func (c *Cardinality) Add(value string) bool {
	if c.values == nil {
		return false
	}
	c.populated++
	c.values[value] = struct{}{}
	if len(c.values) > c.limit {
		c.values = nil
		return false
	}
	return true
}

// Options selects the encoding and compression from the actual number of
// non-null rows. A nil counter selects plain encoding.
func (c *Cardinality) Options(encoding Encoding) (datasetmd.EncodingType, datasetmd.CompressionType) {
	if c == nil {
		return datasetmd.ENCODING_TYPE_PLAIN, datasetmd.COMPRESSION_TYPE_ZSTD
	}
	return encoding.columnOptions(len(c.values), c.populated)
}
