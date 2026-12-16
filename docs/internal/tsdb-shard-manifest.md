# TSDB shard manifests and query routing

## Manifest publication

The compactor alone uses the tenant override to choose the desired shard factor.
The manifest records the committed factor and exact index object names for the
tenant and table. The compactor publishes it after all listed objects are
available. Readers use that object list to identify the active files even when
successive compactions use the same factor.

Configured factors `0` and `1` both produce a committed factor of `1`. The
compactor publishes a manifest listing the single index object using the same
sequence as for higher factors.

If retention removes the last index, the compactor publishes a manifest with an
empty object list before cleaning up the previous files. Readers treat this as
a committed empty index for that tenant and table.

The compactor applies a changed factor when normal compaction next rewrites a
tenant's table. An already-compacted table keeps its committed layout until
such a rewrite.

## Ownership and scheduling

The query frontend schedules shard-planning and LogQL execution requests using
the query, time range, and any fingerprint bounds. The querier uses the
committed layout for each relevant table, including tables reached by lookbacks
and offsets, to send RPCs to the index gateways that own the overlapping
physical shards.

During their existing sync process, gateways resolve manifests and load their
assigned files. If a gateway reports that it cannot serve the requested layout,
the querier rereads the affected manifest. If it changed, the querier discards
the incomplete fanout results and rebuilds the fanout once from the original
request, within its deadline. If the manifest is current, the querier uses
bounded availability retries while gateways sync.

## Manifest lookup on the query path

For both frontend-scheduled and direct requests, the querier reads the manifest
directly from object storage once per tenant and table when building the fanout.
It uses that layout for all gateway calls for that table in the fanout.

## Cross-table planning

For daily tables in a single schema period, use the sizing and merge approach
from [PR #27033](https://github.com/grafana/loki/pull/27033). The querier asks
each table's fingerprint owners for sizing, deduplicates chunks that appear in
multiple tables, and computes one fingerprint plan for the request. Each RPC's
fingerprint bounds follow that table's committed factor.

## Rollout

When a tenant and table have no manifest, readers use the existing unsharded
index at the schema period's regular index path. The first published manifest
switches that tenant and table to the committed layout. Readers distinguish an
absent manifest from an error reading it.
