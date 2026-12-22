package metastore

import (
	"github.com/grafana/loki/v3/pkg/xcap"
)

// RegionSections names the xcap region of [ObjectMetastore.Sections] and
// [ObjectMetastore.SectionsStream]. The region lasts until the sequence ends, so it also covers
// the time the caller spends on each batch.
const RegionSections = "metastore.Sections"

// RegionGetIndexes names the xcap region of [ObjectMetastore.GetIndexes]. It holds the reads of the
// TOC objects and no read of an index object.
const RegionGetIndexes = "metastore.GetIndexes"

// Metastore statistics.
var (
	// StatMetastoreSectionsDuration is the longest time one sections resolution took, in nanoseconds. It
	// records only when the resolution ends without an error and without being canceled. The time does not
	// include the time the caller spends iterating on the result when using the streaming API.
	StatMetastoreSectionsDuration = xcap.NewStatisticInt64("metastore.sections.duration", xcap.AggregationTypeMax)

	// StatMetastoreSectionsFirstIndexDuration is the longest time one sections resolution took to yield the
	// sections of its first index object, in nanoseconds. A later error or break keeps the stat.
	StatMetastoreSectionsFirstIndexDuration = xcap.NewStatisticInt64("metastore.sections.first_index.duration", xcap.AggregationTypeMax)

	// StatMetastoreTocTables is the number of TOC tables read.
	StatMetastoreTocTables = xcap.NewStatisticInt64("metastore.toc.tables", xcap.AggregationTypeSum)

	// StatMetastoreIndexObjects is the number of index objects resolved from the TOC lookup.
	StatMetastoreIndexObjects = xcap.NewStatisticInt64("metastore.index.objects", xcap.AggregationTypeSum)

	// StatMetastoreIndexObjectsResolvedFromCache is the number of index objects that the sections
	// resolver cache covered for a lookup, so the lookup did not read them. A lookup that succeeds
	// counts the index objects of its run when it finds its value in the cache, or waits for the load
	// of another lookup. A lookup that runs a load does not count. The reads of that load count in
	// the opened objects, the bytes and the requests of the data object statistics. A lookup that
	// fails counts nothing.
	//
	// So each read counts once, in the query of the lookup that ran the load. This holds when that
	// lookup waits for the load and the client reads the trailer of the call. Reads that a load makes
	// after the gateway ended the call record in a region that has ended, and nothing counts them.
	//
	// The local read never uses the cache, so it never records the statistic.
	StatMetastoreIndexObjectsResolvedFromCache = xcap.NewStatisticInt64("metastore.index.objects.resolved_from_cache", xcap.AggregationTypeSum)

	// StatMetastoreSectionsResolved is the number of logs section resolved by the metastore query.
	StatMetastoreSectionsResolved = xcap.NewStatisticInt64("metastore.logs.sections.resolved", xcap.AggregationTypeSum)

	// StatMetastoreBloomSectionsChecked is the number of distinct logs sections that a
	// SectionsFromIndexRun call checked against its equality predicates. They are the sections that
	// match the stream selector in the shard buckets of the hash range, and that the time window
	// keeps. The call returns the checked sections that no predicate removes. So they include the
	// sections that have an ambiguous predicate.
	//
	// A call without an equality predicate that has a non-empty value records nothing. The call
	// counts from the cached answers each time, so the sections resolver cache does not change the
	// value. The local read never records it.
	StatMetastoreBloomSectionsChecked = xcap.NewStatisticInt64("metastore.bloom.sections.checked", xcap.AggregationTypeSum)

	// StatMetastoreBloomSectionsPruned is the number of checked sections that the equality predicates
	// remove. A predicate removes a section that has no label row for its name and no bloom hit for
	// its value. A bloom false positive keeps its section, so it does not count.
	StatMetastoreBloomSectionsPruned = xcap.NewStatisticInt64("metastore.bloom.sections.pruned", xcap.AggregationTypeSum)

	// StatMetastoreBloomSectionsAmbiguous is the number of returned checked sections where at least
	// one predicate is ambiguous. A predicate is ambiguous for a section when the section has a label
	// row for its name. The predicate can then mean a stream label or structured metadata. A bloom
	// holds structured metadata only, so the call skips it for an ambiguous predicate.
	//
	// It separates two reasons why a checked section stays in the result. The bloom filters judged
	// it and kept it, or the call skipped them. A high share means that the predicates are mostly
	// ambiguous. Then a low pruning ratio does not show weak bloom filters.
	StatMetastoreBloomSectionsAmbiguous = xcap.NewStatisticInt64("metastore.bloom.sections.ambiguous", xcap.AggregationTypeSum)

	// StatPostingsLabelColumnNameTotalPages – the total number of "column_name" column pages for label-based postings,
	// sum across all the sections.
	StatPostingsLabelColumnNameTotalPages = xcap.NewStatisticInt64(
		"dataobj.postings.label.column_name.pages.total",
		xcap.AggregationTypeSum,
	)

	// StatPostingsLabelColumnNameRelevantPages – the total number of "column_name" column relevant pages for
	// label-based postings, sum across all the sections.
	StatPostingsLabelColumnNameRelevantPages = xcap.NewStatisticInt64(
		"dataobj.postings.label.column_name.pages.relevant",
		xcap.AggregationTypeSum,
	)

	// StatPostingsBloomColumnNameTotalPages – the total number of "column_name" column pages for bloom-based postings,
	// sum across all the sections.
	StatPostingsBloomColumnNameTotalPages = xcap.NewStatisticInt64(
		"dataobj.postings.bloom.column_name.pages.total",
		xcap.AggregationTypeSum,
	)

	// StatPostingsBloomColumnNameRelevantPages – the total number of "column_name" column relevant pages for
	// bloom-based postings, sum across all the sections.
	StatPostingsBloomColumnNameRelevantPages = xcap.NewStatisticInt64(
		"dataobj.postings.bloom.column_name.pages.relevant",
		xcap.AggregationTypeSum,
	)
)
