---
title: Helm chart components
menuTitle: Helm chart components
description: A short introduction to the components installed with the Loki Helm Chart.
aliases:
  - ../../../installation/helm/concepts/
weight: 100
keywords:
  - dashboards
  - gateway
  - caching
---

# Helm chart components

This section describes the components installed by the Helm Chart.
For the ports and protocols these components use, refer to [Loki network ports](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/network-ports/).

## 3 methods of deployment

The Loki chart supports three methods of deployment:

- [Monolithic](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-monolithic/)
- [HA Monolithic](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-ha-monolithic/)
- [Microservice](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-microservices/)

By default, the chart installs in [Monolithic](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-monolithic/) mode (`deploymentMode: Monolithic`). For production at scale, we recommend deploying Loki in *microservices* (`deploymentMode: Distributed`) mode, or in *HA Monolithic* mode for high availability with less operational complexity. Both Monolithic and HA Monolithic use `deploymentMode: Monolithic`; HA Monolithic is a configuration pattern (multiple replicas and HA-oriented settings) rather than a separate `deploymentMode` value. To understand the differences between deployment methods, see the [Loki deployment modes](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/deployment-modes/) documentation.

{{< admonition type="note" >}}
Simple Scalable Deployment (SSD) mode was removed in Loki 4.0. HA Monolithic and Microservices are the replacements for SSD. If you are upgrading from SSD mode, migrate to [distributed mode](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/migrate/ssd-to-distributed/) or [HA monolithic mode](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/migrate/ssd-to-ha-monolithic/) before upgrading to Loki 4.0.
{{< /admonition >}}

## Zone-aware replication

When deploying in [microservices](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-microservices/) mode, the chart enables **zone-aware replication** for ingesters by default (`ingester.zoneAwareReplication.enabled: true`). This creates three ingester StatefulSets (zone-a, zone-b, zone-c) and requires enabling the `rollout-operator` subchart (`rollout_operator.enabled: true`, disabled by default) for coordinated zone rollouts. Zone-aware replication allows multiple ingesters within a single zone to be shut down and restarted simultaneously during rollouts, while the remaining two zones guarantee at least one copy of the data. The ruler also receives zone-awareness flags when ingester zone-aware replication is enabled, so that ruler queries respect zone-aware read consistency.

To disable zone-aware replication (for example, in a development or test environment):

```yaml
ingester:
  zoneAwareReplication:
    enabled: false
```

