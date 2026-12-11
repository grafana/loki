package builder

import (
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"

	"github.com/grafana/loki/v3/pkg/dataobj/index/indexobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/logproto"

	"github.com/grafana/loki/pkg/push"
)

func TestBackfillConsumerGroup(t *testing.T) {
	t.Run("names the group after the builder group and the start offset", func(t *testing.T) {
		require.Equal(t, builderConsumerGroup+"-backfill-100", backfillConsumerGroup(100))
	})

	t.Run("gives each start offset its own group", func(t *testing.T) {
		require.NotEqual(t, backfillConsumerGroup(100), backfillConsumerGroup(101))
	})
}

func TestBackfillTocTopic(t *testing.T) {
	t.Run("names the topic after the Kafka topic and the start offset", func(t *testing.T) {
		require.Equal(t, "ingest-backfill-100", backfillTocTopic("ingest", 100))
	})

	t.Run("gives each start offset its own topic", func(t *testing.T) {
		require.NotEqual(t, backfillTocTopic("ingest", 100), backfillTocTopic("ingest", 101))
	})
}

func TestBackfillState(t *testing.T) {
	t.Run("keeps the group and the ToC topic of the normal builder when no backfill runs", func(t *testing.T) {
		cfg := Config{Topic: "ingest", BackfillStartOffset: -1, BackfillEndOffset: -1}

		group, tocTopic := backfillState(&cfg)

		require.Equal(t, builderConsumerGroup, group)
		require.Equal(t, "ingest", tocTopic)
	})

	t.Run("uses the group and the ToC topic of the backfill run when a backfill runs", func(t *testing.T) {
		cfg := Config{Topic: "ingest", BackfillStartOffset: 100, BackfillEndOffset: 200}

		group, tocTopic := backfillState(&cfg)

		require.Equal(t, backfillConsumerGroup(100), group)
		require.Equal(t, backfillTocTopic("ingest", 100), tocTopic)
	})
}

func TestBackfillOverrides(t *testing.T) {
	inner := disabledFor("off")

	t.Run("returns the overrides unchanged when no tenant is skipped", func(t *testing.T) {
		_, wrapped := newBackfillOverrides(inner, nil).(backfillOverrides)
		require.False(t, wrapped)
	})

	t.Run("turns the builder off for a skipped tenant", func(t *testing.T) {
		o := newBackfillOverrides(inner, []string{"flood"})
		require.False(t, o.DataObjBuilderEnabled("flood"))
	})

	t.Run("keeps the setting of the embedded overrides for the other tenants", func(t *testing.T) {
		o := newBackfillOverrides(inner, []string{"flood"})
		require.True(t, o.DataObjBuilderEnabled("normal"))
		require.False(t, o.DataObjBuilderEnabled("off"))
	})
}

func TestBackfillWatermark(t *testing.T) {
	const (
		tenant  = "tenant"
		topic   = "test-topic"
		mainEnd = int64(100)
	)
	window := testWindow1
	record := func(offset int64, m *MultiObjectBuilder) AppendResult {
		t.Helper()
		stream := logproto.Stream{
			Labels:  `{foo="bar"}`,
			Entries: []push.Entry{{Timestamp: window.Add(time.Minute), Line: "baz"}},
		}
		res, err := m.Append(t.Context(), tenant, stream, window.Add(time.Minute), offset)
		require.NoError(t, err)
		return res
	}
	newMulti := func(bucket objstore.Bucket, tocTopic string) *MultiObjectBuilder {
		cache := newWatermarkCache(tocTopic, 0, bucket, NewWatermarkMetrics(prometheus.NewRegistry()))
		return NewMultiObjectBuilder(newTestBuilderFactory(), 1<<20, cache, testOverrides{})
	}
	writeBackfillWatermark := func(t *testing.T, bucket objstore.Bucket, tocTopic string, expected *int64, end int64) {
		t.Helper()
		reg := prometheus.NewRegistry()
		writer := metastore.NewTableOfContentsWriter(bucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(reg), indexobj.NewBuilderMetrics(reg))
		entry := metastore.TableOfContentsEntry{Path: "index/backfill", StartTime: window.Add(time.Minute), EndTime: window.Add(time.Minute)}
		require.NoError(t, writer.WriteEntryWithWatermark(t.Context(), tenant, entry, metastore.WatermarkUpdate{Topic: tocTopic, Partition: 0, EndOffset: end, Expected: expected}))
	}

	t.Run("drops a record below the normal watermark in a normal run and keeps it in a backfill run", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, tenant, window, mainEnd)

		normal := newMulti(bucket, topic)
		require.Equal(t, 1, record(50, normal).Dropped)

		backfill := newMulti(bucket, backfillTocTopic(topic, 10))
		res := record(50, backfill)
		require.Zero(t, res.Dropped)
		require.Equal(t, 1, res.Appended)
	})

	t.Run("drops the records that an earlier flush of the same backfill run wrote", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, tenant, window, mainEnd)
		backfillTopic := backfillTocTopic(topic, 10)
		writeBackfillWatermark(t, bucket, backfillTopic, nil, 60)

		rerun := newMulti(bucket, backfillTopic)
		require.Equal(t, 1, record(50, rerun).Dropped, "an offset at or below the backfill watermark is a duplicate")
		require.Equal(t, 1, record(60, rerun).Dropped, "the watermark is inclusive")
		require.Zero(t, record(61, rerun).Dropped)
	})

	t.Run("keeps the normal watermark when a backfill run raises its own watermark", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, tenant, window, mainEnd)

		writeBackfillWatermark(t, bucket, backfillTocTopic(topic, 10), nil, 60)

		normal, err := metastore.ReadWatermark(t.Context(), bucket, tenant, window, topic, 0)
		require.NoError(t, err)
		require.Equal(t, ptr(mainEnd), normal)
		backfill, err := metastore.ReadWatermark(t.Context(), bucket, tenant, window, backfillTocTopic(topic, 10), 0)
		require.NoError(t, err)
		require.Equal(t, ptr(int64(60)), backfill)
	})

	t.Run("lets the normal builder write with the watermark it read before a backfill write", func(t *testing.T) {
		bucket := objstore.NewInMemBucket()
		writeTestWatermark(t, bucket, tenant, window, mainEnd)
		expected, err := metastore.ReadWatermark(t.Context(), bucket, tenant, window, topic, 0)
		require.NoError(t, err)

		writeBackfillWatermark(t, bucket, backfillTocTopic(topic, 10), nil, 60)

		reg := prometheus.NewRegistry()
		writer := metastore.NewTableOfContentsWriter(bucket, metastore.DefaultTocWriterBackoffConfig, metastore.DefaultTocBuilderConfig, log.NewNopLogger(), metastore.NewTocWriterMetrics(reg), indexobj.NewBuilderMetrics(reg))
		entry := metastore.TableOfContentsEntry{Path: "index/normal", StartTime: window.Add(time.Minute), EndTime: window.Add(time.Minute)}
		err = writer.WriteEntryWithWatermark(t.Context(), tenant, entry, metastore.WatermarkUpdate{Topic: topic, Partition: 0, EndOffset: mainEnd + 10, Expected: expected})
		require.NoError(t, err)

		normal, err := metastore.ReadWatermark(t.Context(), bucket, tenant, window, topic, 0)
		require.NoError(t, err)
		require.Equal(t, ptr(mainEnd+10), normal)
	})
}
