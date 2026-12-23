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

// PlainOptions returns the encoding and compression of a plain column.
func PlainOptions() (datasetmd.EncodingType, datasetmd.CompressionType) {
	return datasetmd.ENCODING_TYPE_PLAIN, datasetmd.COMPRESSION_TYPE_ZSTD
}

// columnOptions keeps an empty column plain, because a dictionary of no
// entries saves nothing.
func (e Encoding) columnOptions(distinct, populated int) (datasetmd.EncodingType, datasetmd.CompressionType) {
	if e == Plain || distinct == 0 || distinct > maxDistinct(populated) {
		return PlainOptions()
	}
	if e == DictionaryUncompressed {
		return datasetmd.ENCODING_TYPE_DICTIONARY, datasetmd.COMPRESSION_TYPE_NONE
	}
	return datasetmd.ENCODING_TYPE_DICTIONARY, datasetmd.COMPRESSION_TYPE_ZSTD
}

// Cardinality counts the distinct non-null values of one column. It stops
// counting once the column has too many distinct values for a dictionary.
// Use [NewCardinality] to create one. The zero value has a limit of zero, so
// it keeps every column plain.
type Cardinality struct {
	limit      int
	populated  int
	values     map[string]struct{}
	overflowed bool
}

// NewCardinality returns a Cardinality for a column of at most rows non-null
// values. The count sets the limit of distinct values before Add stops. A
// larger count is safe, because Options checks the actual non-null count.
func NewCardinality(rows int) *Cardinality {
	return &Cardinality{limit: maxDistinct(rows)}
}

// Add records a non-null value. It returns false once the column must stay
// plain. No later value can change that result, so the caller can stop.
func (c *Cardinality) Add(value string) bool {
	if c.overflowed {
		return false
	}
	c.populated++
	if c.values == nil {
		c.values = make(map[string]struct{})
	}
	c.values[value] = struct{}{}
	if len(c.values) > c.limit {
		// Drop the values, because they can no longer change the result.
		c.overflowed, c.values = true, nil
		return false
	}
	return true
}

// Options returns the encoding and compression of the column under encoding.
// The count of non-null rows, not the row count, decides the ratio of repeats.
func (c *Cardinality) Options(encoding Encoding) (datasetmd.EncodingType, datasetmd.CompressionType) {
	if c.overflowed {
		return PlainOptions()
	}
	return encoding.columnOptions(len(c.values), c.populated)
}
