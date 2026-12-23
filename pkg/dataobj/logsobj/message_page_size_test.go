package logsobj

import (
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestBuilder_SetMessagePageSizeHint(t *testing.T) {
	newBuilder := func(t *testing.T) *Builder {
		t.Helper()
		cfg := testBuilderConfig
		cfg.TargetPageSize = 2048
		builder, err := NewBuilder(testTenant, cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		return builder
	}
	stream := logproto.Stream{Labels: `{app="api"}`}
	for i := range 6 {
		stream.Entries = append(stream.Entries, logproto.Entry{Timestamp: time.Unix(int64(i+1), 0), Line: strings.Repeat("a", 900)})
	}

	t.Run("rejects invalid sizes and changes to a buffered object", func(t *testing.T) {
		builder := newBuilder(t)
		defer builder.Reset()
		require.Error(t, builder.SetMessagePageSizeHint(-1))
		require.Error(t, builder.SetMessagePageSizeHint(int(testBuilderConfig.TargetObjectSize)))
		require.NoError(t, builder.Append(stream, time.Unix(10, 0)))
		require.Error(t, builder.SetMessagePageSizeHint(4096))
	})

	t.Run("keeps the hint across flushes until zero restores the shared size", func(t *testing.T) {
		builder := newBuilder(t)
		defer builder.Reset()
		check := func(object *dataobj.Object, want []uint64) {
			t.Helper()
			var rows []uint64
			for _, section := range object.Sections().Filter(logs.CheckSection) {
				opened, err := logs.Open(t.Context(), section)
				require.NoError(t, err)
				stats, err := logs.ReadStats(t.Context(), opened)
				require.NoError(t, err)
				for _, column := range stats.Columns {
					if column.Type == logs.ColumnTypeMessage.String() {
						for _, page := range column.Pages {
							rows = append(rows, page.RowsCount)
						}
					}
				}
			}
			require.Equal(t, want, rows)
		}
		require.NoError(t, builder.SetMessagePageSizeHint(4096))
		require.NoError(t, builder.Append(stream, time.Unix(10, 0)))
		first, firstCloser, err := builder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, firstCloser.Close()) })
		check(first, []uint64{4, 2})

		require.NoError(t, builder.Append(stream, time.Unix(10, 0)))
		sorted, sortedCloser, err := builder.FlushAndSort(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sortedCloser.Close()) })
		check(sorted, []uint64{4, 2})

		require.NoError(t, builder.SetMessagePageSizeHint(0))
		require.NoError(t, builder.Append(stream, time.Unix(10, 0)))
		last, lastCloser, err := builder.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, lastCloser.Close()) })
		check(last, []uint64{2, 2, 2})
	})
}
