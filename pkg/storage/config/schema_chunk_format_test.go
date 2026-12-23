package config

import (
	"testing"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/stretchr/testify/require"
)

func TestSchemaChunkFormatOverride(t *testing.T) {
	for _, tc := range []struct {
		schema, store, format string
		want                  byte
		bad                   bool
	}{
		{"v12", "boltdb-shipper", "", chunkenc.ChunkFormatV3, false},
		{"v13", "tsdb", "", chunkenc.ChunkFormatV4, false},
		{"v13", "tsdb", "v4", chunkenc.ChunkFormatV4, false},
		{"v13", "tsdb", "v5", chunkenc.ChunkFormatV5, false},
		{"v12", "tsdb", "v5", 0, true},
		{"v13", "boltdb-shipper", "v5", 0, true},
		{"v13", "tsdb", "v6", 0, true},
		{"v12", "tsdb", "v4", 0, true},
	} {
		t.Run(tc.schema+"/"+tc.store+"/"+tc.format, func(t *testing.T) {
			cfg := PeriodConfig{Schema: tc.schema, IndexType: tc.store, ChunkFormatVersion: tc.format}
			got, head, err := cfg.ChunkFormat()
			if tc.bad {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, chunkenc.ChunkHeadFormatFor(tc.want), head)
		})
	}
}
