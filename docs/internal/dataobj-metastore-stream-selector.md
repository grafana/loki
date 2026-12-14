# Stream selector

The dataobj metastore finds the logs sections that hold the streams of a query.
It does this by reading the postings of the index objects, not the logs themselves.
This document defines the terms that the metastore code and its comments use for the stream
selector of a query.
It also describes how the metastore evaluates it.

## Terms

A **stream selector** is the list of label matchers of a query, such as `{app="loki", env!="dev"}`.
In Go it is a `[]*labels.Matcher`, and the type that evaluates it is `streamSelector`.

A **selector** is one label matcher of a stream selector.
A selector is a filter, a matcher, or a match-all selector.

A **filter** is a selector that matches the empty value, except a match-all selector.
`env!="dev"`, `env!~"dev|prod"`, `env=""` and `env=~"a|"` are filters.
A filter also matches the streams that lack its label, because a missing label reads as the empty
value.
`env!="dev"` keeps a stream with `env="prod"`, and also a stream that has no `env` label.
LogQL splits a stream selector the same way and calls the filters "filters".

A **matcher** is a selector that does not match the empty value.
`app="loki"`, `app=~"lo.*"`, `app=~".+"` and `app!=""` are matchers.
A matcher selects the streams that have its label with a matching value.
A matcher never matches a stream that lacks its label.

A **match-all selector** is a regular expression selector that matches every value, such as
`team=~".*"`, `team=~"(.*)"` or `team=~"a|.*"`.
It matches the empty value, so it keeps a stream that lacks the label.
It is neither a filter nor a matcher, because it cannot narrow the result.
The metastore ignores it, as LogQL does.

The metastore and the LogQL split use the same rule to find a match-all selector.
The rule never accepts a selector that narrows the result.
The rule can miss a match-all selector.
The metastore handles a missed selector as a filter, so every stream passes it and the matching streams do not change.
The metastore can read every label row that has the label name of the missed selector.
The time ranges of those rows can keep a logs section that the time window would drop.

A filter is not a LogQL **label filter**.
A label filter is a stage of the log pipeline, such as `| level="error"`.
The metastore calls the label filters that a query pushes down **predicates**.

An **equality predicate** tests a label for one value, such as `trace_id="abc"`.
The metastore uses the equality predicates to drop logs sections whose bloom filter cannot hold the
value.
An equality predicate with an empty value, such as `trace_id=""`, matches the lines that lack the
label, and no bloom filter holds those lines.
So the metastore ignores it.

The postings that the metastore reads have these terms:

- A **postings section** is a section of an index object. It holds postings rows.
- A **label row** is a postings row of kind label. It maps a label name, a label value and a logs
  section to the streams of that section that have the label with that value.
  It stores the streams as a bitmap of stream IDs, and the time range of their records.
- A **logs section** is a section of a data object. A label row says which of its streams match.

Two terms name a span of time:

- The **time window** is the start and the end of a query.
- The **time range** of a label row, or of a row group, is the earliest and the latest timestamp of
  the records that it covers.

A **row group** is the union of the label rows of one selector in one logs section.
The scan builds one for each postings section.
It merges the row groups of different postings sections when their time ranges are equal.
A row group holds a bitmap of streams and the time range that spans its rows.
In the code, a row group that the scan has cut to the streams of its logs section is a **time
term**.

## How the metastore evaluates a stream selector

1. It splits the selectors into filters and matchers, and ignores the match-all selectors.
   A stream selector needs at least one matcher.
   Filters and match-all selectors alone also select the streams that lack the label, and the
   postings cannot list those streams.
2. It reads the label rows of the matchers.
   The reader pushes the label name and the label value test of each matcher down, so it reads only
   the rows that can match.
   For each logs section, it intersects the streams of all the matchers.
3. If some logs section has a stream that every matcher matches, it reads the label rows of the
   filters.
   It reads every row of the label name, whatever the value.
   It has to find the streams that have the label with a value that fails the filter.
   It skips the rows of a logs section that has no stream that every matcher matches, because a
   filter only narrows the sections that the matchers found.
   A stream passes a filter if its value matches, or if no label row for the label name holds the
   stream.
4. It answers the equality predicates.
   A predicate passes when the logs section has a label row for its name, whatever the label value.
   The bloom filters hold structured metadata only, so they cannot judge a stream label.
   A predicate whose name has no label row needs a bloom hit for its name and value.
   The writer adds a label row for every label of every stream that has a record in the logs
   section.
   So a name without a label row can only be structured metadata.
   A logs section stays only when every predicate passes.
   A bloom hit can be a false positive.
   So the metastore can keep a section that holds no matching line, and it never drops one that
   does.
