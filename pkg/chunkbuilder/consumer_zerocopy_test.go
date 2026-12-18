package chunkbuilder

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/kafka"
	"github.com/grafana/loki/v3/pkg/kafka/partition"
	"github.com/grafana/loki/v3/pkg/logproto"

	"github.com/grafana/loki/pkg/push"
)

// zeroCopyBatches returns batches of records, flat and nested, for streams of
// two tenants, whose entries have structured metadata, both unique and shared,
// lines of every size, some out of order, and repeats of the entry before,
// across records and batches.
func zeroCopyBatches(t *testing.T, rng *rand.Rand) [][]*kgo.Record {
	streams := []string{`{app="a"}`, `{app="b", env="prod"}`, `{app="c"}`}
	tenants := []string{"tenant-1", "tenant-2"}
	var (
		batches [][]*kgo.Record
		offset  int64
		last    = map[string]push.Entry{}
		at      = base
	)
	for range 25 {
		var batch []*kgo.Record
		for range 8 {
			tenant, labels := tenants[rng.IntN(len(tenants))], streams[rng.IntN(len(streams))]
			key := tenant + labels
			var entries []push.Entry
			if e, ok := last[key]; ok && rng.IntN(3) == 0 {
				// The same entry as the last of the stream's previous record.
				entries = append(entries, e)
			}
			for range 1 + rng.IntN(60) {
				at = at.Add(time.Duration(rng.IntN(1000)) * time.Millisecond)
				ts := at
				if rng.IntN(10) == 0 {
					ts = ts.Add(-time.Duration(rng.IntN(60)) * time.Second)
				}
				e := push.Entry{
					Timestamp: ts,
					Line:      fmt.Sprintf("line %d %s", rng.Int(), strings.Repeat("y", rng.IntN(2000))),
					StructuredMetadata: push.LabelsAdapter{
						{Name: "trace_id", Value: fmt.Sprintf("%016x", rng.Uint64())},
						{Name: "level", Value: []string{"info", "warn", "error"}[rng.IntN(3)]},
					},
				}
				entries = append(entries, e)
				if rng.IntN(8) == 0 {
					entries = append(entries, e)
				}
			}
			last[key] = entries[len(entries)-1]
			var recs []*kgo.Record
			var err error
			if rng.IntN(2) == 0 {
				recs, err = kafka.EncodeWithTopic(testTopic, 0, tenant, logproto.Stream{Labels: labels, Entries: entries}, 10<<20)
			} else {
				recs, err = kafka.EncodeInternalWithTopic(testTopic, 0, tenant, logproto.InternalStreamAdapter{
					Labels: labels,
					ResourceLogs: []logproto.ResourceLogs{{
						Attrs:     push.LabelsAdapter{{Name: "host", Value: fmt.Sprintf("host-%d", rng.IntN(3))}},
						ScopeLogs: []logproto.ScopeLogs{{Attrs: push.LabelsAdapter{{Name: "scope", Value: "s"}}, Entries: entries}},
					}},
				}, 10<<20)
			}
			require.NoError(t, err)
			for _, r := range recs {
				r.Offset = offset
				offset++
			}
			batch = append(batch, recs...)
		}
		batches = append(batches, batch)
	}
	return batches
}

// The consumers decode records without copying them, so whatever keeps a
// line, a structured metadata name or value, or the labels of a stream past
// the append copies it. After each batch, the test writes over every record,
// as a Kafka client that reused its buffers would, and checks that the
// chunks, each stream's last entry and labels, and the label caches are those
// of a run that decodes copies. A string that pointed into a record would
// read what was written over it.
func TestConsumer_KeepsNoRecordItDecoded(t *testing.T) {
	for _, tc := range []struct {
		name string
		// heap keeps the heads and symbols of chunks on the heap, and files
		// in the chunks' memory-mapped files.
		heap, files bool
	}{
		// The test store holds heads up to 64KB, so most heads also move to
		// the heap when they outgrow it.
		{name: "heads and symbols in a store"},
		{name: "heads and symbols on the heap", heap: true},
		{name: "heads and symbols in files", files: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(zeroCopy bool) (*testBuilder, *consumer) {
				cfg := testBuilderConfig(t)
				cfg.ZeroCopyDecoding = zeroCopy
				b, m := newTestBuilder(t, cfg, testSchemaConfig("2020-10-24:v13"))
				switch {
				case tc.heap:
					b.blockStores = nil
				case tc.files:
					store, _ := newTestBlockStoreWithHeads(t, blockFileSize(cfg.TargetChunkSize), headAreaBlocks*cfg.BlockSize, 100)
					store.symbolsSize = 2*cfg.TargetChunkSize + blockFileSlack
					store.metrics = m
					b.blockStores = store
				}
				c, err := newConsumerFactory(b.builder, 2, newNext(), m, log.NewNopLogger())(nil, log.NewNopLogger())
				require.NoError(t, err)
				for _, batch := range zeroCopyBatches(t, rand.New(rand.NewPCG(5, 6))) {
					records := make([]partition.Record, len(batch))
					for i, r := range batch {
						records[i] = toRecord(r)
					}
					c.(*consumer).consume(context.Background(), records, testNow)
					if zeroCopy {
						for _, r := range records {
							for i := range r.Content {
								r.Content[i] = 0xa5
							}
						}
					}
				}
				return b, c.(*consumer)
			}
			want, _ := run(false)
			got, c := run(true)

			lastEntries := func(b *testBuilder) map[string]lastEntry {
				out := map[string]lastEntry{}
				for _, tn := range b.tenantList() {
					for _, s := range tn.streamList() {
						l := s.last
						l.buf = nil
						out[tn.id+s.labels.String()] = l
					}
				}
				return out
			}
			require.Equal(t, lastEntries(want), lastEntries(got))
			require.Equal(t, chunkKeys(finalizeAll(t, want)), chunkKeys(finalizeAll(t, got)))

			var keys []string
			for range c.workers {
				w := <-c.pool
				keys = append(keys, w.decoder.(*viewDecoder).cache.Keys()...)
				c.pool <- w
			}
			slices.Sort(keys)
			require.Equal(t, []string{`{app="a"}`, `{app="b", env="prod"}`, `{app="c"}`}, slices.Compact(keys), "the label caches keep copies")
		})
	}
}
