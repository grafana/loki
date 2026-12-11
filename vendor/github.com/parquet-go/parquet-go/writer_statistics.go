package parquet

import "slices"

// computeUnencodedByteArraySize returns the sum of the value lengths in a
// BYTE_ARRAY page, excluding the length prefixes.
func computeUnencodedByteArraySize(page Page) int64 {
	values := page.Data()
	dictionary := page.Dictionary()
	if dictionary == nil {
		return values.Size()
	}

	// A dictionary page stores each distinct value once. Count its byte length
	// every time that value occurs in the data page.
	entries := dictionary.Page().Data()
	_, offsets := entries.ByteArray()
	var size int64
	for _, index := range values.Int32() {
		i := int(index)
		size += int64(offsets[i+1] - offsets[i])
	}
	return size
}

// accumulateLevelHistogram adds level counts from levels to histogram.
func accumulateLevelHistogram(histogram []int64, levels []byte) {
	for _, level := range levels {
		histogram[level]++
	}
}

// appendPageLevelHistogram creates a per-page histogram and appends it to histograms.
// Returns the updated histogram slice with (maxLevel + 1) new elements appended.
func appendPageLevelHistogram(histograms []int64, levels []byte, maxLevel byte) []int64 {
	histSize := int(maxLevel) + 1
	startIndex := len(histograms)
	histograms = slices.Grow(histograms, histSize)[:startIndex+histSize]
	clear(histograms[startIndex : startIndex+histSize])

	for _, level := range levels {
		histograms[startIndex+int(level)]++
	}

	return histograms
}

// accumulateAndAppendPageLevelHistogram combines accumulateLevelHistogram and
// appendPageLevelHistogram into a single pass through the levels array.
// It updates both the column-level histogram and creates a per-page histogram.
func accumulateAndAppendPageLevelHistogram(
	columnHistogram []int64,
	pageHistograms []int64,
	levels []byte,
	maxLevel byte,
) []int64 {
	histSize := int(maxLevel) + 1
	startIndex := len(pageHistograms)
	pageHistograms = slices.Grow(pageHistograms, histSize)[:startIndex+histSize]
	clear(pageHistograms[startIndex : startIndex+histSize])

	for _, level := range levels {
		columnHistogram[level]++
		pageHistograms[startIndex+int(level)]++
	}

	return pageHistograms
}
