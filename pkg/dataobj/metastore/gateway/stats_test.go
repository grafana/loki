package gateway

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/xcap"
	"github.com/grafana/loki/v3/pkg/xcap/xcaptest"
)

func TestSectionsFromIndexRunsStats(t *testing.T) {
	t.Run("lists each field of the message once, so no statistic is forgotten", func(t *testing.T) {
		stats := &gatewaypb.SectionsFromIndexRunsStats{}
		for _, s := range sectionsFromIndexRunsStatBindings {
			require.Zero(t, *s.field(stats), "two entries use the same field")
			*s.field(stats) = 1
		}

		value := reflect.ValueOf(*stats)
		for i := range value.NumField() {
			require.Equal(t, int64(1), value.Field(i).Int(), "the field %s has no entry", value.Type().Field(i).Name)
		}
	})

	t.Run("pairs each field with the statistic that its name says", func(t *testing.T) {
		statsType := reflect.TypeFor[gatewaypb.SectionsFromIndexRunsStats]()
		for _, s := range sectionsFromIndexRunsStatBindings {
			stats := &gatewaypb.SectionsFromIndexRunsStats{}
			*s.field(stats) = 1

			var fieldName string
			value := reflect.ValueOf(*stats)
			for i := range value.NumField() {
				if value.Field(i).Int() != 0 {
					fieldName = protoNameOf(t, statsType.Field(i))
				}
			}

			_, withoutFirstSegment, found := strings.Cut(s.stat.Name(), ".")
			require.True(t, found, s.stat.Name())
			require.Equal(t, strings.ReplaceAll(withoutFirstSegment, ".", "_"), fieldName, "the field of the statistic %s", s.stat.Name())
		}
	})

	t.Run("lists each statistic once", func(t *testing.T) {
		seen := map[xcap.StatisticKey]bool{}
		for _, s := range sectionsFromIndexRunsStatBindings {
			require.False(t, seen[s.stat.Key()], "the statistic %s is listed twice", s.stat.Name())
			seen[s.stat.Key()] = true
		}
		require.Len(t, SectionsFromIndexRunsXcapStatistics(), len(sectionsFromIndexRunsStatBindings))
	})

	t.Run("gives back in the region of the caller what the region of the gateway recorded", func(t *testing.T) {
		gatewayCtx, _ := xcaptest.NewRegion(t)
		for i, s := range sectionsFromIndexRunsStatBindings {
			xcap.RegionFromContext(gatewayCtx).Record(s.stat.Observe(int64(i + 1)))
		}

		trailer, err := encodeSectionsFromIndexRunsStats(sectionsFromIndexRunsStatsOf(xcap.RegionFromContext(gatewayCtx)))
		require.NoError(t, err)
		callerCtx, recorded := xcaptest.NewRegion(t)
		require.NoError(t, recordSectionsFromIndexRunsStats(callerCtx, trailer))

		for i, s := range sectionsFromIndexRunsStatBindings {
			require.Equal(t, int64(i+1), recorded(s.stat), s.stat.Name())
		}
	})

	t.Run("records nothing when the trailer has no statistics", func(t *testing.T) {
		callerCtx, recorded := xcaptest.NewRegion(t)

		require.NoError(t, recordSectionsFromIndexRunsStats(callerCtx, nil))

		for _, s := range sectionsFromIndexRunsStatBindings {
			require.Zero(t, recorded(s.stat), s.stat.Name())
		}
	})

	t.Run("returns an error for a trailer that is not a statistics message, unless the context has no region", func(t *testing.T) {
		trailer := metadata.Pairs(StatsTrailer, "\xff\xff\xff")
		callerCtx, _ := xcaptest.NewRegion(t)

		require.ErrorContains(t, recordSectionsFromIndexRunsStats(callerCtx, trailer), "unmarshal the call statistics")
		require.NoError(t, recordSectionsFromIndexRunsStats(t.Context(), trailer))
	})
}

// protoNameOf returns the name that the protobuf tag of the field gives.
func protoNameOf(t *testing.T, field reflect.StructField) string {
	t.Helper()

	for _, part := range strings.Split(field.Tag.Get("protobuf"), ",") {
		if name, ok := strings.CutPrefix(part, "name="); ok {
			return name
		}
	}
	require.Fail(t, "the field has no protobuf name", field.Name)
	return ""
}
