package ingester

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/tenant"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"golang.org/x/time/rate"

	"github.com/grafana/loki/v3/pkg/chunkenc"
	"github.com/grafana/loki/v3/pkg/logql/syntax"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/config"
	"github.com/grafana/loki/v3/pkg/util"
	"github.com/grafana/loki/v3/pkg/util/constants"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

const (
	// Backoff for retrying 'immediate' flushes. Only counts for queue
	// position, not wallclock time.
	flushBackoff = 1 * time.Second

	// Lower bound on flushes per check period for rate-limiter
	minFlushes = 100

	nameLabel = "__name__"
	logsValue = "logs"

	flushReasonIdle     = "idle"
	flushReasonMaxAge   = "max_age"
	flushReasonForced   = "forced"
	flushReasonNotOwned = "not_owned"
	flushReasonFull     = "full"
	flushReasonSynced   = "synced"
)

// I don't know if this needs to be private but I only needed it in this package.
type flushReasonCounter struct {
	flushReasonIdle     int
	flushReasonMaxAge   int
	flushReasonForced   int
	flushReasonNotOwned int
	flushReasonFull     int
	flushReasonSynced   int
}

func (f *flushReasonCounter) Log() []interface{} {
	// return counters only if they are non zero
	var log []interface{}
	if f.flushReasonIdle > 0 {
		log = append(log, "idle", f.flushReasonIdle)
	}
	if f.flushReasonMaxAge > 0 {
		log = append(log, "max_age", f.flushReasonMaxAge)
	}
	if f.flushReasonForced > 0 {
		log = append(log, "forced", f.flushReasonForced)
	}
	if f.flushReasonNotOwned > 0 {
		log = append(log, "not_owned", f.flushReasonNotOwned)
	}
	if f.flushReasonFull > 0 {
		log = append(log, "full", f.flushReasonFull)
	}
	if f.flushReasonSynced > 0 {
		log = append(log, "synced", f.flushReasonSynced)
	}
	return log
}

func (f *flushReasonCounter) IncrementForReason(reason string) error {
	switch reason {
	case flushReasonIdle:
		f.flushReasonIdle++
	case flushReasonMaxAge:
		f.flushReasonMaxAge++
	case flushReasonForced:
		f.flushReasonForced++
	case flushReasonNotOwned:
		f.flushReasonNotOwned++
	case flushReasonFull:
		f.flushReasonFull++
	case flushReasonSynced:
		f.flushReasonSynced++
	default:
		return fmt.Errorf("unknown reason: %s", reason)
	}
	return nil
}

// Note: this is called both during the WAL replay (zero or more times)
// and then after replay as well.
func (i *Ingester) InitFlushQueues() {
	i.flushQueuesDone.Add(i.cfg.ConcurrentFlushes)
	for j := 0; j < i.cfg.ConcurrentFlushes; j++ {
		i.flushQueues[j] = util.NewPriorityQueue(i.metrics.flushQueueLength)
		go i.flushLoop(j)
	}
}

// Flush implements ring.FlushTransferer
// Flush triggers a flush of all the chunks and closes the flush queues.
// Called from the Lifecycler as part of the ingester shutdown.
func (i *Ingester) Flush() {
	i.flush(true)
}

// TransferOut implements ring.FlushTransferer
// Noop implementation because ingesters have a WAL now that does not require transferring chunks any more.
// We return ErrTransferDisabled to indicate that we don't support transfers, and therefore we may flush on shutdown if configured to do so.
func (i *Ingester) TransferOut(_ context.Context) error {
	return ring.ErrTransferDisabled
}

func (i *Ingester) flush(mayRemoveStreams bool) {
	i.sweepUsers(true, mayRemoveStreams)

	// Close the flush queues, to unblock waiting workers.
	for _, flushQueue := range i.flushQueues {
		flushQueue.Close()
	}

	i.flushQueuesDone.Wait()
	level.Debug(i.logger).Log("msg", "flush queues have drained")
}

