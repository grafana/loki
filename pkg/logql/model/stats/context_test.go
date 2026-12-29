package stats

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

func TestResult(t *testing.T) {
	stats, ctx := NewContext(context.Background())

	stats.AddHeadChunkBytes(10)
	stats.AddHeadChunkLines(20)
	stats.AddDecompressedBytes(40)
	stats.AddDecompressedLines(20)
	stats.AddCompressedBytes(30)
	stats.AddDuplicates(10)
	stats.AddChunksRef(50)
	stats.AddChunksDownloaded(60)
	stats.AddChunksDownloadTime(time.Second)
	stats.AddCacheRequest(ChunkCache, 3)
	stats.AddCacheRequest(IndexCache, 4)
	stats.AddCacheRequest(ResultCache, 1)
	stats.SetQueryReferencedStructuredMetadata()
	stats.AddPipelineWrapperFilterdLines(1)
	stats.AddWireBytesTransferred(42)
	stats.AddChunkFetchFailures(5)

	fakeIngesterQuery(ctx)
	fakeIngesterQuery(ctx)

	res := stats.Result(2*time.Second, 2*time.Nanosecond, 10)
	res.Log(util_log.Logger)
	expected := Result{
		Ingester: Ingester{
			TotalChunksMatched: 200,
			TotalBatches:       50,
			TotalLinesSent:     60,
			TotalReached:       2,
			Store: Store{
				PipelineWrapperFilteredLines: 2,
				Chunk: Chunk{
					HeadChunkBytes:    10,
					HeadChunkLines:    20,
					DecompressedBytes: 24,
					DecompressedLines: 40,
					CompressedBytes:   60,
					TotalDuplicates:   2,
				},
			},
		},
		Querier: Querier{
			Store: Store{
				TotalChunksRef:               50,
				TotalChunksDownloaded:        60,
				ChunksDownloadTime:           time.Second.Nanoseconds(),
				QueryReferencedStructured:    true,
				PipelineWrapperFilteredLines: 1,
				ChunkFetchFailures:           5,
				Chunk: Chunk{
					HeadChunkBytes:    10,
					HeadChunkLines:    20,
					DecompressedBytes: 40,
					DecompressedLines: 20,
					CompressedBytes:   30,
					TotalDuplicates:   10,
				},
				Dataobj: Dataobj{
					WireBytesTransferred: 42,
				},
			},
		},
		Caches: Caches{
			Chunk: Cache{
				Requests: 3,
			},
			Index: Cache{
				Requests: 4,
			},
			Result: Cache{
				Requests: 1,
			},
		},
		Summary: Summary{
			ExecTime:                2 * time.Second.Seconds(),
			QueueTime:               2 * time.Nanosecond.Seconds(),
			BytesProcessedPerSecond: int64(42),
			LinesProcessedPerSecond: int64(50),
			TotalBytesProcessed:     int64(84),
			TotalLinesProcessed:     int64(100),
			TotalEntriesReturned:    int64(10),
		},
	}
	require.Equal(t, expected, res)
}

func TestSnapshot_JoinResults(t *testing.T) {
	statsCtx, ctx := NewContext(context.Background())
	expected := Result{
		Ingester: Ingester{
			TotalChunksMatched: 200,
			TotalBatches:       50,
			TotalLinesSent:     60,
			TotalReached:       2,
			Store: Store{
				QueryReferencedStructured: true,
				Chunk: Chunk{
					HeadChunkBytes:    10,
					HeadChunkLines:    20,
					DecompressedBytes: 24,
					DecompressedLines: 40,
					CompressedBytes:   60,
					TotalDuplicates:   2,
				},
			},
		},
		Querier: Querier{
			Store: Store{
				TotalChunksRef:            50,
				TotalChunksDownloaded:     60,
				ChunksDownloadTime:        time.Second.Nanoseconds(),
				QueryReferencedStructured: true,
				Chunk: Chunk{
					HeadChunkBytes:    10,
					HeadChunkLines:    20,
					DecompressedBytes: 40,
					DecompressedLines: 20,
					CompressedBytes:   30,
					TotalDuplicates:   10,
				},
			},
		},
		Summary: Summary{
			ExecTime:                2 * time.Second.Seconds(),
			QueueTime:               2 * time.Nanosecond.Seconds(),
			BytesProcessedPerSecond: int64(42),
			LinesProcessedPerSecond: int64(50),
			TotalBytesProcessed:     int64(84),
			TotalLinesProcessed:     int64(100),
			TotalEntriesReturned:    int64(10),
		},
	}

	JoinResults(ctx, expected)
	res := statsCtx.Result(2*time.Second, 2*time.Nanosecond, 10)
	require.Equal(t, expected, res)
}

