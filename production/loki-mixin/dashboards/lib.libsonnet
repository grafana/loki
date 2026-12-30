local lib = import 'grafana-databases-lib/main.libsonnet';

{
  // Dashboards extend this instance with their own configuration, panels and rows.
  _lib:: lib.new({
    clusterLabel: $._config.per_cluster_label,
    namespaceLabel: $._config.per_namespace_label,
  }),
}