5. It applies the time window of the query.
   Each row group has a time range.
   A row group counts only when its range overlaps the window.
   A logs section stays when at least one row group counts, and the row groups that count keep at
   least one stream.

The scan of steps 2 and 3 does not depend on the time window or on the predicates.
It depends on the shard bucket range, which limits the label rows that it reads.
The bucketed scan in Shard buckets has no such range.
The answers of step 4 do not depend on the stream selector.
Only step 5 uses the time window.

## Memory

A selector can match millions of label rows, such as `pod=~".+"` on a label with millions of values.
The memory of the scan must not grow with the number of rows.
So the scan keeps row groups, not label rows.
A filter holds a second bitmap in each row group: the streams of all its rows, whether their value
matches or not.

The scan reads one postings section at a time:

```text
label rows ──add──► row groups of the postings section ──merge──► row groups of the scan
                    one for each selector                         one for each selector,
                    and logs section                              logs section and time range
```

The scan merges after it has read the whole postings section, because only then is the time range
of a row group final.
While the scan reads, the memory is the row groups of the scan, plus the row groups of the postings
section that it reads.
The scan evaluates the matchers before it reads the filter rows, so their bitmaps stay in memory
during that read.
Evaluating the row groups adds bitmaps.
It adds one for each matcher and logs section, two for each filter and logs section, and one for
each row group that keeps only some streams of its section.

| What grows | Does the peak follow it? |
|---|---|
| Label rows | No. The scan holds one batch of rows at a time. |
| Postings sections | Only through the time ranges that they add. Row groups with the same time range merge. |
| Distinct (selector, logs section, time range) | Yes. Each one is a row group. |
| Streams of a logs section | Yes. A bitmap has one bit for each stream ID, up to the highest stream in the row group. |

The row groups keep the exact time range, because the result of the scan must not depend on the time
window.
Row groups with the same time range count the same way for any window, so the merge changes no
result.
One row group for each selector and logs section would need a wider time range.
It would keep sections that the window may drop.

Row groups with a slightly different time range do not merge.

## Shard buckets

The shard layout puts each stream in a shard bucket, by the hash of its labels.
A label row has a **shard bucket span**: the first and the last shard bucket of its streams.
A request can ask for a hash range, an inclusive range of stream hashes.
The range covers the shard buckets from the bucket of its first hash to the bucket of its last hash.

Two scans read the label rows:

| | Unbucketed scan (steps 2 and 3) | Bucketed scan |
|---|---|---|
| Label rows it reads | Those that overlap the shard bucket range of one request | All, with no shard bucket range |
| Scans it keeps | One | One for each shard bucket |
| Requests it answers | Any time window and equality predicates, for the shard bucket range that it read | Any hash range, time window and equality predicates |

The bucketed scan adds a label row to the scan of every shard bucket that its span covers.
A request unions the shard buckets that its hash range covers:

```text
                      ┌─► scan of shard bucket 2 ─┐
label row, span 2-4 ──┼─► scan of shard bucket 3 ─┼─► union of the shard buckets ─► sections
                      └─► scan of shard bucket 4 ─┘   of the hash range             of the request
```

### Filters

A shard bucket scan sees only the label rows that cover it.
A filter such as `env!="dev"` needs the rows of all shard buckets. For example:

| Label row | Span | Streams |
|---|---|---|
| `app="a"` | 3 to 20 | S in bucket 20, T in bucket 3 |
| `env="dev"` | 20 to 20 | S |

| Rows that the scan of shard bucket 3 uses | Streams with the label `env` | Result of `env!="dev"` |
|---|---|---|
| Its own: `app="a"` | None | S and T. S is wrong, because it has `env="dev"`. |
| Those of all shard buckets: `app="a"`, `env="dev"` | S | T |

So the scan combines the filter rows of all shard buckets before it evaluates them:

```text
filter rows of shard bucket 3  ──┐
filter rows of shard bucket 4  ──┤        for each logs section and filter:
...                              ├─► OR ─► the streams that have the label, ─► every shard bucket scan
filter rows of shard bucket 20 ──┘         the streams whose value satisfies the filter
```

A filter row counts in two ways:

| Part of the row | Where it counts |
|---|---|
| Its streams | In every shard bucket scan, through the combination |
| Its time range | Only in the shard buckets that its span covers |

The scan skips a filter row when no shard bucket of its span selects its logs section:

- If some shard bucket selects a stream, the shard bucket of that stream selects it too.
- Every row that lists the stream covers the shard bucket of the stream.
- So a skipped row holds no stream that matters.

### Result

- It is a subset of what the unbucketed scan lists for the same hash range.
  The unbucketed scan misses the filter rows outside its range, so it can keep a stream that they
  drop.
