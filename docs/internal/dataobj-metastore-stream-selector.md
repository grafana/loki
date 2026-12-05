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
A selector is either a filter or a matcher.

A **filter** is a selector that matches the empty value.
`env!="dev"`, `env!~"dev|prod"`, `env=""` and `env=~"a|"` are filters.
A filter also matches the streams that lack its label, because a missing label reads as the empty
value.
`env!="dev"` keeps a stream with `env="prod"`, and also a stream that has no `env` label.
LogQL splits a stream selector the same way and calls the filters "filters".

A **matcher** is any other selector.
`app="loki"`, `app=~"lo.*"`, `app=~".+"` and `app!=""` are matchers.
A matcher selects the streams that have its label with a matching value.
A matcher never matches a stream that lacks its label.
One exception: `=~".*"` matches the empty value, but the metastore keeps it as a matcher.
LogQL drops it.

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

1. It splits the selectors into filters and matchers.
   A stream selector needs at least one matcher.
   Filters alone would select every stream, and the postings cannot list the streams that lack a
   label.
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
The method does not cache its result, so each call reads the postings again.
It reads every index object of the run and does not prune the run by posting key range.

1. It opens the postings sections of the tenant in the index objects of the run.
2. It takes the shard layout that the index objects share.
   It returns an error when they record different layouts.
3. It runs the bucketed scan and answers the equality predicates.
4. It applies the hash range and the time window of the request.

The result is a subset of what `ObjectMetastore.Sections` lists for the same request.
The method applies the time window to each shard bucket alone.
A shard bucket uses only the time ranges of the label rows that cover it.
So a logs section can list fewer streams and can have a narrower time range.

A label row whose span does not fit the layout gives an error that wraps `ErrCorruptIndex`.

### Memory of the bucketed scan

| What grows | Effect on the memory of the scan |
|---|---|
| Span of a label row | The row adds its streams to a row group of each shard bucket that it covers. A row that covers every shard bucket costs that many times. |
| Filter rows | The scan keeps them only for the logs sections that some shard bucket selects. Building the result adds one pair of bitmaps for each logs section and filter. |
