// Alerts of the read replica (-target=read-replica), which serves the recent
// data of a Kafka partition from its local disk. Enable them with
// _config.read_replica.enabled.
{
  local cfg = $._config.read_replica,
  local by = '%s, %s' % [$._config.group_by_cluster, $._config.per_instance_label],
  local params = {
    by: by,
    selector: cfg.selector,
    retain_period_seconds: cfg.retain_period_seconds,
    // The oldest chunk outlives the retain period by a sweep, and a margin.
    max_oldest_chunk_age_seconds: cfg.retain_period_seconds + 15 * 60,
    max_checkpoint_age_seconds: 4 * cfg.checkpoint_interval_seconds,
    max_lag_seconds: cfg.max_lag_seconds,
  },
  local description(text) = std.strReplace(text, 'cluster', $._config.per_cluster_label),

  prometheusAlerts+:: {
    groups+: if !cfg.enabled then [] else [
      {
        name: 'loki_read_replica_alerts',
        rules: [
          {
            alert: 'LokiReadReplicaLagging',
            expr: |||
              histogram_quantile(0.99,
                sum by (%(by)s, le) (
                  rate(loki_kafka_client_partition_reader_consumption_lag_seconds_bucket{phase="running", %(selector)s}[5m])
                )
              ) > %(max_lag_seconds)s
            ||| % params,
            'for': '15m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              summary: 'A Loki read replica is behind its partition.',
              description: description(|||
                {{ $labels.cluster }} {{ $labels.namespace }} {{ $labels.pod }} consumes its partition {{ printf "%.0f" $value }}s behind, so the queries it answers miss the most recent logs.
              |||),
            },
          },
          {
            alert: 'LokiReadReplicaDiskFull',
            expr: |||
              max by (%(by)s) (loki_read_replica_disk_full{%(selector)s}) > 0
            ||| % params,
            'for': '10m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              summary: 'A Loki read replica stopped consuming because its disk is full.',
              description: description(|||
                {{ $labels.cluster }} {{ $labels.namespace }} {{ $labels.pod }} is past -read-replica.disk-full-threshold, so it stopped consuming its partition until eviction frees space. Its volume is too small for -read-replica.retain-period.
              |||),
            },
          },
          {
            alert: 'LokiReadReplicaChunkSpillFailures',
            expr: |||
              sum by (%(by)s) (increase(loki_read_replica_chunk_spill_failures_total{%(selector)s}[10m])) > 0
            ||| % params,
            'for': '15m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              summary: 'A Loki read replica fails to move closed chunks to its disk.',
              description: description(|||
                {{ $labels.cluster }} {{ $labels.namespace }} {{ $labels.pod }} keeps closed chunks in memory because it fails to write them to its disk.
              |||),
            },
          },
          {
            alert: 'LokiReadReplicaChunkFileReadFailures',
            // A query can race the eviction of a chunk, so missing files are expected.
            expr: |||
              sum by (%(by)s, reason) (increase(loki_ingester_chunk_file_read_failures_total{reason!="missing", %(selector)s}[10m])) > 0
            ||| % params,
            'for': '15m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              summary: 'A Loki read replica skips chunk files it fails to read.',
              description: description(|||
                {{ $labels.cluster }} {{ $labels.namespace }} {{ $labels.pod }} skips chunk files because they are {{ $labels.reason }}, so its query results miss their logs.
              |||),
            },
          },
          {
            alert: 'LokiReadReplicaCheckpointFailures',
            expr: |||
              sum by (%(by)s) (increase(loki_read_replica_checkpoint_failures_total{%(selector)s}[30m])) > 0
            ||| % params,
            'for': '5m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              summary: 'A Loki read replica fails to checkpoint.',
              description: description(|||
                {{ $labels.cluster }} {{ $labels.namespace }} {{ $labels.pod }} fails to write its checkpoints, so a restart consumes more of its partition again.
              |||),
            },
          },
          {
            alert: 'LokiReadReplicaCheckpointTooOld',
            // A replica that never checkpointed yet has no timestamp.
            expr: |||
              (time() - max by (%(by)s) (loki_read_replica_last_checkpoint_timestamp_seconds{%(selector)s}) > %(max_checkpoint_age_seconds)s)
              and
              max by (%(by)s) (loki_read_replica_last_checkpoint_timestamp_seconds{%(selector)s}) > 0
            ||| % params,
            'for': '10m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              summary: 'A Loki read replica has not checkpointed recently.',
              description: description(|||
                {{ $labels.cluster }} {{ $labels.namespace }} {{ $labels.pod }} last checkpointed {{ printf "%.0f" $value }}s ago, so a restart consumes more of its partition again.
              |||),
            },
          },
          {
            alert: 'LokiReadReplicaEvictionStalled',
            expr: |||
              max by (%(by)s) (loki_read_replica_oldest_chunk_age_seconds{%(selector)s}) > %(max_oldest_chunk_age_seconds)s
            ||| % params,
            'for': '15m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              summary: 'A Loki read replica keeps chunks past its retain period.',
              description: description(|||
                {{ $labels.cluster }} {{ $labels.namespace }} {{ $labels.pod }} keeps a chunk cut {{ printf "%%.0f" $value }}s ago, past its retain period of %(retain_period_seconds)ss, so its disk fills up.
              |||) % params,
            },
          },
        ],
      },
    ],
  },
}
