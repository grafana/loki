---
title: Upgrade from the Loki Helm chart to the Community Helm chart
menuTitle: Upgrade to Community Helm chart
description: Upgrade from the Loki repository Helm chart (6.x) to the Grafana Community Helm chart.
weight: 399
aliases:
  - ../upgrade-to-community/
keywords:
  - upgrade
  - community
  - helm
---

# Upgrade from the Loki Helm chart to the Community Helm chart

The Loki Helm chart has moved from the [Loki repository](https://github.com/grafana/loki) to the [Grafana Community Helm Charts repository](https://github.com/grafana-community/helm-charts). Chart version 6.55.0 (appVersion 3.6.7) was the last release from the Loki repository. Chart version 22.6.0 (appVersion 3.7.11) is the current release from the community repository at the time this topic was last updated.

This guide walks you through upgrading from 6.55.0 to the current community chart version, which spans sixteen major chart versions (7 through 22), each with breaking changes.

{{< admonition type="warning" >}}
Grafana Enterprise Logs (GEL) support was removed from the community chart in version 8.0.0. If you are a GEL user, **do not migrate** to the community chart. The `grafana/loki` chart remains available for GEL users.
{{< /admonition >}}

{{< admonition type="caution" >}}
This upgrade spans several major versions with accumulated breaking changes. Test the upgrade in a non-production environment before applying it to production.
{{< /admonition >}}

## Prerequisites

Before you begin:

- Kubernetes 1.25 or later is required (enforced since chart version 7.0.0).
- Helm 3.x is required.
- Back up your current Helm release values:

  ```bash
  helm get values <RELEASE_NAME> -o yaml > backup-values.yaml
  ```

- Back up any persistent volumes and object store indexes.

## Update your Helm repository

The chart is now published to a different Helm repository and Open Container Initiative (OCI) registry.  The official Helm documentation now recommends using OCI registries as they implement unified storage, distribution, and improved security.

Old location for 6.x from the Loki repository:

```bash
helm repo add grafana https://grafana.github.io/helm-charts
helm upgrade <RELEASE_NAME> grafana/loki -f values.yaml
```

New location for 7.x and later from the community repository:

```bash
helm repo add grafana-community https://grafana-community.github.io/helm-charts
helm repo update
helm upgrade <RELEASE_NAME> grafana-community/loki -f values.yaml --version 22.6.0
```

Or if you are using OCI for 7.x and later:

```bash
helm upgrade <RELEASE_NAME> oci://ghcr.io/grafana-community/helm-charts/loki -f values.yaml --version 22.6.0
```

## Update your values file for breaking changes

The following sections describe every breaking change between chart versions 6.55.0 and 22.x, grouped by the major version that introduced each change. Review each section and update your values file accordingly.

{{< admonition type="caution" >}}
Check the Loki Helm Chart [README](https://github.com/grafana-community/helm-charts/tree/main/charts/loki#upgrading) for the latest changes and upgrade information. The Grafana Community is constantly improving the charts.
{{< /admonition >}}

### 6.x to 7.0: Kubernetes API cleanup

Support for deprecated Kubernetes APIs and PodSecurityPolicy has been removed. Kubernetes 1.25 or later is now required.

Remove the following from your values file:

```yaml
rbac:
  pspEnabled: false        # remove this key
  pspAnnotations: {}       # remove this key
```

The `rbac` section in 13.x only contains:

```yaml
rbac:
  sccEnabled: false
  sccAllowHostDirVolumePlugin: false
  namespaced: false
```

| If you have   | using   | update them to |
| ------------- | ------------- | ------------- |
| custom Ingress resources | `networking.k8s.io/v1beta1` | `networking.k8s.io/v1` |
| PodDisruptionBudget resources | `policy/v1beta1` | `policy/v1` |

### 7.x to 8.0: Enterprise support removed

Enterprise support is removed in the community Helm chart.

Remove the entire `enterprise` configuration section from your chart, including any `enterprise.*` keys:

```yaml
enterprise:
  enabled: false
  version: 3.6.5
  cluster_name: null
  license:
    contents: "NOTAVALIDLICENSE"
  useExternalLicense: false
  externalLicenseName: null
  externalConfigName: ""
  gelGateway: true
```

{{< admonition type="note" >}}
The Helm Chart in the Loki repository is being maintained for GEL customers only.
{{< /admonition >}}

### 8.x to 9.0: Self-monitoring and Grafana Agent Operator removed

The `monitoring.selfMonitoring` section and the `grafana-agent-operator` subchart dependency have been removed.

Remove the `monitoring.selfMonitoring` section from your values file:

```yaml
monitoring:
  selfMonitoring:
    enabled: false
    tenant:
      name: "self-monitoring"
      password: null
      secretNamespace: '{{ include "loki.namespace" . }}'
    grafanaAgent:
      installOperator: false
      annotations: {}
      labels: {}
      enableConfigReadAPI: false
      priorityClassName: null
      resources: {}
      tolerations: []
    podLogs:
      apiVersion: monitoring.grafana.com/v1alpha1
      # ...
    logsInstance:
      # ...
```

Also remove `monitoring.serviceMonitor.metricsInstance`, if present. It referenced a Grafana Agent CRD that no longer exists.

Loki canary tenant authentication has moved from `monitoring.selfMonitoring.tenant` to the top-level `lokiCanary.tenant` section. If you were using canary tenant auth, update as follows:

Before (6.x):

```yaml
monitoring:
  selfMonitoring:
    tenant:
      name: "self-monitoring"
      password: "my-password"
```

After (13.x):

```yaml
lokiCanary:
  tenant:
    name: "self-monitoring"
    password: "my-password"
```

{{< admonition type="tip" >}}
[Grafana Alloy](https://grafana.com/docs/alloy/latest/) is the successor to Grafana Agent. If you relied on Agent-based self-monitoring, consider using Alloy for log collection.
{{< /admonition >}}

### 9.x to 10.0: Index gateway persistence restructured

The `indexGateway.persistence.inMemory` field has been replaced with `indexGateway.persistence.dataVolumeParameters` for more consistent configuration across components.

Before (6.x):

```yaml
indexGateway:
  persistence:
    enabled: false
    inMemory: false
    size: 10Gi
```

After (13.x):

```yaml
indexGateway:
  persistence:
    enabled: false
    dataVolumeParameters:
      emptyDir: {}
    size: 10Gi
```

If you were using in-memory storage (`inMemory: true`), the equivalent configuration is:

```yaml
indexGateway:
  persistence:
    dataVolumeParameters:
      emptyDir:
        medium: Memory
        sizeLimit: 10Gi
```

### 10.x to 11.0: Legacy read target removed

The `read.legacyReadTarget` option has been removed. Simple scalable deployments now always require a dedicated backend target (read, write, and backend).

Remove from your values file if present:

```yaml
read:
  legacyReadTarget: false  # remove this key
```

If you had `legacyReadTarget: true` (running the 2-target read/write mode without a backend), you must now run the 3-target mode (read, write, backend) or switch to a different deployment mode.

### 11.x to 12.0: Deployment mode renamed and default changed

The default `deploymentMode` has changed from `SimpleScalable` to `Monolithic`, and `SingleBinary` has been renamed to `Monolithic`.

Before (6.x default):

```yaml
deploymentMode: SimpleScalable
```

After (13.x default):

```yaml
deploymentMode: Monolithic
```

Action required based on your current mode:

If you are running `SimpleScalable` (the 6.x default), explicitly set it in your values file to preserve your current deployment:

```yaml
deploymentMode: SimpleScalable
```

{{< admonition type="note" >}}
`SimpleScalable` is deprecated and will be removed in Loki 4.0. Plan to migrate to `Monolithic` or `Distributed`.
{{< /admonition >}}

If you are running `SingleBinary`, update the value to the new name:

```yaml
# Before
deploymentMode: SingleBinary

# After
deploymentMode: Monolithic
```

If you are running `Distributed`, no change is needed.

### 12.x to 13.0: Ephemeral volume persistence flattened

The persistence configuration for ephemeral volumes has been flattened across all components. The nested `persistence.ephemeralDataVolume` structure has been replaced with a `persistence.type` field.

{{< admonition type="note" >}}
If you are migrating directly from 6.55.0 and have never used the `ephemeralDataVolume` configuration introduced in the community chart, this change doesn't require action on your existing values. However, be aware of the new `persistence.type` field when configuring persistence for components like the compactor or bloom-builder.
{{< /admonition >}}

If you adopted the `ephemeralDataVolume` pattern from any intermediate community chart version, update your values as follows:

Before (12.x):

```yaml
<component>:
  persistence:
    ephemeralDataVolume:
      enabled: true
      accessModes:
        - ReadWriteOnce
      size: 10Gi
      storageClass: null
```

After (13.x):

```yaml
<component>:
  persistence:
    enabled: true
    type: ephemeral
    accessModes:
      - ReadWriteOnce
    size: 10Gi
    storageClass: null
```

The `type` field accepts `pvc` (default for most components) or `ephemeral`. Fields that were nested under `ephemeralDataVolume` (`accessModes`, `size`, `storageClass`, `volumeAttributesClassName`, `selector`, `annotations`, `labels`) now sit directly under `persistence`.

### 13.x to 14.0: Image registry always applied

The dot-based registry format has been removed. Previously, if the `repository` value contained a dot (`.`) in its first path segment, the chart assumed the full registry was already included and silently skipped prepending `global.imageRegistry` or a component-level `image.registry`. This caused configured registries to be ignored for references such as `mirror.gcr.io/grafana/loki`.

The new behavior is that a configured registry is always prepended, unconditionally. `global.imageRegistry` is the highest-precedence registry setting and overrides all component-level `image.registry` values.

If you stored a fully-qualified image reference in `repository` and relied on the old format to prevent double-prefixing, split the value into separate `registry` and `repository` fields:

Before (13.x):

```yaml
loki:
  image:
    repository: private.registry.com/grafana/loki
```

After (14.x):

```yaml
loki:
  image:
    registry: private.registry.com
    repository: grafana/loki
```

Users who only set `repository` to a plain path (for example, `grafana/loki`) or who already use `global.imageRegistry` / `image.registry` correctly are unaffected.

### 14.x to 15.0: Cilium network policies removed

Support for Cilium-specific network policies has been removed. The chart now renders Kubernetes `NetworkPolicy` resources only.

Remove the following from your values file:

```yaml
networkPolicy:
  flavor: cilium        # remove this key
  egressWorld:
    enabled: true       # remove this section
  egressKubeApiserver:
    enabled: true       # remove this section
```

After (15.x):

```yaml
networkPolicy:
  enabled: true
```

If you relied on Cilium-only behavior such as `CiliumNetworkPolicy` resources, manage those rules outside the Loki chart using separate manifests or your GitOps workflow.

### 15.x to 16.0: Loki Canary pod template isolated

The `loki-canary` workload no longer inherits metadata from the shared Loki pod template. Canary-specific metadata that was previously sourced from `loki.*` keys must now be set explicitly under `lokiCanary.*`.

Before (15.x):

```yaml
loki:
  annotations:
    team: observability
  serviceAnnotations:
    prometheus.io/scrape: "true"
  serviceLabels:
    app: loki
```

After (16.x):

```yaml
lokiCanary:
  annotations:
    team: observability
  podAnnotations:
    team: observability
  service:
    annotations:
      prometheus.io/scrape: "true"
    labels:
      app: loki-canary
  automountServiceAccountToken: false
```

If you did not set any `loki.annotations`, `loki.serviceAnnotations`, or `loki.serviceLabels` for canary purposes, no action is required.

### 16.x to 17.0: Built-in MinIO subchart deprecated

The built-in MinIO subchart was deprecated in this release. Setting `minio.enabled=true` failed chart rendering unless the workaround `ignoreMinioDeprecation: true` was also set.

{{< admonition type="note" >}}
The workaround period has ended. The MinIO subchart, the `minio:` values block, and `ignoreMinioDeprecation` have been removed entirely in chart 20.0.0. If you are upgrading from 16.x or earlier directly to chart 20.0.0 or later, complete the migration steps below before upgrading past chart 19.x. See [19.x to 20.0](#19x-to-200-built-in-minio-subchart-removed) for details on the final removal.
{{< /admonition >}}

#### Temporary workaround (not for new deployments)

If you need to continue using the built-in MinIO subchart temporarily while you plan a migration, this workaround is valid on chart versions 17.x through 19.x only:

```yaml
ignoreMinioDeprecation: true  # Valid on chart 17.x-19.x only; removed in chart 20.0.0
minio:
  enabled: true
```

#### Migrate to external object storage

Grafana recommends migrating to a dedicated external object storage backend. The following steps preserve data continuity using a dual-store transition period.

**Before (legacy state using built-in MinIO):**

```yaml
minio:
  enabled: true

loki:
  schemaConfig:
    configs:
      - from: "2024-01-01"
        store: tsdb
        object_store: s3
        schema: v13
        index:
          prefix: index_
          period: 24h
```

**Transition release (temporary dual-store period):**

Keep old MinIO data readable while writing new data to external storage:

```yaml
ignoreMinioDeprecation: true
minio:
  enabled: true

loki:
  structuredConfig:
    storage_config:
      named_stores:
        aws:
          minio:
            endpoint: '{{ include "loki.minio" $ }}'
            bucketnames: chunks
            secret_access_key: '{{ $.Values.minio.rootPassword }}'
            access_key_id: '{{ $.Values.minio.rootUser }}'
            s3forcepathstyle: true
            insecure: true
          s3-loki-chunks:
            endpoint: 's3.example.com'
            bucketnames: chunks
            access_key_id: '<s3-access-key>'
            secret_access_key: '<s3-secret-key>'
            s3forcepathstyle: true
            insecure: true
    schema_config:
      configs:
        - from: "2024-01-01"
          store: tsdb
          object_store: minio
          schema: v13
          index:
            prefix: index_
            period: 24h
        - from: "<date shortly after migration start>"
          store: tsdb
          object_store: s3-loki-chunks
          schema: v13
          index:
            prefix: index_
            period: 24h
```

**Final release (after retention has elapsed):**

Once the retention window for data in MinIO has elapsed, remove the MinIO configuration entirely. The chart still requires `loki.storage.bucketNames` for helper-generated storage sections:

```yaml
loki:
  storage:
    bucketNames:
      chunks: chunks
      ruler: ruler
  structuredConfig:
    storage_config:
      named_stores:
        aws:
          s3-loki-chunks:
            endpoint: 's3.example.com'
            bucketnames: chunks
            access_key_id: '<s3-access-key>'
            secret_access_key: '<s3-secret-key>'
            s3forcepathstyle: true
            insecure: true
    schema_config:
      configs:
        - from: "<date from transition release>"
          store: tsdb
          object_store: s3-loki-chunks
          schema: v13
          index:
            prefix: index_
            period: 24h
```

For more information on storage schema configuration, see [Storage schema](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/storage/schema/).

### 17.x to 18.0: Monitoring block refactored

The `.Values.monitoring` block has been refactored. Do not assume backwards compatibility with any prior monitoring configuration — review this section in full before upgrading.

All dashboards, recording rules, and alert rules are now generated from the upstream [loki-mixin](https://github.com/grafana/loki/tree/main/production/loki-mixin). This keeps the chart aligned with the upstream Loki observability stack and ensures dashboard queries work correctly across all deployment modes.

#### `cluster` label replaced by `app_instance`

The metric label that identifies the Loki Helm release has changed from `cluster` to `app_instance`. The `cluster` label is no longer added by default — it is now reserved for multi-cluster environments and controlled by `monitoring.multiCluster`.

Actions required:

- Update any alerting rules, dashboards, or downstream recording rules that filter on `cluster=~"<release-name>"` to use `app_instance=~"<release-name>"` instead.
- Update any Grafana dashboard URLs that encode the `cluster` variable.
- If you run Loki across multiple Kubernetes clusters, enable `monitoring.multiCluster.enabled` and set `monitoring.multiCluster.clusterName` to restore the `cluster` label with a per-cluster value.

#### Alerts separated from recording rules

Alert rules have been split into a new `monitoring.alerts` section, separate from `monitoring.rules` (which now only controls recording rules). The old `monitoring.rules.configs` block — with per-alert `enabled`, `for`, `lookbackPeriod`, `threshold`, and `severity` fields — has been removed.

Before (17.x):

```yaml
monitoring:
  rules:
    enabled: true
    alerting: true
    configs:
      LokiRequestErrors:
        enabled: true
        for: 15m
        severity: critical
```

After (18.x):

```yaml
monitoring:
  rules:
    enabled: true    # recording rules only
  alerts:
    enabled: true
    overrides:
      LokiRequestErrors:
        for: 15m
        severity: critical
```

{{< admonition type="note" >}}
The `lookbackPeriod` and `threshold` fields are not carried forward. They did not generalize across all PromQL alert expressions and are not present in the loki-mixin alerts.
{{< /admonition >}}

#### Removed and renamed values

Remove or rename the following keys in your values file:

| Old value | Replacement |
| --- | --- |
| `ingester.updateStrategy` | `ingester.strategy` |
| `clusterLabelOverride` | `monitoring.appInstanceLabelName` and `monitoring.appInstanceLabelValue` |
| `monitoring.serviceMonitor.clusterLabel` | `monitoring.appInstanceLabelName` and `monitoring.appInstanceLabelValue` |
| `monitoring.dashboards.namespace` | `monitoring.namespace` (now applies to all monitoring resources) |
| `monitoring.rules.namespace` | `monitoring.namespace` |
| `monitoring.rules.additionalGroups` | `monitoring.additionalPrometheusRules` (dict structure, supports both recording rules and alerts) |
| `monitoring.dashboards.multiCluster` | `monitoring.multiCluster` (hoisted to the monitoring level) |

#### Recording rule names changed

Recording rule `record:` names now use the `cluster_job:`, `cluster_job_route:`, and `cluster_namespace_job_route:` conventions from the upstream loki-mixin. If you reference recording rule metric names directly in custom alerts or dashboards, update those queries.

#### Dashboard architecture changed

Dashboards are now generated into individual ConfigMap resources (one per dashboard) instead of a single ConfigMap containing all dashboards. If you reference the dashboard ConfigMap by name in any tooling or GitOps manifests, update those references.

### 18.x to 19.0: Headless service labels and annotations separated

Headless services no longer inherit labels and annotations from the primary service. New `.Values.loki.service.headlessService`, `.Values.defaults.service.headlessService`, and `.Values.<component>.service.headlessService` blocks have been introduced for headless service metadata.

If your headless services relied on annotations from `loki.serviceAnnotations`, `defaults.service.annotations`, or `<component>.service.annotations`, those annotations are now only applied to the primary service.

To continue applying the same annotations to both the primary and headless service, copy them into the corresponding `headlessService` block:

Before (18.x):

```yaml
loki:
  serviceAnnotations:
    prometheus.io/scrape: "true"
```

After (19.x):

```yaml
loki:
  serviceAnnotations:
    prometheus.io/scrape: "true"
  service:
    headlessService:
      annotations:
        prometheus.io/scrape: "true"
```

The same applies to labels (`loki.serviceLabels` / `defaults.service.labels` / `<component>.service.labels`).

{{< admonition type="note" >}}
Starting in chart 19.3.0 ([#809](https://github.com/grafana-community/helm-charts/pull/809)), pod templates no longer carry `helm.sh/chart` or `app.kubernetes.io/version` labels. This prevents unnecessary pod rollouts on every chart version bump. If you group metrics by the pod-level `app.kubernetes.io/version` label, use the object-level label instead, or add the value you need through `commonLabels` or a component `podLabels` block.
{{< /admonition >}}

### 19.x to 20.0: Built-in MinIO subchart removed

The `minio` dependency, the `minio:` values block, `ignoreMinioDeprecation`, and the `loki.minio` template helper have been removed entirely. Setting `minio.enabled: true` no longer has any effect. The values schema also now forbids unknown top-level keys (`additionalProperties: false`). Any leftover `minio:` or `ignoreMinioDeprecation:` key in your values file causes `helm install`, `helm upgrade`, or `helm template` to fail with an error similar to:

```text
values don't meet the specifications of the schema(s) in the following chart(s):
loki:
- additional properties 'minio' not allowed
```

{{< admonition type="caution" >}}
If you are still using the built-in MinIO subchart on chart 19.x, complete your migration to external object storage before upgrading to chart 20.0.0 or later. Follow the migration steps in [16.x to 17.0](#16x-to-170-built-in-minio-subchart-deprecated), and wait until the retention window for existing MinIO data has elapsed before upgrading past chart 19.x.
{{< /admonition >}}

**Before (chart 19.x, using the deprecated workaround):**

```yaml
ignoreMinioDeprecation: true
minio:
  enabled: true
```

**After (chart 20.0.0 or later):**

Remove the `minio:` and `ignoreMinioDeprecation` keys entirely, and configure an external object storage backend:

```yaml
loki:
  storage:
    type: s3
    bucketNames:
      chunks: FIXME
      ruler: FIXME
    s3:
      endpoint: FIXME
      accessKeyId: FIXME
      secretAccessKey: FIXME
```

Replace the `FIXME` placeholders with your own S3-compatible endpoint and credentials, or configure GCS or Azure Blob Storage instead. For more information, see [Configure storage](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/configure-storage/).

### 20.x to 21.0: Rollout operator webhook failure policy

`rollout_operator.webhooks.failurePolicy` now defaults to `Fail` instead of `Ignore`, matching the rollout-operator chart. Previously, when the rollout-operator was unreachable or a webhook call timed out, the API server skipped its webhooks, so ingesters could be scaled down without preparing for shutdown.

Who is affected: installations with `rollout_operator.enabled: true` that do not set `rollout_operator.webhooks.failurePolicy` explicitly. While the rollout-operator is unreachable, StatefulSet updates in the release namespace (including `helm upgrade` and HPA/KEDA scaling) and pod evictions (for example `kubectl drain`) are now rejected instead of allowed.

No action is needed if the rollout-operator runs reliably. To keep the previous behavior, set:

```yaml
rollout_operator:
  webhooks:
    failurePolicy: Ignore
```

The new `ingester.zoneAwareReplication.zone[A-C].prepareDownscale`, `noDownscale`, and `downscaleLeader` values are opt-in and do not change the rendered manifests by default.

{{< admonition type="note" >}}
Starting in chart 20.0.3 ([#941](https://github.com/grafana-community/helm-charts/pull/941)), the memberlist Service only selects components that always run a memberlist listener. `query-frontend`, `query-scheduler`, `index-gateway`, the bloom components, and `overrides-exporter` no longer carry the `app.kubernetes.io/part-of: memberlist` pod label. If you run custom NetworkPolicies that allow port 7946 only between pods labeled `app.kubernetes.io/part-of: memberlist`, also allow components that listen conditionally: `query-frontend` and `query-scheduler` with `loki.query_scheduler.use_scheduler_ring`, `index-gateway` and bloom components with `loki.index_gateway.mode: ring`, and all components with `loki.ui.enabled`.
{{< /admonition >}}

### 21.x to 22.0: Gateway admin and restricted operational endpoints

**Breaking** Both gateways no longer route Loki's operational endpoints `/flush`, `/ingester/*`, `/ring`, `/distributor/ring`, `/ruler/ring`, `/compactor/ring`, `/indexgateway/ring`, `/scheduler/ring`, `/memberlist`, and `/config`. Loki does not check tenants on these endpoints, so any tenant credential could previously shut down ingesters, flush all tenants' chunks, remove ring members, or read the configuration through the gateway. When `loki.tenants` is set, `/ui/` is now only routed for a new gateway admin, because the Loki UI can read any tenant's data and proxy to every component. The default `ingress.paths.queryFrontend` and `route.main.paths.queryFrontend` no longer contain `/ui`.

Who is affected: installations that call these operational endpoints through the gateway, installations with `loki.tenants` set that use the Loki UI or the Loki Operational UI Grafana app through the gateway, and installations that reach `/ui` through the chart's Ingress or HTTPRoute. If you replace the gateway configuration entirely with `gateway.nginxConfig.file` or `gateway.envoyConfig.file`, your file keeps every route it defines; remove these endpoints yourself.

To reach the operational endpoints, use `kubectl port-forward` to a Loki pod instead of the gateway. To keep using `/ui/` through the gateway with `loki.tenants` set, enable a gateway admin:

```yaml
gateway:
  basicAuth:
    enabled: true
  admin:
    enabled: true
    username: admin
    password: "<password>"
```

Point the Grafana data source for the Loki Operational UI at the admin credentials. If you override `gateway.nginxConfig.locationSnippet` and use `loki.tenants`, set `X-Scope-OrgID` to `$loki_gateway_orgid` instead of `$remote_user`, so the admin can choose the tenant on `/ui/`. Only add `/ui` back to the Ingress or HTTPRoute paths if every client that can reach them is allowed to read every tenant's data.

{{< admonition type="note" >}}
Starting in chart 22.4.1 ([#1093](https://github.com/grafana-community/helm-charts/pull/1093)), the chart explicitly sets `loki.frontend.compress_responses: true`. A flag-registration bug in Loki 3.4.0 through 3.7.x ([grafana/loki#23885](https://github.com/grafana/loki/issues/23885)) caused this documented default to be silently overridden to `false`, so every chart deployment on those Loki versions served uncompressed query-frontend responses. After upgrading, query responses will be compressed as originally intended, reducing bandwidth usage.
{{< /admonition >}}

### 22.4.x to 22.5.0: Rules sidecar RBAC scoping

Unless `rbac.namespaced` was set, the chart always created a `ClusterRole` with `get/watch/list` on all ConfigMaps and Secrets in the cluster, and bound it to the ServiceAccount shared by the Loki components, even though the rules sidecar only reads its own namespace unless `sidecar.rules.searchNamespace` is set, and even when no pod ran the sidecar at all. The chart now grants only what the sidecar actually reads:

- With `sidecar.rules.searchNamespace` unset (the default), the chart creates a `Role` and `RoleBinding` in the release namespace instead of a `ClusterRole` and `ClusterRoleBinding`.
- With a list of namespaces, it creates a `Role` and `RoleBinding` in each of them. Those namespaces must already exist, and Helm needs permission to create RBAC objects in them.
- With `sidecar.rules.searchNamespace: ALL`, it still creates a `ClusterRole` and `ClusterRoleBinding`, unless `rbac.namespaced` is `true`.
- The rules only include `configmaps` and/or `secrets`, depending on `sidecar.rules.resource`.
- The binding only covers the ServiceAccounts of workloads that actually run the sidecar (single binary, backend, or ruler with `ruler.sidecar: true`). Nothing is rendered when no workload runs it, for example in Distributed mode with the default `ruler.sidecar: false`.

Who is affected: installations that rely on the previous cluster-wide ConfigMap/Secret read access for something other than the rules sidecar, under the Loki-shared ServiceAccount. Rule ConfigMaps and Secrets in the release namespace keep loading with the default values; no action is needed for the sidecar itself. If something else running under the Loki ServiceAccount relied on the old cluster-wide read access, grant it separately. `rbac.useExistingRole` is unaffected: it still binds the ClusterRole you provide, and the chart does not create its own sidecar Role next to it.

## Review additional deprecations

Several per-component fields have been deprecated in favor of unified blocks. These deprecated per-component service fields apply to indexGateway, compactor, and others.

These still work but will be removed in a future release. Consider updating them now:

| Deprecated                      | Use                                |
| ------------------------------- | ------------------------------- -- |
| indexGateway.serviceLabels      | indexGateway.service.labels        |
| indexGateway.serviceAnnotations | indexGateway.service.annotations   |
| indexGateway.serviceType        | indexGateway.service.type          |
| indexGateway.appProtocol        | indexGateway.service.type          |
| indexGateway.maxUnavailable     | podDisruptionBudget.maxUnavailable |

The global image registry override has also been renamed:

```yaml
# Deprecated
global:
  image:
    registry: null

# Use instead
global:
  imageRegistry: null
```

{{< admonition type="note" >}}
As of chart 18.3.0, `singleBinary.persistence.enableStatefulSetAutoDeletePVC` defaults to `false` (it defaulted to `true` before). Since you're upgrading straight to 22.6.0, your deployment starts on the new default: persistent volume claims (PVCs) for the single-binary StatefulSet are retained, not automatically deleted, when the StatefulSet is deleted or scaled down. If you rely on the old auto-delete behavior, set `singleBinary.persistence.enableStatefulSetAutoDeletePVC: true` explicitly in your values file.
{{< /admonition >}}

## Perform the upgrade

After updating your values file, run the upgrade:

```bash
helm upgrade <RELEASE_NAME> grafana-community/loki \
  -f your-updated-values.yaml \
  --version 22.6.0
```

Or using OCI:

```bash
helm upgrade <RELEASE_NAME> oci://ghcr.io/grafana-community/helm-charts/loki \
  -f your-updated-values.yaml \
  --version 22.6.0
```

### Verify the upgrade

```bash
# Check all pods are running
kubectl get pods -l app.kubernetes.io/name=loki

# Verify Loki is accepting writes
kubectl logs -l app.kubernetes.io/component=write --tail=50

# Verify Loki canary is healthy (if enabled)
kubectl logs -l app.kubernetes.io/component=loki-canary --tail=20
```

## Post-migration cleanup

After a successful upgrade:

- Remove the old Helm repository if no longer needed:

  ```bash
  helm repo remove grafana
  ```

- Update any CI/CD pipelines to reference `grafana-community/loki` or the OCI URL `oci://ghcr.io/grafana-community/helm-charts/loki`.
- Review monitoring dashboards for renamed metrics. Refer to the [Loki 3.x upgrade notes](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/upgrade/#30) for metric namespace changes.

## Troubleshoot

### Pods fail to start with PodSecurityPolicy errors

**Cause:** Leftover `rbac.pspEnabled` or `rbac.pspAnnotations` in your values file.

**Fix:** Remove both keys from your values file and re-run the upgrade.

### Loki canary fails authentication

**Cause:** Canary tenant configuration was under `monitoring.selfMonitoring.tenant` in 6.x and has moved to `lokiCanary.tenant` in 13.x.

**Fix:** Move `tenant.name` and `tenant.password` to the `lokiCanary.tenant` section.

### Index gateway CrashLoopBackOff

**Cause:** The old `indexGateway.persistence.inMemory` field is no longer recognized.

**Fix:** Replace `inMemory: true` with the equivalent `dataVolumeParameters` configuration as described in [9.x to 10.0](#9x-to-100-index-gateway-persistence-restructured).

### Unexpected deployment mode change

**Cause:** The default `deploymentMode` changed from `SimpleScalable` to `Monolithic`. If you relied on the default without explicitly setting it, your deployment mode changed on upgrade.

**Fix:** Explicitly set `deploymentMode: SimpleScalable` in your values file (or choose `Monolithic` or `Distributed`) and re-run the upgrade.

### Unknown field errors from enterprise values

**Cause:** The `enterprise.*` section was removed in 8.0.0. Any leftover keys cause Helm to reject the values.

**Fix:** Remove the entire `enterprise` section from your values file.

### Unknown field `ephemeralDataVolume`

**Cause:** The nested `persistence.ephemeralDataVolume` structure was flattened in 13.0.0. If you adopted this pattern from an intermediate community chart version, the old keys are no longer recognized.

**Fix:** Replace `persistence.ephemeralDataVolume.enabled: true` with `persistence.enabled: true` and `persistence.type: ephemeral`, and move all nested fields directly under `persistence` as described in [12.x to 13.0](#12x-to-130-ephemeral-volume-persistence-flattened).

### `minio.enabled=true` fails chart rendering, or `additional properties 'minio' not allowed`

**Cause:** The built-in MinIO subchart was deprecated in 17.0.0 and removed entirely in 20.0.0.

- On chart 17.x through 19.x, setting `minio.enabled=true` without `ignoreMinioDeprecation: true` causes chart rendering to fail with the error: `The Loki chart builtin MinIO dependency is deprecated and will be removed 2026-10-31.`
- On chart 20.0.0 or later, the `minio` and `ignoreMinioDeprecation` keys no longer exist. Any leftover `minio:` or `ignoreMinioDeprecation:` key in your values file causes Helm to reject the values with `additional properties 'minio' not allowed`.

**Fix:** On chart 20.0.0 or later, the only fix is to remove the `minio:` and `ignoreMinioDeprecation` keys and migrate to an external object storage backend. See [19.x to 20.0](#19x-to-200-built-in-minio-subchart-removed) for details. Users still on chart 17.x through 19.x can use `ignoreMinioDeprecation: true` as a temporary workaround while they plan a migration; see [16.x to 17.0](#16x-to-170-built-in-minio-subchart-deprecated) for migration steps.

### Monitoring values rejected or dashboards missing after upgrade to 18.x

**Cause:** The `monitoring` block was refactored in 18.0.0. Old keys such as `clusterLabelOverride`, `monitoring.serviceMonitor.clusterLabel`, `monitoring.dashboards.namespace`, `monitoring.rules.namespace`, `monitoring.rules.additionalGroups`, and `monitoring.dashboards.multiCluster` no longer exist. Alert rules under `monitoring.rules.configs` are also removed.

**Fix:** Remove or rename all obsolete monitoring keys as described in [17.x to 18.0](#17x-to-180-monitoring-block-refactored). In particular:

- Move alert configuration from `monitoring.rules` to `monitoring.alerts`.
- Replace `clusterLabelOverride` with `monitoring.appInstanceLabelName` / `monitoring.appInstanceLabelValue`.
- Rename `monitoring.dashboards.multiCluster` to `monitoring.multiCluster`.

### Metrics show `app_instance` instead of `cluster` after upgrade to 18.x

**Cause:** The 18.0.0 refactoring renamed the Loki release identifier label from `cluster` to `app_instance`.

**Fix:** Update any alerting rules, dashboards, or recording rules that filter on `cluster=~"<release-name>"` to use `app_instance=~"<release-name>"`. See [17.x to 18.0](#17x-to-180-monitoring-block-refactored) for details.

### Image pulled from wrong registry after upgrade to 14.x

**Cause:** The dot-based registry format was removed in 14.0.0. If you had a fully-qualified image reference such as `private.registry.com/grafana/loki` in the `repository` field, the configured registry is now prepended unconditionally, resulting in a double-prefixed reference.

**Fix:** Split the fully-qualified reference into separate `registry` and `repository` fields as described in [13.x to 14.0](#13x-to-140-image-registry-always-applied).

### Loki Canary fails to start or has missing annotations after upgrade to 16.x

**Cause:** The `loki-canary` workload no longer inherits metadata from the shared `loki.*` pod template values. Settings such as `loki.annotations` and `loki.serviceAnnotations` are no longer applied to the canary.

**Fix:** Move canary-specific metadata to the `lokiCanary.*` section as described in [15.x to 16.0](#15x-to-160-loki-canary-pod-template-isolated).

### Headless services missing annotations after upgrade to 19.x

**Cause:** Headless services no longer inherit annotations from `loki.serviceAnnotations`, `defaults.service.annotations`, or `<component>.service.annotations` as of chart 19.0.0.

**Fix:** Copy the annotations you need on headless services into the corresponding `.headlessService.annotations` block. See [18.x to 19.0](#18x-to-190-headless-service-labels-and-annotations-separated).

### StatefulSet updates or pod evictions rejected after upgrade to 21.x

**Cause:** `rollout_operator.webhooks.failurePolicy` changed from `Ignore` to `Fail` in chart 21.0.0. While the rollout-operator is unreachable, the API server rejects StatefulSet updates and pod evictions.

**Fix:** Ensure the rollout-operator is running and healthy. To revert to the previous behavior, set `rollout_operator.webhooks.failurePolicy: Ignore`. See [20.x to 21.0](#20x-to-210-rollout-operator-webhook-failure-policy).

### `/ui/` returns 403 after upgrade to 22.x

**Cause:** Chart 22.0.0 no longer routes `/ui/` through the gateway for regular tenants when `loki.tenants` is set, because the Loki UI has no per-tenant authorization.

**Fix:** Enable a gateway admin. See [21.x to 22.0](#21x-to-220-gateway-admin-and-restricted-operational-endpoints).

## Further reading

- [Community chart changelog](https://grafana-community.github.io/helm-charts/changelog/?chart=loki)
- [Community chart README - Upgrading](https://github.com/grafana-community/helm-charts/blob/main/charts/loki/README.md#upgrading)
- [Helm chart 6.x upgrade guide](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/upgrade/upgrade-helm-to-6.x/)
