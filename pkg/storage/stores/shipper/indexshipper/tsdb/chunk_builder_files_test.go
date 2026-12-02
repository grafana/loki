package tsdb

// Chunk-builders ship their TSDB heads to the live tables as ingesters do:
// one multi-tenant file per daily table, at the table's root, named
// <unix-seconds>-chunk-builder-<partition>-<run>.tsdb.gz. A partition that a
// chunk-builder consumes again after a crash, or that two chunk-builders
// consume at once, gets files that hold identical refs again, since the same
// records build the same chunks under the same keys. A chunk that the second
// consumption cuts elsewhere, by the idle rule, comes out as an overlapping
// chunk under another key.
//
// These tests check that the compactor and the readers need nothing else for
// those files: the compactor merges them with the ingesters' files and the
// tenant's compacted file and drops the identical refs, and before compaction
// queriers and index gateways return each identical ref once. Overlapping
// chunks under other keys stay in the index, and queriers dedupe their
// entries, as across ingester replicas. Index stats and volume count every
// file's chunks until compaction, as for ingesters with a replication factor
// above 1.

import (
	"bytes"
	"context"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/compactor"
	"github.com/grafana/loki/v3/pkg/compression"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/chunk/client/local"
	"github.com/grafana/loki/v3/pkg/storage/config"
	shipperindex "github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
)

const (
	// chunkBuilderNode and otherChunkBuilderNode are the node names of two
	// runs of the chunk-builder of partition 3, as after a restart, or as two
	// chunk-builders that consume the partition at once.
	chunkBuilderNode      = "chunk-builder-3-01JDZ8M4V3X5Q2W9K7B6N4R1TC"
	otherChunkBuilderNode = "chunk-builder-3-01JDZ9Q7XT0K9WZ3R5F2M8H6PA"
	ingesterNode          = "ingester-zone-a-0"
)

// chunkBuilderFiles is a daily table that holds the files of an ingester and
// of two chunk-builder runs, and the compacted file of tenant a.
type chunkBuilderFiles struct {
	periodConfig config.PeriodConfig
	table        string
	// common are the paths of the multi-tenant files, uncompressed.
	common []string
	// compacted is the path of tenant a's compacted file, uncompressed.
	compacted string

	app, db labels.Labels
	// ingested is the ingester's chunk; replayed is in both chunk-builder
	// files and in the compacted file; cutElsewhere overlaps replayed under
	// another checksum; old is only in the compacted file; tenantB is tenant
	// b's chunk, in both chunk-builder files.
	ingested, replayed, cutElsewhere, old, tenantB index.ChunkMeta
}

func newChunkBuilderFiles(t *testing.T, dir string) *chunkBuilderFiles {
	t.Helper()
	periodConfig := config.PeriodConfig{
		IndexTables: config.IndexPeriodicTableConfig{
			PeriodicTableConfig: config.PeriodicTableConfig{Prefix: "index_", Period: config.ObjectStorageIndexRequiredPeriod},
		},
		Schema: "v13",
	}
	format, err := periodConfig.TSDBFormat()
	require.NoError(t, err)

	day := time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC)
	meta := func(from, through time.Duration, checksum uint32) index.ChunkMeta {
		return index.ChunkMeta{Checksum: checksum, MinTime: day.Add(from).UnixMilli(), MaxTime: day.Add(through).UnixMilli(), KB: 1, Entries: 10}
	}
	f := &chunkBuilderFiles{
		periodConfig: periodConfig,
		table:        periodConfig.IndexTables.TableFor(model.TimeFromUnixNano(day.UnixNano())),
		app:          mustParseLabels(`{job="app"}`),
		db:           mustParseLabels(`{job="db"}`),
		ingested:     meta(0, time.Hour, 1),
		replayed:     meta(time.Hour, 2*time.Hour, 2),
		cutElsewhere: meta(90*time.Minute, 150*time.Minute, 3),
		old:          meta(3*time.Hour, 4*time.Hour, 4),
		tenantB:      meta(time.Hour, 2*time.Hour, 5),
	}

	tableDir := filepath.Join(dir, f.table)
	f.common = []string{
		writeMultiTenantFile(t, tableDir, ingesterNode, day.Add(time.Hour), format, map[string][]LoadableSeries{
			"a": {{Labels: f.app, Chunks: index.ChunkMetas{f.ingested}}},
		}),
		writeMultiTenantFile(t, tableDir, chunkBuilderNode, day.Add(2*time.Hour), format, map[string][]LoadableSeries{
			"a": {{Labels: f.app, Chunks: index.ChunkMetas{f.replayed}}},
			"b": {{Labels: f.db, Chunks: index.ChunkMetas{f.tenantB}}},
		}),
		// The second run ships a head that starts in the same second, which
		// its run ID keeps apart from the first run's file.
		writeMultiTenantFile(t, tableDir, otherChunkBuilderNode, day.Add(2*time.Hour), format, map[string][]LoadableSeries{
			"a": {{Labels: f.app, Chunks: index.ChunkMetas{f.replayed, f.cutElsewhere}}},
			"b": {{Labels: f.db, Chunks: index.ChunkMetas{f.tenantB}}},
		}),
	}
	f.compacted = setupPerTenantIndex(t, format, []stream{buildStream(f.app, index.ChunkMetas{f.replayed, f.old}, "")}, filepath.Join(tableDir, "a"), day.Add(5*time.Hour))
	return f
}

