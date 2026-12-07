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

## Limits

The gateway has these limits:

| Limit | Value | What it protects |
|---|---|---|
| Index runs that one request reads at the same time | 64 | The work that one request starts at once. |
| Size of a response message | 1 MiB, plus up to one section | The message limit of the transport. A message above it fails the request. |
| Time of a load | The resolve timeout of the cache | A load that hangs. |
