package loki

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/ingester/client"
	"github.com/grafana/loki/v3/pkg/labelaccess"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/runtime"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/config"
)

// TestLBACIngesterStoreStatsAndVolume checks that LBAC label policies are
// applied to index stats and volume queries.
func TestLBACIngesterStoreStatsAndVolume(t *testing.T) {
	const tenantID = "test"

	dir := t.TempDir()
	cfg := minimalWorkingConfig(t, dir, Ingester, func(c *Config) {
		c.LBAC.Enabled = true
		c.SchemaConfig.Configs[0].From = config.DayTime{Time: model.Now().Add(-24 * time.Hour)}
	})
	runtime.SetDefaultLimitsForYAMLUnmarshalling(cfg.OperationalConfig)
	l, err := New(cfg)
	require.NoError(t, err)

	svcs, err := l.ModuleManager.InitModuleServices(Ingester)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, svc := range svcs {
			svc.StopAsync()
		}
		l.Server.Stop()
	})

	// The ingester serves data from its store and its in-memory streams, so
	// write streams to both to make sure both will get properly filtered.
	now := time.Now()
	ctx := user.InjectOrgID(context.Background(), tenantID)
	require.NoError(t, l.Store.Put(ctx, []chunk.Chunk{
		newTestChunk(t, tenantID, `{env="dev", app="store-in"}`, now),
		newTestChunk(t, tenantID, `{env="prod", app="store-out"}`, now),
	}))
	for _, lbs := range []string{`{env="dev", app="memory-in"}`, `{env="prod", app="memory-out"}`} {
		_, err = l.Ingester.Push(ctx, &logproto.PushRequest{Streams: []logproto.Stream{
			{Labels: lbs, Entries: []logproto.Entry{{Timestamp: now, Line: "line"}}},
		}})
		require.NoError(t, err)
	}

	policies, err := labelaccess.ExtractLabelMatchersFromHeaders(http.Header{
		labelaccess.HTTPHeaderKey: {tenantID + ":" + url.PathEscape(`{env="dev"}`)},
	})
	require.NoError(t, err)
	devOnlyPolicyCtx := labelaccess.InjectLabelMatchersContext(ctx, policies)

	from, through := model.TimeFromUnixNano(now.Add(-time.Hour).UnixNano()), model.TimeFromUnixNano(now.Add(time.Hour).UnixNano())

	t.Run("without a policy all streams are counted", func(t *testing.T) {
		stats, err := l.Ingester.GetStats(ctx, &logproto.IndexStatsRequest{From: from, Through: through, Matchers: `{app=~".+"}`})
		require.NoError(t, err)
		require.Equal(t, uint64(4), stats.Streams)
	})

	t.Run("stats", func(t *testing.T) {
		stats, err := l.Ingester.GetStats(devOnlyPolicyCtx, &logproto.IndexStatsRequest{From: from, Through: through, Matchers: `{app=~".+"}`})
		require.NoError(t, err)
		require.Equal(t, uint64(2), stats.Streams)
	})

	t.Run("volume", func(t *testing.T) {
		vol, err := l.Ingester.GetVolume(devOnlyPolicyCtx, &logproto.VolumeRequest{
			From:         from,
			Through:      through,
			Matchers:     `{app=~".+"}`,
			Limit:        100,
			TargetLabels: []string{"app"},
		})
		require.NoError(t, err)
		var names []string
		for _, v := range vol.Volumes {
			names = append(names, v.Name)
		}
		require.ElementsMatch(t, []string{`{app="memory-in"}`, `{app="store-in"}`}, names)
	})
}

func newTestChunk(t *testing.T, tenantID, lbsStr string, ts time.Time) chunk.Chunk {
	t.Helper()
	lbs, err := syntax.ParseLabels(lbsStr)
	require.NoError(t, err)

	mc := chunkenc.NewMemChunk(chunkenc.ChunkFormatV4, compression.GZIP, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, 256*1024, 0)
	_, err = mc.Append(&logproto.Entry{Timestamp: ts, Line: "line"})
	require.NoError(t, err)
	require.NoError(t, mc.Close())

	from := model.TimeFromUnixNano(ts.UnixNano())
	c := chunk.NewChunk(tenantID, client.Fingerprint(lbs), lbs, chunkenc.NewFacade(mc, 0, 0), from, from, model.Now())
	require.NoError(t, c.Encode())
	return c
}