func fakeIngesterQuery(ctx context.Context) {
	FromContext(ctx).AddIngesterReached(1)
	JoinIngesters(ctx, Ingester{
		TotalChunksMatched: 100,
		TotalBatches:       25,
		TotalLinesSent:     30,
		Store: Store{
			PipelineWrapperFilteredLines: 1,
			Chunk: Chunk{
				HeadChunkBytes:    5,
				HeadChunkLines:    10,
				DecompressedBytes: 12,
				DecompressedLines: 20,
				CompressedBytes:   30,
				TotalDuplicates:   1,
			},
		},
	})
}

func TestResult_Merge(t *testing.T) {
	var res Result

	res.Merge(res) // testing zero.
	require.Equal(t, res, res)

	toMerge := Result{
		Ingester: Ingester{
			TotalChunksMatched: 200,
			TotalBatches:       50,
			TotalLinesSent:     60,
			TotalReached:       2,
			Store: Store{
				PipelineWrapperFilteredLines: 4,
				Chunk: Chunk{
					HeadChunkBytes:    10,
					HeadChunkLines:    20,
					DecompressedBytes: 24,
					DecompressedLines: 40,
					CompressedBytes:   60,
					TotalDuplicates:   2,
				},
			},
		},
		Querier: Querier{
			Store: Store{
				TotalChunksRef:               50,
				TotalChunksDownloaded:        60,
				ChunksDownloadTime:           time.Second.Nanoseconds(),
				QueryReferencedStructured:    true,
				PipelineWrapperFilteredLines: 2,
				ChunkFetchFailures:           3,
				Chunk: Chunk{
					HeadChunkBytes:    10,
					HeadChunkLines:    20,
					DecompressedBytes: 40,
					DecompressedLines: 20,
					CompressedBytes:   30,
					TotalDuplicates:   10,
				},
			},
		},
		Caches: Caches{
			Chunk: Cache{
				Requests:      5,
				BytesReceived: 1024,
				BytesSent:     512,
			},
			Index: Cache{
				EntriesRequested: 22,
				EntriesFound:     2,
			},
			Result: Cache{
				EntriesStored:     3,
				QueryLengthServed: int64(3 * time.Hour),
			},
		},
		Summary: Summary{
			ExecTime:                2 * time.Second.Seconds(),
			QueueTime:               2 * time.Nanosecond.Seconds(),
			BytesProcessedPerSecond: int64(42),
			LinesProcessedPerSecond: int64(50),
			TotalBytesProcessed:     int64(84),
			TotalLinesProcessed:     int64(100),
		},
	}

	res.Merge(toMerge)
	require.Equal(t, toMerge, res)

	// merge again
	res.Merge(toMerge)
	require.Equal(t, Result{
		Ingester: Ingester{
			TotalChunksMatched: 2 * 200,
			TotalBatches:       2 * 50,
			TotalLinesSent:     2 * 60,
			Store: Store{
				PipelineWrapperFilteredLines: 8,
				Chunk: Chunk{
					HeadChunkBytes:    2 * 10,
					HeadChunkLines:    2 * 20,
					DecompressedBytes: 2 * 24,
					DecompressedLines: 2 * 40,
					CompressedBytes:   2 * 60,
					TotalDuplicates:   2 * 2,
				},
			},
			TotalReached: 2 * 2,
		},
		Querier: Querier{
			Store: Store{
				TotalChunksRef:               2 * 50,
				TotalChunksDownloaded:        2 * 60,
				ChunksDownloadTime:           2 * time.Second.Nanoseconds(),
				QueryReferencedStructured:    true,
				PipelineWrapperFilteredLines: 4,
				ChunkFetchFailures:           2 * 3,
				Chunk: Chunk{
					HeadChunkBytes:    2 * 10,
					HeadChunkLines:    2 * 20,
					DecompressedBytes: 2 * 40,
					DecompressedLines: 2 * 20,
					CompressedBytes:   2 * 30,
					TotalDuplicates:   2 * 10,
				},
			},
		},
		Caches: Caches{
			Chunk: Cache{
				Requests:      2 * 5,
				BytesReceived: 2 * 1024,
				BytesSent:     2 * 512,
			},
			Index: Cache{
				EntriesRequested: 2 * 22,
				EntriesFound:     2 * 2,
			},
			Result: Cache{
				EntriesStored:     2 * 3,
				QueryLengthServed: int64(2 * 3 * time.Hour),
			},
		},
		Summary: Summary{
			ExecTime:                2 * 2 * time.Second.Seconds(),
			QueueTime:               2 * 2 * time.Nanosecond.Seconds(),
			BytesProcessedPerSecond: int64(42), // 2 requests at the same pace should give the same bytes/lines per sec
			LinesProcessedPerSecond: int64(50),
			TotalBytesProcessed:     2 * int64(84),
			TotalLinesProcessed:     2 * int64(100),
		},
	}, res)

	t.Run("it adds the counts of the index objects that the cache covered", func(t *testing.T) {
		merged := Result{Querier: Querier{Store: Store{Dataobj: Dataobj{IndexObjectsResolvedFromCacheCount: 3}}}}
		merged.Merge(Result{Querier: Querier{Store: Store{Dataobj: Dataobj{IndexObjectsResolvedFromCacheCount: 4}}}})

		require.Equal(t, int64(7), merged.Querier.Store.Dataobj.IndexObjectsResolvedFromCacheCount)
	})

	t.Run("it adds the counts of the sections that the bloom filters checked", func(t *testing.T) {
		merged := Result{Querier: Querier{Store: Store{Dataobj: Dataobj{BloomCheckedSectionsCount: 10, BloomPrunedSectionsCount: 4, BloomAmbiguousSectionsCount: 1}}}}
		merged.Merge(Result{Querier: Querier{Store: Store{Dataobj: Dataobj{BloomCheckedSectionsCount: 5, BloomPrunedSectionsCount: 2, BloomAmbiguousSectionsCount: 3}}}})

		require.Equal(t, int64(15), merged.Querier.Store.Dataobj.BloomCheckedSectionsCount)
		require.Equal(t, int64(6), merged.Querier.Store.Dataobj.BloomPrunedSectionsCount)
		require.Equal(t, int64(4), merged.Querier.Store.Dataobj.BloomAmbiguousSectionsCount)
	})

	t.Run("it adds the counts of the sections that the time range hints checked and pruned", func(t *testing.T) {
		merged := Result{Querier: Querier{Store: Store{Dataobj: Dataobj{TimeRangeHintCheckedSectionsCount: 10, TimeRangeHintPrunedSectionsCount: 4}}}}
		merged.Merge(Result{Querier: Querier{Store: Store{Dataobj: Dataobj{TimeRangeHintCheckedSectionsCount: 5, TimeRangeHintPrunedSectionsCount: 2}}}})

		require.Equal(t, int64(15), merged.Querier.Store.Dataobj.TimeRangeHintCheckedSectionsCount)
		require.Equal(t, int64(6), merged.Querier.Store.Dataobj.TimeRangeHintPrunedSectionsCount)
	})
}