- It lists every stream that is in a shard bucket of the hash range and matches the stream selector.
  The stream also needs a label row of a selector whose time range overlaps the time window.
  This holds in each logs section that stays after step 4.
- It can list streams outside the hash range.
  The range can cover only part of its first and last shard buckets.
  A label row can also list streams of shard buckets that the range does not cover.

### Resolving one index run

An index run is a set of index objects that the metastore reads as one index.
`ObjectMetastore.SectionsFromIndexRun` lists the logs sections of one index run with the bucketed
scan.
It reads every index object of the run and does not prune the run by posting key range.

The method reads two kinds of value from the index objects.
Neither kind depends on the time window or on the hash range of the request.

| Value | What it holds | Depends on |
|---|---|---|
| Matches | For each shard bucket, the logs sections whose streams match the stream selector | The tenant, the index objects and the stream selector |
| Admission | The logs sections that can hold the value of one equality predicate | The tenant, the index objects and the predicate |

1. It reads the matches of the stream selector.
   It opens the postings sections of the tenant in the index objects of the run.
   It takes the shard layout that the index objects share, and returns an error when they record
   different layouts.
   Then it runs the bucketed scan.
2. It reads the admission of each equality predicate.
   It opens the postings sections of the tenant again for each predicate.
   A stream selector that reads no label row reads the answer to that predicate.
   It needs no shard layout.
3. It applies the admissions, the hash range and the time window of the request to the matches.

Steps 1 and 2 run in parallel.

The result is a subset of what `ObjectMetastore.Sections` lists for the same request.
The method applies the time window to each shard bucket alone.
A shard bucket uses only the time ranges of the label rows that cover it.
So a logs section can list fewer streams and can have a narrower time range.

A label row whose span does not fit the layout gives an error that wraps `ErrCorruptIndex`.

### Sections resolver cache

The sections resolver is the part of the metastore that turns a stream selector and equality
predicates into logs sections.
`ObjectMetastore.SectionsFromIndexRun` is its entry point for one index run.

The `sections_resolver_cache` block of the metastore config gives the metastore a cache in memory.
The cache is on by default.
`SectionsFromIndexRun` keeps its matches and its admissions in the cache.
With the cache off, it runs the same loads and keeps nothing.
`Sections` does not use the cache.

| Setting | Flag | Default | Meaning |
|---|---|---|---|
| `enabled` | `-dataobj-metastore.sections-resolver-cache.enabled` | `true` | Turns the cache on. |
| `max_memory_bytes` | `-dataobj-metastore.sections-resolver-cache.max-memory-bytes` | `1GB` | The size limit of the values, with their keys and overhead. It must be positive. |
| `resolve_timeout` | `-dataobj-metastore.sections-resolver-cache.resolve-timeout` | `2m` | The time limit of one load. It must be positive. |

The cache never expires a value by age.
A key names the exact index objects, and an index object does not change, so a stored value stays
right.
Only the size limit drops a value.

#### One entry for each predicate admission

The cache loads and keeps the admission of each equality predicate on its own.
A request runs one load for the matches, and one load for each admission that misses.
The loads run in parallel.

Each admission has its own entry for these reasons:

- An admission depends on the tenant, the index objects and the predicate.
  It does not depend on the stream selector, the time window or the other predicates.
- A predicate that comes back with another selector, another window or other predicates still hits.
- Each predicate hits or misses alone.
  A request that adds one new predicate loads only that predicate.

The cost is on a miss.
Each load opens the index objects and their postings sections again.
Before the cache, one open served the matches and every predicate.
A hit reads no index object, so only cold values pay the cost.
A cold value is a new run, an entry that the size limit dropped, or a predicate value that no request used before.
A predicate on a unique ID, such as a trace ID, is always a cold value.

The table shows a request that misses every value, compared with the single pass before the cache.

| Predicates | CPU | Peak heap | Reads from the object store | Bytes read |
|---|---|---|---|---|
| 0 | same | same | same | same |
| 1 | +7% | +15% | 1.25x | 1.6x |
| 2 | +55% | +69% | 2.0x | 2.4x |
| 4 | +154% | +160% | 3.5x | 3.9x |
| 8 | +310% | +360% | 6.3x | 6.9x |

The numbers come from a benchmark with 4 index objects, 160 postings sections and 8 bloom columns.
It used an in-memory bucket and no index metadata cache.
Use the ratios as a guide.
A request without predicates costs the same as before the cache.

### Memory of the bucketed scan

| What grows | Effect on the memory of the scan |
|---|---|
| Span of a label row | The row adds its streams to a row group of each shard bucket that it covers. A row that covers every shard bucket costs that many times. |
| Filter rows | The scan keeps them only for the logs sections that some shard bucket selects. Building the result adds one pair of bitmaps for each logs section and filter. |
