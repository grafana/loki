package ingester

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/logproto"
	storageconfig "github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/validation"
)

func TestStreamChunkFormatBoundaryAndRecovery(t *testing.T) {
	boundary := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	schema := storageconfig.SchemaConfig{Configs: []storageconfig.PeriodConfig{
		{From: storageconfig.DayTime{Time: model.TimeFromUnixNano(boundary.Add(-24 * time.Hour).UnixNano())}, Schema: "v13", IndexType: "tsdb"},
		{From: storageconfig.DayTime{Time: model.TimeFromUnixNano(boundary.UnixNano())}, Schema: "v13", IndexType: "tsdb", ChunkFormatVersion: "v5"},
	}}
	newTestStream := func() *stream {
		limits, err := validation.NewOverrides(defaultLimitsTestConfig(), nil)
		require.NoError(t, err)
		limiter := NewLimiter(limits, NilMetrics, newIngesterRingLimiterStrategy(&ringCountMock{count: 1}, 1), &TenantBasedStrategy{limits: limits})
		cfg := defaultConfig()
		cfg.SyncPeriod = 0
		cfg.MaxChunkAge = 2 * time.Hour
		s := newStream(chunkenc.ChunkFormatV4, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, cfg, limiter.rateLimitStrategy, "fake", 0, labels.FromStrings("job", "format"), NewStreamRateCalculator(), NilMetrics, nil, nil, "24", noPolicy)
		s.chunkFormatAt = func(at model.Time) (byte, chunkenc.HeadBlockFmt, error) {
			p, err := schema.SchemaForTime(at)
			if err != nil {
				return 0, 0, err
			}
			return p.ChunkFormat()
		}
		return s
	}
	entries := []logproto.Entry{
		{Timestamp: boundary.Add(-time.Second), Line: "old"},
		{Timestamp: boundary, Line: "new"},
		{Timestamp: boundary.Add(-time.Millisecond), Line: "late old period"},
		{Timestamp: boundary.Add(time.Second), Line: "new again"},
	}
	s := newTestStream()
	// WAL replay uses the same accepted-entry rotation path as live ingestion.
	_, err := s.PushWalReplay(context.Background(), entries, 0, nil, time.Time{})
	require.NoError(t, err)
	require.Len(t, s.chunks, 4)
	for i, want := range []byte{chunkenc.ChunkFormatV4, chunkenc.ChunkFormatV5, chunkenc.ChunkFormatV4, chunkenc.ChunkFormatV5} {
		require.Equal(t, want, s.chunks[i].chunk.Format())
		require.Equal(t, i < 3, s.chunks[i].closed)
	}
	wire, err := toWireChunks(s.chunks, nil)
	require.NoError(t, err)
	defer func() { _, _ = toWireChunks(nil, wire) }()
	chunks := make([]Chunk, len(wire))
	for i := range wire {
		chunks[i] = wire[i].Chunk
	}
	recovered := newTestStream() // Initial format differs from checkpoint's live chunk.
	_, _, err = recovered.setChunks(chunks)
	require.NoError(t, err)
	recovered.entryCt = s.entryCt
	recovered.highestTs = s.highestTs
	recovered.lastLine = s.lastLine
	_, err = recovered.PushWalReplay(context.Background(), []logproto.Entry{{Timestamp: boundary.Add(2 * time.Second), Line: "after recovery"}}, s.entryCt+1, nil, time.Time{})
	require.NoError(t, err)
	require.Len(t, recovered.chunks, 4, "checkpoint's v5 chunk should remain appendable")
	require.Equal(t, chunkenc.ChunkFormatV5, recovered.chunks[3].chunk.Format())
	require.Equal(t, 2, recovered.chunks[3].chunk.Size())
	_, err = recovered.PushWalReplay(context.Background(), entries, s.entryCt, nil, time.Time{})
	require.ErrorIs(t, err, ErrEntriesExist)
	require.Len(t, recovered.chunks, 4, "duplicate WAL record must not rotate chunks")

	// The flush-time experiment must rotate a recovered native-v5 head before
	// appending, including when no explicit format remains in the schema.
	for _, explicitV5 := range []bool{false, true} {
		recovered := newTestStream()
		_, _, err = recovered.setChunks(chunks)
		require.NoError(t, err)
		recovered.entryCt = s.entryCt
		recovered.highestTs = s.highestTs
		recovered.lastLine = s.lastLine
		trialSchema := schema
		if !explicitV5 {
			trialSchema.Configs = schema.Configs[:1]
		}
		trial := &instance{instanceID: shadowV5SourceTenant, schemaconfig: &trialSchema, cfg: &Config{V5ShadowTenant: shadowV5SourceTenant}}
		trial.setStreamChunkFormatSelector(recovered)
		_, err = recovered.PushWalReplay(context.Background(), []logproto.Entry{{Timestamp: boundary.Add(2 * time.Second), Line: "after recovery"}}, s.entryCt+1, nil, time.Time{})
		require.NoError(t, err)
		require.Len(t, recovered.chunks, 5)
		require.True(t, recovered.chunks[3].closed)
		require.Equal(t, chunkenc.ChunkFormatV5, recovered.chunks[3].chunk.Format())
		require.Equal(t, chunkenc.ChunkFormatV4, recovered.chunks[4].chunk.Format())
	}
}

