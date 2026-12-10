---
title: Loki architecture
menuTitle: Architecture
description: Describes the Grafana Loki architecture.
weight: 400
aliases:
    - ../architecture/
    - ../fundamentals/architecture/
---
# Loki architecture

Grafana Loki has a microservices-based architecture and is designed to run as a horizontally scalable, distributed system.
The system has multiple components that can run separately and in parallel. The
Grafana Loki design compiles the code for all components into a single binary or Docker image.
The `-target` command-line flag controls which component(s) that binary will behave as.

To get started easily, run Grafana Loki in "monolithic" mode with all components running simultaneously in one process. For high availability without the complexity of microservices, use "HA monolithic" mode, which runs multiple all-in-one replicas with shared storage. For fine-grained, per-component scaling, use "microservices" (distributed) mode.

Grafana Loki is designed to easily redeploy a cluster under a different mode as your needs change, with no configuration changes or minimal configuration changes.

For more information, refer to [Deployment modes](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/deployment-modes/) and [Components](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/components/).

{{< mermaid >}}
flowchart LR
    subgraph write ["Write path"]
        Distributor --> Ingester
        Distributor -.->|"tee"| PatternIngester["Pattern Ingester"]
    end
    subgraph read ["Read path"]
        QueryFrontend["Query Frontend"] --> QueryScheduler["Query Scheduler"]
        QueryScheduler --> Querier
        Querier --> IndexGateway["Index Gateway"]
    end
    Ingester --> Storage[("Object storage: index + chunks")]
    IndexGateway --> Storage
    Querier --> Storage
    Compactor --> Storage
    Ruler --> Storage
    Cache[("Memcached: results / index stats / chunks")]
    QueryFrontend -.-> Cache
    Querier -.-> Cache
{{< /mermaid >}}

## Storage

Loki stores all data in a single object storage backend, such as Amazon Simple Storage Service (S3), Google Cloud Storage (GCS), Azure Blob Storage, among others.
This mode uses an adapter called **index shipper** (or short **shipper**) to store index (TSDB) files the same way we store chunk files in object storage.
This mode of operation became generally available with Loki 2.0 and is fast, cost-effective, and simple. It is where all current and future development lies.

### Data format

Grafana Loki has two main file types: **index** and **chunks**.