func TestResult_Merge_TotalEntriesReturned(t *testing.T) {
	t.Run("accumulates TotalEntriesReturned across merges", func(t *testing.T) {
		var res Result

		// First split returns 100 entries
		res.ComputeSummary(1*time.Second, 0, 100)
		require.Equal(t, int64(100), res.Summary.TotalEntriesReturned)

		// Merge second split with 150 entries
		toMerge := Result{}
		toMerge.ComputeSummary(1*time.Second, 0, 150)
		res.Merge(toMerge)
		require.Equal(t, int64(250), res.Summary.TotalEntriesReturned,
			"TotalEntriesReturned should be 100+150=250")

		// Merge third split with 50 entries
		toMerge2 := Result{}
		toMerge2.ComputeSummary(1*time.Second, 0, 50)
		res.Merge(toMerge2)
		require.Equal(t, int64(300), res.Summary.TotalEntriesReturned,
			"TotalEntriesReturned should be 100+150+50=300")
	})

	t.Run("MergeSplit preserves totalEntriesReturned", func(t *testing.T) {
		var res Result
		res.ComputeSummary(1*time.Second, 0, 100)

		toMerge := Result{}
		toMerge.ComputeSummary(1*time.Second, 0, 200)

		res.MergeSplit(toMerge)

		require.Equal(t, int64(1), res.Summary.Splits)
		require.Equal(t, int64(300), res.Summary.TotalEntriesReturned,
			"MergeSplit should accumulate entries: 100+200=300")
	})
}

