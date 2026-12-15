# Caching the metadata of data objects

This document describes how queriers cache the metadata of data objects, and why the caches work the
way they do. Data objects and the metadata prefetcher are experimental.

## Purpose

A query opens a data object before it reads any section. To open it, the querier reads the metadata:
the header, the file metadata that lists the sections, and the metadata of the sections and columns
that the query reads. Without a cache, a cold open needs several object storage reads, one after the
other. A query opens many objects, so this latency adds up.

Metadata is small (compared to the whole object size) and an object never changes after it is written.
Every query that touches an object needs nearly the same bytes. So queriers keep the metadata in a cache that
they share. A querier that starts cold, or opens an object for the first time, finds the metadata that
another querier cached. The cache needs no invalidation: compaction writes new objects, and it never
edits old ones.

## Which cache serves what

| Object | Served by |
|---|---|
| Index objects | the metadata cache |
| Log objects | the metadata cache, or the metadata prefetcher when it is enabled |

The prefetcher is opt-in. When it is enabled, it takes over the log objects, and the metadata cache does
not serve them any more. A querier never uses both for one object. When the prefetcher cannot serve a log
object, the querier reads the metadata directly from object storage.

Both store their items in the same cache backend, for example memcached, under different keys.

## The metadata cache

The metadata cache keeps one cache item for each object, under the path of the object. A lookup reads one
key. On a miss, the querier reads the object from object storage and stores the item. Concurrent calls
for one object in one querier share one lookup and, when the lookup gives no usable item, one read from
the object storage. The lookup has a time limit (`-dataobj.metadata-cache.lookup-timeout`). The read has
its own limit (`-dataobj.metadata-cache.load-timeout`), which starts when the lookup ends. A cache that
fails costs time and nothing more: the querier reads the object directly. The cache does not store an item
above the item size limit of the backend.

The lookup has its own time limit, although the cache backend has a timeout. The backend timeout can end
the lookup sooner, but it does not replace the limit, for two reasons:

- The lookup is shared, and no caller can cancel it. No query deadline applies to it. Without a limit, a
  stuck backend keeps the lookup open, and every later call for the object waits behind it.
- The backend timeout does not bound a whole lookup. For example, the memcached timeout applies to each
  socket operation, so one lookup can last longer than the timeout.

When the lookup reaches its limit, it counts as a fetch error, and the querier reads the object from object
storage.

When the read reaches its limit, every call that waits for it fails with an error that says the load failed.
The error does not match `context.DeadlineExceeded`. The query API turns a deadline error into a 504 that says
the request timed out. A call that joined the read just before its limit would get that 504 at once, although
its query did not run out of time. The call gets a 500 instead.

### Index objects

The cache holds the metadata region of an index object, or the whole object when it is tiny. An index
object has few sections with a fixed schema, its metadata is tens of kilobytes, and a query reads whole
sections. So one item for the object is the right shape. A hit replaces the first read of the open. A
tiny object is kept whole, so a warm open reads nothing from object storage.

### Log objects, when the prefetcher is off

A writer places the streams section before the logs sections. The cache holds the object from its start
to the end of the metadata of the last section that is not a logs section. So the item holds the file
metadata and the metadata of the streams section, and it is small. A tiny object is kept whole.

The item leaves out the metadata of the logs sections on purpose, because it grows with the number of
columns. This shape does not fit log objects well:

- The metadata of the logs sections is the part that grows and that a query needs, and it is not in the
  item. Every query reads it from object storage.
- One item for that metadata would not help. Every query would fetch the columns that it does not
  read.

The prefetcher exists to fix this.

## The metadata prefetcher

The prefetcher takes over the metadata cache for log objects. It applies to the log objects that a querier
opens to serve a stream-first metric query from data objects. In this section, "the cache" means the
cache items of the prefetcher.

### What the cache holds

The metadata region of an object is the part from its start to the end of the metadata of all its
sections.

```
| header + file metadata | section metadata ... | section data ... |
|<-------------- metadata region -------------->| not cached
```

The cache does not hold section data. A section can hold a lot of it, and it would push the metadata
out of the cache. Metadata is the part that every query reuses.

The cache holds the region in two shapes:

- **Groups.** Each group is a small cache item. The groups are:
  - The file metadata. It is a group of its own, because a query that needs all the metadata reads
    the file metadata and the whole region, and it does not need the core metadata.
  - The core metadata that every query needs: the stream ID and timestamp columns, and the non-log
    sections.
  - The log line column.
  - One group for each structured metadata column.
- **The whole region.** One cache item holds all of it.

The cache stores both shapes, so an object takes about twice the memory of its region. The second copy
lets a miss on one group read the region from the cache, and not from object storage.

A query tells the cache which metadata it needs, and the cache returns only the groups for it. A query
that filters on one structured metadata column then prefetches a few kilobytes, and not the whole
region. The whole region serves the queries that need all the metadata, and it is the source for the
groups.

### How a query reads metadata

```mermaid
flowchart TD
    open["Query opens an object"] --> lookup["One cache lookup for the groups the query needs"]
    lookup -->|"all groups found"| done["Use the cached metadata"]
    lookup -->|"some groups missing"| load["Load the whole region"]
    lookup -->|"lookup failed"| direct["Read the metadata directly from object storage"]
    load -->|"region too large, layout not supported, or read failed"| direct
    load --> fill["Write the missing groups to the cache"]
    fill --> done
```

- **Load the whole region on a miss.** One or two large reads cost less than the many small reads of
  a direct open. The load writes the groups that the query missed. When the cache does not know the
  object at all, it writes every group, so a later query that needs other metadata of the same object
  also hits.
- **Never fail because of the cache.** Every path that cannot use the cache ends in the direct read,
  as if there were no cache. After a failed lookup, the query goes straight to the direct read.
  Loading the whole region would cost more, and a failed cache cannot take the fill.

#### Loading the whole region

```mermaid
flowchart LR
    load["Load the region"] --> cache["Read the region item from the cache"]
    load --> storage["Read the region from object storage"]
    cache -->|"answers first with a hit"| hit["Return the cached region<br/>Cancel the storage read"]
    storage -->|"answers first, or the cache read misses or fails"| miss["Return the region<br/>Write it to the cache"]
```

The load does not know if the cache holds the region, so it reads from both at the same time. The
first answer wins. We race the request to the cache and storage because:

- Asking the cache first, and object storage after (sequentially), would add a round trip to every miss. Racing the
  two requests avoid the 2x round trip on a cache miss.
- The storage read also protects the query from a slow cache.

The price is a storage read that a cache hit makes unnecessary. The price is small. The load is the
last resort, after a group miss. It leaves the groups in the cache, so the next request for the object
stops at the groups. The load also cancels the storage read when the cache answers first.

### Size limit

The cache skips an object whose metadata region is above a limit. Moving a very large region costs
more than the direct read saves. A cache item also cannot be larger than the item size limit of the
cache backend. Loki checks at startup that the limit fits in a cache item.

A querier writes nothing to the cache for an object above its limit, so its lookup for the object
misses. The load that follows reads the head of the object only to find that the region is too large.
So each querier remembers the region size of the objects that it opened, in a cache in memory. For an
object above the limit, the prefetcher then fails before it asks the cache, and the query reads the
metadata directly.

A known size also helps an object within the limit. When the cache has no file metadata item for it,
the load reads the region with one read. Without the size, it reads the head first, and then the rest
when the region is larger than the head.

An object never changes, so an entry of the cache never goes stale. The cache has a limit in bytes
(`-dataobj.metadata-prefetcher.max-region-size-cache-bytes`). A read of an entry, and a write of a known
path, count as a use. When the cache is full, it drops the entry that was used least recently. It also
drops every entry that was not used for 24 hours. That drop runs on a read or a write, at most once a
minute, so an idle querier keeps its entries.

A querier remembers a size above the limit only when its own load read the object and found the size. A
cache hit for an object that another querier cached, with a larger limit, stays a hit.

### Cache items

A cache item has these properties:

- **Collision resistant.** The cache stores an item under a hash of its key, because backends limit
  the length of a key. The item also holds the full key, so a reader detects a hash collision.
- **Corruption resistant.** A checksum detects a truncated or corrupt item.
- **Versioned.** Old and new queriers share the cache during a rollout, and the layout of an item can
  change between them.
- **Compressed.** Metadata compresses well, which saves cache memory and network bandwidth. Small items
  and items that compress poorly stay uncompressed, so the querier spends no CPU for no gain.

