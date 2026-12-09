package dataset

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/result"
	"github.com/grafana/loki/v3/pkg/memory"
)

func TestRowReader_EqualityPageStats(t *testing.T) {
	// The env column has three pages of four rows:
	//   - page 0 holds only "b",
	//   - page 1 holds "a" and "c", so its min/max admit "b" but it holds no "b",
	//   - page 2 holds only "x", so its min/max prune "b".
	envValues := []string{
		"b", "b", "b", "b",
		"a", "c", "a", "c",
		"x", "x", "x", "x",
	}

	build := func(t *testing.T, envLogical string) (Dataset, []Column, []int64) {
		t.Helper()

		newBuilder := func(name string, typ ColumnType, encoding datasetmd.EncodingType) *ColumnBuilder {
			builder, err := NewColumnBuilder(name, BuilderOptions{
				PageMaxRowCount: 4,
				Type:            typ,
				Compression:     datasetmd.COMPRESSION_TYPE_NONE,
				Encoding:        encoding,
				Statistics:      StatisticsOptions{StoreRangeStats: true},
			})
			require.NoError(t, err)
			return builder
		}

		ids := newBuilder("id", ColumnType{Physical: datasetmd.PHYSICAL_TYPE_INT64, Logical: "number"}, datasetmd.ENCODING_TYPE_DELTA)
		env := newBuilder("env", ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: envLogical}, datasetmd.ENCODING_TYPE_PLAIN)
		for row, value := range envValues {
			require.NoError(t, ids.Append(row, Int64Value(int64(row))))
			require.NoError(t, env.Append(row, BinaryValue([]byte(value))))
		}
		dset, columns := memDatasetOf(t, ids, env)

		pages, err := result.Collect(columns[1].ListPages(t.Context()))
		require.NoError(t, err)
		require.Len(t, pages, 3)
		pageBytes := make([]int64, len(pages))
		for i, page := range pages {
			pageBytes[i] = int64(page.PageDesc().CompressedSize)
		}
		return dset, columns, pageBytes
	}

	readEqualityStats := func(t *testing.T, dset Dataset, columns []Column, predicates []Predicate) map[string]int64 {
		t.Helper()

		opts := RowReaderOptions{Dataset: dset, ProjectedColumns: columns, Predicates: predicates}
		return runAndCollectStats(t, func(ctx context.Context) {
			// A batch size of three makes pages span record batches.
			readAllRecordBatches(ctx, t, opts, 3)
		})
	}

	equalB := func(c Column) Predicate { return EqualPredicate{Column: c, Value: BinaryValue([]byte("b"))} }
	idAtLeast := func(c Column, id int64) Predicate {
		return GreaterThanOrEqualPredicate{Column: c, Value: Int64Value(id)}
	}
	// A func predicate has no page pruning, so it drops rows only when the
	// reader evaluates them.
	idAtLeastByRow := func(c Column, id int64) Predicate {
		return FuncPredicate{Column: c, Keep: func(_ Column, v Value) bool { return v.Int64() >= id }}
	}

	for _, tc := range []struct {
		name       string
		predicates func(c []Column) []Predicate
		wantPages  []int // Pages that the predicate evaluates.
		wantMatch  []int // Pages where the predicate keeps a row.
	}{
		{
			name:       "counts a page whose min/max admit the value but that holds no match as evaluated only",
			predicates: func(c []Column) []Predicate { return []Predicate{equalB(c[1])} },
			wantPages:  []int{0, 1},
			wantMatch:  []int{0},
		},
		{
			name: "counts an in predicate like an equal predicate",
			predicates: func(c []Column) []Predicate {
				return []Predicate{InPredicate{Column: c[1], Values: NewBinaryValueSet([]Value{BinaryValue([]byte("b"))})}}
			},
			wantPages: []int{0, 1},
			wantMatch: []int{0},
		},
		{
			name:       "does not count a page whose rows an earlier predicate dropped",
			predicates: func(c []Column) []Predicate { return []Predicate{idAtLeastByRow(c[0], 4), equalB(c[1])} },
			wantPages:  []int{1},
		},
		{
			name:       "does not count a page that the page ranges of an earlier predicate exclude",
			predicates: func(c []Column) []Predicate { return []Predicate{idAtLeast(c[0], 4), equalB(c[1])} },
			wantPages:  []int{1},
		},
		{
			name: "does not count an equality inside an and predicate",
			predicates: func(c []Column) []Predicate {
				return []Predicate{AndPredicate{Left: equalB(c[1]), Right: idAtLeast(c[0], 0)}}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dset, columns, pageBytes := build(t, "metadata")
			stats := readEqualityStats(t, dset, columns, tc.predicates(columns))

			sumBytes := func(pages []int) int64 {
				var total int64
				for _, page := range pages {
					total += pageBytes[page]
				}
				return total
			}
			require.Equal(t, int64(len(tc.wantPages)), stats[dataobj.StatDatasetEqualityPagesEvaluated.Name()])
			require.Equal(t, sumBytes(tc.wantPages), stats[dataobj.StatDatasetEqualityPagesEvaluatedBytes.Name()])
			require.Equal(t, int64(len(tc.wantMatch)), stats[dataobj.StatDatasetEqualityPagesMatched.Name()])
			require.Equal(t, sumBytes(tc.wantMatch), stats[dataobj.StatDatasetEqualityPagesMatchedBytes.Name()])
		})
	}

	equalityStats := []string{
		dataobj.StatDatasetEqualityPagesEvaluated.Name(),
		dataobj.StatDatasetEqualityPagesEvaluatedBytes.Name(),
		dataobj.StatDatasetEqualityPagesMatched.Name(),
		dataobj.StatDatasetEqualityPagesMatchedBytes.Name(),
	}

	t.Run("counts each page once when a failed read is retried", func(t *testing.T) {
		dset, columns, _ := build(t, "metadata")
		predicates := []Predicate{equalB(columns[1])}
		want := readEqualityStats(t, dset, columns, predicates)

		for failAt := 1; ; failAt++ {
			failing := &failingAtDataset{Dataset: dset, failAt: failAt}
			got := runAndCollectStats(t, func(ctx context.Context) {
				r := NewRowReader(RowReaderOptions{Dataset: failing, ProjectedColumns: columns, Predicates: predicates})
				require.NoError(t, r.Open(ctx))
				// Download one page at a time, so that a read can fail after the
				// predicate ran on the record batch.
				r.dl.targetCompressedBytes = 1

				var alloc memory.Allocator
				for {
					alloc.Reclaim()
					_, err := r.ReadRecordBatch(ctx, &alloc, 3)
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						require.ErrorIs(t, err, errInjectedReadPages, "fail at %d", failAt)
					}
				}
				require.NoError(t, r.Close())
			})
			for _, stat := range equalityStats {
				require.Equal(t, want[stat], got[stat], "%s, fail at %d", stat, failAt)
			}

			if failing.calls < failAt {
				return
			}
		}
	})

	t.Run("counts the pages again after a reset", func(t *testing.T) {
		dset, columns, _ := build(t, "metadata")
		opts := RowReaderOptions{Dataset: dset, ProjectedColumns: columns, Predicates: []Predicate{equalB(columns[1])}}
		once := readEqualityStats(t, dset, columns, opts.Predicates)

		twice := runAndCollectStats(t, func(ctx context.Context) {
			r := NewRowReader(opts)
			t.Cleanup(func() { require.NoError(t, r.Close()) })
			require.NoError(t, r.Open(ctx))
			readRemainingRecordBatches(ctx, t, r, 3)

			r.Reset(opts)
			require.NoError(t, r.Open(ctx))
			readRemainingRecordBatches(ctx, t, r, 3)
		})
		for _, stat := range equalityStats {
			require.Equal(t, 2*once[stat], twice[stat], stat)
		}
	})

	t.Run("does not count an equality on a column that is not metadata", func(t *testing.T) {
		dset, columns, _ := build(t, "label")
		stats := readEqualityStats(t, dset, columns, []Predicate{equalB(columns[1])})

		require.NotContains(t, stats, dataobj.StatDatasetEqualityPagesEvaluated.Name())
		require.NotContains(t, stats, dataobj.StatDatasetEqualityPagesMatched.Name())
	})
}