func TestSummaryMerge_EstimatedQueryBytesUsesMax(t *testing.T) {
	s := Summary{
		Splits:              1,
		Shards:              2,
		EstimatedQueryBytes: 1024,
	}

	s.Merge(Summary{
		Splits:              3,
		Shards:              4,
		EstimatedQueryBytes: 512,
	})
	require.Equal(t, int64(1024), s.EstimatedQueryBytes)
	require.Equal(t, int64(4), s.Splits)
	require.Equal(t, int64(6), s.Shards)

	s.Merge(Summary{
		EstimatedQueryBytes: 2048,
	})
	require.Equal(t, int64(2048), s.EstimatedQueryBytes)
}

func TestSummaryMerge_ShouldTakeTheMaxIntermediateSeriesPeak(t *testing.T) {
	s := Summary{}

	s.Merge(Summary{IntermediateSeriesPeak: 7})
	s.Merge(Summary{IntermediateSeriesPeak: 12})
	s.Merge(Summary{IntermediateSeriesPeak: 3})
	s.Merge(Summary{IntermediateSeriesPeak: 0})

	require.Equal(t, int64(12), s.IntermediateSeriesPeak)
}

func TestContext_RecordIntermediateSeriesPeak_ShouldKeepTheMaximum(t *testing.T) {
	statsCtx, _ := NewContext(context.Background())

	statsCtx.RecordIntermediateSeriesPeak(5)
	statsCtx.RecordIntermediateSeriesPeak(9)
	statsCtx.RecordIntermediateSeriesPeak(2)

	require.Equal(t, int64(9), statsCtx.Result(0, 0, 0).Summary.IntermediateSeriesPeak)
	require.NotPanics(t, func() { (*Context)(nil).RecordIntermediateSeriesPeak(1) })
}

