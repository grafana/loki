package gateway

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel"
	"google.golang.org/grpc/metadata"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/bucketstat"
	dataobjmetadata "github.com/grafana/loki/v3/pkg/dataobj/metadata"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/xcap"
)

var tracer = otel.Tracer("pkg/dataobj/metastore/gateway")

// regionSectionsFromIndexRuns names the xcap region and the span of one call on the gateway. The
// reads of the call record their statistics in the region.
const regionSectionsFromIndexRuns = "metastore.SectionsFromIndexRuns"

// sectionsFromIndexRunsStatBinding ties a field of [gatewaypb.SectionsFromIndexRunsStats] to its
// xcap statistic.
type sectionsFromIndexRunsStatBinding struct {
	stat  *xcap.StatisticInt64
	field func(*gatewaypb.SectionsFromIndexRunsStats) *int64
}

// sectionsFromIndexRunsStatBindings lists the statistics that a call reports, one for each field
// of [gatewaypb.SectionsFromIndexRunsStats]. A statistic that is not in the list does not reach
// the query.
var sectionsFromIndexRunsStatBindings = []sectionsFromIndexRunsStatBinding{
	{dataobj.StatObjectsOpenedCompacted, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.ObjectsOpenedCompacted }},
	{dataobj.StatObjectsOpenedUncompacted, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.ObjectsOpenedUncompacted }},
	{metastore.StatMetastoreIndexObjectsResolvedFromCache, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.IndexObjectsResolvedFromCache }},
	{bucketstat.StatObjectBytesDownloaded, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.ObjectBytesDownloaded }},
	{bucketstat.StatObjectRequestsAttributes, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.ObjectRequestsAttributes }},
	{bucketstat.StatObjectRequestsGet, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.ObjectRequestsGet }},
	{bucketstat.StatObjectRequestsGetRange, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.ObjectRequestsGetRange }},
	{bucketstat.StatObjectRequestFailuresAttributes, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.ObjectRequestFailuresAttributes }},
	{bucketstat.StatObjectRequestFailuresGet, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.ObjectRequestFailuresGet }},
	{bucketstat.StatObjectRequestFailuresGetRange, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.ObjectRequestFailuresGetRange }},
	{dataobjmetadata.StatMetadataPrefetchBytesFromCache, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.MetadataPrefetchBytesFromCache }},
	{dataobjmetadata.StatMetadataPrefetchRequestsToCache, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.MetadataPrefetchRequestsToCache }},
	{dataobjmetadata.StatMetadataPrefetchBytesFromStorage, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.MetadataPrefetchBytesFromStorage }},
	{dataobjmetadata.StatMetadataPrefetchRequestsToStorage, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.MetadataPrefetchRequestsToStorage }},
	{dataobjmetadata.StatMetadataBytesFromCache, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.MetadataBytesFromCache }},
	{dataobjmetadata.StatMetadataRequestsToCache, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.MetadataRequestsToCache }},
	{dataobjmetadata.StatMetadataBytesFromStorage, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.MetadataBytesFromStorage }},
	{dataobjmetadata.StatMetadataRequestsToStorage, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.MetadataRequestsToStorage }},
	{metastore.StatMetastoreBloomSectionsChecked, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.BloomSectionsChecked }},
	{metastore.StatMetastoreBloomSectionsPruned, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.BloomSectionsPruned }},
	{metastore.StatMetastoreBloomSectionsAmbiguous, func(s *gatewaypb.SectionsFromIndexRunsStats) *int64 { return &s.BloomSectionsAmbiguous }},
}

// SectionsFromIndexRunsXcapStatistics returns the xcap statistics that the gateway reports to the
// caller of a SectionsFromIndexRuns call.
func SectionsFromIndexRunsXcapStatistics() []xcap.Statistic {
	statistics := make([]xcap.Statistic, len(sectionsFromIndexRunsStatBindings))
	for i, s := range sectionsFromIndexRunsStatBindings {
		statistics[i] = s.stat
	}
	return statistics
}

// sectionsFromIndexRunsStatsOf returns the statistics that the call recorded in region.
func sectionsFromIndexRunsStatsOf(region *xcap.Region) *gatewaypb.SectionsFromIndexRunsStats {
	stats := &gatewaypb.SectionsFromIndexRunsStats{}
	for _, s := range sectionsFromIndexRunsStatBindings {
		*s.field(stats) = region.Int64Value(s.stat)
	}
	return stats
}

// encodeSectionsFromIndexRunsStats returns the trailer that carries the binary form of stats.
func encodeSectionsFromIndexRunsStats(stats *gatewaypb.SectionsFromIndexRunsStats) (metadata.MD, error) {
	data, err := stats.Marshal()
	if err != nil {
		return nil, fmt.Errorf("marshal the call statistics: %w", err)
	}
	return metadata.Pairs(StatsTrailer, string(data)), nil
}

// recordSectionsFromIndexRunsStats records the statistics that trailer carries in the xcap region
// of ctx. It does nothing when ctx has no region, because the statistics have nowhere to go. It
// also does nothing when the trailer has no statistics, which is the case for a call that the
// gateway rejected before it read anything. It returns an error only when the trailer holds a value
// that is not a statistics message.
func recordSectionsFromIndexRunsStats(ctx context.Context, trailer metadata.MD) error {
	region := xcap.RegionFromContext(ctx)
	if region == nil {
		return nil
	}

	values := trailer.Get(StatsTrailer)
	if len(values) == 0 {
		return nil
	}

	stats := &gatewaypb.SectionsFromIndexRunsStats{}
	if err := stats.Unmarshal([]byte(values[0])); err != nil {
		return fmt.Errorf("unmarshal the call statistics: %w", err)
	}

	for _, s := range sectionsFromIndexRunsStatBindings {
		if value := *s.field(stats); value != 0 {
			region.Record(s.stat.Observe(value))
		}
	}
	return nil
}
