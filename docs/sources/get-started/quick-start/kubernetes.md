---
title: Deploy Loki on Kubernetes with Alloy
menuTitle: Kubernetes quick start
weight: 400
description: How to deploy Loki on Kubernetes in monolithic mode and ship Pod logs to it using Grafana Alloy.
---

# Deploy Loki on Kubernetes with Alloy

Because all Loki implementations are unique, the installation process is different for every user.
But there are some steps in the process that are common to every installation.

To collect logs and view your log data generally involves the following steps:

![Loki implementation steps](../loki-install.png)

1. Install Loki on Kubernetes in monolithic (single-binary) mode, using the recommended [Helm chart](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-monolithic/).
   Supply the Helm chart with your object storage authentication details.
   - [Storage options](https://grafana.com/docs/loki/<LOKI_VERSION>/operations/storage/)
   - [Configuration reference](https://grafana.com/docs/loki/<LOKI_VERSION>/configure/)
   - There are [examples](https://grafana.com/docs/loki/<LOKI_VERSION>/configure/examples/) for specific object storage providers that you can modify.
1. Deploy [Grafana Alloy](https://grafana.com/docs/alloy/latest/) to collect logs from your applications.
   1. On Kubernetes, deploy Grafana Alloy using the Helm chart.
      Configure Grafana Alloy to scrape logs from your Kubernetes cluster, and add your Loki endpoint details.
      Refer to the following section for an example Grafana Alloy configuration file.
   1. Add [labels](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/labels/) to your logs following our [best practices](https://grafana.com/docs/loki/<LOKI_VERSION>/get-started/labels/bp-labels/).
      Most Loki users start by adding labels that describe where the logs are coming from such as region, cluster, or environment.
1. Deploy [Grafana](https://grafana.com/docs/grafana/latest/setup-grafana/) or [Grafana Cloud](https://grafana.com/docs/grafana-cloud/quickstart/) and configure a [Loki data source](https://grafana.com/docs/grafana/latest/datasources/loki/configure/).
1. View your logs in Grafana:
   - **[Logs Drilldown](https://grafana.com/docs/grafana-cloud/visualizations/simplified-exploration/logs/)**: Automatically visualize and explore your logs without writing LogQL. From the Grafana main menu, select **Drilldown** > **Logs**.
   - **[Grafana Explore](https://grafana.com/docs/grafana/latest/explore/)**: Build and run your own [LogQL](https://grafana.com/docs/loki/<LOKI_VERSION>/query/) queries. To [view logs in Explore](https://grafana.com/docs/grafana/latest/explore/logs-integration/):
     1. Pick a time range.
     1. Choose the Loki data source.
     1. Use LogQL in the [query editor](https://grafana.com/docs/grafana/latest/datasources/loki/query-editor/), use the Builder view to explore your labels, or select from sample pre-configured queries using the **Kick start your query** button.

**Next steps:** Explore your logs with [Logs Drilldown](https://grafana.com/docs/grafana-cloud/visualizations/simplified-exploration/logs/), or learn the Loki query language, [LogQL](https://grafana.com/docs/loki/<LOKI_VERSION>/query/).

## Example Grafana Alloy configuration file to ship Kubernetes Pod logs to Loki

To deploy Grafana Alloy to collect Pod logs from your Kubernetes cluster and ship them to Loki, you can use a Helm chart, and a `values.yaml` file.

This sample `values.yaml` file is configured to:

- Install Grafana Alloy to discover Pod logs.
- Add `container` and `pod` labels to the logs.
- Push the logs to your Loki cluster using the tenant ID `local`.

1. Install Loki with the [monolithic Helm chart](https://grafana.com/docs/loki/<LOKI_VERSION>/setup/install/helm/install-monolithic/), setting `deploymentMode: Monolithic`.

1. Deploy Grafana Alloy using the Helm chart. Refer to [Install Grafana Alloy on Kubernetes](https://grafana.com/docs/alloy/latest/get-started/install/kubernetes/) for more information.

1. Create a `values.yaml` file, based on the following example, making sure to update the value for `forward_to = [loki.write.endpoint.receiver]`:

   ```yaml
   alloy:
     mounts:
       varlog: true
     configMap:
       content: |
         logging {
           level  = "info"
           format = "logfmt"
         }

         discovery.kubernetes "pods" {
           role = "pod"
         }

         loki.source.kubernetes "pods" {
           targets    = discovery.kubernetes.pods.targets
           forward_to = [loki.write.endpoint.receiver]
         }

         loki.write "endpoint" {
           endpoint {
               url = "http://loki.default.svc.cluster.local:3100/loki/api/v1/push"
               tenant_id = "local"
           }
         }
   ```

   {{< admonition type="note" >}}
   The monolithic Helm chart exposes Loki directly on the `loki` Kubernetes service, port `3100`. It doesn't deploy a separate nginx gateway, so don't use a `loki-gateway` hostname here.
   {{< /admonition >}}

1. Then install Alloy in your Kubernetes cluster using:

   ```bash
   helm install alloy grafana/alloy -f ./values.yaml
   ```

## Sample Alloy scenarios

The [Alloy scenarios repo](https://github.com/grafana/alloy-scenarios) contains a collection of dozens of working Alloy scenarios.
