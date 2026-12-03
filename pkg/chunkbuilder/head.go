package chunkbuilder

import (
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	dslog "github.com/grafana/dskit/log"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/storage/types"
)

// An indexFunc adds the ref of an uploaded chunk of the stream with ls and fp
// to the index, and returns the generation of the TSDB head that holds it.
type indexFunc func(tenant string, ls labels.Labels, fp model.Fingerprint, meta index.ChunkMeta) uint64

// A head is the in-memory TSDB index of the chunks uploaded since its start,
// as the ingester's TSDB head, without the WAL and the reads. It holds one
// multi-tenant TSDB builder per daily table, in the TSDB format of the table's
// schema period, and tells tenants apart with the __loki_tenant__ label, as
// the ingester's tsdbManager.buildFromHead does. So a rotation only builds and
// uploads the tables. It is safe for concurrent use.
type head struct {
	// ranges are the TSDB tables of every schema period, and formats the TSDB
	// format of each period, by its start.
	ranges        config.TableRanges
	formats       map[config.DayTime]int
	metrics       *metrics
	failureLogger log.Logger

	// mtx guards the fields below. An append holds it while it adds its chunk
	// to the tables, and a rotation while it swaps in an empty head, so every
	// chunk lands in exactly one head.
	mtx    sync.Mutex
	start  time.Time
	tables map[string]*headTable
	chunks int
	// gen is the generation of the head, which every rotation bumps, so a
	// chunk's ref is durable once the head of its generation shipped.
	gen uint64
}

// A headTable is the index of the chunks of one daily table.
type headTable struct {
	table   config.IndexTable
	builder *tsdb.Builder
}

// A rotatedHead is a head that a rotation swapped out, so no append reaches
// it. tables holds the tables that are not shipped yet.
type rotatedHead struct {
	start  time.Time
	tables map[string]*headTable
	chunks int
	gen    uint64
}

func newHead(schemaCfg config.SchemaConfig, metrics *metrics, logger log.Logger) (*head, error) {
	// GetIndexStoreTableRanges needs the periods in order.
	periods := append([]config.PeriodConfig(nil), schemaCfg.Configs...)
	sort.Slice(periods, func(i, j int) bool { return periods[i].From.Before(periods[j].From) })
	// Get the formats once: PeriodConfig.TSDBFormat memoizes the schema
	// version, so concurrent appends must not call it.
	formats := map[config.DayTime]int{}
	for i := range periods {
		if periods[i].IndexType != types.IndexTypeTSDB {
			continue
		}
		format, err := periods[i].TSDBFormat()
		if err != nil {
			return nil, fmt.Errorf("the schema period from %s has no TSDB format: %w", periods[i].From, err)
		}
		formats[periods[i].From] = format
	}
	return &head{
		ranges:        config.GetIndexStoreTableRanges(types.IndexTypeTSDB, periods),
		formats:       formats,
		metrics:       metrics,
		failureLogger: dslog.NewRateLimitedLogger(logger, failureLogsPerSecond, failureLogsBurst, nil),
		tables:        map[string]*headTable{},
		// Generation 0 is the one before the first head, which counts as
		// shipped from the start.
		gen: 1,
	}, nil
}

// append implements indexFunc. It adds the chunk to the table of every day it
// spans, as ingesters do, so a chunk across midnight is in two tables. ls are
// the stream labels. It drops __name__, as the ingester's HeadManager.Append
// does even when a stream carries it, since TSDB does not need it.
func (h *head) append(tenant string, ls labels.Labels, fp model.Fingerprint, meta index.ChunkMeta) uint64 {
	tables := h.ranges.IndexTablesFor(meta.From(), meta.Through())
	if len(tables) == 0 {
		// Only a schema period with another index type has no TSDB table. The
		// chunk is as durable as it gets once the current head ships.
		level.Warn(h.failureLogger).Log("msg", "no TSDB table holds the chunk, so it is not indexed", "tenant", tenant, "stream", ls.String(), "from", meta.From().Time().UTC(), "through", meta.Through().Time().UTC())
		h.mtx.Lock()
		defer h.mtx.Unlock()
		return h.gen
	}
	lb := labels.NewBuilder(ls)
	lb.Del(model.MetricNameLabel)
	lb.Set(index.TenantLabel, tenant)
	withTenant := lb.Labels()
	chks := []index.ChunkMeta{meta}

	h.mtx.Lock()
	defer h.mtx.Unlock()
	for _, table := range tables {
		t, ok := h.tables[table.Name]
		if !ok {
			t = &headTable{table: table, builder: tsdb.NewBuilder(h.formats[table.Config.From])}
			h.tables[table.Name] = t
		}
		// The fingerprint is the stream's, without the tenant label, so
		// queries find the chunks under their own fingerprint.
		t.builder.AddSeries(withTenant, fp, chks)
	}
	h.chunks++
	h.metrics.tsdbHeadChunks.Inc()
	return h.gen
}

// reset empties the head and starts it at start.
func (h *head) reset(start time.Time) {
	h.mtx.Lock()
	defer h.mtx.Unlock()
	h.start, h.tables, h.chunks = start, map[string]*headTable{}, 0
	h.metrics.tsdbHeadChunks.Set(0)
}

// startTime returns when the head started.
func (h *head) startTime() time.Time {
	h.mtx.Lock()
	defer h.mtx.Unlock()
	return h.start
}

// rotate swaps in an empty head that starts at now, and returns the old one.
// Appends wait only for the swap, never for the build or the upload of the
// old head. A start in the same second as the previous one moves to the next
// second, as in the ingester's HeadManager.Rotate, since file names hold the
// start in seconds.
func (h *head) rotate(now time.Time) *rotatedHead {
	h.mtx.Lock()
	defer h.mtx.Unlock()
	if now.Unix() <= h.start.Unix() {
		now = time.Unix(h.start.Unix()+1, 0)
	}
	r := &rotatedHead{start: h.start, tables: h.tables, chunks: h.chunks, gen: h.gen}
	h.start, h.tables, h.chunks = now, map[string]*headTable{}, 0
	h.gen++
	h.metrics.tsdbHeadChunks.Set(0)
	return r
}

// discard empties the head and returns the number of chunks it held.
func (h *head) discard() int {
	h.mtx.Lock()
	defer h.mtx.Unlock()
	n := h.chunks
	h.tables, h.chunks = map[string]*headTable{}, 0
	h.metrics.tsdbHeadChunks.Set(0)
	return n
}

// chunkMeta returns the index entry of an encoded chunk, as the TSDB index
// store's IndexChunk builds it for ingesters.
func chunkMeta(ch *chunk.Chunk) index.ChunkMeta {
	return index.ChunkMeta{
		Checksum:   ch.Checksum,
		MinTime:    int64(ch.From),
		MaxTime:    int64(ch.Through),
		IngestedAt: int64(ch.IngestedAt),
		KB:         uint32(math.Round(float64(ch.Data.UncompressedSize()) / float64(1<<10))),
		Entries:    uint32(ch.Data.Entries()),
	}
}
