---
menuTitle: Hash rings
title: Consistent hash rings
description: Describes how the Loki architecture uses consistent hash rings.
weight: 800
aliases:
    - ../fundamentals/architecture/rings
---
# Consistent hash rings

[Consistent hash rings](https://en.wikipedia.org/wiki/Consistent_hashing)
are incorporated into Loki cluster architectures to

- aid in the sharding of log lines
- implement high availability
- ease the horizontal scale up and scale down of clusters.
There is less of a performance hit for operations that must rebalance data.

Hash rings connect instances of a single type of component when

- there are multiple Loki instances in [HA monolithic deployment mode](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/deployment-modes/#ha-monolithic-mode)
- there are multiple instances of one type of component in [microservices deployment mode](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/deployment-modes/#microservices-mode)

Not all Loki components are connected by hash rings.

These components are always connected into a hash ring:

- distributors
- ingesters
- compactors

These components are connected into a hash ring only when a related feature is enabled, which Grafana Labs recommends doing in any deployment that runs more than one replica of the component:

- rulers, when `ruler.enable_sharding` is `true`
- query schedulers, when `query_scheduler.use_scheduler_ring` is `true`
- index gateway, when `index_gateway.mode` is `ring`

Loki also uses a few other, differently-shaped rings for specific features. These are covered in their own sections below:

- the **partition ring**, used by Kafka-based ingestion
- the **pattern ingester ring**, used by the experimental pattern ingester
- the **ingest limits ring**, used by the experimental ingest limits service

In an architecture that has three distributors and three ingesters defined,
the hash rings for these components connect the instances of same-type components.

![Distributor and ingester rings](../ring-overview.png "Distributor and ingester rings")

Each node in the ring represents an instance of a component.
All nodes in a ring share the same key-value store, which holds an entry for each node in that ring.
Nodes update the key-value store periodically to keep the contents consistent
across all nodes.
For each node, the key-value store entry holds:

- an ID of the component node
- component address, used by other nodes as a communication channel
- tokens, the set of hash positions on the ring that the node owns; tokens determine which data or work the node is responsible for
- state, the node's lifecycle status (`PENDING`, `JOINING`, `ACTIVE`, or `LEAVING`)
- the availability zone of the node, used for zone-aware replication
- a timestamp of the node's last heartbeat

## Configuring rings

Define [ring configuration](https://grafana.com/docs/loki/<LOKI_VERSION>/configure/#common) within the `common.ring` block.

Use the `memberlist` key-value store type unless there is
a compelling reason to use a different key-value store type.
`memberlist` uses a [gossip protocol](https://en.wikipedia.org/wiki/Gossip_protocol)
to propagate information to all the nodes
to guarantee the eventual consistency of the key-value store contents.

There are additional configuration options for distributor, ingester, ruler, compactor, query scheduler, and index gateway rings.
These options are for advanced, specialized use only.
These options are defined within the `distributor.ring` block for distributors,
the `ingester.lifecycler.ring` block for ingesters,
the `ruler.ring` block for rulers,
the `query_scheduler.scheduler_ring` block for query schedulers,
the `compactor.compactor_ring` block for compactors,
and the `index_gateway.ring` block for the index gateway.

## About the distributor ring

Distributors use the information in their key-value store
to keep a count of the quantity of distributors in the distributor ring.
The count further informs cluster limits.

## About the ingester ring

Ingester ring information in the key-value stores is used by distributors.
The information lets the distributors shard log lines,
determining which ingester or set of ingesters a distributor sends log lines to.

## About the query scheduler ring

By default, query schedulers are discovered using a static address configured on the query frontend and the querier worker, and do not use a ring.
Setting `query_scheduler.use_scheduler_ring` to `true` has query schedulers register themselves in a ring instead.
If no frontend address, scheduler address, or downstream URL is configured anywhere in your configuration, Loki automatically enables the scheduler ring for you.
Queriers and query frontends then use the information in the ring to discover all available query schedulers,
effectively creating a single queue that aids in balancing the query load.
For configuration details, refer to [Scheduler discovery using a ring](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/scalability/#scheduler-discovery-using-a-ring).

## About the compactor ring

Compactors use the information in the key-value store to identify
a single compactor instance that will be responsible for compaction.
The compactor is only enabled on the responsible instance,
despite the compactor target being on multiple instances.

In horizontally scalable compactor mode the `main` compactor  still uses the compactor ring for leader election. `worker` compactors do not join that ring or receive work through it, since they connect to the main compactor using the configured `common.compactor_grpc_address`.

## About the ruler ring

The ruler ring is used to determine which rulers evaluate which rule groups.
The ring is only used when rule group sharding is enabled by setting `ruler.enable_sharding` to `true`,
which is recommended for any deployment running more than one ruler.

## About the index gateway ring

The index gateway ring is used to determine which gateway is responsible for which tenant's indexes when queried by rulers or queriers.
The ring is only used when the index gateway runs in `ring` mode (`index_gateway.mode: ring`); in the default `simple` mode, each index gateway instance handles requests for all tenants and no ring is used.

## About the partition ring

Kafka-based ingestion uses a separate **partition ring** instead of the classic hash ring described above.
The partition ring assigns each Kafka partition to exactly one ingester at a time, with no replication,
rather than distributing hash ranges across multiple replicas the way the classic ring does.
Ingesters, distributors, queriers, and rulers that participate in Kafka-based ingestion use the partition ring
to determine which ingester owns a given partition.
For details, including configuration and migration guidance, refer to [Kafka-based ingestion](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/kafka/).

## About the pattern ingester ring

The experimental pattern ingester maintains its own ring, separate from the ingester ring, so that the distributor
can discover available pattern ingester instances and tee log data to them independently of the ingester write path.
For details, refer to [Pattern ingester](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/components/#pattern-ingester).

## About the ingest limits ring

The experimental ingest limits service and ingest limits frontend each maintain their own ring.
The ring lets distributors discover and query the ingest limits frontend, which forwards per-tenant stream and
ingestion-rate limit checks to the ingest limits service before a write is accepted.
For details, refer to [Ingest Limits (experimental)](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/components/#ingest-limits-experimental).
