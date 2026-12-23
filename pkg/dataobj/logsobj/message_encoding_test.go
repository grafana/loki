package logsobj

import (
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/pkg/push"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/logs"
	"github.com/grafana/loki/v3/pkg/logproto"
)

func TestBuilder_MessageEncoding(t *testing.T) {
	lines := []string{"", "hello 世界", string([]byte{0, 255, 1}), strings.Repeat("message ", 50), "last line"}
	now := time.Unix(10, 0)

	appendLines := func(t *testing.T, b *Builder) {
		t.Helper()
		for i, line := range lines {
			require.NoError(t, b.Append(logproto.Stream{
				Labels:  `{app="api"}`,
				Entries: []push.Entry{{Timestamp: time.Unix(int64(i+1), 0), Line: line}},
			}, now))
		}
	}

	for _, f := range builderFlushes {
		t.Run(f.name+" writes the message encoding of the overrides and applies a change to the next object", func(t *testing.T) {
			overrides := &mutableOverrides{messageEncoding: logs.MessageEncodingFSST}
			cfg := testBuilderConfig
			cfg.MaxPageRows = 2
			b, err := NewBuilder(testTenant, cfg, nil, NewBuilderMetrics(), log.NewNopLogger(), overrides)
			require.NoError(t, err)

			appendLines(t, b)
			overrides.messageEncoding = logs.MessageEncodingOnPair
			first, firstCloser, err := f.flush(t, b)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, firstCloser.Close()) })
			requireMessageEncoding(t, first, "ENCODING_TYPE_FSST", "COMPRESSION_TYPE_NONE")
			require.ElementsMatch(t, lines, recordLines(t, first, testTenant))

			appendLines(t, b)
			second, secondCloser, err := f.flush(t, b)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, secondCloser.Close()) })
			requireMessageEncoding(t, second, "ENCODING_TYPE_ONPAIR", "COMPRESSION_TYPE_NONE")
			require.ElementsMatch(t, lines, recordLines(t, second, testTenant))
		})
	}

	t.Run("NoTenantOverrides writes plain messages", func(t *testing.T) {
		b, err := NewBuilder(testTenant, testBuilderConfig, nil, NewBuilderMetrics(), log.NewNopLogger(), NoTenantOverrides{})
		require.NoError(t, err)
		appendLines(t, b)

		obj, closer, err := b.Flush()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, closer.Close()) })
		requireMessageEncoding(t, obj, "ENCODING_TYPE_PLAIN", "COMPRESSION_TYPE_ZSTD")
	})
}

// requireMessageEncoding checks that every page of the message columns in obj
// has the given encoding, and that every message column has the given
// compression.
func requireMessageEncoding(t *testing.T, obj *dataobj.Object, wantEncoding, wantCompression string) {
	t.Helper()

	var pages int
	for _, sec := range obj.Sections().Filter(logs.CheckSection) {
		section, err := logs.Open(t.Context(), sec)
		require.NoError(t, err)
		stats, err := logs.ReadStats(t.Context(), section)
		require.NoError(t, err)

		for _, column := range stats.Columns {
			if column.Type != logs.ColumnTypeMessage.String() {
				continue
			}
			require.Equal(t, wantCompression, column.Compression)
			for _, page := range column.Pages {
				require.Equal(t, wantEncoding, page.Encoding)
				pages++
			}
		}
	}
	require.Positive(t, pages, "obj must have message pages")
}