func TestContext_RecordDataobjSectionsResolutionTime(t *testing.T) {
	resolutionTime := func(statsCtx *Context) time.Duration {
		return statsCtx.Result(0, 0, 0).DataobjSectionsResolutionMaxTime()
	}

	t.Run("it keeps the largest time it has seen", func(t *testing.T) {
		statsCtx, _ := NewContext(context.Background())

		statsCtx.RecordDataobjSectionsResolutionTime(5 * time.Millisecond)
		statsCtx.RecordDataobjSectionsResolutionTime(9 * time.Millisecond)
		statsCtx.RecordDataobjSectionsResolutionTime(2 * time.Millisecond)

		require.Equal(t, 9*time.Millisecond, resolutionTime(statsCtx))
	})

	t.Run("it keeps the largest time when many goroutines record at once", func(t *testing.T) {
		statsCtx, _ := NewContext(context.Background())

		var wg sync.WaitGroup
		for i := 1; i <= 100; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				statsCtx.RecordDataobjSectionsResolutionTime(time.Duration(i) * time.Millisecond)
			}()
		}
		wg.Wait()

		require.Equal(t, 100*time.Millisecond, resolutionTime(statsCtx))
	})

	t.Run("it reports zero when no section was resolved", func(t *testing.T) {
		statsCtx, _ := NewContext(context.Background())
		require.Zero(t, resolutionTime(statsCtx))
	})
}

func TestResultMerge_DataobjSectionsResolutionMaxTime(t *testing.T) {
	resultWith := func(d time.Duration) Result {
		return Result{Querier: Querier{Store: Store{Dataobj: Dataobj{SectionsResolutionMaxTime: int64(d)}}}}
	}

	t.Run("it keeps the larger of the two times instead of adding them", func(t *testing.T) {
		merged := resultWith(5 * time.Millisecond)
		merged.Merge(resultWith(8 * time.Millisecond))

		require.Equal(t, 8*time.Millisecond, merged.DataobjSectionsResolutionMaxTime())
	})

	t.Run("a smaller merged time does not lower the larger one", func(t *testing.T) {
		merged := resultWith(8 * time.Millisecond)
		merged.Merge(resultWith(2 * time.Millisecond))

		require.Equal(t, 8*time.Millisecond, merged.DataobjSectionsResolutionMaxTime())
	})
}

func TestContext_AddDataobjIndexObjectsResolvedFromCacheCount(t *testing.T) {
	t.Run("it adds the counts that the query records", func(t *testing.T) {
		statsCtx, _ := NewContext(t.Context())
		statsCtx.AddDataobjIndexObjectsResolvedFromCacheCount(2)
		statsCtx.AddDataobjIndexObjectsResolvedFromCacheCount(5)

		require.Equal(t, int64(7), statsCtx.Result(0, 0, 0).Querier.Store.Dataobj.IndexObjectsResolvedFromCacheCount)
	})
}

func TestContext_AddDataobjBloomSectionsCounts(t *testing.T) {
	t.Run("it sums the calls of each count on its own", func(t *testing.T) {
		statsCtx, _ := NewContext(t.Context())
		statsCtx.AddDataobjBloomCheckedSectionsCount(2)
		statsCtx.AddDataobjBloomCheckedSectionsCount(5)
		statsCtx.AddDataobjBloomPrunedSectionsCount(3)
		statsCtx.AddDataobjBloomPrunedSectionsCount(1)
		statsCtx.AddDataobjBloomAmbiguousSectionsCount(4)
		statsCtx.AddDataobjBloomAmbiguousSectionsCount(2)

		dataobj := statsCtx.Result(0, 0, 0).Querier.Store.Dataobj
		require.Equal(t, int64(7), dataobj.BloomCheckedSectionsCount)
		require.Equal(t, int64(4), dataobj.BloomPrunedSectionsCount)
		require.Equal(t, int64(6), dataobj.BloomAmbiguousSectionsCount)
	})
}

func TestContext_AddDataobjTimeRangeHintSectionsCounts(t *testing.T) {
	t.Run("it sums the calls of each count on its own", func(t *testing.T) {
		statsCtx, _ := NewContext(t.Context())
		statsCtx.AddDataobjTimeRangeHintCheckedSectionsCount(2)
		statsCtx.AddDataobjTimeRangeHintCheckedSectionsCount(5)
		statsCtx.AddDataobjTimeRangeHintPrunedSectionsCount(3)
		statsCtx.AddDataobjTimeRangeHintPrunedSectionsCount(1)

		dataobj := statsCtx.Result(0, 0, 0).Querier.Store.Dataobj
		require.Equal(t, int64(7), dataobj.TimeRangeHintCheckedSectionsCount)
		require.Equal(t, int64(4), dataobj.TimeRangeHintPrunedSectionsCount)
	})
}

