# Buffer pools of data object reads

This document describes how data object reads get their buffer pool, and why a query or a compaction
task owns its pool. Data objects are experimental.

## Purpose

`rangeio.RangesReader` reads many ranges of an object in parallel, and each range needs a buffer. A
`rangeio.BufferPool` keeps the idle buffers, so the next read reuses them and does not allocate again.

The pool has a limit on the total size of its idle buffers. The limit is
`-dataobj.rangeio-buffer-pool-max-idle-bytes` (default 64 MiB, `0` disables pooling).

## One pool for each query and each task

A query or a compaction task builds a new pool when it starts. The pool has no `Close` method. When the
query or the task ends, nothing references the pool, and the garbage collector frees it with its idle
buffers.

| Reader | Pools | Built by |
|---|---|---|
| Querier `SelectSamples` | One for each call. A call reads one log streams selector of one tenant. | `DataObjStore.SelectSamples` |
| Compaction worker | One for each task. | `thread.runJob` |
| Compaction planner | One for each planning window, and one for each read of a job. | `pairPlanner.planWindow`, `pairMerge.mergeIndexes` and `logSectionSizes` |
| Compaction task builders | The pool of the task. The builders of a task share it. | `Context.builderOptions` |
| Log and index builders of the builder service | One for each object that a builder flushes. | `dataobj.Builder.Flush` |
| Metastore | One for the whole life of the process. It reads index objects for many queries. | `initDataObjMetastore` in `modules.go` |

The planner builds a pool for each read of a job, and not for the whole job, because a job idles while
its tasks run.

A `dataobj.Builder` lives as long as its process, and it flushes many objects. So `Flush` builds a new
config for each object with the function of `dataobj.WithRangeIOConfig`. The pool lives as long as the
object that `Flush` returns. The reads of that object use it, for example the sort of `FlushAndSort`.
The ToC writer builds small ToC objects, and they read with no pool.

Every `NewRangeIOConfig` call returns a config with a new pool. The config has the limit from
`-dataobj.rangeio-buffer-pool-max-idle-bytes`.

## Why the pool is short-lived

- **No garbage collector hook.** A `sync.Pool` drops its buffers at a garbage collection. A
  `BufferPool` does not. It keeps its idle buffers, up to the limit, for as long as it is reachable.
- **The lifetime bounds the idle memory.** A pool that lives for the process would hold its idle buffers
  for the process. A pool that lives for one query holds them for that query.
- **One query reuses its own buffers.** A query makes many reads, many of them in parallel. A pool
  that serves only this query gets enough reuse, so it needs no shared pool.

The limit applies to each pool. The idle memory of a process in the worst case is the number of running
pools times the limit.

## How the pool reaches the read

The owner passes a `*rangeio.RangesReader` down to the object that it opens, with the option
`dataobj.WithRangesReader`. No context carries it.

```
SelectSamples ─ NewRangeIOConfig ─ RangesReader ─ OpenObjects ─┐
                                                               ├─ dataobj.FromBucket(WithRangesReader) ─ ReadRanges
runJob ─ NewRangeIOConfig ─ RangesReader ─ executor ───────────┘
```

- `dataobj.FromBucket` and `dataobj.FromReaderAt` take the `RangesReader` as the option
  `dataobj.WithRangesReader`. Without the option, the object reads with `rangeio.DefaultRangesReader()`,
  which has no pool. A nil `RangesReader` is not valid.
- The object and its sections use the same `RangesReader` for every read. `SectionReader.RangesReader`
  returns it.
- `executor.Config.RangesReader`, `worker.Config.NewRangeIOConfig`, `compactor.WorkerParams.NewRangeIOConfig`,
  `compactor.PlannerParams.NewRangeIOConfig`, `logsobj.NewBuilderFactory` and `index.NewSimpleIndexer`
  require the function or the reader.

The owners of a unit of work require the config or the function that builds it. A caller that forgets
it fails to compile or gets an error. The reader of one object is an implementation detail of the
owner, so `WithRangesReader` is an option and has a default without a pool.

## Rules for new code

- Build the config once for each query or task. Do not build it for each `ReadRanges` call, and do not
  build it at startup. The metastore is the only exception.
- Give a builder the function with `dataobj.WithRangeIOConfig`, not a config. A builder flushes many
  objects, and each one needs its own pool.
- Do not keep a `RangesReader` in an object that outlives the query or the task.
- Do not pass `dataobj.WithRangesReader` when the reads are small or the data is in memory, for example
  the table of contents of the metastore, tools and tests. The object then reads with no pool.
