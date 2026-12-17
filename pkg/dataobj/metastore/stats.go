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
