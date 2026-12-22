package retention

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql/log"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
)

func TestChunkRewriterPagedRoundTrip(t *testing.T) {
	for _, paged := range []bool{false, true} {
		for _, deletion := range []string{"partial", "all", "none"} {
			name := "v4/" + deletion
			if paged {
				name = "v5/" + deletion
			}
			t.Run(name, func(t *testing.T) {
				base := time.Now().UTC().Truncate(24 * time.Hour).Add(time.Hour)
				entries := []logproto.Entry{
					{Timestamp: base, Line: "remove-row", StructuredMetadata: []logproto.LabelAdapter{{Name: "deleted.only", Value: "removed-exclusive-value"}}},
					{Timestamp: base.Add(time.Second), Line: "keep-row", StructuredMetadata: []logproto.LabelAdapter{{Name: "retained.name", Value: "retained-original-value"}}},
					{Timestamp: base.Add(2 * time.Second), Line: "keep-another", StructuredMetadata: []logproto.LabelAdapter{{Name: "retained.name", Value: "another-value"}}},
				}
				var enc chunkenc.Chunk
				if paged {
					var err error
					enc, err = chunkenc.BuildPagedChunk(entries, []int{1, 2}, compression.None)
					require.NoError(t, err)
				} else {
					m := chunkenc.NewMemChunk(chunkenc.ChunkFormatV4, compression.None, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, 256<<10, 1<<20)
					for i := range entries {
						_, err := m.Append(&entries[i])
						require.NoError(t, err)
					}
					require.NoError(t, m.Close())
					enc = m
				}
				metric := labels.FromStrings(model.MetricNameLabel, "logs", "job", "rewrite-paged")
				ingestedAt := model.TimeFromUnixNano(base.Add(time.Hour).UnixNano())
				original := chunk.NewChunk("1", model.Fingerprint(labels.StableHash(metric)), metric, chunkenc.NewFacade(enc, 256<<10, 1<<20), model.TimeFromUnixNano(base.UnixNano()), model.TimeFromUnixNano(entries[2].Timestamp.UnixNano()), ingestedAt)
				require.NoError(t, original.Encode())
				originalBytes, err := original.Encoded()
				require.NoError(t, err)
				store := newTestStore(t)
				require.NoError(t, store.Put(context.Background(), []chunk.Chunk{original}))
				tables := store.indexTables()
				require.Len(t, tables, 1)
				table := tables[0]
				cr := newTestChunkRewriter(store.chunkClient, table.name, table)
				wrote, deleted, err := cr.rewriteChunk(context.Background(), []byte(original.UserID), Chunk{ChunkID: getChunkID(original.ChunkRef), From: original.From, Through: original.Through}, ExtractIntervalFromTableName(table.name), func(_ time.Time, line string, sm labels.Labels) bool {
					if deletion == "all" {
						return true
					}
					if deletion == "none" {
						return false
					}
					// Filtering observes normalized names, while serialization must
					// retain the original names of surviving entries.
					return line == "remove-row" && sm.Get("deleted_only") == "removed-exclusive-value"
				})
				require.NoError(t, err)
				require.Equal(t, deletion == "partial", wrote)
				require.Equal(t, deletion != "none", deleted)
				stored := store.GetChunks(original.UserID, original.From, original.Through, original.Metric)
				if deletion != "partial" {
					require.Len(t, stored, 1)
					require.Empty(t, table.indexedIngestedAt)
					b, err := stored[0].Encoded()
					require.NoError(t, err)
					require.Equal(t, originalBytes, b, "physical deletion is deferred to the sweeper")
					return
				}
				require.Len(t, stored, 2)
				require.Equal(t, []model.Time{ingestedAt}, table.indexedIngestedAt)
				for _, c := range stored {
					require.Equal(t, ingestedAt, c.IngestedAt)
					if c.Checksum == original.Checksum {
						b, err := c.Encoded()
						require.NoError(t, err)
						require.Equal(t, originalBytes, b)
						continue // Original remains until the separate sweep step.
					}
					require.Equal(t, 2, c.Data.Entries())
					require.Equal(t, model.TimeFromUnixNano(entries[1].Timestamp.UnixNano()), c.From)
					var raw bytes.Buffer
					require.NoError(t, c.Data.Marshal(&raw))
					require.Equal(t, paged, chunkenc.IsPagedChunk(raw.Bytes()))
					// None compression makes dictionary string preservation/removal
					// observable in the persisted payload, not just iterator output.
					require.Contains(t, raw.String(), "retained.name")
					require.NotContains(t, raw.String(), "retained_name")
					require.NotContains(t, raw.String(), "deleted.only")
					require.NotContains(t, raw.String(), "removed-exclusive-value")
					it, err := c.Data.(*chunkenc.Facade).LokiChunk().Iterator(context.Background(), base, base.Add(3*time.Second), logproto.FORWARD, log.NewNoopPipeline().ForStream(labels.EmptyLabels()))
					require.NoError(t, err)
					var lines []string
					for it.Next() {
						lines = append(lines, it.At().Line)
						require.Contains(t, it.Labels(), "retained_name=")
					}
					require.NoError(t, it.Err())
					require.NoError(t, it.Close())
					require.Equal(t, []string{"keep-row", "keep-another"}, lines)
				}
			})
		}
	}
}
