local lib = import 'grafana-databases-lib/main.libsonnet';

// Include HTTP pushes forwarded to the distributor through the HTTP-over-gRPC handler.
local writeHTTP = [
  'api_prom_push',
  'loki_api_v1_push',
  'api_v1_push',
  'otlp_v1_logs',
  '/httpgrpc[.]HTTP/Handle',
];
local writeGRPC = [
  '/logproto.Pusher/Push',
];
local readHTTP = [
  'api_prom_rules',
  'api_prom_rules_namespace_groupname',
  'api_v1_rules',
  'loki_api_v1_delete',
  'loki_api_v1_detected_labels',
  'loki_api_v1_detected_fields',
  'loki_api_v1_index_stats',
  'loki_api_v1_index_volume',
  'loki_api_v1_index_volume_range',
  'loki_api_v1_label_name_values',
  'loki_api_v1_label_values',
  'loki_api_v1_labels',
  'loki_api_v1_patterns',
  'loki_api_v1_query',
  'loki_api_v1_query_range',
  'loki_api_v1_series',
  'prometheus_api_v1_rules',
];
local readGRPC = [
  '/httpgrpc.*',
  '/frontendv2pb.FrontendForQuerier/QueryResult',
];

// Query builders
local requestErrors(labels) = lib.promql.errors(
  metric='loki_request_duration_seconds_count',
  errLabels='status_code=~"5.*|error"',
  labels=labels,
);

local classicLatencyFallback(clusterLabel, jobLabel, labels) =
  // Recording rules group by the literal job label. Use raw rates for custom labels.
  local rate(part) =
    if jobLabel == 'job' then
      '%s_job_route:loki_request_duration_seconds_%s:sum_rate{%s}' % [clusterLabel, part, labels]
    else
      'rate(loki_request_duration_seconds_%s{%s}[$__rate_interval])' % [part, labels];

  lib.promql.classicLatency(rate('bucket'), rate('sum'), rate('count'));

local latency(query, clusterLabel, jobLabel, labels) =
  // Use native histograms first. Only the classic fallback uses recording rules.
  local rates = lib.promql.latency(
    'rate(loki_request_duration_seconds{%s}[$__rate_interval])' % labels,
    fallback=classicLatencyFallback(clusterLabel, jobLabel, labels),
  );

  [
    query('99th percentile', rates.percentile(0.99)),
    query('50th percentile', rates.percentile(0.50)),
    query('Average', rates.average),
  ];

// The timeline maps -1 to "No data" when there are no attempts.
local failureRatio(failures, attempts) = |||
  (%(failures)s or vector(0))
  / (%(attempts)s > 0)
  or vector(-1)
||| % { failures: failures, attempts: attempts };

// Prefer Loki metrics per cluster and namespace during ruler migrations.
local rulerRate(metric, scope, groupBy) = |||
  sum(
    sum by (%(groupBy)s) (rate(loki_prometheus_%(metric)s{%(scope)s}[$__rate_interval]))
    or
    sum by (%(groupBy)s) (rate(cortex_prometheus_%(metric)s{%(scope)s}[$__rate_interval]))
  )
||| % { groupBy: groupBy, metric: metric, scope: scope };

// Each replica reports successful flushes. Apply increase before summing to
// handle counter resets, then normalize each deployment by its own replica count.
local estimatedChunks(scope, groupBy) = |||
  sum(
    sum by (%(groupBy)s) (increase(loki_ingester_chunks_flushed_total{%(scope)s}[15m]))
    /
    (max by (%(groupBy)s) (loki_distributor_replication_factor{%(scope)s}) > 0)
  )
||| % { groupBy: groupBy, scope: scope };

