# loki-mixin

loki-mixin is a jsonnet library containing a set of Loki monitoring dashboards, alerts and rules collected based on our experience operating Loki in Grafana Cloud.

## Dashboards

To test the dashboards against a local grafana & Loki setup perform the following steps.

### Pre-requisites

* jb is a jsonnet package manager
To install it follow the instructions at: <https://github.com/jsonnet-bundler/jsonnet-bundler>.

* Grizzly is a tool for managing jsonnet dashboards in Grafana: <https://github.com/grafana/grizzly>.
To install it follow the instructions at: <https://grafana.github.io/grizzly/installation/>.

* Make sure you have the latest dependencies in the `vendor` directory by running the following command in `production/loki-mixin`:

```shell
jb install
```

* On your Grafana instance create an API key with role 'Admin' under Configuration > API keys.
Copy this key for the next step.

### Autoscaling panels

The Resources dashboards omit autoscaling panels by default. If you use KEDA,
set `_config.autoscaling_metrics: true` to show HPA replicas and bounds,
per-trigger desired replicas, and scaler failures. The default mode uses the
hosted Loki KEDA names.

Both modes require the `kube_horizontalpodautoscaler_*` metrics from
kube-state-metrics. The per-trigger and failure panels in KEDA mode also
require `keda_scaler_*` metrics from KEDA. If you already set
`autoscaling_metrics: true`, these metrics replace the `loki_autoscaler_*`
metrics previously used by the autoscaling panels.

For a native Kubernetes HPA, set the mode to `hpa` and supply the complete HPA
name regex for each component you monitor. Use the HPA's rendered
`metadata.name`, including any Helm fullname override. For example, if Helm
rendered the querier HPA as `logs-prod-querier`, add this overlay to your mixin:

```jsonnet
{
  _config+:: {
    autoscaling_metrics: true,
    autoscaling_mode: 'hpa',
    autoscaling_native_hpa_names+: {
      querier: 'logs-prod-querier',
    },
  },
}
```

Native mode shows the minimum, maximum, current, and desired replica counts from
kube-state-metrics. Components without a matching HPA display "Not auto-scaled".

### Testing dashboards

To test the dashboard in your local grafana instance, in directory `production/loki-mixin` run the command:

```shell
GRAFANA_URL=http://localhost:3000 GRAFANA_TOKEN=<API_KEY> JSONNET_PATH=$(pwd)/lib:$(pwd)/vendor grr watch ./ dashboards.libsonnet
```

`grr watch` will detect changes when you save files and try to add/update dashboards:

```shell
INFO[0000] Watching for changes
INFO[0005] Changes detected. Applyingdashboards.libsonnet
INFO[0007] Applying 10 resources
Dashboard.reads-resources added
Dashboard.writes-resources added
Dashboard.reads updated
Dashboard.writes updated
...
```

**Disclaimer:** Since these dashboards are used on our own production setup, these contain very specific configurations to our cloud environment which may need to overridden for other setups and use-cases.