// writeMultiTenantFile builds the multi-tenant file of node for the streams
// of each tenant, as an ingester or a chunk-builder builds it from its head:
// the series carry the tenant label, and their fingerprints are those of the
// stream labels. It writes it to dir, uncompressed, and returns its path.
func writeMultiTenantFile(t *testing.T, dir, node string, ts time.Time, format int, tenants map[string][]LoadableSeries) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o750))
	b := NewBuilder(format)
	for tenant, series := range tenants {
		for _, s := range series {
			lb := labels.NewBuilder(s.Labels)
			lb.Set(TenantLabel, tenant)
			b.AddSeries(lb.Labels(), model.Fingerprint(labels.StableHash(s.Labels)), s.Chunks)
		}
	}
	id := MultitenantTSDBIdentifier{NodeName: node, Ts: ts}
	_, data, err := b.BuildInMemory(context.Background(), func(model.Time, model.Time, uint32) Identifier { return id })
	require.NoError(t, err)
	p := filepath.Join(dir, id.Name())
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

// gzipInPlace replaces the file at p with p.gz, as the shippers upload files.
func gzipInPlace(t *testing.T, p string) {
	t.Helper()
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	var buf bytes.Buffer
	w := compression.GetWriterPool(compression.GZIP).GetWriter(&buf)
	_, err = w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, os.WriteFile(p+".gz", buf.Bytes(), 0o600))
	require.NoError(t, os.Remove(p))
}

func TestChunkBuilderFileNames_ParseAsMultitenantFiles(t *testing.T) {
	ts := time.Unix(1704880800, 0)
	for _, node := range []string{chunkBuilderNode, "chunk-builder-12-01JDZ8M4V3X5Q2W9K7B6N4R1TC", "chunk-builder-0"} {
		t.Run(node, func(t *testing.T) {
			name := MultitenantTSDBIdentifier{NodeName: node, Ts: ts}.Name()
			_, ok := ParseSingleTenantTSDBPath(name)
			require.False(t, ok, "%s must not parse as a compacted per-tenant file", name)

			id, err := identifierFromPath(filepath.Join("/index", "index_19732", name))
			require.NoError(t, err)
			multi, ok := id.(prefixedIdentifier).Identifier.(MultitenantTSDBIdentifier)
			require.True(t, ok, "%s must parse as a multi-tenant file", name)
			require.Equal(t, node, multi.NodeName)
			require.True(t, ts.Equal(multi.Ts))
		})
	}
}

// TestCompactor_MergesChunkBuilderFilesWithIngesterFiles runs the compaction
// of a daily table, as the compactor runs it for every table, over the files
// that an ingester and two chunk-builder runs shipped and tenant a's
// compacted file.
func TestCompactor_MergesChunkBuilderFilesWithIngesterFiles(t *testing.T) {
	objectStoragePath := t.TempDir()
	f := newChunkBuilderFiles(t, objectStoragePath)
	for _, p := range append(f.common, f.compacted) {
		gzipInPlace(t, p)
	}

	objectClient, err := local.NewFSObjectClient(local.FSConfig{Directory: objectStoragePath})
	require.NoError(t, err)
	workingDir := t.TempDir()

	var mtx sync.Mutex
	indexSets := map[string]compactor.IndexSet{}
	userIndexSet := func(userID string) (compactor.IndexSet, error) {
		s, err := newMockIndexSet(userID, f.table, filepath.Join(workingDir, userID), objectClient)
		if err != nil {
			return nil, err
		}
		mtx.Lock()
		defer mtx.Unlock()
		indexSets[userID] = s
		return s, nil
	}
	existingA, err := userIndexSet("a")
	require.NoError(t, err)
	require.Len(t, existingA.ListSourceFiles(), 1)
	commonIndexSet, err := newMockIndexSet("", f.table, workingDir, objectClient)
	require.NoError(t, err)
	require.Len(t, commonIndexSet.ListSourceFiles(), 3)

	tc := newTableCompactor(context.Background(), commonIndexSet, map[string]compactor.IndexSet{"a": existingA}, userIndexSet, f.periodConfig, newDedupeMetrics(prometheus.NewRegistry()))
	require.NoError(t, tc.CompactTable())

	// The multi-tenant files are compacted away, into one file per tenant.
	require.Nil(t, commonIndexSet.(*mockIndexSet).compactedIndex)
	require.True(t, commonIndexSet.(*mockIndexSet).removeSourceFiles)
	require.Len(t, tc.compactedIndexes, 2)

	for tenant, want := range map[string]map[string]index.ChunkMetas{
		// Each identical ref once; the overlapping chunk under its own key.
		"a": {f.app.String(): {f.ingested, f.replayed, f.cutElsewhere, f.old}},
		"b": {f.db.String(): {f.tenantB}},
	} {
		set := indexSets[tenant].(*mockIndexSet)
		require.True(t, set.removeSourceFiles, "tenant %s", tenant)
		idx, err := set.compactedIndex.ToIndexFile()
		require.NoError(t, err)
		got := map[string]index.ChunkMetas{}
		err = idx.(*TSDBFile).Index.(*TSDBIndex).ForSeries(context.Background(), "", nil, 0, math.MaxInt64, func(ls labels.Labels, fp model.Fingerprint, chks []index.ChunkMeta) bool {
			require.Equal(t, model.Fingerprint(labels.StableHash(ls)), fp, "the series keeps the fingerprint of its labels")
			got[ls.String()] = append(index.ChunkMetas(nil), chks...)
			return false
		}, labels.MustNewMatcher(labels.MatchEqual, "", ""))
		require.NoError(t, err)
		require.Equal(t, want, got, "tenant %s", tenant)
		require.NoError(t, idx.Close())
	}
}