func TestShadowV5ResidentFormatSelection(t *testing.T) {
	for _, tc := range []struct {
		tenant, schema, explicit string
		want                     byte
	}{
		{shadowV5SourceTenant, "v13", "", chunkenc.ChunkFormatV4},
		{shadowV5SourceTenant, "v13", "v5", chunkenc.ChunkFormatV4},
		{shadowV5SourceTenant, "v12", "", chunkenc.ChunkFormatV3},
		{"control", "v13", "v5", chunkenc.ChunkFormatV5},
		{shadowV5Tenant, "v13", "v5", chunkenc.ChunkFormatV5},
	} {
		t.Run(tc.tenant+"/"+tc.schema+"/"+tc.explicit, func(t *testing.T) {
			i := &instance{instanceID: tc.tenant, cfg: &Config{V5ShadowTenant: shadowV5SourceTenant}, schemaconfig: &storageconfig.SchemaConfig{Configs: []storageconfig.PeriodConfig{{Schema: tc.schema, IndexType: "tsdb", ChunkFormatVersion: tc.explicit}}}}
			format, head, err := i.chunkFormatAt(model.Now())
			require.NoError(t, err)
			require.Equal(t, tc.want, format)
			require.Equal(t, chunkenc.ChunkHeadFormatFor(tc.want), head)
			i.cfg.V5ShadowTenant = ""
			format, _, err = i.chunkFormatAt(model.Now())
			require.NoError(t, err)
			if tc.explicit == "v5" {
				require.Equal(t, byte(chunkenc.ChunkFormatV5), format, "disabled experiment must preserve schema selection")
			}
		})
	}
}

func TestStreamV5EmptyAcceptedBatch(t *testing.T) {
	s := &stream{chunkFormat: chunkenc.ChunkFormatV5}
	n, stored, failed := s.appendEntries(context.Background(), nil, nil, "loki", time.Time{})
	require.Zero(t, n)
	require.Empty(t, stored)
	require.Empty(t, failed)
	require.Empty(t, s.chunks)
	s.cfg = defaultConfig()
	s.metrics = NilMetrics
	s.chunkHeadBlockFormat = chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt
	s.chunkFormatAt = func(model.Time) (byte, chunkenc.HeadBlockFmt, error) { return 0, 0, errors.New("no schema for entry") }
	n, stored, failed = s.appendEntries(context.Background(), []logproto.Entry{{Timestamp: time.Now(), Line: "rejected"}}, nil, "loki", time.Time{})
	require.Zero(t, n)
	require.Empty(t, stored)
	require.Len(t, failed, 1)
	require.Empty(t, s.chunks)
}

func TestInstanceChunkFormatSelectorOptIn(t *testing.T) {
	i := &instance{schemaconfig: &storageconfig.SchemaConfig{Configs: []storageconfig.PeriodConfig{{Schema: "v13", IndexType: "tsdb"}}}}
	s := &stream{}
	i.setStreamChunkFormatSelector(s)
	require.Nil(t, s.chunkFormatAt)
	i.schemaconfig.Configs = append(i.schemaconfig.Configs, storageconfig.PeriodConfig{Schema: "v13", IndexType: "tsdb", ChunkFormatVersion: "v5"})
	i.setStreamChunkFormatSelector(s)
	require.NotNil(t, s.chunkFormatAt)
}
