{
  local makePrefix(groups) = std.join('_', groups),
  local makeGroupBy(groups) = std.join(', ', groups),

  _config+:: {
    // Tags for dashboards.
    tags: ['loki'],

    // The label used to differentiate between different Loki components
    per_component_label: 'container',

    // The label used to differentiate between different application instances (i.e. 'pod' in a kubernetes install).
    per_instance_label: 'pod',

    // The label used to differentiate between different nodes (i.e. servers).
    per_node_label: 'instance',

    // The label used to differentiate between different clusters.
    per_cluster_label: 'cluster',
    per_namespace_label: 'namespace',
    per_job_label: 'job',

    // The Log Formater that is used within the Dashboards (logfmt,json)
    log_format: 'logfmt',

    // Grouping labels, to uniquely identify and group by {jobs, clusters}
    job_labels: [$._config.per_cluster_label, $._config.per_namespace_label, $._config.per_job_label],
    cluster_labels: [$._config.per_cluster_label, $._config.per_namespace_label],

    // Each group prefix is composed of `_`-separated labels
    group_prefix_jobs: makePrefix($._config.job_labels),
    group_prefix_clusters: makePrefix($._config.cluster_labels),

    // Each group-by label list is `, `-separated and unique identifies
    group_by_job: makeGroupBy($._config.job_labels),
    group_by_cluster: makeGroupBy($._config.cluster_labels),

    // Enable dashboard and panels for Grafana Labs internal components.
    internal_components: false,

    blooms: {
      // Whether or not to include blooms specific dashboards
      enabled: true,
    },

    thanos: {
      // Whether or not to include thanos specific dashboards
      enabled: true,
    },

    operational: {
      // Whether or not to include memcached in the operational dashboard
      memcached: true,
      // Whether or not to include consul in the operational dashboard
      consul: false,
      // Whether or not to include gcs in the operational dashboard
      gcs: true,
      // Whether or not to include s3 in the operational dashboard
      s3: true,
      // Whether or not to include azure blob in the operational dashboard
      azureBlob: true,
    },

    // Tunes histogram recording rules to aggregate over this interval.
    // Set to at least twice the scrape interval; otherwise, recording rules will output no data.
    // Set to four times the scrape interval to account for edge cases: https://www.robustperception.io/what-range-should-i-use-with-rate/
    recording_rules_range_interval: '1m',

    // Meta-monitoring related configuration
    meta_monitoring: {
      enabled: false,
    },

    // Enable panels that depend on the HPAs of auto-scaled components (kube-state-metrics
    // kube_horizontalpodautoscaler_*).
    autoscaling_metrics: false,

    // 'keda' adds trigger and failure panels; 'hpa' shows only HPA replica metrics.
    autoscaling_mode: 'keda',

    // Native HPA name regexes keyed by component. Match the complete rendered
    // HPA name, including the Helm fullname. Omitted components match no HPA.
    autoscaling_native_hpa_names: {},

    // KEDA names the HPA behind a ScaledObject "keda-hpa-<ScaledObject name>".
    autoscaling_hpa_prefix: 'keda-hpa-',

    // HPA name (without the prefix) of each component, as a regex. Components
    // without an HPA show "Not auto-scaled".
    autoscaling_hpa_names: {
      gateway: 'cortex-gw(-internal)?',
      distributor: 'distributor',
      query_frontend: 'query-frontend',
      query_scheduler: 'query-scheduler',
      querier: 'querier.*',
      index_gateway: 'index-gateway',
      bloom_gateway: 'bloom-gateway',
      ingester: '(partition-)?ingester.*',
      ruler: 'ruler',
    },
  },
}
