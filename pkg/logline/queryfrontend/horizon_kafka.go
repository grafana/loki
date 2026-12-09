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

// progressReadTimeout bounds one offset read so a stuck broker cannot hold the poll.
const progressReadTimeout = 10 * time.Second

// newHorizonKafkaClient reads the builder group's commits and does not join the group.
// cfg is a copy. Auto-create stays off so this client neither creates topics nor
// changes the cluster partition default.
func newHorizonKafkaClient(cfg kafka.Config, logger log.Logger, reg prometheus.Registerer) (*kgo.Client, error) {
	cfg.AutoCreateTopicEnabled = false
	return kclient.NewReaderClient("logline-query-frontend", cfg, logger, reg)
}

// readProgress reads log start, the high watermark, and the builder group's commits.
// Commit metadata is the last indexed record time, as unix nanoseconds.
// fetchedAt is when the read started; the caller records it before this call.
func readProgress(ctx context.Context, client *kgo.Client, topic, group string, fetchedAt time.Time) progressSnapshot {
	ctx, cancel := context.WithTimeout(ctx, progressReadTimeout)
	defer cancel()

	snap := progressSnapshot{fetchedAt: fetchedAt}
	parts, err := partitionProgresses(ctx, client, topic, group)
	if err != nil {
		snap.err = err
		return snap
	}
	snap.parts = parts
	return snap
}

func partitionProgresses(ctx context.Context, client *kgo.Client, topic, group string) ([]partitionProgress, error) {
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

	parts := make([]partitionProgress, 0, len(partitions))
	for _, partition := range partitions {
		logStart, ok := start[partition]
		if !ok {
			return nil, fmt.Errorf("no start offset for partition %d", partition)
		}
		p := partitionProgress{partition: partition, logStart: logStart, highWatermark: end[partition]}
		commit := committed[partition]
		if commit.Offset < 0 { // -1 means no commit
			parts = append(parts, p)
			continue
		}
		p.hasCommit = true
		p.committed = commit.Offset
		if ts, ok := commitRecordTime(commit.Metadata); ok {
			p.lastRecordTs = ts
			p.timestampOK = true
		}
		parts = append(parts, p)
	}
	return parts, nil
}

// commitRecordTime parses the unix-nanosecond timestamp the builder stores on a
// commit. Anything else, including a member id, is not a timestamp.
func commitRecordTime(metadata string) (time.Time, bool) {
	if metadata == "" {
		return time.Time{}, false
	}
	nanos, err := strconv.ParseInt(metadata, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	ts := time.Unix(0, nanos).UTC()
	if ts.IsZero() {
		return time.Time{}, false
	}
	return ts, true
}
