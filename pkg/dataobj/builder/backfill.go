package builder

import (
	"errors"
	"fmt"
)

// errBackfillFinished means that the backfill run read a record past its end
// offset. The processor flushes what it holds and stops without an error.
var errBackfillFinished = errors.New("backfill range finished")

// flushReasonBackfillEnd is the reason of the last flush of a backfill run.
const flushReasonBackfillEnd = "backfill_end"

// A backfill run builds data objects from a range of offsets that the normal
// builder skipped, for example after an operator moved the committed offset
// forward.
//
// The normal builder drops each record at or below the ToC watermark of its
// tenant and window. Later records raised that watermark above the range, so a
// normal replay of the range drops it. A backfill run keeps its own watermark
// row in each ToC and its own consumer group. It keeps each record of the
// range once, and it never changes the committed offset or the ToC watermarks
// of the normal builder:
//
//   - The watermark row uses the topic that [backfillTocTopic] returns. After a restart, the
//     run skips the records that an earlier flush of the run wrote. A second
//     run over the same range writes nothing.
//   - The consumer group is [backfillConsumerGroup]. After a restart, the run
//     resumes after the last offset that it committed.
//
// The start offset alone names the state. Two runs with the same start offset
// share it, even if their end offsets or skip lists differ.

// backfillConsumerGroup returns the consumer group that a backfill run with
// the given start offset commits to.
func backfillConsumerGroup(startOffset int64) string {
	return fmt.Sprintf("%s-backfill-%d", builderConsumerGroup, startOffset)
}

// backfillTocTopic returns the topic name of the ToC watermark row of a
// backfill run with the given start offset. The name differs from the Kafka
// topic, so the run never reads or raises the watermark of the normal builder.
func backfillTocTopic(topic string, startOffset int64) string {
	return fmt.Sprintf("%s-backfill-%d", topic, startOffset)
}

// backfillState returns the consumer group that the builder commits to and the
// topic name of its ToC watermark row. A normal builder uses the consumer
// group of the builder and the Kafka topic. A backfill run uses its own.
func backfillState(cfg *Config) (consumerGroup, tocTopic string) {
	if !cfg.BackfillEnabled() {
		return builderConsumerGroup, cfg.Topic
	}
	return backfillConsumerGroup(cfg.BackfillStartOffset), backfillTocTopic(cfg.Topic, cfg.BackfillStartOffset)
}

// backfillOverrides turns off the builder for the skipped tenants. Every other
// setting comes from the embedded overrides.
type backfillOverrides struct {
	TenantOverrides
	skip map[string]struct{}
}

func newBackfillOverrides(overrides TenantOverrides, skip []string) TenantOverrides {
	if len(skip) == 0 {
		return overrides
	}
	skipSet := make(map[string]struct{}, len(skip))
	for _, tenant := range skip {
		skipSet[tenant] = struct{}{}
	}
	return backfillOverrides{TenantOverrides: overrides, skip: skipSet}
}

// DataObjBuilderEnabled returns false for a skipped tenant. For any other
// tenant it returns the value of the embedded overrides.
func (o backfillOverrides) DataObjBuilderEnabled(tenant string) bool {
	if _, skipped := o.skip[tenant]; skipped {
		return false
	}
	return o.TenantOverrides.DataObjBuilderEnabled(tenant)
}
