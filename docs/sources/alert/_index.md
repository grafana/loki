---
title: Alerting and recording rules
menuTitle: Alert
description: Learn how the rule evaluates queries for alerting.
aliases:
  - ./rules/
  - ./alerting/
weight: 800
keywords:
  - loki
  - alert
  - alerting
  - ruler
---

# Alerting and recording rules

There are two types of alerts in Grafana:

- **Grafana-managed alerts:** The recommended alert rule type in Grafana Alerting.
    These alert rules can query a wide range of backend data sources, including multiple data sources in a single alert rule. They support expression-based transformations, advanced alert conditions, images in notifications, handling of error and no data states, and more.
- **Data-source-managed alerts:** These alert rules can only query Prometheus-based data sources such as Mimir, Loki, and Prometheus. The rules are stored in the data source.

To learn more about Grafana managed alerts, you can refer to the [Alert and measure reliability documentation](https://grafana.com/docs/grafana-cloud/observe-and-act/alert-and-measure-reliability/), or follow this Learning Path.

{{< docs/learning-paths title="Create infrastructure alerts" url="https://grafana.com/docs/learning-paths/infrastructure-alerting/" >}}

## Loki alerting and recording rules

This section explains how to create Loki managed rules. We support two kinds of rules: [alerting](#alerting-rules) rules and [recording](#recording-rules) rules.

An alert rule consists of one or more queries and expressions that select the data you want to measure. It also contains a condition, which is the threshold that an alert rule must meet or exceed to fire.

A recording rule precomputes frequently used or computationally expensive queries and saves the results as a new time series metric.

### Rule evaluation intervals

The Grafana Loki ruler evaluates alerting and recording rules periodically.
The ruler schedules each group at its configured interval. If a group takes longer than its interval to evaluate, the ruler can delay or skip subsequent evaluations. Ingesting a log entry doesn't trigger an evaluation.

Set `ruler.evaluation_interval` in the Loki configuration to specify the default interval for all rule groups.
It defaults to `1m`.
To override this setting for a specific group, set `interval` on that group in the rules file.

The range in a LogQL expression determines how far back each evaluation looks.
For example, with `interval: 30s` and `[5m]` in the query, the ruler schedules a query every 30 seconds that looks back five minutes.
When evaluations run on schedule, consecutive windows overlap by four minutes and 30 seconds.
Longer ranges can increase the amount of data each query processes, while shorter intervals run the query more often.

### Ruler configuration example

This example configuration sources rules from a local disk. [Ruler storage](#ruler-storage) provides further details.

```yaml
ruler_storage:
  backend: local
  local:
    directory: /tmp/rules

ruler:
  evaluation_interval: 1m
  rule_path: /tmp/scratch
  alertmanager_url: http://localhost
  ring:
    kvstore:
      store: inmemory
  enable_api: true
```

## Use cases

The Ruler's Prometheus compatibility further accentuates the marriage between metrics and logs. For those looking to get started with metrics and alerts based on logs, or wondering why this might be useful, here are a few use cases we think fit very well.

### Black box monitoring

We don't always control the source code of applications we run. Load balancers and many other components, both open source and closed third-party, support our applications while they don't expose the metrics we want. Some don't expose any metrics at all. The Loki alerting and recording rules can produce metrics and alert on the state of the system, bringing the components into our observability stack by using the logs. This is an incredibly powerful way to introduce advanced observability into legacy architectures.

### Event alerting

Sometimes you want to know whether _any_ instance of something has occurred. Alerting based on logs can be a great way to handle this, such as finding examples of leaked authentication credentials:

```yaml
- name: credentials_leak
  rules:
    - alert: http-credentials-leaked
      annotations:
        message: "{{ $labels.job }} is leaking http basic auth credentials."
      expr: 'sum by (cluster, job, pod) (count_over_time({namespace="prod"} |~ "http(s?)://(\\w+):(\\w+)@" [5m]) > 0)'
      for: 10m
      labels:
        severity: critical
```

### Alerting on high-cardinality sources

Another great use case is alerting on high cardinality sources. These are things which are difficult/expensive to record as metrics because the potential label set is huge. A great example of this is per-tenant alerting in multi-tenanted systems like Loki. It's a common balancing act between the desire to have per-tenant metrics and the cardinality explosion that ensues (adding a single _tenant_ label to an existing Prometheus metric would increase its cardinality by the number of tenants).

Creating these alerts in LogQL is attractive because these metrics can be extracted at _query time_, meaning we don't suffer the cardinality explosion in our metrics store.

{{< admonition type="note" >}}
As an example, we can use LogQL v2 to help Loki to monitor _itself_, alerting us when specific tenants have queries that take longer than 10s to complete! To do so, we'd use the following query: `sum by (org_id) (rate({job="loki-prod/query-frontend"} |= "metrics.go" | logfmt | duration > 10s [1m]))`.
{{< /admonition >}}

## Alerting Rules

We support [Prometheus-compatible](https://prometheus.io/docs/prometheus/latest/configuration/alerting_rules/) alerting rules. From Prometheus' documentation:

_Alerting rules allow you to define alert conditions based on Prometheus expression language expressions and to send notifications about firing alerts to an external service._

Loki alerting rules are exactly the same, except they use LogQL for their expressions.

### Alerting rule example

With the [ruler configuration](#ruler-configuration-example) above, the ruler evaluates the `should_fire` group every 30 seconds.
The `credentials_leak` group omits `interval`, so it inherits the one-minute default.
For both alerts, `for: 10m` means the condition must remain true for a given label set for 10 minutes before the alert fires.

```yaml
groups:
  - name: should_fire
    interval: 30s
    rules:
      - alert: HighPercentageError
        expr: |
          sum(rate({app="foo", env="production"} |= "error" [5m])) by (job)
            /
          sum(rate({app="foo", env="production"}[5m])) by (job)
            > 0.05
        for: 10m
        labels:
          severity: page
        annotations:
          summary: High request latency
  - name: credentials_leak
    rules:
      - alert: http-credentials-leaked
        annotations:
          message: "{{ $labels.job }} is leaking http basic auth credentials."
        expr: 'sum by (cluster, job, pod) (count_over_time({namespace="prod"} |~ "http(s?)://(\\w+):(\\w+)@" [5m]) > 0)'
        for: 10m
        labels:
          severity: critical
```

## Recording Rules

We support [Prometheus-compatible](https://prometheus.io/docs/prometheus/latest/configuration/recording_rules/#recording-rules) recording rules. From Prometheus' documentation:

_Recording rules allow you to precompute frequently needed or computationally expensive expressions and save their result as a new set of time series.
Querying the precomputed result will then often be much faster than executing the original expression every time it is needed. This is especially useful for dashboards, which need to query the same expression repeatedly every time they refresh._

Loki allows you to run [metric queries](https://grafana.com/docs/loki/<LOKI_VERSION>/query/metric_queries/) over your logs, which means
that you can derive a numeric aggregation from your logs, like calculating the number of requests over time from your NGINX access log.

### Recording rule example

```yaml
name: NginxRules
interval: 1m
rules:
  - record: nginx:requests:rate1m
    expr: |
      sum(
        rate({container="nginx"}[1m])
      )
    labels:
      cluster: "us-central1"
```

This query (`expr`) will be executed every 1 minute (`interval`), the result of which will be stored in the metric
name we have defined (`record`). This metric named `nginx:requests:rate1m` can now be sent to Prometheus, where it will be stored
just like any other metric.

### Limiting Alerts and Recording Rule Samples

Like [Prometheus](https://prometheus.io/docs/prometheus/latest/configuration/recording_rules/#limiting-alerts-and-series), you can configure a limit for alerts produced by alerting rules and samples produced by recording rules. This limit can be configured per-group. Using limits can prevent a faulty rule from generating a large number of alerts or recording samples. When the limit is exceeded, all recording samples produced by the rule are discarded, and if it is an alerting rule, all alerts for the rule, active, pending, or inactive, are cleared. The event will be recorded as an error in the evaluation, and the rule health will be set to `err`. The default value for limit is `0` meaning no limit.

### Rule group example

Here is an example of a rule group along with its limit configured.

```yaml
groups:
  - name: production_rules
    limit: 10
    interval: 1m
    rules:
      - alert: HighPercentageError
        expr: |
          sum(rate({app="foo", env="production"} |= "error" [5m])) by (job)
            /
          sum(rate({app="foo", env="production"}[5m])) by (job)
            > 0.05
        for: 10m
        labels:
          severity: page
        annotations:
          summary: High request latency
      - record: nginx:requests:rate1m
        expr: |
          sum(
            rate({container="nginx"}[1m])
          )
        labels:
          cluster: "us-central1"
```

### Remote-Write

With recording rules, you can run these metric queries periodically, and have the resulting metrics written
to a Prometheus-compatible remote-write endpoint. They produce Prometheus metrics from log entries.

The following backends are compatible with remote-write:

- [Prometheus](https://prometheus.io/docs/prometheus/latest/disabled_features/#remote-write-receiver) (`>=v2.25.0`):
  Prometheus is generally a pull-based system, but since `v2.25.0` has allowed for metrics to be written directly to it as well.
- [Grafana Mimir](https://grafana.com/docs/mimir/<MIMIR_VERSION>/references/http-api/#remote-write)
- [Thanos (`Receiver`)](https://thanos.io/tip/components/receive.md/)

Here is an example of a remote-write configuration for sending data to a local Prometheus instance:

```yaml
ruler:
  ... other settings ...

  remote_write:
    enabled: true
    clients:
      prometheus:
        url: http://localhost:9090/api/v1/write
```

Here is an example of a remote-write configuration for sending data to a Grafana Mimir instance:

```yaml
ruler:
  remote_write:
    enabled: true
    clients:
      mimir:
        url: http://mimir:9009/api/v1/push
```

If the Mimir endpoint requires authentication, configure it on the remote-write client:

```yaml
ruler:
  remote_write:
    enabled: true
    clients:
      mimir:
        url: https://mimir.example.com/api/v1/push
        basic_auth:
          username: <USERNAME>
          password: <PASSWORD>
```

By default, Loki adds the `X-Scope-OrgID` header using the tenant ID of the
recording rules that produced the samples. Do not set `X-Scope-OrgID` manually
under `headers`; Loki strips that header at runtime before sending remote-write requests.

Further configuration options can be found under [ruler](https://grafana.com/docs/loki/<LOKI_VERSION>/configure/#ruler).

### Operations

For information on managing recording rules, refer to the [Recording Rules](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/recording-rules/) page.

## Interacting with the Ruler

### Lokitool

Because the rule files are identical to Prometheus rule files, we can interact with the Loki Ruler via `lokitool`. You can download `lokitool` from the [Loki Releases page](https://github.com/grafana/loki/releases) under Assets. Note that versions of Loki older than 3.1 used `cortextool` instead of `lokitool`.

{{< admonition type="note" >}}
lokitool is intended to run against multi-tenant Loki. The commands need an `--id=` flag set to the Loki instance ID or set the environment variable `LOKI_TENANT_ID`. If Loki is running in single tenant mode, the required ID is `fake`.
{{< /admonition >}}

An example workflow is included below:

```sh
# format the rules.yaml file, reordering keys and reformatting PromQL expressions
lokitool rules format ./output/rules.yaml

# diff rules against the currently managed ruleset in Loki
lokitool rules diff --rule-dirs=./output

# diff only specific namespaces using comma-separated list
lokitool rules diff --rule-dirs=./output --namespaces=namespace1,namespace2

# diff using regex to match namespaces
lokitool rules diff --rule-dirs=./output --namespaces-regex='^prod-.*'

# diff while ignoring specific namespaces
lokitool rules diff --rule-dirs=./output --ignored-namespaces=test,dev

# diff while ignoring namespaces matching regex
lokitool rules diff --rule-dirs=./output --ignored-namespaces-regex='^test-.*'

# ensure the remote ruleset matches your local ruleset, creating/updating/deleting remote rules which differ from your local specification.
lokitool rules sync --rule-dirs=./output

# sync only specific namespaces (supports --namespaces, --namespaces-regex, --ignored-namespaces, --ignored-namespaces-regex)
lokitool rules sync --rule-dirs=./output --namespaces-regex='^prod-.*'

# print the remote ruleset
lokitool rules print
```

{{< admonition type="note" >}}
The `diff` and `sync` commands support namespace filtering with the following flags (only one can be used at a time):
- `--namespaces`: comma-separated list of namespaces to check
- `--namespaces-regex`: regex matching namespaces to check
- `--ignored-namespaces`: comma-separated list of namespaces to ignore
- `--ignored-namespaces-regex`: regex matching namespaces to ignore
{{< /admonition >}}

### Terraform

With the [Terraform provider for Loki](https://registry.terraform.io/providers/fgouteroux/loki/latest), you can manage alerts and recording rules in Terraform HCL format:

```tf
terraform {
  required_providers {
    loki = {
      source = "fgouteroux/loki"
    }
  }
}

# Provider config
provider "loki" {
  uri = "http://127.0.0.1:3100"
  org_id = "mytenant"
}

# Create an alert rule
resource "loki_rule_group_alerting" "test" {
  name      = "test1"
  namespace = "namespace1"
  rule {
    alert       = "HighPercentageError"
    expr        = <<EOT
sum(rate({app="foo", env="production"} |= "error" [5m])) by (job)
  /
sum(rate({app="foo", env="production"}[5m])) by (job)
  > 0.05
EOT
    for         = "10m"
    labels      = {
      severity = "warning"
    }
    annotations = {
      summary = "High request latency"
    }
  }
}

# Create a recording rule
resource "loki_rule_group_recording" "test" {
  name      = "test1"
  namespace = "namespace1"
  rule {
    expr   = "sum by (job) (http_inprogress_requests)"
    record = "job:http_inprogress_requests:sum"
  }
}

```

### Cortex rules action

The [Cortex rules action](https://github.com/grafana/cortex-rules-action) introduced Loki as a backend which can be handy for managing rules in a CI/CD pipeline. It can be used to lint, diff, and sync rules between a local directory and a remote Loki instance.

```yaml
- name: Lint Loki rules
  uses: grafana/cortex-rules-action@master
  env:
    ACTION: check
    RULES_DIR: <SOURCE_DIR_OF_RULES> # Example: logs/recording_rules/,logs/alerts/
    BACKEND: loki

- name: Deploy rules to Loki staging
  uses: grafana/cortex-rules-action@master
  env:
    CORTEX_ADDRESS: <LOKI_INGRESS_ADDR>
    CORTEX_TENANT_ID: fake
    ACTION: sync
    RULES_DIR: <SOURCE_DIR_OF_RULES> # Example: logs/recording_rules/,logs/alerts/
    BACKEND: loki
```

## Scheduling and best practices

One option to scale the Ruler is by scaling it horizontally. However, with multiple Ruler instances running they will need to coordinate to determine which instance will evaluate which rule. Similar to the ingesters, the Rulers establish a hash ring to divide up the responsibilities of evaluating rules.

The possible configurations are listed fully in the [configuration documentation](https://grafana.com/docs/loki/<LOKI_VERSION>/configure/). To shard rules across multiple Rulers, set `-ruler.enable-sharding` (`enable_sharding`) to `true` and configure the Ruler's ring. The ruler API (`-ruler.enable-api` / `enable_api`) is `true` by default and must remain enabled. This API registers the gRPC endpoint that Rulers use to exchange rule and alert state across the ring. From there the Rulers shard and handle the division of rules automatically. Unlike ingesters, Rulers do not hand over responsibility: all rules are re-sharded randomly every time a Ruler is added to or removed from the ring.

A full sharding-enabled Ruler example is:

```yaml
ruler_storage:
  backend: gcs
  gcs:
    bucket_name: <LOKI_RULES_BUCKET>

ruler:
  alertmanager_url: <ALERTMANAGER_ENDPOINT>
  enable_alertmanager_v2: true # true by default since Loki 3.2.0
  enable_api: true
  enable_sharding: true
  ring:
    kvstore:
      consul:
        host: consul.loki-dev.svc.cluster.local:8500
      store: consul
  rule_path: /tmp/rules
```

For details on how rules are distributed within a tenant (by group or by individual rule), refer to the [recording rules tuning documentation](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/recording-rules/#tuning). For per-tenant shard sizing, refer to [shuffle sharding in the ruler](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/shuffle-sharding/#shuffle-sharding-in-the-ruler).

## Ruler storage

The Ruler supports the following types of storage: `azure`, `gcs`, `s3`, `swift`, `cos`, `bos`, `alibabacloud`, and `local`. Most kinds of storage work with the sharded Ruler configuration in an obvious way, that is, configure all Rulers to use the same backend.

The local implementation reads the rule files off of the local filesystem. This is a read-only backend that does not support the creation and deletion of rules through the [Ruler API](https://grafana.com/docs/loki/<LOKI_VERSION>/reference/loki-http-api/#ruler). Despite the fact that it reads the local filesystem this method can still be used in a sharded Ruler configuration if the operator takes care to load the same rules to every Ruler. For instance, this could be accomplished by mounting a [Kubernetes ConfigMap](https://kubernetes.io/docs/concepts/configuration/configmap/) onto every Ruler pod.

A typical local configuration might look something like:

```yaml
  -ruler-storage.backend=local
  -ruler-storage.local.directory=/tmp/loki/rules
```

{{< admonition type="note" >}}
Loki also accepts the older, deprecated `-ruler.storage.type` and `-ruler.storage.local.directory` flags (or the equivalent nested `ruler.storage` YAML block) for backward compatibility. New configurations should use the top-level `ruler_storage` block or its `-ruler-storage.*` flags shown here instead.
{{< /admonition >}}

With the above configuration, the Ruler would expect the following layout:

```bash
/tmp/loki/rules/<tenant id>/rules1.yaml
                           /rules2.yaml
```

The `<tenant id>` directory name must match the tenant ID under which the Ruler evaluates rules. When `auth_enabled` is `false`, Loki runs in single tenant mode and the tenant ID defaults to `fake` (the default value of the `-auth.no-auth-tenant` flag), so with the configuration above the Ruler reads rule files from:

```bash
/tmp/loki/rules/fake/rules1.yaml
                    /rules2.yaml
```

{{< admonition type="note" >}}
If Loki is started with `-auth.no-auth-tenant` set to a custom value, use that value as the tenant directory name instead of `fake`.
{{< /admonition >}}

The local backend reads and parses every non-hidden file in the tenant directory: there is no glob matching (unlike Prometheus' [`rule_file`](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#configuration-file)) and subdirectories are ignored. If the tenant directory does not exist, the Ruler keeps running but logs an error on every rule sync (`level=error msg="unable to list rules" ... unable to read rule dir ...`) and evaluates no rules until the directory is created.

Note that `-ruler-storage.local.directory` is not the same as `rule_path`: the former is where the Ruler reads rule files from, while `rule_path` (default `/rules`) is a scratch directory where the Ruler writes temporary rule files during evaluation.

Yaml files are expected to be [Prometheus-compatible](https://prometheus.io/docs/prometheus/latest/configuration/alerting_rules/) but include LogQL expressions as specified earlier in this topic.

## Remote rule evaluation

With larger deployments and complex rules, running a ruler in local evaluation mode causes problems where results could be inconsistent or incomplete compared to what you see in Grafana. To solve this, use the remote evaluation mode to evaluate rules against the query frontend. A more detailed explanation can be found in [scalability documentation](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/scalability/#remote-rule-evaluation).

## Metrics backends vs in-memory

Currently the Loki Ruler is decoupled from a backing Prometheus store. Generally, the result of evaluating rules as well as the history of the alert's state are stored as a time series. Loki is unable to store/retrieve these in order to allow it to run independently of i.e. Prometheus. As a workaround, Loki keeps a small in memory store whose purpose is to lazy load past evaluations when rescheduling or resharding Rulers.

## Learn more

To learn more about Grafana managed alerts, you can visit the [Grafana YouTube channel](https://www.youtube.com/@Grafana), where you can find videos like the following:

- [Creating Alerts](https://www.youtube.com/watch?v=6W8Nu4b_PXM)
- [Create and receive your first alert](https://www.youtube.com/watch?v=YVhKNbQNNss)