// Request jobs may be overridden independently of the components reporting health.
local buildQueries(database, jobLabel, components, requestJobs) =
  local query = database.overview.query;
  local clusterLabel = database.config.clusterLabel;
  local outcomes(total, failed, success='successful') =
    local rates = lib.promql.outcomes(total, failed);
    [query(success, rates.successful), query('failed', rates.failed)];

  local cluster = '%s=~"$cluster"' % clusterLabel;
  local scope = database.config.selector;
  local groupBy = std.join(', ', database.config.groupBy);
  local ruler(metric) = rulerRate(metric, scope, groupBy);

  local selector(base, jobs, routes) =
    '%s, %s=~"($namespace)/%s", route=~"(%s)"' % [base, jobLabel, jobs, std.join('|', routes)];

  local requestRate(labels) = 'rate(loki_request_duration_seconds_count{%s}[$__rate_interval])' % labels;
  local rate(metric) = 'sum(rate(%s{%s}[$__rate_interval]))' % [metric, scope];

  local requestsByStatus(labels) = query('{{status}}', lib.promql.requestsByStatus(requestRate(labels)));

  local writes = selector(cluster, requestJobs.write, writeHTTP);
  local reads = selector(cluster, requestJobs.read, readHTTP);
  local evaluations = ruler('rule_evaluations_total');
  local failures = ruler('rule_evaluation_failures_total');

  {
    scope: scope,
    status: [
      query('Writes', requestErrors(selector(scope, components.write, writeGRPC + writeHTTP))),
      query('Reads', requestErrors(selector(scope, components.read, readGRPC + readHTTP))),
      query('Rule evaluations', failureRatio(failures, evaluations)),
      // Requests include failed attempts, even when no chunks were stored.
      query('Object storage', failureRatio(
        rate('loki_ingester_chunks_flush_failures_total'),
        rate('loki_ingester_chunks_flush_requests_total'),
      )),
    ],

    writeRequests: [requestsByStatus(writes)],
    writeLatency: latency(query, clusterLabel, jobLabel, writes),
    ingestion: [query('lines / sec', rate('loki_distributor_lines_received_total'))],

    readRequests: [requestsByStatus(reads)],
    readLatency: latency(query, clusterLabel, jobLabel, reads),
    queries: [query('{{route}}', 'sum by (route) (%s)' % requestRate(reads))],

    evaluations: outcomes(evaluations, failures, success='success') + [
      query('missed', ruler('rule_group_iterations_missed_total')),
    ],
    evaluationLatency: [
      query('average', '%s / %s' % [
        ruler('rule_evaluation_duration_seconds_sum'),
        ruler('rule_evaluation_duration_seconds_count'),
      ]),
    ],
    notifications: outcomes(
      ruler('notifications_sent_total'),
      ruler('notifications_errors_total'),
    ),

    storageRequests: outcomes(
      rate('loki_objstore_bucket_operations_total'),
      rate('loki_objstore_bucket_operation_failures_total'),
    ),
    operations: [
      query('{{operation}}', |||
        sum by (operation) (rate(loki_objstore_bucket_operations_total{%s}[$__rate_interval]))
      ||| % scope),
    ],
    chunks: [query('chunks', estimatedChunks(scope, groupBy))],
  };

// Keep route names readable and let Grafana assign the series colors.
local route(suffix, label) = {
  matcher: { id: 'byRegexp', options: '/.*%s($|[^_])/' % suffix },
  properties: [{ id: 'displayName', value: label }],
};

local queryOverrides = [
  route('api_v1_query', 'instant queries'),
  route('api_v1_query_range', 'range queries'),
  route('_api_v1_labels', '"label names" queries'),
  route('_api_v1_label_name_values', '"label values" queries'),
  route('_api_v1_series', 'series queries'),
  route('_api_v1_patterns', 'patterns queries'),
  route('_api_v1_detected_labels', '"detected labels" queries'),
  route('_api_v1_detected_fields', '"detected fields" queries'),
  route('_api_v1_index_stats', '"index stats" queries'),
  route('_api_v1_index_volume', '"index volume" queries'),
  route('_api_v1_index_volume_range', '"index volume" range queries'),
  route('_api_v1_delete', 'delete queries'),
  route('api_v1_rules', 'rules queries'),
  route('api_prom_rules', 'rules queries (Prometheus)'),
  route('api_prom_rules_namespace_groupname', 'rules by namespace/groupname queries (Prometheus)'),
  route('api_v1_rules_namespace_groupname', 'rules by namespace/groupname queries'),
];

// Extend the shared groups with Loki-specific ingestion, query and chunk panels.
// Each section is independently overridable through _lib.overview.panels.
function(database, jobLabel, components, requestJobs, links)
  local q = buildQueries(database, jobLabel, components, requestJobs);
  {
    clusterHealth: database.overview.panels.health(links.health, q.scope, q.status),

    writes: database.overview.panels.traffic(
      key='write',
      title='Write',
      links=links.write,
      requests=q.writeRequests,
      latency=q.writeLatency,
    ) {
      ingestion: database.overview.series(
        'ingestion',
        title='Ingestion / sec',
        unit='cps',  // Counts per second, here log lines per second.
        queries=q.ingestion,
        stacked=true,
      ),
    },

    reads: database.overview.panels.traffic(
      key='read',
      title='Read',
      links=links.read,
      requests=q.readRequests,
      latency=q.readLatency,
    ) {
      queries: database.overview.series(
        'queries',
        title='Queries / sec',
        unit='reqps',
        queries=q.queries,
        stacked=true,
        overrides=queryOverrides,
      ),
    },

    ruleEvaluations: database.overview.panels.rules(
      links=links.rules,
      evaluations=q.evaluations,
      latency=q.evaluationLatency,
      notifications=q.notifications,
    ),

    objectStorage: database.overview.panels.storage(
      links=links.storage,
      requests=q.storageRequests,
      operations=q.operations,
    ) {
      chunks: database.overview.series(
        'chunks',
        title='Estimated chunks stored in the last 15m',
        unit='short',
        queries=q.chunks,
      ) {
        spec+: {
          description: 'Successful chunk flushes divided by the replication factor. Replica lag, retries and replication changes can skew the estimate. This does not measure retained objects.',
        },
      },
    },
  }
