package builder

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/grafana/loki/v3/pkg/dataobj/logsobj"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/logproto"
)

// expiredLineBuffer is how much older than the retention period of its tenant
// a line can be before Append drops it.
//
// A line past retention is a candidate for removal as soon as it is stored,
// so the builder does not ingest it. The cutoff uses the wall clock, so a line
// ages while it waits in Kafka. The buffer keeps a line that was within
// retention when it reached Kafka, while the builder lags less than the
// buffer behind Kafka.
//
// Append uses the default retention period of the tenant and ignores
// per-stream retention. The builder applies it only if the compactor has
// retention enabled. So Append drops a line of a stream with a longer
// retention once the line passes the default period.
const expiredLineBuffer = time.Hour

type builderFactory interface {
	NewBuilder(tenant string) (*logsobj.Builder, error)
}

// MultiObjectBuilder keeps the builders of each ToC (tenant and window). A
// tenant with a late log threshold can get a second builder per window, for the
// late lines of that window.
type MultiObjectBuilder struct {
	buildersByToc   map[tocKey]*tocScopedBuilders
	builderFactory  builderFactory
	limits          MultiObjectBuilderLimits
	bufferedRecords int
	bufferedStreams int
	watermarks      *watermarkCache
	overrides       TenantOverrides
	// cutoffByTenant holds the retention cutoff of each tenant that Append saw
	// after the last Reset. Append computes it for the first record of the
	// tenant, so the cutoff does not move while the builders of the tenant
	// fill. The zero time means that the tenant has no retention.
	cutoffByTenant map[string]time.Time
	// now returns the wall clock time.
	now func() time.Time
}

// tocKey identifies one ToC: the ToC of a tenant and a time window. The ToC
// watermark belongs to this ToC.
type tocKey struct {
	tenant string
	window time.Time
}

func (k tocKey) String() string {
	return fmt.Sprintf("{tenant=%s, window=%s}", k.tenant, k.window.Format(time.RFC3339))
}

func compareTocKeys(a, b tocKey) int {
	return cmp.Or(strings.Compare(a.tenant, b.tenant), a.window.Compare(b.window))
}

// tocScopedBuilders holds the builders whose indexes go to the same ToC: the
// builder of the in-time lines and the builder of the late lines of one tenant
// and window. A builder is nil if the ToC has no lines of its kind.
//
// Both builders share the initial watermark: the ToC watermark that the first
// record of the ToC was checked against. The flush expects the ToC to hold it
// when it adds the indexes. Nil means the ToC holds no watermark for the
// partition.
type tocScopedBuilders struct {
	toc              tocKey
	initialWatermark *int64
	inTime, late     logsBuilder
}

// A class says whether a builder holds in-time lines or late lines.
type class int

const (
	classInTime class = iota
	classLate
	// numClasses is the number of classes. It is not a class.
	numClasses
)

// String returns the label value of the class in the metrics.
func (c class) String() string {
	switch c {
	case classInTime:
		return "in_time"
	case classLate:
		return "late"
	default:
		return fmt.Sprintf("class(%d)", int(c))
	}
}

// classedBuilder lets a flush loop over the builders of a ToC and still know
// the class of each one.
type classedBuilder struct {
	logsBuilder
	cls class
}

// all returns the builders that exist, in-time first. It allocates, so the
// append path does not call it.
func (t *tocScopedBuilders) all() []classedBuilder {
	var result []classedBuilder
	if t.inTime != nil {
		result = append(result, classedBuilder{logsBuilder: t.inTime, cls: classInTime})
	}
	if t.late != nil {
		result = append(result, classedBuilder{logsBuilder: t.late, cls: classLate})
	}
	return result
}

func (t *tocScopedBuilders) estimatedCompressedSize() int {
	size := 0
	if t.inTime != nil {
		size += t.inTime.GetEstimatedCompressedSize()
	}
	if t.late != nil {
		size += t.late.GetEstimatedCompressedSize()
	}
	return size
}

// MultiObjectBuilderLimits are the limits of a [MultiObjectBuilder]. Each limit
// applies to the sum over all builders of the group.
//
// The group is full when a sum is greater than its limit. A zero limit makes
// the group full as soon as its sum is greater than zero.
type MultiObjectBuilderLimits struct {
	// CompressedSize limits the estimated compressed size in bytes. It sets the
	// approximate size of the objects.
	CompressedSize uint64
	// Records limits the number of records that the builders have not encoded.
	// A record that is small in bytes can still take more heap than its bytes,
	// so the size limit alone does not protect the process from out-of-memory
	// kills.
	Records uint64
	// Streams limits the number of streams that the builders hold. The builders
	// keep all streams until they flush, so a burst of new label sets can take
	// more heap than the size estimate counts.
	Streams uint64
}

