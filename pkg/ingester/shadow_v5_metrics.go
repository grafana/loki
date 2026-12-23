package ingester

import (
	"context"
	"math"
	"time"

	"github.com/grafana/loki/v3/pkg/chunkenc"
)

func (i *Ingester) observeShadowV5Phase(phase string, start time.Time, err error) {
	status := "success"
	if err != nil {
		status = "error"
	}
	i.metrics.shadowV5PhaseDuration.WithLabelValues(phase, status).Observe(time.Since(start).Seconds())
}

func (i *Ingester) acquireShadowV5Slot(ctx context.Context) (err error) {
	start := time.Now()
	i.metrics.shadowV5Waiting.Inc()
	defer func() {
		i.metrics.shadowV5Waiting.Dec()
		i.observeShadowV5Phase("wait", start, err)
	}()
	select {
	case shadowV5FlushSlots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Record both sides together only after the shadow Put succeeds. Failed attempts
// therefore cannot inflate either side of the storage comparison. The caller
// retains the resident chunk on failure and skips its successful primary Put on
// retry. Replicas/recovery may still repeat a completed pair, like other flush
// counters; these are paired write observations, not unique bucket inventory.
func (i *Ingester) observeShadowV5Pair(v4Bytes, v5Bytes, v4Logical, v5Logical int, codec string, stats chunkenc.V4ToV5Stats) {
	for _, group := range shadowV5Groups(v4Bytes, stats) {
		i.metrics.shadowV5PairedBytes.WithLabelValues(codec, "v4", group.dimension, group.bucket).Add(float64(v4Bytes))
		i.metrics.shadowV5PairedBytes.WithLabelValues(codec, "v5", group.dimension, group.bucket).Add(float64(v5Bytes))
		i.metrics.shadowV5SizeRatio.WithLabelValues(codec, group.dimension, group.bucket).Observe(float64(v5Bytes) / float64(v4Bytes))
	}
	for _, v := range []struct {
		format string
		bytes  int
	}{{"v4", v4Logical}, {"v5", v5Logical}} {
		i.metrics.shadowV5PairedUncompressed.WithLabelValues(codec, v.format).Add(float64(v.bytes))
		// Match TSDB store.IndexChunk; compressed bytes do not belong in KB.
		i.metrics.shadowV5PairedIndexed.WithLabelValues(codec, v.format).Add(math.Round(float64(v.bytes)/1024) * 1024)
	}
}

type shadowV5Group struct{ dimension, bucket string }

// Marginal buckets avoid a Cartesian product of stream characteristics. Each
// pair contributes to each dimension separately. No stream labels, identifiers,
// arbitrary values or tenant IDs enter the metric labels.
func shadowV5Groups(sourceBytes int, stats chunkenc.V4ToV5Stats) [5]shadowV5Group {
	size := "ge_1m"
	switch {
	case sourceBytes < 4<<10:
		size = "lt_4k"
	case sourceBytes < 64<<10:
		size = "4k_64k"
	case sourceBytes < 256<<10:
		size = "64k_256k"
	case sourceBytes < 1<<20:
		size = "256k_1m"
	}
	average := float64(stats.LineBytes) / float64(max(stats.Entries, 1))
	line := "ge_1024"
	switch {
	case average < 128:
		line = "lt_128"
	case average < 1024:
		line = "128_1024"
	}
	metadata := "none"
	if stats.MetadataBytes != 0 {
		share := float64(stats.MetadataBytes) / (float64(stats.LineBytes) + float64(stats.MetadataBytes))
		switch {
		case share < 0.1:
			metadata = "lt_10pct"
		case share < 0.5:
			metadata = "10_50pct"
		default:
			metadata = "ge_50pct"
		}
	}
	timestamps := "regular"
	switch {
	case stats.TimestampPairs == 0:
		timestamps = "insufficient"
	case stats.TimestampTies > 0:
		timestamps = "ties"
	case stats.DifferentTimestampDeltas:
		timestamps = "irregular"
	}
	return [5]shadowV5Group{{"all", "all"}, {"source_size", size}, {"avg_line_size", line}, {"metadata_share", metadata}, {"timestamps", timestamps}}
}