// fileIterator serves the files of a daily table as the index shipper does to
// queriers and index gateways: every multi-tenant file of the table, and the
// files of the queried tenant.
type fileIterator struct {
	table  string
	common []shipperindex.Index
	tenant map[string][]shipperindex.Index
}

func (it fileIterator) ForEachConcurrent(_ context.Context, table, userID string, callback shipperindex.ForEachIndexCallback) error {
	if table != it.table {
		return nil
	}
	for _, idx := range it.common {
		if err := callback(true, idx); err != nil {
			return err
		}
	}
	for _, idx := range it.tenant[userID] {
		if err := callback(false, idx); err != nil {
			return err
		}
	}
	return nil
}

// TestIndexClient_ReadsChunkBuilderFilesBeforeCompaction queries a daily table
// that holds the files that an ingester and two chunk-builder runs shipped and
// tenant a's compacted file, as queriers and index gateways read it before
// the compactor merges them.
func TestIndexClient_ReadsChunkBuilderFilesBeforeCompaction(t *testing.T) {
	f := newChunkBuilderFiles(t, t.TempDir())
	open := func(p string) shipperindex.Index {
		idx, err := OpenShippableTSDB(p, index.MmapOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = idx.Close() })
		return idx
	}
	it := fileIterator{table: f.table, tenant: map[string][]shipperindex.Index{"a": {open(f.compacted)}}}
	for _, p := range f.common {
		it.common = append(it.common, open(p))
	}

	periodConfig := f.periodConfig
	querier := newIndexShipperQuerier(it, config.TableRange{Start: 0, End: math.MaxInt64, PeriodConfig: &periodConfig})
	client := NewIndexClient(querier, IndexClientOptions{}, &fakeLimits{})

	ctx := context.Background()
	from, through := model.Time(f.ingested.MinTime), model.Time(f.old.MaxTime)
	all := labels.MustNewMatcher(labels.MatchRegexp, "job", ".+")
	ref := func(tenant string, ls labels.Labels, m index.ChunkMeta) logproto.ChunkRef {
		return logproto.ChunkRef{Fingerprint: labels.StableHash(ls), UserID: tenant, From: m.From(), Through: m.Through(), Checksum: m.Checksum}
	}

	for tenant, want := range map[string][]logproto.ChunkRef{
		// Each identical ref once, however many files hold it; the
		// overlapping chunk under its own key.
		"a": {ref("a", f.app, f.ingested), ref("a", f.app, f.replayed), ref("a", f.app, f.cutElsewhere), ref("a", f.app, f.old)},
		"b": {ref("b", f.db, f.tenantB)},
	} {
		refs, err := client.GetChunkRefs(ctx, tenant, from, through, chunk.NewPredicate([]*labels.Matcher{all}, nil))
		require.NoError(t, err)
		sort.Slice(refs, func(i, j int) bool { return refs[i].Less(refs[j]) })
		sort.Slice(want, func(i, j int) bool { return want[i].Less(want[j]) })
		require.Equal(t, want, refs, "tenant %s", tenant)
	}

	series, err := client.GetSeries(ctx, "a", from, through, all)
	require.NoError(t, err)
	require.Equal(t, []labels.Labels{f.app}, series, "each series once, without the tenant label")

	values, err := client.LabelValuesForMetricName(ctx, "b", from, through, "", "job")
	require.NoError(t, err)
	require.Equal(t, []string{"db"}, values, "a tenant sees only its own series")

}