func TestResult_Merge_LoglineStats(t *testing.T) {
	lookup := &Logline{
		Outcome:            "data_skipped",
		HintStatus:         "ok",
		HintLookupTime:     int64(100 * time.Millisecond),
		HintWaitTime:       int64(60 * time.Millisecond),
		HintRanges:         2,
		HintRangesDuration: int64(30 * time.Minute),
		PlannedChunks:      26,
		ScannedChunks:      4,
		ChunkFilterRatio:   0.85,
		ObjectRequests:     12,
		IOBytes:            2048,
		IOWait:             int64(40 * time.Millisecond),
	}
	skipped := Result{
		Index:   Index{ShardPlannedChunks: 10},
		Logline: &Logline{SkippedRequests: 1},
	}
	narrowed := Result{
		Index: Index{
			ShardPlannedChunks:        8,
			ShardPlannedChunksScanned: 2,
		},
		Logline:  &Logline{NarrowedRequests: 1},
		Querier:  Querier{Store: Store{TotalChunksScanned: 2}},
		Ingester: Ingester{TotalChunksMatched: 3, Store: Store{TotalChunksScanned: 1}},
	}

	var res Result
	res.Merge(Result{})
	require.Nil(t, res.Logline, "merging results without logline stats must not add them")

	res.Merge(skipped)
	res.Merge(narrowed)
	res.Merge(narrowed)
	res.Merge(Result{Logline: &Logline{PassthroughRequests: 1}})
	res.Merge(Result{Logline: &Logline{PassthroughRequests: 3}})
	res.Merge(Result{Logline: lookup})
	// A second lookup-level value must not overwrite the first.
	res.Merge(Result{Logline: &Logline{Outcome: "lookup_failed", HintStatus: "error", HintWaitTime: 1, HintRanges: 5, IOBytes: 1}})
	res.Merge(Result{})

	expected := *lookup
	expected.SkippedRequests = 1
	expected.NarrowedRequests = 2
	expected.PassthroughRequests = 4
	require.Equal(t, &expected, res.Logline)
	require.Equal(t, int64(26), res.Index.ShardPlannedChunks)
	require.Equal(t, int64(4), res.Index.ShardPlannedChunksScanned)
	require.Equal(t, int64(12), res.TotalChunksScanned(), "querier and ingester store chunks plus ingester matches")

	require.Equal(t, int64(1), skipped.Logline.SkippedRequests, "merging must not change the merged result")
	require.Equal(t, int64(1), narrowed.Logline.NarrowedRequests, "merging must not change the merged result")
}

func TestResult_Merge_LoglineStatsDoesNotAlias(t *testing.T) {
	src := Result{Logline: &Logline{SkippedRequests: 1}}

	var res Result
	res.Merge(src)
	res.Logline.SkippedRequests++

	require.Equal(t, int64(2), res.Logline.SkippedRequests)
	require.Equal(t, int64(1), src.Logline.SkippedRequests)
}

func TestContext_LoglineStats(t *testing.T) {
	statsCtx, ctx := NewContext(context.Background())
	JoinResults(ctx, Result{Logline: &Logline{SkippedRequests: 1}})
	JoinResults(ctx, Result{Logline: &Logline{NarrowedRequests: 2}})

	res := statsCtx.Result(0, 0, 0)
	require.Equal(t, &Logline{SkippedRequests: 1, NarrowedRequests: 2}, res.Logline)

	// The returned result must not alias the context's own statistics.
	res.Logline.SkippedRequests = 10
	require.Equal(t, int64(1), statsCtx.Result(0, 0, 0).Logline.SkippedRequests)

	statsCtx.Reset()
	require.Nil(t, statsCtx.Result(0, 0, 0).Logline)
}

