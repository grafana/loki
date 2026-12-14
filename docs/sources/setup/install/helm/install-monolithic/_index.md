---
title: Install the monolithic Helm chart
menuTitle: Install monolithic Loki
description: Installing Loki in monolithic, single-binary mode using the Helm chart.
aliases:
 - ../../../installation/helm/monolithic
 - ../../../installation/helm/install-monolithic/
weight: 100
---

# Install the monolithic Helm chart

This Helm Chart installation deploys Grafana Loki in [monolithic mode](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/deployment-modes/#monolithic-mode) within a Kubernetes cluster.

{{< admonition type="note" >}}
As of March 16, 2026, the Loki Helm Chart is being maintained by Grafana Champions and the Grafana Community in the [Grafana-community/helm-charts repository](https://github.com/grafana-community/helm-charts). Please open issues and pull requests for the chart against the Grafana-community repo.
{{< /admonition >}}

{{< admonition type="tip" >}}
With the move to the Grafana-community repository, the chart numbering has changed. Major version updates signal breaking changes in the chart. For more information, refer to the [README](https://github.com/grafana-community/helm-charts/blob/main/charts/loki/README.md#upgrading).
{{< /admonition >}}

{{< admonition type="note" >}}
As of community chart 12.0.0, `SingleBinary` was renamed to `Monolithic`. Set `deploymentMode: Monolithic` explicitly. The legacy value `SingleBinary` is still accepted but deprecated.
{{< /admonition >}}

## Prerequisites

- Helm 3 or above. See [Installing Helm](https://helm.sh/docs/intro/install/).
- Kubernetes 1.25 or later.
- A running Kubernetes cluster.

## Single Replica or Multiple Replicas

There are two ways to deploy Loki in monolithic mode:

1. **Single Replica**: Run Loki with a single replica. This mode is useful for testing and development or if you are planning to run Loki as a meta-monitoring system.
2. **Multiple Replicas**: Run Loki with multiple replicas. This mode is useful for high availability. This mode is less economical than microservice mode, but it is simpler to operate. We recommend running at least three replicas for high availability.

Once you have selected how many replicas you would like to deploy, choose the appropriate `values.yaml` configuration file below and then continue with the deployment steps.

### Single Replica

Deploying the Helm chart with a single replica deploys the following components:

- Loki (1 replica)
- Loki Canary (1 DaemonSet)
- Loki Gateway (1 nginx replica)
- Chunks cache (1 StatefulSet)
- Results cache (1 StatefulSet)

Create the configuration file `values.yaml`:

{{< admonition type="note" >}}
You must specify `commonConfig.replication_factor: 1` if you are only using 1 replica, otherwise requests will fail.
{{< /admonition >}}

```yaml
loki:
  commonConfig:
    replication_factor: 1
  schemaConfig:
    configs:
      - from: "2024-04-01"
        store: tsdb
        object_store: filesystem
        schema: v13
        index:
          prefix: loki_index_
          period: 24h
  storage:
    type: filesystem
  pattern_ingester:
    enabled: true
  limits_config:
    allow_structured_metadata: true
    volume_enabled: true
  rulerConfig:
    enable_api: true

deploymentMode: Monolithic

singleBinary:
  replicas: 1
```

{{< admonition type="note" >}}
`allow_structured_metadata`, `volume_enabled`, and `rulerConfig.enable_api` are all `true` by default as of Loki 4.0. They're shown explicitly here for clarity, but you don't need to set them unless you want to override them.
{{< /admonition >}}

This configuration uses filesystem storage for convenience. For production deployments, configure an external object storage provider such as AWS S3, GCS, or Azure Blob Storage.

{{< admonition type="tip" >}}
A single-replica monolithic deployment runs a single ingester. Automatic stream sharding can't distribute a high-volume stream across multiple ingesters in this case, and each shard still adds a separate in-memory stream, which can increase memory usage during ingestion bursts. Refer to [Considerations for monolithic deployments](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/automatic-stream-sharding/#considerations-for-monolithic-deployments) for guidance on monitoring and tuning this trade-off.
{{< /admonition >}}

### Multiple Replicas  

Deploying the Helm chart with multiple replicas deploys the following components:

- Loki (3 replicas)
- Loki Canary (1 DaemonSet)
- Loki Gateway (1 nginx replica)
- Chunks cache (1 StatefulSet)
- Results cache (1 StatefulSet)

Create the configuration file `values.yaml`:

{{< admonition type="note" >}}
If you set the `singleBinary.replicas` value to 2 or more, this chart configures Loki to run a *single binary* in a replicated, highly available mode. When running replicas of a single binary, you must configure object storage.
{{< /admonition >}}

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
    type: s3
    bucketNames:
      chunks: <CHUNKS-BUCKET>
      ruler: <RULER_BUCKET>
    s3:
      endpoint: <S3-ENDPOINT>
      accessKeyId: <KEY-ID>
      secretAccessKey: <ACCESS-KEY>
  pattern_ingester:
    enabled: true
  limits_config:
    allow_structured_metadata: true
    volume_enabled: true
  rulerConfig:
    enable_api: true

deploymentMode: Monolithic

singleBinary:
  replicas: 3
```

In this configuration, update `commonConfig.replication_factor` and `singleBinary.replicas` to your desired number of replicas. This configuration uses S3-compatible object storage. Replace the placeholders with your own S3-compatible endpoint and credentials. For production deployments, configure an external object storage provider such as AWS S3, GCS, or Azure Blob Storage.

## Deploy the Helm chart

{{< admonition type="note" >}}
If this is the first time you have deployed the Loki Helm chart since the move to the Community managed Helm chart, note that the URL for the chart has changed. For more information see the [Upgrade to Community Helm chart](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/upgrade/upgrade-helm-to-community/).
{{< /admonition >}}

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

## Object Storage Configuration

We recommend configuring Loki with an object storage provider for production deployments. The following examples show how to configure Loki with different object storage providers:

{{< admonition type="note" >}}
As of chart 18.3.0, `singleBinary.persistence.enableStatefulSetAutoDeletePVC` defaults to `false` (it defaulted to `true` before). This means the persistent volume claims (PVCs) for the single-binary StatefulSet are retained, not automatically deleted, when the StatefulSet is deleted or scaled down. Set `singleBinary.persistence.enableStatefulSetAutoDeletePVC: true` in your values file to restore the old auto-delete behavior.
{{< /admonition >}}

{{< admonition type="caution" >}}
When deploying Loki using S3 Storage **DO NOT** use the default bucket names;  `chunk`, `ruler` and `admin`. Choose a unique name for each bucket. For more information see the following [security update](https://grafana.com/blog/2024/06/27/grafana-security-update-grafana-loki-and-unintended-data-write-attempts-to-amazon-s3-buckets/).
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
    type: s3
    bucketNames:
      chunks: <Your AWS bucket for chunk, for example, `aws-loki-dev-chunk`>
      ruler: <Your AWS bucket for ruler, for example, `aws-loki-dev-ruler`>
      admin: <Your AWS bucket for admin, for example, `aws-loki-dev-admin`>
    s3:
      # s3 URL can be used to specify the endpoint, access key, secret key, and bucket name this works well for S3 compatible storages or are hosting Loki on-premises and want to use S3 as the storage backend. Either use the s3 URL or the individual fields below (AWS endpoint, region, secret).
      s3: s3://access_key:secret_access_key@custom_endpoint/bucket_name
      # AWS endpoint URL
      endpoint: <your-endpoint>
      # AWS region where the S3 bucket is located
      region: <your-region>
      # AWS secret access key
      secretAccessKey: <your-secret-access-key>
      # AWS access key ID
      accessKeyId: <your-access-key-id>
      # AWS signature version (e.g., v2 or v4)
      signatureVersion: <your-signature-version>
      # Forces the path style for S3 (true/false)
      s3ForcePathStyle: false
      # Allows insecure (HTTP) connections (true/false)
      insecure: false
      # HTTP configuration settings
      http_config: {}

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
  limits_config:
    allow_structured_metadata: true
    volume_enabled: true
    retention_period: 672h # 28 days retention

  storage:
    type: azure
    azure:
      # Name of the Azure Blob Storage account
      accountName: <your-account-name>
      # Key associated with the Azure Blob Storage account
      accountKey: <your-account-key>
      # Comprehensive connection string for Azure Blob Storage account (Can be used to replace endpoint, accountName, and accountKey)
      connectionString: <your-connection-string>
      # Flag indicating whether to use Azure Managed Identity for authentication
      useManagedIdentity: false
      # Flag indicating whether to use a federated token for authentication
      useFederatedToken: false
      # Client ID of the user-assigned managed identity (if applicable)
      userAssignedId: <your-user-assigned-id>
      # Timeout duration for requests made to the Azure Blob Storage account (in seconds)
      requestTimeout: <your-request-timeout>
      # Domain suffix of the Azure Blob Storage service endpoint (e.g., core.windows.net)
      endpointSuffix: <your-endpoint-suffix>
    bucketNames:
      chunks: <Your Azure container for chunks, for example, `azure-loki-dev-chunks`>
      ruler: <Your Azure container for ruler, for example, `azure-loki-dev-ruler`>
      admin: <Your Azure container for admin, for example, `azure-loki-dev-admin`>

  rulerConfig:
    enable_api: true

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

To configure other storage providers, refer to the [Helm Chart Reference](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/reference/).

## Deploying the Loki Helm chart to a Production Environment

{{< admonition type="note" >}}
We are actively working on providing more guides for deploying Loki in production.
{{< /admonition >}}

We recommend running Loki at scale within a cloud environment like AWS, Azure, or GCP. The following guides will show you how to deploy a minimally viable production environment:

- [Deploy Loki on AWS](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/deployment-guides/aws/)
- [Deploy Loki on Azure](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/deployment-guides/azure/)
- [Deploy Loki on GCP](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/deployment-guides/gcp/)

## Next Steps

* Configure an agent to [send log data to Loki](https://grafana.com/docs/loki/<LOKI_VERSION>/send-data/).
* [Monitor the Loki deployment](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/monitor-and-alert/), using the recommended Kubernetes monitoring Helm chart.
