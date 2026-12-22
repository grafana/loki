package deletion

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gogo/protobuf/proto"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/compactor/client/grpc"
	"github.com/grafana/loki/v3/pkg/compactor/deletion/deletionproto"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	storagechunk "github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client"
)

// Unlike the existing map client, this forces the caller through the persisted
// outer envelope and Facade.UnmarshalFromBuf on every fetch.
type pagedJobChunkClient struct{ *mockChunkClient }

func (m pagedJobChunkClient) GetChunks(ctx context.Context, refs []storagechunk.Chunk) ([]storagechunk.Chunk, error) {
	chunks, err := m.mockChunkClient.GetChunks(ctx, refs)
	if err != nil {
		return nil, err
	}
	for i := range chunks {
		b, err := chunks[i].Encoded()
		if err != nil {
			return nil, err
		}
		decoded := storagechunk.Chunk{ChunkRef: chunks[i].ChunkRef}
		if err = decoded.Decode(storagechunk.NewDecodeContext(), b); err != nil {
			return nil, err
		}
		chunks[i] = decoded
	}
	return chunks, nil
}

func TestJobRunnerPagedRewrite(t *testing.T) {
	for _, paged := range []bool{false, true} {
		for _, all := range []bool{false, true} {
			t.Run(fmt.Sprintf("paged=%v/all=%v", paged, all), func(t *testing.T) {
				base := time.Now().UTC().Truncate(24 * time.Hour).Add(time.Hour)
				rows := []logproto.Entry{
					{Timestamp: base, Line: "delete", StructuredMetadata: []logproto.LabelAdapter{{Name: "deleted.only", Value: "removed-exclusive-value"}}},
					{Timestamp: base.Add(time.Second), Line: "keep", StructuredMetadata: []logproto.LabelAdapter{{Name: "retained.name", Value: "original-value"}}},
				}
				var enc chunkenc.Chunk
				if paged {
					var err error
					enc, err = chunkenc.BuildPagedChunk(rows, []int{1, 1}, compression.None)
					require.NoError(t, err)
				} else {
					m := chunkenc.NewMemChunk(chunkenc.ChunkFormatV4, compression.None, chunkenc.UnorderedWithStructuredMetadataHeadBlockFmt, 256<<10, 1<<20)
					for i := range rows {
						_, err := m.Append(&rows[i])
						require.NoError(t, err)
					}
					require.NoError(t, m.Close())
					enc = m
				}
				metric := labels.FromStrings(model.MetricNameLabel, "logs", "job", "rewrite-paged")
				from, through := model.TimeFromUnixNano(base.UnixNano()), model.TimeFromUnixNano(rows[1].Timestamp.UnixNano())
				ingestedAt := through.Add(time.Hour)
				c := storagechunk.NewChunk("paged-user", model.Fingerprint(labels.StableHash(metric)), metric, chunkenc.NewFacade(enc, 256<<10, 1<<20), from, through, ingestedAt)
				require.NoError(t, c.Encode())
				key := chunkKey(c)
				clientMock := pagedJobChunkClient{&mockChunkClient{chunks: map[string]storagechunk.Chunk{key: c}}}
				runner := NewJobRunner(1, func(string) (client.Client, error) { return clientMock, nil }, nil)
				query := `{job="rewrite-paged"} | deleted_only="removed-exclusive-value"`
				if all {
					query = `{job="rewrite-paged"} |~ ".*"`
				}
				job := &grpc.Job{Id: "paged-rewrite", Payload: mustMarshal(t, &deletionproto.DeletionJob{
					UserID: c.UserID, TableName: fmt.Sprintf("table_%d", base.Unix()/86400), ChunkIDs: []string{key},
					DeleteRequests: []deletionproto.DeleteRequest{{RequestID: "delete-paged", Query: query, StartTime: from, EndTime: through}},
				})}
				resultBytes, err := runner.Run(context.Background(), job)
				require.NoError(t, err)
				var updates deletionproto.StorageUpdates
				require.NoError(t, proto.Unmarshal(resultBytes, &updates))
				require.Len(t, updates.RebuiltChunks, 1)
				update, ok := updates.RebuiltChunks[key]
				require.True(t, ok)
				if all {
					require.Nil(t, update)
					require.Len(t, clientMock.chunks, 1)
					return
				}
				require.NotNil(t, update)
				require.Equal(t, uint32(1), update.Entries)
				require.Equal(t, through, update.From)
				require.Equal(t, through, update.Through)
				require.Equal(t, ingestedAt, update.IngestedAt)
				require.Len(t, clientMock.chunks, 2)
				for id, rebuilt := range clientMock.chunks {
					if id == key {
						continue
					}
					fetched, err := clientMock.GetChunks(context.Background(), []storagechunk.Chunk{rebuilt})
					require.NoError(t, err)
					require.Len(t, fetched, 1)
					require.Equal(t, update.Checksum, fetched[0].Checksum)
					require.Equal(t, ingestedAt, fetched[0].IngestedAt)
					var raw bytes.Buffer
					require.NoError(t, fetched[0].Data.Marshal(&raw))
					require.Equal(t, paged, chunkenc.IsPagedChunk(raw.Bytes()))
					require.Contains(t, raw.String(), "retained.name")
					require.Contains(t, raw.String(), "original-value")
					require.NotContains(t, raw.String(), "retained_name")
					require.NotContains(t, raw.String(), "deleted.only")
					require.NotContains(t, raw.String(), "removed-exclusive-value")
				}
			})
		}
	}
}
