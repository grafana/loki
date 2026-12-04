package tsdb

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

func TestStreamingChunkRefReadWorkers(t *testing.T) {
	series := make([]LoadableSeries, 3*seriesReadBatchSize+1)
	for j := range series {
		series[j] = LoadableSeries{
			Labels:      labels.FromStrings("app", "test", "id", fmt.Sprint(j), "access", []string{"allowed", "denied"}[j%2]),
			Fingerprint: model.Fingerprint(j + 1),
			Chunks:      []index.ChunkMeta{{MinTime: 0, MaxTime: 1, Checksum: uint32(j), KB: 1, Entries: 2}},
		}
	}
	// Put a series larger than the chunk-ref buffer target in the second batch.
	manyChunks := make(index.ChunkMetas, bufferedChunkRefTarget+1)
	for j := range manyChunks {
		manyChunks[j] = index.ChunkMeta{MinTime: int64(j), MaxTime: int64(j + 1), Checksum: uint32(j), KB: 2, Entries: 3}
	}
	series[seriesReadBatchSize].Chunks = manyChunks

	dir := t.TempDir()
	file := BuildIndex(t, dir, series)
	require.NoError(t, file.Close())

	opts := index.DefaultStreamOptions()
	serial, _, err := NewTSDBIndexFromFile(file.Path(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, serial.Close()) })

	t.Run("soft buffer target", func(t *testing.T) {
		p, err := serial.reader.Postings("app", nil, "test")
		require.NoError(t, err)
		defer p.Close()
		for range seriesReadBatchSize + 1 {
			require.True(t, p.Next())
		}
		worker := chunkRefReadWorker{chunkRefScan: serial.newChunkRefScan(false)}
		defer worker.close()
		worker.fill(p)

		query := chunkRefReadQuery{through: int64(len(manyChunks))}
		refs, err := worker.read(t.Context(), &query, &worker.chunkRefScan, nil, bufferedChunkRefTarget)
		require.NoError(t, err)
		require.Len(t, refs, len(manyChunks))
		require.Len(t, worker.remaining, seriesReadBatchSize-1)
	})

	t.Run("empty results leave worker buffers unallocated", func(t *testing.T) {
		p, err := serial.reader.Postings("app", nil, "test")
		require.NoError(t, err)
		defer p.Close()
		require.True(t, p.Next())

		workers := make([]*chunkRefReadWorker, 2)
		for j := range workers {
			worker := &chunkRefReadWorker{chunkRefScan: serial.newChunkRefScan(false)}
			defer worker.close()
			require.True(t, worker.fill(p))
			workers[j] = worker
		}
		from := int64(len(manyChunks) + 1)
		query := chunkRefReadQuery{from: from, through: from + 1}
		require.NoError(t, readBatchesInParallel(t.Context(), &query, workers))
		for _, worker := range workers {
			require.Nil(t, worker.result)
		}
	})

	slots := semaphore.NewWeighted(1)
	downloaded, err := openShippableTSDBWithPostingsCache(file.Path(), opts, nil, "index/", dir, slots)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, downloaded.Close()) })
	parallel := downloaded.(*TSDBFile).Index.(*TSDBIndex)

	matcher := labels.MustNewMatcher(labels.MatchEqual, "app", "test")
	read := func(t *testing.T, idx *TSDBIndex, fpFilter index.FingerprintFilter) []logproto.ChunkRefWithSizingInfo {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		refs, err := idx.GetChunkRefs(ctx, "tenant", 0, model.Time(len(manyChunks)), nil, fpFilter, matcher)
		require.NoError(t, err)
		t.Cleanup(func() { ChunkRefsPool.Put(refs) })
		return refs
	}
	t.Run("permit available during drain", func(t *testing.T) {
		largeSeries := series[seriesReadBatchSize].Fingerprint
		firstRemaining := series[seriesReadBatchSize+1].Fingerprint
		var heldBeforeDrain, freeDuringDrain bool
		observe := observingFingerprintFilter(func(fp model.Fingerprint) {
			if fp != largeSeries && fp != firstRemaining {
				return
			}
			available := slots.TryAcquire(1)
			if available {
				slots.Release(1)
			}
			if fp == largeSeries {
				heldBeforeDrain = !available
			} else {
				freeDuringDrain = available
			}
		})

		require.Equal(t, read(t, serial, nil), read(t, parallel, observe))
		require.True(t, heldBeforeDrain, "the permit should be in use while reading the large series")
		require.True(t, freeDuringDrain, "another lookup should be able to acquire a permit while the remaining series are read")
	})

	for _, tc := range []struct {
		name     string
		policies [][]*labels.Matcher
		wantRefs int
	}{
		{
			name:     "unfiltered",
			wantRefs: len(series) - 1 + len(manyChunks),
		},
		{
			name:     "label access",
			policies: [][]*labels.Matcher{{labels.MustNewMatcher(labels.MatchEqual, "access", "allowed")}},
			wantRefs: len(series)/2 + len(manyChunks),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.policies != nil {
				serial.SetChunkFilterer(&policyFilterer{policies: tc.policies})
				parallel.SetChunkFilterer(&policyFilterer{policies: tc.policies})
				t.Cleanup(func() {
					serial.SetChunkFilterer(nil)
					parallel.SetChunkFilterer(nil)
				})
			}
			want := read(t, serial, nil)
			require.Len(t, want, tc.wantRefs)
			require.Equal(t, want, read(t, parallel, nil))

			require.True(t, slots.TryAcquire(1), "the lookup should return its permit")
			defer slots.Release(1)
			require.Equal(t, want, read(t, parallel, nil), "a lookup should complete with the worker budget exhausted")
		})
	}
}

type observingFingerprintFilter func(model.Fingerprint)

func (f observingFingerprintFilter) Match(fp model.Fingerprint) bool {
	f(fp)
	return true
}

func (observingFingerprintFilter) GetFromThrough() (model.Fingerprint, model.Fingerprint) {
	return 0, math.MaxUint64
}
