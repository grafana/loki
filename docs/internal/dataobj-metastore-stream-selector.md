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