// NewMultiObjectBuilder creates a builder group. It keeps the builders of each
// ToC (tenant and window). The group drops the records that the ToC watermarks
// already cover.
//
// The group puts a line in a separate builder if its record reached Kafka more
// than the late threshold of the tenant after the line timestamp. It drops a
// line older than the retention period of the tenant plus expiredLineBuffer,
// unless the period is 0 or less. It reads the late threshold for each
// record. It computes the retention cutoff once for each tenant between two
// calls to Reset, so the cutoff does not move in the middle of an object.
func NewMultiObjectBuilder(builderFactory builderFactory, limits MultiObjectBuilderLimits, watermarks *watermarkCache, overrides TenantOverrides) *MultiObjectBuilder {
	return &MultiObjectBuilder{
		watermarks:     watermarks,
		buildersByToc:  make(map[tocKey]*tocScopedBuilders),
		cutoffByTenant: make(map[string]time.Time),
		builderFactory: builderFactory,
		limits:         limits,
		overrides:      overrides,
		now:            time.Now,
	}
}

var _ multiBuilder = (*MultiObjectBuilder)(nil)

// AppendResult counts what Append did with a record.
type AppendResult struct {
	// Appended is the number of builders that received lines.
	Appended int
	// Dropped is the number of ToCs whose watermark already covers the offset of
	// the record. A ToC counts once, whatever its number of builders.
	Dropped int
	// Expired is the number of lines that Append dropped because they are
	// older than the retention period of the tenant plus expiredLineBuffer.
	Expired int
}

// splitStreams holds the in-time and the late lines of a stream.
type splitStreams struct {
	inTime, late logproto.Stream
}

// Append appends the lines of stream to the builders of their ToCs.
//
// If an error follows a successful append of the same record, the lines that
// were appended stay in their builders.
//
// If the error does not wrap errUnrecoverable, the caller skips the record and
// treats it as processed. The next flush then raises the ToC watermark over the
// lines that were appended, and a restart does not append them again.
//
// If the error wraps errUnrecoverable, the caller must stop and read the record
// again. The record is not complete in the builders, so the caller must not
// raise the offset over it.
func (m *MultiObjectBuilder) Append(ctx context.Context, tenant string, stream logproto.Stream, recTime time.Time, offset int64) (AppendResult, error) {
	var res AppendResult

	// A record can hold entries for several time windows. Split it into one
	// stream for each window. Each window has an in-time stream and a late
	// stream, if it has lines of that kind.
	//
	// A line is late if recTime is more than the late threshold after the line
	// timestamp. Every other line is in-time. A record without a timestamp has
	// the zero time, so none of its lines is late. Use recTime, not the wall
	// clock. The split then does not depend on how far the builder lags behind
	// Kafka.
	threshold := m.overrides.DataObjLateLogsThreshold(tenant)

	cutoff := m.retentionCutoff(tenant)
	streamsByToc := make(map[tocKey]splitStreams, 1)
	for _, e := range stream.Entries {
		if !cutoff.IsZero() && e.Timestamp.Before(cutoff) {
			res.Expired++
			continue
		}
		toc := tocKey{tenant: tenant, window: e.Timestamp.UTC().Truncate(metastore.MetastoreWindowSize)}
		streams, ok := streamsByToc[toc]
		if !ok {
			streams = splitStreams{inTime: logproto.Stream{Labels: stream.Labels}, late: logproto.Stream{Labels: stream.Labels}}
		}
		if threshold > 0 && recTime.Sub(e.Timestamp) > threshold {
			streams.late.Entries = append(streams.late.Entries, e)
		} else {
			streams.inTime.Entries = append(streams.inTime.Entries, e)
		}
		streamsByToc[toc] = streams
	}

	for toc, streams := range streamsByToc {
		sb, exists := m.buildersByToc[toc]
		if !exists {
			initialWatermark, err := m.watermarks.get(ctx, toc)
			if err != nil {
				return res, fmt.Errorf("%w: %w", errUnrecoverable, err)
			}
			sb = &tocScopedBuilders{toc: toc, initialWatermark: initialWatermark}
		}
		// The ToC watermark covers the whole window, so a record is dropped or kept
		// as a whole, whether its lines are late or in-time.
		if sb.initialWatermark != nil && offset <= *sb.initialWatermark {
			res.Dropped++
			continue
		}

		// The order of the appends does not change the result. The in-time builder goes first to make a failure
		// reproducible and easier to debug.
		inTimeAppended, err := m.appendTo(&sb.inTime, "in-time", toc, streams.inTime, recTime, offset)
		lateAppended := false
		if err == nil {
			lateAppended, err = m.appendTo(&sb.late, "late", toc, streams.late, recTime, offset)
		}
		// Only store a new group if an append succeeded to avoid empty groups on Append errors.
		if (inTimeAppended || lateAppended) && !exists {
			m.buildersByToc[toc] = sb
		}
		if inTimeAppended {
			res.Appended++
		}
		if lateAppended {
			res.Appended++
		}
		if err != nil {
			return res, err
		}
	}

	return res, nil
}

