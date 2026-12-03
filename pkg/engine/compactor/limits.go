package compactor

import "time"

// Limits is the per-tenant configuration the compaction coordinator consults.
// *github.com/grafana/loki/v3/pkg/validation.Overrides satisfies it.
type Limits interface {
	// CompactionEnabled reports whether compaction runs for the tenant.
	CompactionEnabled(userID string) bool

	// DeletionSweepEnabled reports whether the deletion sweep runs for the
	// tenant.
	DeletionSweepEnabled(userID string) bool

	// DataObjRetentionEnabled reports whether the tenant allows the retention
	// task. The task also needs compaction and a long enough retention
	// period.
	DataObjRetentionEnabled(userID string) bool

	// RetentionPeriod returns the retention period of the tenant. A period of
	// 0 or less disables retention.
	RetentionPeriod(userID string) time.Duration

	// RejectOldSamples reports whether the distributor rejects log lines older
	// than RejectOldSamplesMaxAge for the tenant.
	RejectOldSamples(userID string) bool

	// RejectOldSamplesMaxAge returns the age of the oldest log line that the
	// distributor accepts for the tenant, if RejectOldSamples is true.
	RejectOldSamplesMaxAge(userID string) time.Duration

	// MaxLogsRunSizeUncompressedBytes returns the exclusive upper bound of the
	// uncompressed size of a run that log compaction writes for the tenant,
	// in bytes. Log compaction merges a group of runs only if their summed
	// size is below it. 0 means no maximum.
	MaxLogsRunSizeUncompressedBytes(userID string) uint64
}