If you deploy Loki using the jsonnet ([ksonnet](https://github.com/grafana/loki/tree/main/production/ksonnet)) method instead of the Helm chart, refer to [Speed up ingester rollout using zone awareness](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/zone-ingesters/), which describes the equivalent `multi_zone_ingester_*` jsonnet configuration.

## Pattern ingester

The chart includes an optional **pattern ingester** component (`patternIngester`) for detecting and extracting log patterns. It is disabled by default (`patternIngester.enabled: false`, `replicas: 0`). In Distributed mode (`deploymentMode: Distributed`), enable the standalone workload with:

```yaml
deploymentMode: Distributed
patternIngester:
  enabled: true
  replicas: 1
loki:
  pattern_ingester:
    enabled: true
```

Outside of Distributed mode, enable it via Loki configuration only:

```yaml
loki:
  pattern_ingester:
    enabled: true
```

## Overrides exporter

The **overrides exporter** (`overridesExporter`) is an optional component that exposes per-tenant configuration overrides as Prometheus metrics. It is disabled by default (`overridesExporter.enabled: false`). Enable it when you need visibility into tenancy-level limit settings.

## Ruler dedicated query path

By default, ruler alert and recording rule evaluations share the same querier and query-frontend components that serve user and Grafana queries. In Distributed mode, you can isolate ruler queries onto a dedicated query path by setting `ruler.remoteEvaluationDedicatedQueryPath: true`. This deploys three additional components:

- `ruler-querier`: A querier instance dedicated to ruler evaluations.
- `ruler-query-frontend`: A query-frontend instance dedicated to ruler evaluations.
- `ruler-query-scheduler`: A query-scheduler instance dedicated to ruler evaluations.

When enabled, the chart configures the ruler to use `remote` evaluation mode and routes its queries through the dedicated path. This prevents heavy ruler workloads from affecting interactive query latency.

## Bloom filters (deprecated)

[Bloom filters](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/bloom-filters/) are deprecated and will be removed in a future release.

The chart includes support for **bloom filters** through three components:

- `bloomGateway`: Serves bloom filter queries
- `bloomPlanner`: Plans bloom filter build jobs
- `bloomBuilder`: Builds bloom filters

All three are disabled by default (replicas set to 0). Enable bloom filters in the Loki configuration (`loki.bloom_build.enabled: true`, `loki.bloom_gateway.enabled: true`) and set non-zero replica counts for the corresponding components.

## Data objects and logline index (experimental)

The chart includes two sets of experimental components for Loki 4.0 and later. Both require a Loki 4.0 or later image; the chart fails to render if the image tag is below 4.0.0. All components below are disabled by default.

**Data objects**: `dataobjBuilder` writes data objects, `dataobjCompactionPlanner` plans compaction of those data objects, and `dataobjCompactionWorker` executes the compaction tasks.

**Logline index**: `loglineIndexBuilder` builds logline indexes, `loglineScheduler` plans index compaction jobs and handles retention, and `loglineCompactor` executes the compaction jobs.

These components are experimental: their configuration values and behavior may change in minor chart releases.

## Monitoring Loki

The Loki Helm chart includes built-in monitoring resources that can be enabled:

- **ServiceMonitor** (`monitoring.serviceMonitor.enabled`): Creates Prometheus Operator ServiceMonitor resources for scraping Loki metrics.
- **Recording rules** (`monitoring.rules.enabled`): Creates a PrometheusRule resource with loki-mixin recording rules.
- **Alert rules** (`monitoring.alerts.enabled`): Creates a PrometheusRule resource with alerts such as `LokiRequestErrors`, `LokiRequestPanics`, and `LokiRequestLatency`.
- **Dashboards** (`monitoring.dashboards.enabled`): Creates ConfigMaps containing Grafana dashboards for monitoring Loki.

These built-in monitoring resources are disabled by default. For comprehensive cluster-wide observability, use the [Kubernetes monitoring Helm chart](https://github.com/grafana/k8s-monitoring-helm). See [Monitoring](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/monitor-and-alert/) for details.

{{< admonition type="note" >}}
For comprehensive cluster-wide observability, Grafana Labs recommends the [Kubernetes monitoring Helm chart](https://github.com/grafana/k8s-monitoring-helm). The Loki chart still provides optional built-in Prometheus Operator resources under `monitoring.*`; only the former `monitoring.selfMonitoring` / Grafana Agent integration has been removed.
{{< /admonition >}}

## Canary

This chart installs the [Loki Canary app](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/loki-canary/) by default. This is another tool to verify the Loki deployment is in a healthy state. It can be disabled by setting `lokiCanary.enabled=false`.

## Gateway

By default and inspired by Grafana's [Tanka setup](https://github.com/grafana/loki/blob/main/production/ksonnet/loki), the chart
installs the gateway component, which is an nginx reverse proxy that exposes the Loki API and automatically proxies requests to the correct
Loki components (write path or read path in Distributed mode, or the single instance in Monolithic mode).
You can expose Loki either through `gateway.ingress` (with `gateway.enabled: true`) or through the top-level `ingress` key (with `gateway.enabled: false`), but not both.
If the gateway is enabled, Grafana and log shipping agents, such as Grafana Alloy, should be configured to use the gateway.
If NetworkPolicies are enabled, they are more restrictive if the gateway is enabled.

An experimental Envoy-based gateway implementation is also available. Set `gateway.type: envoy` to use it instead of nginx. The Envoy gateway provides the same Loki API routing and deployment-mode support as the nginx gateway, with additional authentication options (JWT validation, client certificate mapping). Its configuration values under `gateway.envoyConfig` may change in minor chart releases. See the chart's [README](https://github.com/grafana-community/helm-charts/tree/main/charts/loki#gateway-proxy) for full Envoy gateway documentation.

Neither gateway routes Loki's operational endpoints (`/flush`, `/ingester/*`, `/ring` and per-component ring pages, `/memberlist`, `/config`), since Loki does not check tenants on them. With `loki.tenants` set, the Loki UI under `/ui/` is likewise only routed for a dedicated gateway admin (`gateway.admin`), since the UI itself has no per-tenant authorization. See the chart's [README](https://github.com/grafana-community/helm-charts/tree/main/charts/loki#gateway-admin) for full configuration details.

## Caching

By default, the chart deploys Memcached-based **chunks cache** (`chunksCache.enabled: true`) and **results cache** (`resultsCache.enabled: true`). To use an externally managed Memcached instead, disable the built-in caches and point `chunksCache.addresses` / `resultsCache.addresses` at your service. See [caching](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/caching/) for tuning guidance.

## StatefulSet persistence

Several components in this chart run as Kubernetes StatefulSets. Which StatefulSets are rendered depends on the deployment mode: `singleBinary` in Monolithic mode and `ingester` in Distributed mode. All use `kind: StatefulSet` by default. Some Helm values map to StatefulSet fields that Kubernetes treats as immutable after the StatefulSet is created, such as storage class, persistent volume claim (PVC) size, access modes, and `podManagementPolicy`. If you change one of these values and run `helm upgrade`, the upgrade can fail.

For a few of these values, including PVC size and `podManagementPolicy`, you can set `*.statefulSetRecreateJob.enabled` on a Loki component. This runs an experimental job before the upgrade that deletes the StatefulSet but keeps its pods and PVCs, so no data is lost. The job does not handle other changes, such as storage class or access modes. Those still require a manual migration.

For the full list of affected values, which components render StatefulSets in each deployment mode, and how the recreate job works, see the "StatefulSet immutability" section of the [chart's README](https://github.com/grafana-community/helm-charts/tree/main/charts/loki#statefulset-immutability) on GitHub.