- The [**index**](#index-format) is a table of contents of where to find logs for a specific set of labels.
- The [**chunk**](#chunk-format) is a container for log entries for a specific set of labels.

![Loki data format: chunks and indexes](../chunks_diagram.png)

The diagram above shows the high-level overview of the data that is stored in the chunk and data that is stored in the index.

#### Index format

Loki uses [TSDB](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/storage/tsdb/) as its index format with the single store index shipper.

Time Series Database (or short TSDB) is an [index format](https://github.com/prometheus/prometheus/blob/main/tsdb/docs/format/index.md) originally developed by the maintainers of [Prometheus](https://github.com/prometheus/prometheus) for time series (metric) data. It is extensible, and new storage features in Loki are solely available when using TSDB.

Loki also offers an experimental secondary index, the [Full-Text Index](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/logline/), that accelerates "needle in a haystack" log searches, such as looking up a specific trace ID or request ID across a large volume of logs. The Full-Text Index builds an n-gram index from Kafka records and uses it to narrow the time ranges a query needs to scan; it does not replace the TSDB index or change how label-based lookups work. The Full-Text Index requires [Kafka-based ingestion](#kafka-based-write-path-experimental) and a microservices deployment, and is disabled by default.


#### Chunk format

A chunk is a container for log lines of a stream (unique set of labels) of a specific time range.

The following ASCII diagram describes the chunk format in detail.

```
----------------------------------------------------------------------------
|                        |                       |                         |
|     MagicNumber(4b)    |     version(1b)       |      encoding (1b)      |
|                        |                       |                         |
----------------------------------------------------------------------------
|                      #structuredMetadata (uvarint)                       |
----------------------------------------------------------------------------
|      len(label-1) (uvarint)      |          label-1 (bytes)              |
----------------------------------------------------------------------------
|      len(label-2) (uvarint)      |          label-2 (bytes)              |
----------------------------------------------------------------------------
|      len(label-n) (uvarint)      |          label-n (bytes)              |
----------------------------------------------------------------------------
|                      checksum(from #structuredMetadata)                  |
----------------------------------------------------------------------------
|           block-1 bytes          |           checksum (4b)               |
----------------------------------------------------------------------------
|           block-2 bytes          |           checksum (4b)               |
----------------------------------------------------------------------------
|           block-n bytes          |           checksum (4b)               |
----------------------------------------------------------------------------
|                           #blocks (uvarint)                              |
----------------------------------------------------------------------------
| #entries(uvarint) | mint, maxt (varint)  | offset, len (uvarint)         |
----------------------------------------------------------------------------
| #entries(uvarint) | mint, maxt (varint)  | offset, len (uvarint)         |
----------------------------------------------------------------------------
| #entries(uvarint) | mint, maxt (varint)  | offset, len (uvarint)         |
----------------------------------------------------------------------------
| #entries(uvarint) | mint, maxt (varint)  | offset, len (uvarint)         |
----------------------------------------------------------------------------
|                          checksum(from #blocks)                          |
----------------------------------------------------------------------------
| #structuredMetadata len (uvarint) | #structuredMetadata offset (uvarint) |
----------------------------------------------------------------------------
|     #blocks len (uvarint)         |       #blocks offset (uvarint)       |
----------------------------------------------------------------------------
```

`mint` and `maxt` describe the minimum and maximum Unix nanosecond timestamp,
respectively.

The `structuredMetadata` section stores non-repeated strings. It is used to store label names and label values from
[structured metadata](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/labels/structured-metadata/).
Note that the labels strings and lengths within the `structuredMetadata` section are stored compressed.

#### Block format

A block is comprised of a series of entries, each of which is an individual log line.
Note that the bytes of a block are stored compressed. The following is their form when uncompressed:

```
-----------------------------------------------------------------------------------------------------------------------------------------------
|  ts (varint)  |  len (uvarint)  |  log-1 bytes  |  len(from #symbols)  |  #symbols (uvarint)  |  symbol-1 (uvarint)  | symbol-n*2 (uvarint) |
-----------------------------------------------------------------------------------------------------------------------------------------------
|  ts (varint)  |  len (uvarint)  |  log-2 bytes  |  len(from #symbols)  |  #symbols (uvarint)  |  symbol-1 (uvarint)  | symbol-n*2 (uvarint) |
-----------------------------------------------------------------------------------------------------------------------------------------------
|  ts (varint)  |  len (uvarint)  |  log-3 bytes  |  len(from #symbols)  |  #symbols (uvarint)  |  symbol-1 (uvarint)  | symbol-n*2 (uvarint) |
-----------------------------------------------------------------------------------------------------------------------------------------------
|  ts (varint)  |  len (uvarint)  |  log-n bytes  |  len(from #symbols)  |  #symbols (uvarint)  |  symbol-1 (uvarint)  | symbol-n*2 (uvarint) |
-----------------------------------------------------------------------------------------------------------------------------------------------
```

`ts` is the Unix nanosecond timestamp of the logs, while `len` is the length in
bytes of the log entry.

Symbols store references to the actual strings containing label names and values in the
`structuredMetadata` section of the chunk.


## Write path

On a high level, the write path in Loki works as follows:

1. The distributor receives an HTTP POST request with streams and log lines.
1. The distributor hashes each stream contained in the request so it can determine the ingester instance to which it needs to be sent based on the information from the consistent hash ring.
1. The distributor sends each stream to the appropriate ingester and its replicas (based on the configured replication factor).
1. The ingester receives the stream with log lines and creates a chunk or appends to an existing chunk for the stream's data.
   A chunk is unique per tenant and per label set.
1. The ingester acknowledges the write.
1. The distributor waits for a majority (quorum) of the ingesters to acknowledge their writes.
1. The distributor responds with a success (2xx status code) in case it received at least a quorum of acknowledged writes.
   or with an error (4xx or 5xx status code) in case write operations failed.

Refer to [Components](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/components/) for a more detailed description of the components involved in the write path.

### Kafka-based write path (experimental)

{{< admonition type="warning" >}}
Kafka-based ingestion is an [experimental feature](https://grafana.com/docs/release-life-cycle/). Engineering and on-call support is not available. No SLA is provided.
{{< /admonition >}}

Loki can optionally use Apache Kafka, or a Kafka-protocol-compatible system, as a durable buffer on the write path. When you enable Kafka-based ingestion, the write path changes: the distributor writes log streams as Kafka records to a configured topic, instead of, or in addition to, pushing them directly to ingesters over gRPC.

Each ingester consumes from exactly one Kafka partition, determined by its position in the partition ring. This decouples ingestion durability from ingester availability, because Kafka buffers writes while an ingester is restarting or unavailable.

Enabling Kafka-based ingestion primarily changes the write path. The read path still works the same way, but the querier must be configured to look up ingesters using the partition ring instead of the classic hash ring. For full details, including configuration, monitoring, and migration guidance, refer to [Kafka-based ingestion](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/kafka/).

## Read path

On a high level, the read path in Loki works as follows:

1. The query frontend receives an HTTP GET request with a LogQL query.
1. The query frontend splits the query into sub-queries and passes them to the query scheduler (or queues them internally if no scheduler is deployed).
1. The querier pulls sub-queries from the scheduler.
1. The querier passes the query to all ingesters for in-memory data.
1. The ingesters return in-memory data matching the query, if any.
1. The querier also queries the backing store for the overlapping time range, bounded by the `query_ingesters_within` setting, running both lookups together rather than waiting on the ingester result.
1. The querier iterates over all received data and deduplicates, returning the result of the sub-query to the query frontend.
1. The query frontend waits for all sub-queries of a query to be finished and returned by the queriers.
1. The query frontend merges the individual results into a final result and returns it to the client.

Refer to [Components](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/components/) for a more detailed description of the components involved in the read path.


## Multi-tenancy

All data, both in memory and in long-term storage, may be partitioned by a
tenant ID, pulled from the `X-Scope-OrgID` HTTP header in the request when Grafana Loki
is running in multi-tenant mode. When Loki is **not** in multi-tenant mode, the
header is ignored and the tenant ID is set to the value of the `no_auth_tenant`
configuration option (default `fake`), which will appear in the index and in
stored chunks.