func TestIndex_ChunkFilterRatio(t *testing.T) {
	for _, tc := range []struct {
		name          string
		planned       int64
		scanned       int64
		expectedRatio float64
		expectedOK    bool
	}{
		{name: "nothing planned", scanned: 5},
		{name: "some chunks filtered", planned: 40, scanned: 10, expectedRatio: 0.75, expectedOK: true},
		{name: "no chunks filtered", planned: 40, scanned: 40, expectedOK: true},
		{name: "all chunks filtered", planned: 40, expectedRatio: 1, expectedOK: true},
		{name: "more chunks scanned than planned", planned: 40, scanned: 50, expectedOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ratio, ok := Index{ShardPlannedChunks: tc.planned, ShardPlannedChunksScanned: tc.scanned}.ChunkFilterRatio()
			require.Equal(t, tc.expectedOK, ok)
			require.InDelta(t, tc.expectedRatio, ratio, 1e-9)
		})
	}
}

func TestContext_ChunksScanned(t *testing.T) {
	statsCtx, _ := NewContext(context.Background())
	statsCtx.AddChunksScanned(10)
	statsCtx.AddChunksScanned(7)
	require.Equal(t, int64(17), statsCtx.Result(0, 0, 0).TotalChunksScanned())
}

func TestReset(t *testing.T) {
	statsCtx, ctx := NewContext(context.Background())
	fakeIngesterQuery(ctx)
	res := statsCtx.Result(2*time.Second, 2*time.Millisecond, 10)
	require.NotEmpty(t, res)
	statsCtx.Reset()
	res = statsCtx.Result(0, 0, 0)
	res.Summary.Subqueries = 0
	require.Empty(t, res)
}

func TestTotalChunkFetchFailures(t *testing.T) {
	r := Result{
		Querier:  Querier{Store: Store{ChunkFetchFailures: 3}},
		Ingester: Ingester{Store: Store{ChunkFetchFailures: 2}},
	}
	require.Equal(t, int64(5), r.TotalChunkFetchFailures())
}

func TestIngester(t *testing.T) {
	statsCtx, ctx := NewContext(context.Background())
	fakeIngesterQuery(ctx)
	statsCtx.AddCompressedBytes(100)
	statsCtx.AddDuplicates(10)
	statsCtx.AddHeadChunkBytes(200)
	statsCtx.SetQueryReferencedStructuredMetadata()
	statsCtx.AddPipelineWrapperFilterdLines(1)
	require.Equal(t, Ingester{
		TotalReached:       1,
		TotalChunksMatched: 100,
		TotalBatches:       25,
		TotalLinesSent:     30,
		Store: Store{
			QueryReferencedStructured:    true,
			PipelineWrapperFilteredLines: 1,
			Chunk: Chunk{
				HeadChunkBytes:  200,
				CompressedBytes: 100,
				TotalDuplicates: 10,
			},
		},
	}, statsCtx.Ingester())
}

func TestCaches(t *testing.T) {
	statsCtx, _ := NewContext(context.Background())

	statsCtx.AddCacheRequest(ChunkCache, 5)
	statsCtx.AddCacheEntriesStored(ResultCache, 3)
	statsCtx.AddCacheQueryLengthServed(ResultCache, 3*time.Hour)
	statsCtx.AddCacheEntriesRequested(IndexCache, 22)
	statsCtx.AddCacheBytesRetrieved(ChunkCache, 1024)
	statsCtx.AddCacheBytesSent(ChunkCache, 512)
	statsCtx.AddCacheEntriesFound(IndexCache, 2)

	require.Equal(t, Caches{
		Chunk: Cache{
			Requests:      5,
			BytesReceived: 1024,
			BytesSent:     512,
		},
		Index: Cache{
			EntriesRequested: 22,
			EntriesFound:     2,
		},
		Result: Cache{
			EntriesStored:     3,
			QueryLengthServed: int64(time.Hour * 3),
		},
	}, statsCtx.Caches())
}
