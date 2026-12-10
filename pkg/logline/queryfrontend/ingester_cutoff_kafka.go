package queryfrontend

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/grafana/loki/v3/pkg/kafka"
	kclient "github.com/grafana/loki/v3/pkg/kafka/client"
	"github.com/grafana/loki/v3/pkg/kafkav2"
)

const progressReadTimeout = 10 * time.Second

func newIngesterCutoffKafkaClient(cfg kafka.Config, logger log.Logger, reg prometheus.Registerer) (*kgo.Client, error) {
	cfg.AutoCreateTopicEnabled = false
	return kclient.NewReaderClient("logline-query-frontend", cfg, logger, reg)
}

// readProgress reads the offsets and last-committed record timestamp of every partition, in order.
func readProgress(ctx context.Context, client *kgo.Client, topic, group string, fetchedAt time.Time) progressSnapshot {
	ctx, cancel := context.WithTimeout(ctx, progressReadTimeout)
	defer cancel()

	snap := progressSnapshot{fetchedAt: fetchedAt}
	offsets, err := readOffsets(ctx, client, topic, group)
	if err != nil {
		snap.err = err
		return snap
	}
	for _, o := range offsets {
		snap.parts = append(snap.parts, o.progress())
	}
	return snap
}

type partitionOffsets struct {
	start, end int64
	committed  kafkav2.CommittedOffset
}

// readOffsets returns the offsets of every partition of the topic, in partition order.
func readOffsets(ctx context.Context, client *kgo.Client, topic, group string) ([]partitionOffsets, error) {
	reader := kafkav2.NewOffsetReader(client, topic)
	end, err := reader.EndOffsets(ctx)
	if err != nil {
		return nil, err
	}
	start, err := reader.StartOffsets(ctx)
	if err != nil {
		return nil, err
	}
	partitions := slices.Sorted(maps.Keys(end))
	committed, err := reader.CommittedOffsets(ctx, group, partitions)
	if err != nil {
		return nil, err
	}

	offsets := make([]partitionOffsets, 0, len(partitions))
	for _, partition := range partitions {
		startOffset, ok := start[partition]
		if !ok {
			return nil, fmt.Errorf("no start offset for partition %d", partition)
		}
		offsets = append(offsets, partitionOffsets{
			start:     startOffset,
			end:       end[partition],
			committed: committed[partition],
		})
	}
	return offsets, nil
}

// progress summarizes offsets and last-committed record timestamp for the partition.
func (o partitionOffsets) progress() partitionProgress {
	p := partitionProgress{
		logStart:      o.start,
		highWatermark: o.end,
		committed:     o.committed.Offset,
	}

	if ts, ok := commitRecordTime(o.committed.Metadata); ok {
		p.lastRecordTs = ts
	}
	return p
}

// committedRecordTime parses the timestamp of the last committed record, which
// the builder stores in the commit's metadata at flush time. It saves a Kafka fetch.
func commitRecordTime(metadata string) (time.Time, bool) {
	nanos, err := strconv.ParseInt(metadata, 10, 64)
	if err != nil || nanos <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, nanos).UTC(), true
}
