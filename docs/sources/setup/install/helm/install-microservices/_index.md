---
title: Install the microservice Helm chart
menuTitle: Install microservice Loki
description: Installing Loki in microservice mode using the Helm chart.
weight: 300
keywords: 
---

# Install the microservice Helm chart

This Helm Chart deploys Grafana Loki on Kubernetes.

{{< admonition type="note" >}}
As of March 16, 2026, the Loki Helm Chart is being maintained by Grafana Champions and the Grafana Community in the [Grafana-community/helm-charts repository](https://github.com/grafana-community/helm-charts). Please open issues and pull requests for the chart against the Grafana-community repo.
{{< /admonition >}}

{{< admonition type="tip" >}}
With the move to the Grafana-community repository, the chart numbering has changed. Major version updates signal breaking changes in the chart. For more information, refer to the [README](https://github.com/grafana-community/helm-charts/blob/main/charts/loki/README.md#upgrading).
{{< /admonition >}}

This Helm chart deploys Loki to run Loki in [microservice mode](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/deployment-modes/#microservices-mode) within a Kubernetes cluster. The microservices deployment is also referred to as a Distributed deployment. The microservices deployment mode runs components of Loki as distinct processes.

When you deploy with `deploymentMode: Distributed` and the replica settings shown in the examples below, the chart deploys the following components:

- **Compactor component** (1 replica): Compacts and processes stored data.
- **Distributor component** (3 replicas): Distributes incoming requests.
- **IndexGateway component** (2 replicas): Handles indexing.
- **Ingester component** (3 replicas): Handles ingestion of data. By default, the chart enables zone-aware replication for ingesters, creating three StatefulSets (zone-a, zone-b, zone-c) with one replica each when `ingester.replicas: 3`. The examples in this guide disable zone-aware replication (`ingester.zoneAwareReplication.enabled: false`) to simplify the development and testing setup; a single StatefulSet with 3 replicas is created instead. Production deployments should leave zone-aware replication enabled.
- **Querier component** (3 replicas): Processes queries.
- **QueryFrontend component** (2 replicas): Manages frontend queries.
- **QueryScheduler component** (2 replicas): Schedules queries.
- **Gateway** (1 nginx replica): Exposes the Loki API and proxies requests to the correct Loki components.
- **Loki Canary** (1 DaemonSet): Verifies the Loki deployment is in a healthy state.
- **Chunks cache** (1 replica): Caches chunks data using memcached.
- **Results cache** (1 replica): Caches query results using memcached.

{{< admonition type="note" >}}
Zone-aware replication is enabled by default for ingesters. This creates three ingester StatefulSets (one per zone) and requires the rollout-operator for safe multi-zone rollouts. Enable it with `rollout_operator.enabled: true` in your values.yaml (or install rollout-operator separately). The examples in this guide set `ingester.zoneAwareReplication.enabled: false` to simplify development and testing; omit this setting to keep the zone-aware default for production deployments.
{{< /admonition >}}

{{< admonition type="note" >}}
Microservices (distributed) mode requires object storage; filesystem storage is not supported for this deployment mode. The example below requires a real S3-compatible object storage endpoint.
{{< /admonition >}}

## Prerequisites

- Helm 3 or above. See [Installing Helm](https://helm.sh/docs/intro/install/).
- Kubernetes 1.25 or later.
- A running Kubernetes cluster. Production deployments using the default zone-aware replication for ingesters must have at least 3 nodes.

## Deploying the Helm chart for development and testing

{{< admonition type="note" >}}
If this is the first time you have deployed the Loki Helm chart since the move to the Community managed Helm chart, note that the URL for the chart has changed. For more information see the [Upgrade documentation](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/upgrade/upgrade-helm-to-6.x/).
{{< /admonition >}}

1. Add the [Grafana Community chart repository](https://github.com/grafana-community/helm-charts) to Helm:

   ```bash
   helm repo add grafana-community https://grafana-community.github.io/helm-charts
   ```

1. Update the chart repository:

   ```bash
   helm repo update
   ```

1. Create the configuration file `values.yaml`. The example below illustrates how to deploy Loki in microservices mode using S3-compatible object storage:

     ```yaml
     loki:
       schemaConfig:
         configs:
           - from: "2024-04-01"
             store: tsdb
             object_store: s3
             schema: v13
             index:
               prefix: loki_index_
               period: 24h
       ingester:
         chunk_encoding: snappy
       querier:
         # Default is 4, if you have enough memory and CPU you can increase, reduce if OOMing
         max_concurrent: 4
       pattern_ingester:
         enabled: true
       limits_config:
         allow_structured_metadata: true
         volume_enabled: true
       storage:
         type: s3
         bucketNames:
           chunks: <CHUNKS_BUCKET>
           ruler: <RULER_BUCKET>
         s3:
           endpoint: <S3_ENDPOINT>
           accessKeyId: <KEY_ID>
           secretAccessKey: <ACCESS_KEY>

     deploymentMode: Distributed

     ingester:
       replicas: 3 # To ensure data durability with replication
       zoneAwareReplication:
         enabled: false
     querier:
       replicas: 3 # Improve query performance via parallelism
       podDisruptionBudget:
         maxUnavailable: 2
     queryFrontend:
       replicas: 2
       podDisruptionBudget:
         maxUnavailable: 1
     queryScheduler:
       replicas: 2
     distributor:
       replicas: 3
       podDisruptionBudget:
         maxUnavailable: 2
     compactor:
       replicas: 1
     indexGateway:
       replicas: 2
       podDisruptionBudget:
         maxUnavailable: 1
     patternIngester:
       enabled: true
       replicas: 1

     backend:
       replicas: 0
     read:
       replicas: 0
     write:
       replicas: 0

     singleBinary:
       replicas: 0

     # This exposes the Loki gateway so it can be written to and queried externally
     gateway:
       service:
         type: LoadBalancer
     ```

1. Install or upgrade the Loki deployment.
     - To install:

        ```bash
       helm install --values values.yaml loki grafana-community/loki
       ```

     - To upgrade:

       ```bash
       helm upgrade --values values.yaml loki grafana-community/loki
       ```

1. Verify that Loki is running:

    ```bash
    kubectl get pods -n loki
    ```

    You should see output similar to the following:

    ```bash
      loki-canary-8thrx                      1/1     Running   0          167m
      loki-canary-h965l                      1/1     Running   0          167m
      loki-canary-th8kb                      1/1     Running   0          167m
      loki-chunks-cache-0                    2/2     Running   0          167m
      loki-compactor-0                       1/1     Running   0          167m
      loki-distributor-7c9bb8f4dd-bcwc5      1/1     Running   0          167m
      loki-distributor-7c9bb8f4dd-jh9h8      1/1     Running   0          167m
      loki-distributor-7c9bb8f4dd-np5dw      1/1     Running   0          167m
      loki-gateway-77bc447887-qgc56          1/1     Running   0          167m
      loki-index-gateway-0                   1/1     Running   0          167m
      loki-index-gateway-1                   1/1     Running   0          166m
      loki-ingester-0                        1/1     Running   0          167m
      loki-ingester-1                        1/1     Running   0          167m
      loki-ingester-2                        1/1     Running   0          167m
      loki-querier-bb8695c6d-bv9x2           1/1     Running   0          167m
      loki-querier-bb8695c6d-bz2rw           1/1     Running   0          167m
      loki-querier-bb8695c6d-z9qf8           1/1     Running   0          167m
      loki-query-frontend-6659566b49-528j5   1/1     Running   0          167m
      loki-query-frontend-6659566b49-84jtx   1/1     Running   0          167m
      loki-query-scheduler-f6dc4b949-fknfk   1/1     Running   0          167m
      loki-query-scheduler-f6dc4b949-h4nwh   1/1     Running   0          167m
      loki-results-cache-0                   2/2     Running   0          167m
    ```

## Object Storage Configuration

You must configure Loki with an object storage provider for production deployments. The following examples show how to configure Loki with different object storage providers:

{{< admonition type="caution" >}}
When deploying Loki using S3 Storage **DO NOT** use the default bucket names; `chunk` and `ruler`. Choose a unique name for each bucket. For more information see the following [security update](https://grafana.com/blog/2024/06/27/grafana-security-update-grafana-loki-and-unintended-data-write-attempts-to-amazon-s3-buckets/).
{{< /admonition >}}

{{< collapse title="S3" >}}

```yaml
# Example configuration for Loki with S3 storage

loki:
  schemaConfig:
    configs:
      - from: 2024-04-01
        store: tsdb
        object_store: s3
        schema: v13
        index:
          prefix: loki_index_
          period: 24h
  ingester:
    chunk_encoding: snappy
  pattern_ingester:
    enabled: true
  limits_config:
    allow_structured_metadata: true
    volume_enabled: true
    retention_period: 672h # 28 days retention
  querier:
    max_concurrent: 4

  storage:
    type: s3
    bucketNames:
      chunks: <CHUNKS_BUCKET>
      ruler: <RULER_BUCKET>
    s3:
      # s3 URL can be used to specify the endpoint, access key, secret key, and bucket name this works well for S3 compatible storage or if you are hosting Loki on-premises and want to use S3 as the storage backend. Either use the s3 URL or the individual fields below (AWS endpoint, region, secret).
      s3: s3://access_key:secret_access_key@custom_endpoint/bucket_name
      # AWS endpoint URL
      endpoint: <ENDPOINT>
      # AWS region where the S3 bucket is located
      region: <REGION>
      # AWS secret access key
      secretAccessKey: <SECRET_ACCESS_KEY>
      # AWS access key ID
      accessKeyId: <ACCESS_KEY_ID>
      # AWS signature version (e.g., v2 or v4)
      signatureVersion: <SIGNATURE_VERSION>
      # Forces the path style for S3 (true/false)
      s3ForcePathStyle: false
      # Allows insecure (HTTP) connections (true/false)
      insecure: false
      # HTTP configuration settings
      http_config: {}

deploymentMode: Distributed

ingester:
  replicas: 3
  zoneAwareReplication:
    enabled: false
querier:
  replicas: 3
  podDisruptionBudget:
    maxUnavailable: 2
queryFrontend:
  replicas: 2
  podDisruptionBudget:
    maxUnavailable: 1
queryScheduler:
  replicas: 2
distributor:
  replicas: 3
  podDisruptionBudget:
    maxUnavailable: 2
compactor:
  replicas: 1
indexGateway:
  replicas: 2
  podDisruptionBudget:
    maxUnavailable: 1
patternIngester:
  enabled: true
  replicas: 1

backend:
  replicas: 0
read:
  replicas: 0
write:
  replicas: 0

singleBinary:
  replicas: 0

```

{{< /collapse >}}

{{< collapse title="Azure" >}}

```yaml
# Example configuration for Loki with Azure Blob Storage

loki:
  schemaConfig:
    configs:
      - from: "2024-04-01"
        store: tsdb
        object_store: azure
        schema: v13
        index:
          prefix: loki_index_
          period: 24h
  ingester:
    chunk_encoding: snappy
  tracing:
    enabled: true
  pattern_ingester:
    enabled: true
  limits_config:
    allow_structured_metadata: true
    volume_enabled: true
    retention_period: 672h # 28 days retention
  querier:
    max_concurrent: 4

  storage:
    type: azure
    azure:
      # Name of the Azure Blob Storage account
      accountName: <ACCOUNT_NAME>
      # Key associated with the Azure Blob Storage account
      accountKey: <ACCOUNT_KEY>
      # Comprehensive connection string for Azure Blob Storage account (Can be used to replace endpoint, accountName, and accountKey)
      connectionString: <CONNECTION_STRING>
      # Flag indicating whether to use Azure Managed Identity for authentication
      useManagedIdentity: false
      # Flag indicating whether to use a federated token for authentication
      useFederatedToken: false
      # Client ID of the user-assigned managed identity (if applicable)
      userAssignedId: <USER_ASSIGNED_ID>
      # Timeout duration for requests made to the Azure Blob Storage account (in seconds)
      requestTimeout: <REQUEST_TIMEOUT>
      # Domain suffix of the Azure Blob Storage service endpoint (e.g., core.windows.net)
      endpointSuffix: <ENDPOINT_SUFFIX>
    bucketNames:
      chunks: <CHUNKS_BUCKET>
      ruler: <RULER_BUCKET>
deploymentMode: Distributed

ingester:
  replicas: 3
  zoneAwareReplication:
    enabled: false
querier:
  replicas: 3
  podDisruptionBudget:
    maxUnavailable: 2
queryFrontend:
  replicas: 2
  podDisruptionBudget:
    maxUnavailable: 1
queryScheduler:
  replicas: 2
distributor:
  replicas: 3
  podDisruptionBudget:
    maxUnavailable: 2
compactor:
  replicas: 1
indexGateway:
  replicas: 2
  podDisruptionBudget:
    maxUnavailable: 1

backend:
  replicas: 0
read:
  replicas: 0
write:
  replicas: 0

singleBinary:
  replicas: 0

```

{{< /collapse >}}

To configure other storage providers, refer to the [Helm Chart Reference](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/reference/).

## Gateway API

As an alternative to traditional Kubernetes Ingress, the Loki Helm chart supports [Gateway API](https://gateway-api.sigs.k8s.io/) routes. There are two independent options depending on whether you want to keep the nginx gateway or bypass it entirely.

### Option 1: Expose the nginx gateway via Gateway API

Use `gateway.route` to replace `gateway.ingress` with a Gateway API route that points to the nginx gateway. This keeps nginx as the proxy but exposes it through a Gateway API resource instead of a traditional Ingress.

```yaml
gateway:
  ingress:
    enabled: false  # disable traditional Ingress
  route:
    main:
      enabled: true
      kind: HTTPRoute
      parentRefs:
        - name: my-gateway
          namespace: gateway-namespace
      hostnames:
        - loki.example.com
```

### Option 2: Bypass nginx and route directly to Loki services

Use the top-level `route:` key (mutually exclusive with the top-level `ingress:`) to route Gateway API traffic directly to Loki services, bypassing nginx. The chart auto-generates path-based rules that route requests to the correct microservice components (distributor, query-frontend, ruler, compactor) when `deploymentMode: Distributed` is set.

```yaml
gateway:
  enabled: false

route:
  main:
    enabled: true
    kind: HTTPRoute
    parentRefs:
      - name: my-gateway
        namespace: gateway-namespace
    hostnames:
      - loki.example.com
```

For both options, if `apiVersion` is not set, the chart auto-detects the latest available Gateway API version installed in the cluster. Supported route kinds include `HTTPRoute`, `GRPCRoute`, `TCPRoute`, `TLSRoute`, and `UDPRoute`.

## Graceful distributor shutdown

For graceful distributor shutdown during rollouts or scale-down, set `distributor.shutdownDelay` (for example `90s`). On SIGTERM the distributor reports 503 on `/ready` for that duration so load balancers can drain connections before shutdown. Keep `distributor.terminationGracePeriodSeconds` greater than `shutdownDelay` plus `loki.server.graceful_shutdown_timeout` (default `5s`).

```yaml
distributor:
  shutdownDelay: 90s
  terminationGracePeriodSeconds: 120
```

## Deploying the Loki Helm chart to a Production Environment

{{< admonition type="note" >}}
We are actively working on providing more guides for deploying Loki in production.
{{< /admonition >}}

We recommend running Loki at scale within a cloud environment like AWS, Azure, or GCP. The below guides will show you how to deploy a minimally viable production environment.

- [Deploy Loki on AWS](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/deployment-guides/aws/)
- [Deploy Loki on Azure](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/deployment-guides/azure/)
- [Deploy Loki on GCP](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/deployment-guides/gcp/)

## Next Steps

* Configure an agent to [send log data to Loki](https://grafana.com/docs/loki/<LOKI_VERSION>/send-data/).
* [Monitor the Loki deployment](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/monitor-and-alert/), using the recommended Kubernetes monitoring Helm chart.
