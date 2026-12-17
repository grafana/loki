---
title: Monitoring
description: Describes monitoring options for Loki deployed with Helm, including built-in Prometheus Operator resources and the recommended Kubernetes monitoring Helm chart.
weight: 500
aliases:
  - ../../../installation/helm/monitor-and-alert/
keywords:
  - helm 
  - scalable
  - simple-scalable
  - monitor
---

# Monitoring

## Built-in monitoring (Prometheus Operator)

The Loki Helm chart can render ServiceMonitors, PrometheusRule recording rules, PrometheusRule alerts, and Grafana dashboards from the upstream [loki-mixin](https://github.com/grafana/loki/tree/main/production/loki-mixin):

```yaml
monitoring:
  serviceMonitor:
    enabled: true
  rules:
    enabled: true   # recording rules only
  alerts:
    enabled: true   # alert rules (separate since chart 18.0.0)
  dashboards:
    enabled: true
```

All monitoring resources are disabled by default and are created in the release namespace. Set `monitoring.namespace` to deploy PrometheusRules and dashboards into a different namespace. The ServiceMonitor is always created in the release namespace regardless of this setting.

As of chart 18.0.0, alert rules are managed under `monitoring.alerts`, not `monitoring.rules` (which now controls recording rules only). The metric label that identifies the Helm release is `app_instance` by default, set by `monitoring.appInstanceLabelName` (the label name) and `monitoring.appInstanceLabelValue` (the label value). If you change the label name, also set the label value so both stay in sync.

The ServiceMonitor scrapes Loki every 15 seconds by default. The included recording rules use a one-minute rate, so the scrape interval must stay at or below 15 seconds (one quarter of the rate interval). Raising it above that threshold causes the recording rules and their dependent dashboards to lose accuracy.

For details on available monitoring keys, refer to the [Helm Chart Reference](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/reference/).

### Customizing alerts

Use `monitoring.alerts.disabled` to turn off individual alerts by name, and `monitoring.alerts.overrides` to adjust the `for` duration or `severity` of individual alerts:

```yaml
monitoring:
  alerts:
    enabled: true
    disabled:
      LokiTooManyCompactorsRunning: true
    overrides:
      LokiRequestErrors:
        for: 5m
        severity: warning
```

### Custom recording rules and alerts

To add recording rules or alerts beyond the built-in ones from the loki-mixin, use `monitoring.additionalPrometheusRules`. Each key creates a separate `PrometheusRule` resource, and this setting doesn't require `monitoring.rules.enabled` or `monitoring.alerts.enabled`:

```yaml
monitoring:
  additionalPrometheusRules:
    my-alerts:
      groups:
        - name: my-loki-alerts
          rules:
            - alert: MyLokiAlert
              expr: 'up{job="loki"} == 0'
```

### Multi-cluster monitoring

If you scrape metrics from multiple Loki clusters into one Prometheus or Mimir instance, enable `monitoring.multiCluster.enabled` and set `monitoring.multiCluster.clusterName` to add a `cluster` label to scraped metrics, recording rules, and alerts, and to show a cluster selector in dashboards:

```yaml
monitoring:
  multiCluster:
    enabled: true
    clusterName: '{{ .Values.global.clusterName }}'
```

Leave `clusterName` empty to enable only the dashboard cluster selector. Use this when an external tool, such as Grafana Alloy, already injects the `cluster` label into your metrics.

### Deploying dashboards via ConfigMaps (sidecar)

When `monitoring.dashboards.enabled` is `true`, the chart renders each dashboard as a ConfigMap. These ConfigMaps are labeled `grafana_dashboard: "1"` by default (`monitoring.dashboards.labels`), which is the label the standard Grafana sidecar watches for. If your sidecar is configured to watch a different label, update `monitoring.dashboards.labels` to match.

### Deploying dashboards via the Grafana Operator

Instead of ConfigMaps, the chart can render `GrafanaDashboard` custom resources for the [Grafana Operator](https://github.com/grafana/grafana-operator) project. When you run an operator-managed Grafana instance, this lets that instance import the Loki dashboards automatically, without a sidecar.

```yaml
monitoring:
  dashboards:
    enabled: true
    grafanaOperator:
      enabled: true
      instanceSelector:
        matchLabels:
          dashboards: "grafana"
      folder: Loki   # defaults to "General" if unset
```

`instanceSelector` is a label selector that the Grafana Operator matches against the labels on your Grafana custom resource. An empty selector (the default) matches every Grafana instance in any namespace, because the chart sets `allowCrossNamespaceImport: true` on the rendered `GrafanaDashboard` resources. `folder`, `folderUID`, and `folderRef` all place the dashboards into a folder in Grafana, so set only one of them.

For the full list of `monitoring.dashboards.grafanaOperator` keys, including `annotations`, `labels`, and `resyncPeriod`, refer to the [Helm Chart Reference](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/reference/).

## Recommended: Kubernetes monitoring Helm chart

<!-- vale Grafana.We = NO -->
{{< admonition type="warning" >}}
We no longer recommend using the meta-monitoring Helm chart to monitor Loki. The former `monitoring.selfMonitoring` / Grafana Agent integration was removed in chart 9.0.0. To consolidate monitoring efforts into one Helm chart, Grafana Labs recommends using the [Kubernetes monitoring Helm chart](https://github.com/grafana/k8s-monitoring-helm). Instructions for setting up the Kubernetes monitoring Helm chart can be found under [Manage](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/meta-monitoring/).
{{< /admonition >}}
<!-- vale Grafana.We = YES -->