// retentionCutoff returns the time before which Append drops the lines of
// tenant, until the next Reset. It returns the zero time if the tenant has no
// retention.
//
// The cutoff is the wall clock time minus the retention period of the tenant
// and expiredLineBuffer. Unlike the late split, it uses the wall clock. The
// two calls to Add stop a period near the maximum duration from overflowing
// into a future cutoff.
func (m *MultiObjectBuilder) retentionCutoff(tenant string) time.Time {
	cutoff, ok := m.cutoffByTenant[tenant]
	if !ok {
		if period := m.overrides.RetentionPeriod(tenant); period > 0 {
			cutoff = m.now().Add(-period).Add(-expiredLineBuffer)
		}
		m.cutoffByTenant[tenant] = cutoff
	}
	return cutoff
}

func (m *MultiObjectBuilder) appendTo(builder *logsBuilder, kind string, toc tocKey, stream logproto.Stream, recTime time.Time, offset int64) (bool, error) {
	if len(stream.Entries) == 0 {
		return false, nil
	}
	b := *builder
	if b == nil {
		var err error
		if b, err = m.builderFactory.NewBuilder(toc.tenant); err != nil {
			return false, fmt.Errorf("error creating %s logsobj builder for %s, offset %d: %w", kind, toc, offset, err)
		}
	}
	recordsBefore, streamsBefore := b.BufferedRecords(), b.BufferedStreams()
	err := b.Append(stream, recTime)
	// A failed append can add records before it fails, so the group counts the
	// difference before it checks the error. The record difference is negative
	// when the append encodes a section.
	m.bufferedRecords += b.BufferedRecords() - recordsBefore
	m.bufferedStreams += b.BufferedStreams() - streamsBefore
	if err != nil {
		return false, fmt.Errorf("append to %s builder for %s, offset %d: %w", kind, toc, offset, err)
	}
	*builder = b
	return true, nil
}

// IsFull reports whether the combined estimated compressed size, the combined
// number of buffered records or the combined number of streams of all builders
// exceeds its limit.
//
// IsFull compares the sums, not the state of each builder. A partition with
// records for many tenants and windows then holds about one limit in total, not
// one limit for each builder.
func (m *MultiObjectBuilder) IsFull() bool {
	return uint64(m.GetEstimatedCompressedSize()) > m.limits.CompressedSize ||
		uint64(m.bufferedRecords) > m.limits.Records ||
		uint64(m.bufferedStreams) > m.limits.Streams
}

// IsEmpty reports whether no builder holds a record. A builder enters the map
// only after an append succeeded, so the check does not sum the sizes.
func (m *MultiObjectBuilder) IsEmpty() bool {
	return len(m.buildersByToc) == 0
}

// GetEstimatedCompressedSize returns the sum of the estimated compressed sizes
// of all builders.
func (m *MultiObjectBuilder) GetEstimatedCompressedSize() int {
	size := 0
	for _, t := range m.buildersByToc {
		size += t.estimatedCompressedSize()
	}
	return size
}

// BufferedRecords returns the sum of the records that the builders have not
// encoded. It is 0 after Reset.
func (m *MultiObjectBuilder) BufferedRecords() int {
	return m.bufferedRecords
}

// BufferedStreams returns the sum of the streams that the builders hold. It is
// 0 after Reset.
func (m *MultiObjectBuilder) BufferedStreams() int {
	return m.bufferedStreams
}

// Reset drops the builders after their flush was handed off. The next record
// of each tenant computes its retention cutoff again.
//
// The flush raises the ToC watermark of each ToC to flushOffset (inclusive).
// Reset stores flushOffset in the watermark cache, so the next record of a ToC
// does not read the ToC from the bucket again. This assumes that only one
// process handles the partition.
//
// If a flush fails, the processor stops and its restart discards the cache. If
// another process changes a watermark, the next flush of that ToC fails,
// because the ToC no longer holds the expected watermark. The builder then
// restarts and reads the watermarks again.
func (m *MultiObjectBuilder) Reset(flushOffset int64) {
	for toc := range m.buildersByToc {
		m.watermarks.set(toc, flushOffset)
	}
	clear(m.buildersByToc)
	clear(m.cutoffByTenant)
	m.bufferedRecords = 0
	m.bufferedStreams = 0
}

// getBuilders returns the builders of all ToCs, sorted by tenant and then by
// ascending window start time.
//
// The order does not depend on Go's map iteration, so the same builders always
// come back in the same order. This makes tests and operational reasoning
// simpler.
func (m *MultiObjectBuilder) getBuilders() []*tocScopedBuilders {
	tocs := slices.SortedFunc(maps.Keys(m.buildersByToc), compareTocKeys)

	result := make([]*tocScopedBuilders, 0, len(tocs))
	for _, toc := range tocs {
		result = append(result, m.buildersByToc[toc])
	}
	return result
}