// FlushHandler triggers a flush of all in memory chunks of all tenants. By
// default the flush is only enqueued and the request returns without waiting
// for it. The optional flush_index param is EXPERIMENTAL: if true, the request
// waits for the chunks to be flushed and then also forces the in-memory index to
// be shipped to object storage. A bare flush_index is true, an explicit value
// is parsed as a bool. Only one flush_index request runs at a time across
// FlushHandler and FlushTenantHandler; a concurrent one gets a 429.
func (i *Ingester) FlushHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	flushIndex, err := parseFlushIndex(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if flushIndex { // only 1 index flush allowed at a time
		if !i.tryLockIndexFlush(w) {
			return
		}
		defer i.indexFlushMtx.Unlock()
	}

	if err := i.flushStreams(ctx, "", nil, flushIndex); err != nil { // flushIndex implies synchronous
		level.Error(i.logger).Log("msg", "failed flushing streams", "err", err)
		http.Error(w, err.Error(), flushErrorStatus(err))
		return
	}

	if flushIndex {
		// Every chunk has been written by now, so the shipped index references them.
		if err := i.store.FlushIndexes(ctx); err != nil {
			level.Error(i.logger).Log("msg", "failed flushing index", "err", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// FlushTenantHandler is EXPERIMENTAL. It triggers a flush of the in-memory chunks
// for a single tenant, optionally restricted to the streams matching a LogQL
// stream selector. The params are:
//
//   - tenant: the tenant to flush. Required. The tenant is a param, not the
//     X-Scope-OrgID header, because the caller is an operator rather than the
//     tenant.
//   - matchers: a LogQL stream selector restricting the flush to the tenant's
//     matching streams. Absent means all of the tenant's in-memory streams.
//   - flush_index: after the chunks are flushed, also force the in-memory index
//     (the TSDB head) to be built and shipped to object storage so the flushed
//     chunks are immediately referenceable. The index is shared by all tenants
//     on the ingester, so this is not tenant-scoped. Absent means chunks only. A
//     bare "flush_index" is true; an explicit value is parsed as a bool. if
//     flush_index is true then the request blocks until the index is flushed.
//     Only one flush_index request runs at a time across FlushHandler and
//     FlushTenantHandler; a concurrent one gets a 429.
//
// The flush is async like the normal flush unless flush_index is true, in which case the request blocks until the index is flushed too.
func (i *Ingester) FlushTenantHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenantID, matchers, flushIndex, err := parseFlushTenantParams(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if flushIndex { // only 1 index flush allowed at a time
		if !i.tryLockIndexFlush(w) {
			return
		}
		defer i.indexFlushMtx.Unlock()
	}

	if err := i.flushStreams(ctx, tenantID, matchers, flushIndex); err != nil { // flushIndex implies synchronous
		level.Error(i.logger).Log("msg", "failed flushing tenant streams", "tenant", tenantID, "err", err)
		http.Error(w, err.Error(), flushErrorStatus(err))
		return
	}

	if flushIndex {
		// Every chunk has been written by now, so the shipped index references them.
		if err := i.store.FlushIndexes(ctx); err != nil {
			level.Error(i.logger).Log("msg", "failed flushing index", "tenant", tenantID, "err", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// flushErrorStatus maps an error from flushStreams to an HTTP status: 503 when
// the ingester isn't running or is shutting down, 500 otherwise.
func flushErrorStatus(err error) int {
	if errors.Is(err, errFlushNotRunning) || errors.Is(err, ErrReadOnly) {
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// tryLockIndexFlush takes indexFlushMtx for a flush_index request, or writes a
// 429 and returns false if another one holds it. only one flush_index request
// can run at a time across FlushHandler and FlushTenantHandler.
func (i *Ingester) tryLockIndexFlush(w http.ResponseWriter) bool {
	if !i.indexFlushMtx.TryLock() {
		http.Error(w, "an index flush is already in progress, retry later", http.StatusTooManyRequests)
		return false
	}
	return true
}

// parseFlushIndex parses the flush_index param. Absent is false, a bare
// flush_index is true, and an explicit value is parsed as a bool.
func parseFlushIndex(q url.Values) (bool, error) {
	flushIndex := q.Has("flush_index")
	if v := q.Get("flush_index"); v != "" {
		var err error
		flushIndex, err = strconv.ParseBool(v)
		if err != nil {
			return false, fmt.Errorf("invalid flush_index param: %w", err)
		}
	}
	return flushIndex, nil
}

// parseFlushTenantParams parses and validates the query params of
// FlushTenantHandler, returning the tenant, the stream matchers and whether to
// flush the index.
func parseFlushTenantParams(q url.Values) (tenantID string, matchers []*labels.Matcher, flushIndex bool, err error) {
	tenantID = q.Get("tenant")
	if tenantID == "" {
		return "", nil, false, errors.New("the tenant param is required")
	}

	if m := q.Get("matchers"); m != "" {
		matchers, err = syntax.ParseMatchers(m, true)
		if err != nil {
			return "", nil, false, fmt.Errorf("invalid matchers param: %w", err)
		}
	}

	flushIndex, err = parseFlushIndex(q)
	if err != nil {
		return "", nil, false, err
	}

	return tenantID, matchers, flushIndex, nil
}

type flushOp struct {
	from      model.Time
	userID    string
	fp        model.Fingerprint
	immediate bool
	// jobs is a mechanism to report back resuls from the flush loop.
	// flushJobs are created and added to flushOps by the handler endpoints when synchronous processing is required
	jobs []*flushJob
}

// finishJobs reports the result of the op to the jobs waiting on it.
func (o *flushOp) finishJobs(err error) {
	for _, j := range o.jobs {
		j.done(err)
	}
	o.jobs = nil
}

func (o *flushOp) Key() string {
	return fmt.Sprintf("%s-%s-%v", o.userID, o.fp, o.immediate)
}

func (o *flushOp) Priority() int64 {
	return -int64(o.from)
}

// sweepUsers periodically schedules series for flushing and garbage collects users with no streams
func (i *Ingester) sweepUsers(immediate, mayRemoveStreams bool) {
	instances := i.getInstances()

	for _, instance := range instances {
		i.sweepInstance(instance, immediate, mayRemoveStreams)
	}
	i.setFlushRate()
}

func (i *Ingester) sweepInstance(instance *instance, immediate, mayRemoveStreams bool) {
	_ = instance.streams.ForEach(func(s *stream) (bool, error) {
		i.sweepStream(instance, s, immediate)
		i.removeFlushedChunks(instance, s, mayRemoveStreams)
		return true, nil
	})
}

func (i *Ingester) sweepStream(instance *instance, stream *stream, immediate bool) {
	stream.chunkMtx.RLock()
	defer stream.chunkMtx.RUnlock()
	if len(stream.chunks) == 0 {
		return
	}

	// Streams with more than one chunk, or swept for an immediate flush, are
	// always enqueued, so only resolve the chunk idle period when it matters.
	if len(stream.chunks) == 1 && !immediate {
		shouldFlush, _ := i.shouldFlushChunk(stream.chunks[0], i.chunkIdlePeriod(instance.instanceID, stream))
		if !shouldFlush && !instance.ownedStreamsSvc.isStreamNotOwned(stream.fp) {
			return
		}
	}

	flushQueueIndex := i.flushQueueIndex(stream.fp)
	firstTime, _ := stream.chunks[0].chunk.Bounds()
	i.flushQueues[flushQueueIndex].Enqueue(&flushOp{
		from:      model.TimeFromUnixNano(firstTime.UnixNano()),
		userID:    instance.instanceID,
		fp:        stream.fp,
		immediate: immediate,
	})
}

// Compute a rate such to spread calls to the store over nearly all of the flush period,
// for example if we have 600 items in the queue and period 1 min we will send 10.5 per second.
// Note if the store can't keep up with this rate then it doesn't make any difference.
func (i *Ingester) setFlushRate() {
	totalQueueLength := 0
	for _, q := range i.flushQueues {
		totalQueueLength += q.Length()
	}
	const jitter = 1.05 // aim to finish a little bit before the end of the period
	flushesPerSecond := float64(totalQueueLength) / i.cfg.FlushCheckPeriod.Seconds() * jitter
	// Avoid going very slowly with tiny queues
	if flushesPerSecond*i.cfg.FlushCheckPeriod.Seconds() < minFlushes {
		flushesPerSecond = minFlushes / i.cfg.FlushCheckPeriod.Seconds()
	}
	level.Debug(util_log.Logger).Log("msg", "computed flush rate", "rate", flushesPerSecond)
	i.flushRateLimiter.SetLimit(rate.Limit(flushesPerSecond))
}

func (i *Ingester) flushLoop(j int) {
	l := log.With(i.logger, "loop", j)
	defer func() {
		level.Debug(l).Log("msg", "Ingester.flushLoop() exited")
		i.flushQueuesDone.Done()
	}()

	for {
		o := i.flushQueues[j].Dequeue()
		if o == nil {
			return
		}
		op := o.(*flushOp)

		if !op.immediate {
			_ = i.flushRateLimiter.Wait(context.Background())
		}

		m := util_log.WithUserID(op.userID, l)
		err := i.doFlushOp(m, op)
		if err != nil {
			level.Error(m).Log("msg", "failed to flush", "err", err)
		}

		// ops with jobs are part of sync flushes. they are being tracked. if they fail then we report the error and continue
		if len(op.jobs) > 0 {
			op.finishJobs(err)
			continue
		}

		// ops marked immediate are created by shutdown flushes. if they fail then we requeue them with a backoff to give the store time to recover
		if op.immediate && err != nil {
			op.from = op.from.Add(flushBackoff)
			i.flushQueues[j].Enqueue(op)
		}
	}
}

// doFlushOp flushes the chunks of a single stream, retrying with the configured
// FlushOpBackoff.
func (i *Ingester) doFlushOp(l log.Logger, op *flushOp) error {
	ctx, cancelFunc := context.WithCancel(context.Background())
	defer cancelFunc()

	b := backoff.New(ctx, i.cfg.FlushOpBackoff)
	for b.Ongoing() {
		err := i.flushUserSeries(ctx, op.userID, op.fp, op.immediate)
		if err == nil {
			break
		}
		level.Error(l).Log("msg", "failed to flush", "retries", b.NumRetries(), "err", err)
		b.Wait()
	}
	return b.Err()
}

func (i *Ingester) flushUserSeries(ctx context.Context, userID string, fp model.Fingerprint, immediate bool) error {
	instance, ok := i.getInstanceByID(userID)
	if !ok {
		return nil
	}

	chunks, labels, chunkMtx := i.collectChunksToFlush(instance, fp, immediate)
	if len(chunks) < 1 {
		return nil
	}

	totalCompressedSize := 0
	totalUncompressedSize := 0
	frc := flushReasonCounter{}
	for _, c := range chunks {
		totalCompressedSize += c.chunk.CompressedSize()
		totalUncompressedSize += c.chunk.UncompressedSize()
		err := frc.IncrementForReason(c.reason)
		if err != nil {
			level.Error(i.logger).Log("msg", "error incrementing flush reason", "err", err)
		}
	}

	lbs := labels.String()
	logValues := make([]interface{}, 0, 35)
	logValues = append(logValues,
		"msg", "flushing stream",
		"user", userID,
		"fp", fp,
		"immediate", immediate,
		"num_chunks", len(chunks),
		"total_comp", humanize.Bytes(uint64(totalCompressedSize)),
		"avg_comp", humanize.Bytes(uint64(totalCompressedSize/len(chunks))),
		"total_uncomp", humanize.Bytes(uint64(totalUncompressedSize)),
		"avg_uncomp", humanize.Bytes(uint64(totalUncompressedSize/len(chunks))))
	logValues = append(logValues, frc.Log()...)
	logValues = append(logValues, "labels", lbs)
	level.Info(i.logger).Log(logValues...)

	ctx = user.InjectOrgID(ctx, userID)
	err := i.flushChunks(ctx, fp, labels, chunks, chunkMtx)
	if err != nil {
		return fmt.Errorf("failed to flush chunks: %w, num_chunks: %d, labels: %s", err, len(chunks), lbs)
	}

	return nil
}

func (i *Ingester) collectChunksToFlush(instance *instance, fp model.Fingerprint, immediate bool) ([]*chunkDesc, labels.Labels, *sync.RWMutex) {
	var stream *stream
	var ok bool
	stream, ok = instance.streams.LoadByFP(fp)

	if !ok {
		return nil, labels.EmptyLabels(), nil
	}

	stream.chunkMtx.Lock()
	defer stream.chunkMtx.Unlock()
	notOwnedStream := instance.ownedStreamsSvc.isStreamNotOwned(fp)
	maxIdle := i.chunkIdlePeriod(instance.instanceID, stream)

	var result []*chunkDesc
	for j := range stream.chunks {
		shouldFlush, reason := i.shouldFlushChunk(stream.chunks[j], maxIdle)
		if !shouldFlush && notOwnedStream {
			shouldFlush, reason = true, flushReasonNotOwned
		}
		if immediate || shouldFlush {
			// Ensure no more writes happen to this chunk.
			if !stream.chunks[j].closed {
				stream.chunks[j].closed = true
			}
			// Flush this chunk if it hasn't already been successfully flushed.
			if stream.chunks[j].flushed.IsZero() {
				if immediate {
					reason = flushReasonForced
				}
				stream.chunks[j].reason = reason

				result = append(result, stream.chunks[j])
			}
		}
	}
	return result, stream.labels, &stream.chunkMtx
}

// chunkIdlePeriod returns how long the chunks of the stream may go without
// appends before being flushed: the chunk_idle_period of the stream's policy,
// or -ingester.chunks-idle-period if the policy does not override it.
func (i *Ingester) chunkIdlePeriod(tenant string, s *stream) time.Duration {
	if s.policy == "" {
		return i.cfg.MaxChunkIdle
	}
	if idle, ok := i.limiter.limits.PolicyChunkIdlePeriod(tenant, s.policy); ok {
		return idle
	}
	return i.cfg.MaxChunkIdle
}

func (i *Ingester) shouldFlushChunk(chunk *chunkDesc, maxIdle time.Duration) (bool, string) {
	// Append should close the chunk when the a new one is added.
	if chunk.closed {
		if chunk.synced {
			return true, flushReasonSynced
		}
		return true, flushReasonFull
	}

	if time.Since(chunk.lastUpdated) > maxIdle {
		return true, flushReasonIdle
	}

	if from, to := chunk.chunk.Bounds(); to.Sub(from) > i.cfg.MaxChunkAge {
		return true, flushReasonMaxAge
	}

	return false, ""
}

func (i *Ingester) removeFlushedChunks(instance *instance, stream *stream, mayRemoveStream bool) {
	now := time.Now()

	stream.chunkMtx.Lock()
	defer stream.chunkMtx.Unlock()
	prevNumChunks := len(stream.chunks)
	var subtracted int
	for len(stream.chunks) > 0 {
		if stream.chunks[0].flushed.IsZero() || now.Sub(stream.chunks[0].flushed) < i.cfg.RetainPeriod {
			break
		}

		subtracted += stream.chunks[0].chunk.UncompressedSize()
		stream.chunks[0].chunk = nil // erase reference so the chunk can be garbage-collected
		stream.chunks = stream.chunks[1:]
	}
	i.metrics.memoryChunks.Sub(float64(prevNumChunks - len(stream.chunks)))

	// Signal how much data has been flushed to lessen any WAL replay pressure.
	i.replayController.Sub(int64(subtracted))

	if mayRemoveStream && len(stream.chunks) == 0 {
		// Unlock first, then lock inside streams' lock to prevent deadlock
		stream.chunkMtx.Unlock()
		// Only lock streamsMap when it's needed to remove a stream
		instance.streams.WithLock(func() {
			stream.chunkMtx.Lock()
			// Double check length
			if len(stream.chunks) == 0 {
				instance.removeStream(stream)
			}
		})
	}
}

// flushChunks gives primary writes one bounded pass before any experimental
// shadow work. Shadow writes get a fresh pass budget, still bounded by the caller
// context. Completed primary writes are retained across shadow retries; a mirrored
// chunk is marked flushed only after both object/index writes succeed.
func (i *Ingester) flushChunks(ctx context.Context, fp model.Fingerprint, labelPairs labels.Labels, cs []*chunkDesc, chunkMtx sync.Locker) error {
	primaryCtx, cancelPrimary := context.WithTimeout(ctx, i.cfg.FlushOpTimeout)
	defer cancelPrimary()
	userID, err := tenant.TenantID(ctx)
	if err != nil {
		return err
	}

	// Historical index stores still require the metric-name label.
	labelsBuilder := labels.NewBuilder(labelPairs)
	labelsBuilder.Set(nameLabel, logsValue)
	metric := labelsBuilder.Labels()
	sizePerTenant := i.metrics.chunkSizePerTenant.WithLabelValues(userID)
	countPerTenant := i.metrics.chunksPerTenant.WithLabelValues(userID)
	shadowEnabled := i.cfg.shadowV5EnabledFor(userID)
	finish := func(ch *chunk.Chunk, c *chunkDesc) {
		chunkMtx.Lock()
		reason := c.reason
		chunkMtx.Unlock()
		i.reportFlushedChunkStatistics(ch, c, sizePerTenant, countPerTenant, reason)
		i.markChunkAsFlushed(c, chunkMtx)
	}

	hasShadows := false
	for _, c := range cs {
		chunkMtx.Lock()
		flushed, primaryFlushed := !c.flushed.IsZero(), c.primaryFlushed
		chunkMtx.Unlock()
		if flushed {
			continue
		}
		if err := primaryCtx.Err(); err != nil {
			return err
		}
		if err := i.closeChunk(c, chunkMtx); err != nil {
			return fmt.Errorf("chunk close for flushing: %w", err)
		}
		mirror := shadowEnabled && c.chunk.Format() == chunkenc.ChunkFormatV4 && c.chunk.Size() > 0
		if mirror {
			hasShadows = true
			if primaryFlushed {
				continue
			}
		}
		ch, err := i.encodeFlushChunk(primaryCtx, userID, fp, metric, c, chunkMtx)
		if err != nil {
			return err
		}
		if err := i.flushChunk(primaryCtx, &ch); err != nil {
			return err
		}
		if mirror {
			chunkMtx.Lock()
			c.primaryFlushed = true
			i.metrics.shadowV5PendingChunks.Inc()
			chunkMtx.Unlock()
			continue
		}
		if shadowEnabled {
			status := "skipped_non_v4"
			if c.chunk.Format() == chunkenc.ChunkFormatV4 {
				status = "skipped_empty"
			}
			i.metrics.shadowV5Flushes.WithLabelValues(status).Inc()
		}
		finish(&ch, c)
	}
	cancelPrimary()
	if !hasShadows {
		return nil
	}

	// Do not retain a batch of encoded source objects. Recreate one envelope at
	// a time from the already-closed compressed frames. The existing two-slot
	// limiter still bounds converted v5 copies through their storage writes.
	shadowCtx, cancelShadow := context.WithTimeout(ctx, i.cfg.FlushOpTimeout)
	defer cancelShadow()
	for _, c := range cs {
		chunkMtx.Lock()
		pending := c.primaryFlushed && c.flushed.IsZero()
		chunkMtx.Unlock()
		if !pending {
			continue
		}
		ch, err := i.flushPendingShadowV5(shadowCtx, userID, fp, metric, c, chunkMtx)
		if err != nil {
			return err
		}
		i.metrics.shadowV5PendingChunks.Dec()
		finish(&ch, c)
	}
	return nil
}

// encodeFlushChunk assembles a storage envelope from a closed chunk. Encoding
// updates block offsets, so it must hold the same lock as ingestion/query reads.
func (i *Ingester) encodeFlushChunk(ctx context.Context, userID string, fp model.Fingerprint, metric labels.Labels, c *chunkDesc, chunkMtx sync.Locker) (chunk.Chunk, error) {
	chunkMtx.Lock()
	defer chunkMtx.Unlock()
	firstTime, lastTime := util.RoundToMilliseconds(c.chunk.Bounds())
	ch := chunk.NewChunk(userID, fp, metric,
		chunkenc.NewFacade(c.chunk, i.cfg.BlockSize, i.cfg.TargetChunkSize),
		firstTime, lastTime, i.chunkIngestedAt(metric, firstTime, c.ingestedAt))
	if err := i.encodeChunk(ctx, &ch, c); err != nil {
		return chunk.Chunk{}, err
	}
	return ch, nil
}

// markChunkAsFlushed mark a chunk to make sure it won't be flushed if this operation fails.
func (i *Ingester) markChunkAsFlushed(desc *chunkDesc, chunkMtx sync.Locker) {
	chunkMtx.Lock()
	defer chunkMtx.Unlock()
	desc.flushed = time.Now()
}

// validRecordTimestamp reports whether ts can be used as the timestamp of an ingested Kafka record.
// Records without one come with a zero time or Kafka's NoTimestamp (-1).
func validRecordTimestamp(ts time.Time) bool {
	return ts.UnixMilli() > 0
}

func (i *Ingester) chunkIngestedAt(metric labels.Labels, from model.Time, recordTime time.Time) model.Time {
	if metric.Get(constants.BackfillLabel) != "true" {
		return 0
	}

	// Only set for chunks that fall within >= v14
	schemaCfg := config.SchemaConfig{Configs: i.periodicConfigs}
	if !schemaCfg.SupportsIngestedAtForTime(from) {
		return 0
	}

	if !validRecordTimestamp(recordTime) {
		return 0
	}

	// Replicas of a partition consume the same records in the same order, so the record timestamp is the same on
	// all of them and chunks will be able to deduplicate.
	return model.Time(recordTime.UnixMilli())
}

// closeChunk closes the given chunk while locking it to ensure that new blocks are cut before flushing.
//
// If the chunk isn't closed, data in the head block isn't included.
func (i *Ingester) closeChunk(desc *chunkDesc, chunkMtx sync.Locker) error {
	chunkMtx.Lock()
	defer chunkMtx.Unlock()

	return desc.chunk.Close()
}

// encodeChunk encodes a chunk.Chunk based on the given chunkDesc.
//
// If the encoding is unsuccessful the flush operation is reinserted in the queue which will cause
// the encoding for a given chunk to be evaluated again.
func (i *Ingester) encodeChunk(ctx context.Context, ch *chunk.Chunk, desc *chunkDesc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	start := time.Now()
	chunkBytesSize := desc.chunk.BytesSize() + 4*1024 // size + 4kB should be enough room for cortex header
	if err := ch.EncodeTo(bytes.NewBuffer(make([]byte, 0, chunkBytesSize)), i.logger); err != nil {
		if !errors.Is(err, chunk.ErrChunkDecode) {
			return fmt.Errorf("chunk encoding: %w", err)
		}

		i.metrics.chunkDecodeFailures.WithLabelValues(ch.UserID).Inc()
	}
	i.metrics.chunkEncodeTime.Observe(time.Since(start).Seconds())
	i.metrics.chunksEncoded.WithLabelValues(ch.UserID).Inc()
	return nil
}

// flushChunk flushes the given chunk to the store.
//
// If the flush is successful, metrics for this flush are to be reported.
// If the flush isn't successful, the operation for this userID is requeued allowing this and all other unflushed
// chunk to have another opportunity to be flushed.
func (i *Ingester) flushChunk(ctx context.Context, ch *chunk.Chunk) error {
	i.metrics.chunksFlushRequestsTotal.Inc()
	if err := i.store.Put(ctx, []chunk.Chunk{*ch}); err != nil {
		i.metrics.chunksFlushFailures.Inc()
		return fmt.Errorf("store put chunk: %w", err)
	}
	i.metrics.flushedChunksStats.Inc(1)
	return nil
}

// reportFlushedChunkStatistics calculate overall statistics of flushed chunks without compromising the flush process.
func (i *Ingester) reportFlushedChunkStatistics(ch *chunk.Chunk, desc *chunkDesc, sizePerTenant prometheus.Counter, countPerTenant prometheus.Counter, reason string) {
	byt, err := ch.Encoded()
	if err != nil {
		level.Error(i.logger).Log("msg", "failed to encode flushed wire chunk", "err", err)
		return
	}

	i.metrics.chunksFlushedPerReason.WithLabelValues(reason).Add(1)

	compressedSize := float64(len(byt))
	uncompressedSize, ok := chunkenc.UncompressedSize(ch.Data)

	if ok && compressedSize > 0 {
		i.metrics.chunkCompressionRatio.Observe(float64(uncompressedSize) / compressedSize)
	}
	if ok {
		// Rounded to whole KB per chunk, the size the chunk's index entry records and the only one the
		// compactor sees, so this can be compared with the compactor's dedupe counters.
		i.metrics.indexedChunkBytes.Add(math.Round(float64(uncompressedSize)/1024) * 1024)
	}

	utilization := ch.Data.Utilization()
	i.metrics.chunkUtilization.Observe(utilization)
	numEntries := desc.chunk.Size()
	i.metrics.chunkEntries.Observe(float64(numEntries))
	i.metrics.chunkSize.Observe(compressedSize)
	sizePerTenant.Add(compressedSize)
	countPerTenant.Inc()

	boundsFrom, boundsTo := desc.chunk.Bounds()
	i.metrics.chunkAge.Observe(time.Since(boundsFrom).Seconds())
	i.metrics.chunkLifespan.Observe(boundsTo.Sub(boundsFrom).Hours())

	i.metrics.flushedChunksBytesStats.Record(compressedSize)
	i.metrics.flushedChunksLinesStats.Record(float64(numEntries))
	i.metrics.flushedChunksUtilizationStats.Record(utilization)
	i.metrics.flushedChunksAgeStats.Record(time.Since(boundsFrom).Seconds())
	i.metrics.flushedChunksLifespanStats.Record(boundsTo.Sub(boundsFrom).Seconds())
}
