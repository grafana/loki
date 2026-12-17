---
menuTitle: Deployment modes
title: Loki deployment modes
description: Describes the three different Loki deployment models.
weight: 600
aliases:
    - ../fundamentals/architecture/deployment-modes
---
# Loki deployment modes

Loki is a distributed system consisting of many microservices. It also has a unique build model where all of those microservices exist within the same binary.

You can configure the behavior of the single binary with the `-target` command-line flag to specify which microservices will run on startup. You can further configure each of the components in the `loki.yaml` file.

Because Loki decouples the data it stores from the software which ingests and queries it, you can easily redeploy a cluster under a different mode as your needs change, with minimal or no configuration changes.

## Comparison of deployment modes

| | [Monolithic](#monolithic-mode) | [HA Monolithic](#ha-monolithic-mode) | [Microservices](#microservices-mode) |
|---|---|---|---|
| Durability | ✅ | ✅ | ✅ |
| High availability | ❌ | ✅ | ✅ |
| Separation of execution paths | ❌ | ❌ | ✅ |
| Operational complexity | 🟩 low  | 🟧 medium| 🟥 high |
| Scalability | 🟥 low | 🟧 medium | 🟩 high |

## Monolithic mode

Sometimes also referred to as **single-binary** deployment.

The simplest mode of operation is the monolithic deployment mode. You enable monolithic mode by setting the `-target=all` command line parameter. This mode runs all of Loki’s microservice components inside a single process as a single binary or Docker image.

{{< mermaid >}}
flowchart LR
    subgraph binary ["Loki Binary (-target=all)"]
        Distributor --> Ingester
        QueryFrontend["Query Frontend"] --> Querier
        Ruler
        Compactor
    end
    Ingester -->|"write"| Storage[("Object storage")]
    Storage -->|"read"| Querier
    Ruler <-->|"rule storage"| Storage
    Compactor <-->|"compacts index"| Storage
{{< /mermaid >}}

Monolithic mode is useful for getting started quickly to experiment with Loki, as well as for small read/write volumes of up to approximately 20GB per day.

Query parallelization is limited by the number of instances and the setting `max_query_parallelism` which is defined in the `loki.yaml` file.

## HA Monolithic mode

Sometimes also referred to as **HA single-binary** deployment. This mode replaces Simple Scalable Deployment (SSD) mode, which was removed in Loki 4.0.

HA monolithic mode sits between [monolithic mode](#monolithic-mode) and [microservices mode](#microservices-mode): it provides high availability and moderate horizontal scalability without the operational complexity of managing individual microservices.
If you need fine-grained, per-component scaling, use microservices mode instead.

{{< mermaid >}}
flowchart TB
    LB["Load balancer"]

    subgraph instances [" "]
        direction LR

        subgraph instance1 ["Instance 1: Loki Binary (-target=all, main compactor)"]
            direction TB
            Distributor1["Distributor"] --> Ingester1["Ingester"]
            QueryFrontend1["Query<br/>Frontend"] --> Querier1["Querier"]
            Ruler1["Ruler"]
            Compactor1["Compactor<br/>(main)"]
        end

        subgraph instance2 ["Instance 2: Loki Binary (-target=all, worker compactor)"]
            direction TB
            Distributor2["Distributor"] --> Ingester2["Ingester"]
            QueryFrontend2["Query<br/>Frontend"] --> Querier2["Querier"]
            Ruler2["Ruler"]
            Compactor2["Compactor<br/>(worker)"]
        end

        subgraph instance3 ["Instance 3: Loki Binary (-target=all, worker compactor)"]
            direction TB
            Distributor3["Distributor"] --> Ingester3["Ingester"]
            QueryFrontend3["Query<br/>Frontend"] --> Querier3["Querier"]
            Ruler3["Ruler"]
            Compactor3["Compactor<br/>(worker)"]
        end
    end

    LB --> instance1
    LB --> instance2
    LB --> instance3

    Compactor2 -.->|"compactor_grpc_address"| Compactor1
    Compactor3 -.->|"compactor_grpc_address"| Compactor1

    Ring[("Shared memberlist ring<br/>gossips membership & tokens for<br/>ingester, distributor, compactor, ruler")]
    instance1 -.-> Ring
    instance2 -.-> Ring
    instance3 -.-> Ring

    Storage[("<br/><br/>Shared object storage<br/><br/>")]
    instance1 --> Storage
    instance2 --> Storage
    instance3 --> Storage
{{< /mermaid >}}

You can horizontally scale a monolithic mode deployment to more instances by using a shared object store, and by configuring the [`ring` section](https://grafana.com/docs/loki/<LOKI_VERSION>/configure/#common) of the `loki.yaml` file to share cluster state between all instances.

### Configuration requirements

The following requirements must be met to run Loki in HA monolithic mode:

1. **Run every instance with `-target=all`.**
   All replicas use the single-binary target so that every process serves every component.

1. **Shared object storage.**
   All instances must read from and write to the same S3-compatible bucket (or equivalent) for chunk data and, if rulers are used, a separate bucket for ruler data.
   Local disk is only used for ephemeral caches and the write-ahead log (WAL).

1. **Memberlist for ring state.**
   Configure the `memberlist` block so that every instance knows the addresses of all other instances.
   Set `common.ring.kvstore.store: memberlist` so that all internal rings (ingester, distributor, and so on) use the shared memberlist cluster.

1. **Replication factor of 3.**
   Set `common.replication_factor: 3` and run **at least three** instances so that the cluster can tolerate the loss of one instance without data loss.

1. **Dedicated compactor instance.**
   Designate one instance as the main compactor by setting `compactor.horizontal_scaling_mode: main` on one instance and `worker` on all others. The address of the main compactor needs to be set in `common.compactor_grpc_address`.

   {{< admonition type="caution" >}}
   Compactor horizontal scaling is an experimental feature. A Worker instance fails to start with the error `no job runners registered` unless `compactor.retention_enabled: true` is also set. Refer to [Horizontal scaling of Compactor](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/storage/compactor-horizontal-scaling/) for full prerequisites and details.
   {{< /admonition >}}

1. **Load balancer in front of all instances.**
   Route all inbound push and query traffic to every replica in round-robin order.

If you run Loki on Kubernetes, refer to [Install the HA monolithic Helm chart](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-ha-monolithic/) for a complete Helm chart configuration. Otherwise, see the [Loki HA Monolithic example](https://github.com/grafana/loki/tree/main/examples/ha-monolithic) for a Docker Compose reference configuration.

## Microservices mode

Sometimes also referred to as **distributed** deployment.

The microservices deployment mode runs components of Loki as distinct processes. The microservices deployment is also referred to as a Distributed deployment. Each process is invoked specifying its `target`.
The common components are:

- Bloom Builder (deprecated)
- Bloom Gateway (deprecated)
- Bloom Planner (deprecated)
- Compactor
- Distributor
- Index Gateway
- Ingester
- Overrides Exporter
- Pattern Ingester
- Querier
- Query Frontend
- Query Scheduler
- Ruler

{{< admonition type="tip" >}}
You can see the complete list of targets for your version of Loki by running Loki with the flag `-list-targets`, for example:

```bash
docker run docker.io/grafana/loki:4.0.0 -config.file=/etc/loki/local-config.yaml -list-targets
```
{{< /admonition >}}

{{< mermaid >}}
flowchart LR
    Distributor --> Ingester
    Distributor -.->|"tee"| PatternIngester["Pattern Ingester"]
    Ingester -->|"write"| Storage[("Object storage")]
    QueryFrontend["Query Frontend"] --> QueryScheduler["Query Scheduler"]
    QueryScheduler --> Querier
    Querier --> IndexGateway["Index Gateway"]
    Storage -->|"read"| Querier
    IndexGateway --> Storage
    Compactor <-->|"compacts index"| Storage
    Ruler <-->|"rule storage"| Storage
{{< /mermaid >}}

Running components as individual microservices provides more granularity, letting you scale each component as individual microservices, to better match your specific use case.

Microservices mode deployments can be more efficient Loki installations. However, they are also the most complex to set up and maintain.

Microservices mode is only recommended for very large Loki clusters or for operators who need more precise control over scaling and cluster operations.

Microservices mode is designed for Kubernetes deployments.
The [`grafana/loki` Helm chart](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-microservices/) is available for deploying Loki in microservices mode.
