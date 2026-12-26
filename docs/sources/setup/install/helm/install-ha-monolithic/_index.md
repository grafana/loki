---
title: Install the HA monolithic Helm chart
menuTitle: Install HA monolithic Loki
description: Installing Loki in highly available (HA) monolithic mode using the Helm chart.
aliases:
  - ../../../installation/helm/scalable/
  - ../../../installation/helm/install-scalable/
weight: 200
keywords:
  - helm
  - ha-monolithic
  - high-availability
---

# Install the HA monolithic Helm chart

This Helm Chart installation deploys Grafana Loki in [HA monolithic mode](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/deployment-modes/#ha-monolithic-mode) within a Kubernetes cluster. HA monolithic mode runs multiple replicas of the single-binary Loki process behind a load balancer, giving you high availability without the operational complexity of microservices.

{{< admonition type="note" >}}
As of March 16, 2026, the Loki Helm Chart is being maintained by Grafana Champions and the Grafana Community in the [Grafana-community/helm-charts repository](https://github.com/grafana-community/helm-charts). Please open issues and pull requests for the chart against the Grafana-community repo.
{{< /admonition >}}

{{< admonition type="tip" >}}
With the move to the Grafana-community repository, the chart numbering has changed. Major version updates signal breaking changes in the chart. For more information, refer to the [README](https://github.com/grafana-community/helm-charts/blob/main/charts/loki/README.md#upgrading).
{{< /admonition >}}

## Prerequisites

- Helm 3 or above. See [Installing Helm](https://helm.sh/docs/intro/install/).
- Kubernetes 1.25 or later.
- A running Kubernetes cluster.
- A managed or self-hosted object storage service (for example, AWS S3, Google Cloud Storage, or Azure Blob Storage). Unlike a single-replica [monolithic](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-monolithic/) deployment, HA monolithic requires object storage; it can't use filesystem storage, because every replica must read and write the same data.

## Does HA monolithic deployment fit my purpose?

| | HA Monolithic |
|---|---|
| Durability | ✅ |
| High availability | ✅ |
| Separation of execution paths | ❌ |
| Operational complexity | 🟧 medium |
| Scalability | 🟧 medium |

If you need fine-grained, per-component scaling, use [microservices mode](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-microservices/) instead. Refer to [Comparison of deployment modes](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/deployment-modes/#comparison-of-deployment-modes) for the full comparison, including single-replica monolithic and microservices modes.

## Configuration requirements

To run Loki in HA monolithic mode, your deployment must meet the following requirements. The Helm chart handles some of these automatically when you set `singleBinary.replicas` to 3 or more; others you must configure yourself.

1. **Run every instance with `-target=all`.** The chart's `singleBinary` component always runs with this target, so this is automatic.
1. **Shared object storage.** All replicas must read from and write to the same object storage bucket for chunk data, and, if you use the ruler, a separate bucket for ruler data. You must configure this yourself; see [Object Storage Configuration](#object-storage-configuration) below.
1. **Memberlist for ring state.** The chart automatically configures the `memberlist` block and `common.ring.kvstore.store: memberlist` so that every replica discovers the others and shares ring state.
1. **Replication factor of 3.** Set `loki.commonConfig.replication_factor: 3` and run **at least three** replicas, so that the cluster tolerates the loss of one instance without losing quorum.
1. **A load balancer in front of all instances.** The chart's Loki Gateway (NGINX) Service routes push and query traffic to all replicas; you don't need to configure this yourself.
1. **A persistent volume per replica.** Each replica needs its own volume for the write-ahead log (WAL), ring tokens, and compactor working directory. Replicas must never share a volume. The chart's `singleBinary` StatefulSet already provisions one `PersistentVolumeClaim` per replica through `volumeClaimTemplates`, so this is automatic as long as `singleBinary.persistence.enabled` is `true` (the default).

   {{< admonition type="note" >}}
   `singleBinary.persistence.enableStatefulSetAutoDeletePVC` defaults to `false`, so PVCs for the `singleBinary` StatefulSet are retained, not automatically deleted, when the StatefulSet is deleted or scaled down. This is the safer default for HA monolithic: it protects the WAL and ring tokens of the remaining replicas from an accidental scale-down. Set `singleBinary.persistence.enableStatefulSetAutoDeletePVC: true` only if you intentionally want PVCs removed when you scale down.
   {{< /admonition >}}

   The chart defaults `singleBinary.persistence.size` to `10Gi`. Size it for your expected ingestion rate and retention of in-flight data; the production examples in this guide use `30Gi` as a starting point.

{{< admonition type="note" >}}
A HA monolithic deployment doesn't need a dedicated main/worker compactor split to run correctly. By default, `compactor.horizontal_scaling_mode` is `disabled`, so the compactor on each replica elects a single active instance through the ring automatically. Main/worker compactor scaling is an optional, experimental feature for scaling the log-deletion workload specifically; refer to [Operate the HA monolithic deployment](#operate-the-ha-monolithic-deployment) below.
{{< /admonition >}}

## Deploy with at least 3 replicas

Deploying the Helm chart with 3 or more replicas deploys the following components:

- Loki (3 replicas)
- Loki Canary (1 DaemonSet)
- Loki Gateway (1 nginx replica)
- Chunks cache (1 StatefulSet)
- Results cache (1 StatefulSet)

Create the configuration file `values.yaml`:

```yaml
loki:
  commonConfig:
    replication_factor: 3
  schemaConfig:
    configs:
      - from: "2024-04-01"
        store: tsdb
        object_store: s3
        schema: v13
        index:
          prefix: loki_index_
          period: 24h
  storage:
    use_thanos_objstore: true
    bucketNames:
      chunks: <CHUNKS-BUCKET>
      ruler: <RULER_BUCKET>
    object_store:
      type: s3
      s3:
        endpoint: <S3-ENDPOINT>
        region: <S3-REGION>
        access_key_id: <KEY-ID>
        secret_access_key: <ACCESS-KEY>
  pattern_ingester:
    enabled: true
  rulerConfig:
    enable_api: true
  limits_config:
    allow_structured_metadata: true
    volume_enabled: true

deploymentMode: Monolithic

singleBinary:
  replicas: 3
```

{{< admonition type="note" >}}
`allow_structured_metadata`, `volume_enabled`, and `rulerConfig.enable_api` are all `true` by default. They're shown explicitly here for clarity, but you don't need to set them unless you want to override them.
{{< /admonition >}}

Update `commonConfig.replication_factor` and `singleBinary.replicas` together, and keep both at 3 or more. This configuration uses S3-compatible object storage; replace the placeholders with your own S3-compatible endpoint and credentials. For production deployments, configure an external object storage provider such as AWS S3, GCS, or Azure Blob Storage, as shown in [Object Storage Configuration](#object-storage-configuration).

{{< admonition type="tip" >}}
When the number of healthy ingesters equals the replication factor, as with 3 replicas and a replication factor of 3, each ingester receives every shard of a stream. The memory-usage trade-off described in [Considerations for monolithic deployments](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/automatic-stream-sharding/#considerations-for-monolithic-deployments) then applies to each replica. Adding replicas beyond the replication factor lets Loki place shards on different sets of ingesters, but the distribution isn't guaranteed to be uniform. Refer to [Automatic stream sharding](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/automatic-stream-sharding/) for general tuning guidance.
{{< /admonition >}}

## Object Storage Configuration

We recommend configuring Loki with an object storage provider for production deployments. The following examples show how to configure Loki with different object storage providers:

{{< admonition type="caution" >}}
When deploying Loki using S3 Storage **DO NOT** use the default bucket names; `chunk`, `ruler` and `admin`. Choose a unique name for each bucket. For more information see the following [security update](https://grafana.com/blog/2024/06/27/grafana-security-update-grafana-loki-and-unintended-data-write-attempts-to-amazon-s3-buckets/).
{{< /admonition >}}

{{< collapse title="S3" >}}

```yaml
loki:
  commonConfig:
    replication_factor: 3
  schemaConfig:
    configs:
      - from: "2024-04-01"
        store: tsdb
        object_store: s3
        schema: v13
        index:
          prefix: loki_index_
          period: 24h
  pattern_ingester:
    enabled: true
  rulerConfig:
    enable_api: true
  limits_config:
    allow_structured_metadata: true
    volume_enabled: true
    retention_period: 672h # 28 days retention

  storage:
    use_thanos_objstore: true
    bucketNames:
      chunks: <Your S3 bucket for chunks, for example, `loki-dev-chunks`>
      ruler: <Your S3 bucket for ruler, for example, `loki-dev-ruler`>
    object_store:
      type: s3
      s3:
        # AWS endpoint URL, or the endpoint of your S3-compatible storage
        endpoint: <your-endpoint>
        # AWS region where the S3 bucket is located
        region: <your-region>
        # Access key for your S3-compatible storage
        access_key_id: <your-access-key-id>
        # Secret key for your S3-compatible storage
        secret_access_key: <your-secret-access-key>
        # Allows insecure (HTTP) connections (true/false)
        insecure: false

deploymentMode: Monolithic

singleBinary:
  replicas: 3
  persistence:
    storageClass: gp2
    accessModes:
      - ReadWriteOnce
    size: 30Gi
```

{{< /collapse >}}

{{< collapse title="Azure" >}}

```yaml
loki:
  commonConfig:
    replication_factor: 3
  schemaConfig:
    configs:
      - from: "2024-04-01"
        store: tsdb
        object_store: azure
        schema: v13
        index:
          prefix: loki_index_
          period: 24h
  pattern_ingester:
    enabled: true
  rulerConfig:
    enable_api: true
  limits_config:
    allow_structured_metadata: true
    volume_enabled: true
    retention_period: 672h # 28 days retention

  storage:
    use_thanos_objstore: true
    bucketNames:
      chunks: <Your Azure container for chunks, for example, `loki-dev-chunks`>
      ruler: <Your Azure container for ruler, for example, `loki-dev-ruler`>
    object_store:
      type: azure
      azure:
        # Name of the Azure Blob Storage account
        account_name: <your-account-name>
        # Key associated with the Azure Blob Storage account
        account_key: <your-account-key>

deploymentMode: Monolithic

singleBinary:
  replicas: 3
  persistence:
    storageClass: managed-csi
    accessModes:
      - ReadWriteOnce
    size: 30Gi
```

{{< /collapse >}}

To configure other storage providers, refer to [Configure storage](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/configure-storage/) and the [Helm Chart Reference](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/reference/).

## Deploy the Helm chart

### OCI registry (recommended)

OCI registries are the preferred way to install the chart, because they implement unified storage, distribution, and improved security.

1. Install or upgrade the Loki deployment:

   - To install:

     ```bash
     helm install --values values.yaml loki oci://ghcr.io/grafana-community/helm-charts/loki -n loki --create-namespace
     ```

   - To upgrade:

     ```bash
     helm upgrade --values values.yaml loki oci://ghcr.io/grafana-community/helm-charts/loki -n loki
     ```

1. Verify that Loki is running:

   ```bash
   kubectl get pods -n loki
   ```

### HTTP registry (alternative)

1. Add the [Grafana Community chart repository](https://github.com/grafana-community/helm-charts) to Helm:

   ```bash
   helm repo add grafana-community https://grafana-community.github.io/helm-charts
   ```

1. Update the chart repository:

   ```bash
   helm repo update
   ```

1. Install or upgrade the Loki deployment:

   - To install:

     ```bash
     helm install --values values.yaml loki grafana-community/loki -n loki --create-namespace
     ```

   - To upgrade:

     ```bash
     helm upgrade --values values.yaml loki grafana-community/loki -n loki
     ```

1. Verify that Loki is running:

   ```bash
   kubectl get pods -n loki
   ```

## Verify the deployment

1. Open the ring page (`/ring`) of one instance, for example by port-forwarding to one of the `singleBinary` Pods. Verify that all replicas are registered and in an `ACTIVE` state.
1. Push a log line through the Loki Gateway Service and query it back. If multi-tenancy is enabled, use a test tenant.
1. Check the logs of all replicas for errors:

   ```bash
   kubectl logs -n loki -l app.kubernetes.io/component=single-binary --all-containers
   ```

## Operate the HA monolithic deployment

- Restart replicas one at a time and wait until a replica is `Ready` before restarting the next one. The `singleBinary` StatefulSet's default `RollingUpdate` strategy does this automatically. The chart also enables a `PodDisruptionBudget` for the `singleBinary` component by default (`singleBinary.podDisruptionBudget.enabled: true`), which helps prevent voluntary disruptions, such as node drains, from taking down a quorum of replicas at once.
- The compactor on each replica elects a single active instance through the ring automatically; you don't need to configure anything for this to work correctly. If you need to scale the log-deletion workload specifically, refer to [Horizontal scaling of Compactor](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/storage/compactor-horizontal-scaling/) for the main/worker compactor pattern. This chart doesn't provide a built-in way to designate one replica as the main compactor, because all `singleBinary` replicas share the same StatefulSet spec; you would need a custom workaround, such as a startup script that checks the replica's ordinal.
- For a non-Helm reference architecture that includes the main/worker compactor pattern, refer to the [Loki HA Monolithic Docker Compose example](https://github.com/grafana/loki/tree/main/examples/ha-monolithic).

## Next Steps

* Configure an agent to [send log data to Loki](https://grafana.com/docs/loki/<LOKI_VERSION>/send-data/).
* [Monitor the Loki deployment](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/monitor-and-alert/), using the recommended Kubernetes monitoring Helm chart.