A reader treats an item that fails a check as a miss, and the next write replaces it. A wrong or
damaged cache costs time, and it cannot change the result of a query.

### Where the items live

A cache backend such as memcached can spread keys over several servers. Each group has its own key, so
without help the groups of one object land on different servers. A lookup for several groups then reads
from several servers, and it fails when one of them is slow or down.

The prefetcher and the region loader give every cache call for an object the same shard key. A cache
that spreads keys over servers picks the server from the shard key, and not from the key of the item.
So all the items of an object sit on one server, and a lookup reads from one server. A cache that does
not spread keys ignores the shard key.

- **A hash of the path.** The memcached client checks a shard key like an item key: at most 250 bytes,
  with no whitespace or control character. A path can break both rules, so the shard key is a hash of
  the path. A collision is harmless, because the shard key only picks a server. The two objects then
  share one.
- **The same key for the store and the lookup.** A lookup does not find an item that a store wrote with
  another shard key, because it asks another server. Every cache call of the prefetcher and of the
  region loader passes the shard key.
- **A server that is down.** It fails the lookups for the objects that it holds. Without a shard key,
  it fails a part of most lookups.
- **A rollout.** Items that an older querier stored sit on the servers that their own keys picked. A
  lookup with the shard key misses them, so each object loads once more and fills the cache again. This
  is the same as a restart of the cache.

## Metrics

Two counters show where the metadata of a query comes from.

| Metric | Counts |
|---|---|
| `loki_querier_dataobj_metadata_bytes_total` | Bytes of metadata that queries took from a cache or from object storage |
| `loki_querier_dataobj_metadata_requests_total` | Lookups in a cache, and requests to object storage, that read metadata |

Each counter has these labels:

| Label | Values |
|---|---|
| `component` | The part of the read path that read the metadata: `metastore`, `streams-reader`, `logs-reader` or `other` |
| `source` | `cache` or `storage` |
| `phase` | `prefetch` or `on_demand` |

### Prefetch and on demand

| Phase | What it is |
|---|---|
| `prefetch` | The work of the metadata prefetcher, when an object opens. It reads the metadata that a query will need, before the query asks for it. |
| `on_demand` | Every other read, when something asks for the metadata: the reads of a section that no prefetched range held, the open of an object that the prefetcher did not serve, the metadata cache, and the tables of contents of the metastore. |

The prefetcher serves a section read from memory. That read counts in neither phase, because the
`prefetch` phase counted its bytes already. With the prefetcher on, the `on_demand` storage reads of a logs
object are the metadata that the prefetch could not serve. The index objects and the tables of contents of
the metastore always count as `on_demand`. With the prefetcher off, every read is `on_demand`.

### Series

| `source` | `phase` | Counts |
|---|---|---|
| `cache` | `prefetch` | The lookups of the prefetcher, and the bytes that it returned from the cache |
| `storage` | `prefetch` | The loads of the prefetcher after a miss |
| `cache` | `on_demand` | The lookups of the metadata cache, and the bytes that it served |
| `storage` | `on_demand` | The reads of sections, of an open without the prefetcher, of the metadata cache after a miss, and of the tables of contents |

### What a number means

- A request counts when it is sent, whether or not it fails.
- A cache lookup is one call of the cache, whatever the number of keys. A cache client can split it
  into several network requests.
- Cache bytes are the decoded length of the metadata that the cache returned, and not the size of the
  stored item. The prefetcher counts what the cache returned, also when it then reads object storage
  because a group was missing.
- Storage bytes and requests come from the instrumented bucket, so they are the bytes that were
  downloaded, as stored. The metadata of an object is not compressed, so a read of metadata alone
  matches its actual size. A load can download more than it keeps, for example the whole head of a
  small object or a whole table of contents. The section data in those bytes counts at its compressed
  size.
- A call of the metadata cache that waits for the lookup of another in-flight call for the same object
  counts nothing. Concurrent calls for one object share one lookup and, when the lookup gives no usable
  item, one load. Only the first query counts the lookup, the bytes that the cache served and the
  storage requests of the load.
- The prefetcher shares only the load. Each query counts its own lookup. Only the first query counts the
  storage requests of a shared load.
