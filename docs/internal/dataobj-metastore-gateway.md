# Metastore gateway RPC

The `dataobj-metastore-gateway` target resolves the logs sections of index runs for the queriers.
A querier names the index runs to read, and the gateway lists the logs sections that hold the
streams of the request.
The gateway uses [the sections resolver cache](dataobj-metastore-stream-selector.md#sections-resolver-cache),
When the cache holds the values of a run, a repeated request reads no index object.

The gateway serves one gRPC method, `SectionsFromIndexRuns` of the service
`dataobjmetastoregatewaypb.DataObjMetastoreGateway`.
It calls `ObjectMetastore.SectionsFromIndexRun` for each run.

## The request

| Field | Meaning |
|---|---|
| `protocol_version` | The version of the matching rules. See the protocol version. |
| `start_unix_nanos`, `end_unix_nanos` | The time window. Both are zero when the request has none. |
| `matchers`, `predicates` | The stream selector and the equality predicates. The metastore rules apply: a request needs a matcher that selects a value. |
| `stream_hash_range` | Limits the response to the shard buckets that the range covers. The response can list streams outside the range. |
| `index_runs` | The runs to read. Each run has the path of its ToC, its run ID, and its index objects with their shard bucket count. |

The tenant comes from the org ID of the gRPC metadata.
A run carries its ToC path and run ID, because the metastore checks that the index objects of one
run belong together.

The gateway does not skip an index object that it receives.
It reads no ToC, so it cannot check that a request names every index object that can hold a posting
that the request reads.
If one is missing, the result can be wrong, and the gateway returns no error.

## The response

The response is a stream.
It has one answer for each run, and the answers arrive in the order in which the runs end, not in
the order of the request.
An answer lists the logs sections of the run that hold a stream of the request. For each section, it
gives the data object, the section, the matching streams and their time range.

An answer takes one message, or several when the run has many sections.
The messages of a run follow each other, and each names the run by its position in the request.
A run without a matching section still gets one message, so every run of the request has an answer.
A message takes sections until its size reaches 1 MiB, so it can exceed 1 MiB by one section.
A message above the message limit of the transport fails the request.

The fields of the messages are in `pkg/dataobj/metastore/gateway/gatewaypb/gateway.proto`.

## The protocol version

The version changes when the matching rules change, so a gateway never answers with rules that the
caller does not expect.
A gateway rejects another version with `FAILED_PRECONDITION` and the trailer
`x-dataobj-metastore-gateway-protocol-mismatch`, whose value is the protocol version of the gateway.
The trailer tells this rejection from the other `FAILED_PRECONDITION` errors, for example the
cluster validation of a middleware.

## Errors

| Code | Cause |
|---|---|
| `INVALID_ARGUMENT` | The request is not valid, for example: no run, a matcher that does not parse, no matcher that selects a value, an inverted hash range, or index objects that are not one run. |
| `FAILED_PRECONDITION` | Another protocol version. |
| `DATA_LOSS` | An index object has a label row whose shard bucket span does not fit its layout. |
| `UNAVAILABLE` | A load did not end within the resolve timeout of the cache. |
| `DEADLINE_EXCEEDED`, `CANCELED` | The request ended before the gateway finished. |
| `RESOURCE_EXHAUSTED` and the other statuses of a failed send | A send failed, for example because a response message exceeds the message limit of the transport. The gateway returns the status of the send. |
| `INTERNAL` | Any other error of the metastore, such as a failed read of the object store. |

A request fails as a whole when one run fails.
The gateway stops the other runs of the request.

## The statistics of the reads

The gateway reads the index objects, so the statistics of those reads happen in the gateway process.
A query would not see them: its stats would show no index object and no index byte.
So the gateway reports the statistics of the reads of each call, and the client records them as the
statistics of the query.

The gateway counts the reads of a call and sends them in the trailer `x-dataobj-metastore-gateway-stats-bin`.
The value is a `SectionsFromIndexRunsStats` message, with one field for each statistic.
The gateway sends the trailer when the call ends, also when the call fails, so a failed call reports
what it read.
A request that the gateway rejects, for example for a protocol mismatch, has no such trailer.
The client reads the trailer when the call ends and records each field in the metastore statistics of
the query.
Then the querier counts the reads of the gateway in the same query stats and metrics as the reads
that it makes itself.

A call that the client ends before the gateway does, for example because the client cancels it,
has no trailer, so its statistics are lost.
The local read counts the part that it read before the cancel.

The sections resolver cache keeps the result of a lookup, so the query whose lookup started a load
owns the statistics of that load.
A query that the cache served reports its index objects as resolved from the cache, not as opened.

### The bloom statistics

`SectionsFromIndexRunsStats` also counts what the equality predicates did to the logs sections of a run:

| Field | Counts |
|---|---|
| `bloom_sections_checked` | The sections that match the stream selector and the time window, in a run with an equality predicate |
| `bloom_sections_pruned` | The checked sections that the predicates remove |
| `bloom_sections_ambiguous` | The returned checked sections with an ambiguous predicate |

A predicate is ambiguous for a section when the section has a label row for its name.
It can then mean a stream label or structured metadata.
The bloom filters hold structured metadata only, so the gateway skips them for it.
So a low `pruned / checked` does not show weak bloom filters when `ambiguous / checked` is high.

A run counts a section once.
Two runs that read the same section count it twice.
The counts are 0 for a query without an equality predicate.

| Metric | Meaning |
|---|---|
| `loki_dataobj_metastore_gateway_bloom_sections_total` | The checked sections, by `outcome`: `pruned`, `passed_by_ambiguity` or `passed_by_bloom` |
| `loki_dataobj_metastore_gateway_bloom_pruning_ratio` | A histogram of `pruned / checked` for each request that checked a section |

## Limits

The gateway has these limits:

| Limit | Value | What it protects |
|---|---|---|
| Index runs that one request reads at the same time | 64 | The work that one request starts at once. |
| Size of a response message | 1 MiB, plus up to one section | The message limit of the transport. A message above it fails the request. |
| Time of a load | The resolve timeout of the cache | A load that hangs. |

## The client

A querier calls the gateways with a client.
The client is off by default. `-dataobj-metastore.remote-sections-resolver.enabled` turns it on.
A process that runs the gateway and no querier builds no client.

The querier does not read an index run itself when the client is on. A query fails when the
gateways cannot resolve a run. So run the gateways before you turn the client on. To go back to
the local read, turn the client off and restart the queriers.

The client reads the gateway ring and does not join it.
A gateway does not need to know about the clients.

| Setting | Block | What it configures |
|---|---|---|
| `-dataobj-metastore.remote-sections-resolver.*` | `dataobj.metastore.remote_sections_resolver` | Whether the metastore resolves index runs via the gateways, and the gRPC connections to them. |
| `-dataobj.metastore-gateway.ring.*` | `dataobj.metastore_gateway.ring` | The ring where the client finds the gateways. The gateways register in the same ring. |

### How the client finds the gateways

- The ring key of a run holds the tenant and the identity of the run. An index object that is in
  no run is a run of its own, and its path is its identity. Every index object of a run gives the
  same key.
- The owners of a run are the healthy gateways that the ring lists for its key, in ring order.
  The replication factor of the ring is 3, so a run has at most 3 owners. When zone awareness is
  on, there is at most one for each zone.
- The client works in rounds. A round sends each run without an answer to its first owner that is
  not excluded. It makes one call for each gateway. The client looks the owners up in the ring
  again for each round, so a change of the ring takes effect.
- A gateway that fails is excluded for the rest of the resolution, for every run. It would
  probably fail for the other runs too. The exclusion lasts for one resolution.
- The client does not try the next owner when the next owner would probably fail the same way. The
  resolution then fails. The Failures table lists all the failures that end a resolution.
- The connection pool checks the health of each gateway with the standard gRPC health service. It
  drops the connection to a gateway that fails the check or is no longer healthy in the ring.

### How the metastore uses the client

1. The metastore lists the index objects of the time window and groups them in runs.
2. It drops the index objects that cannot hold a posting that the request reads.
   The gateway cannot check that, because it does not read the ToC.
3. It asks the client for the sections of all the runs.
4. It handles each answer when it arrives, while the client still works on the other runs.
   The sections of an answer go to the deduplication.

The metastore fails the resolution with the error of the client. Without an error, the client
returns the sections of each run exactly once. The metastore relies on this and does not check it.

### Failures

The resolution fails, and the error names the cause, in these cases:

| Cause | Why the client does not try again |
|---|---|
| The ring failed to give owners, for example because it is empty. | No gateway is known. |
| The ring has no owner for a run. | No gateway is known. |
| The client could not build the request. | No gateway can answer it. |
| A gateway rejected the request as invalid, with `INVALID_ARGUMENT`. | The next owner would probably reject it too. |
| A gateway found a corrupt index object, with `DATA_LOSS`. | The next owner would find it too. |
| A gateway speaks another protocol version. | The next owner can run another version too. |
| Every owner of a run failed, for this run or for another run. | No owner is left. |
| The resolution needs more than 6 rounds. | The replication factor is 3, so a run has at most 3 owners. Each failed round excludes a gateway, so only a bug can cause this. |
