local lib = import 'grafana-databases-lib/main.libsonnet';
local dash = (import 'grafonnet-latest/main.libsonnet').apps.dashboard.v2;
local buildPanels = import './panels/overview.libsonnet';

local filename = 'loki-overview.json';
local components = {
  write: '(distributor|loki|loki-write.*|loki-single-binary)',
  read: '(query-frontend|querier|loki|loki-read.*|loki-single-binary)',
};

// The values match the native and classic query guards in mixin-utils.
local latencyMetrics = {
  kind: 'CustomVariable',
  spec: {
    name: 'latency_metrics',
    label: 'Latency metrics',
    query: 'native : -1,classic : 1',
    current: { text: 'native', value: '-1' },
    options: [
      { text: 'native', value: '-1', selected: true },
      { text: 'classic', value: '1', selected: false },
    ],
    multi: false,
    includeAll: false,
    allowCustomValue: false,
    hide: 'dontHide',
    skipUrlSync: false,
  },
};

local link(title, uid) = { title: title, uid: uid };

{
  _overview+:: {
    local opts = self,

    config: {
      local shared = self,
      clusterLabel: $._config.per_cluster_label,
      namespaceLabel: $._config.per_namespace_label,
      overview+: {
        // A Loki namespace identifies a cell even when its cluster is unknown.
        variables: [
          lib.variables.datasource(),
          lib.variables.labels(
            name='cluster',
            metric='loki_build_info',
            label=shared.clusterLabel,
            datasource=shared.datasource,
            allByDefault=true,
          ),
          lib.variables.labels(
            name='namespace',
            metric='loki_build_info{%s=~"$cluster"}' % shared.clusterLabel,
            label=shared.namespaceLabel,
            datasource=shared.datasource,
          ),
          latencyMetrics,
        ],
      },
    },
    database:: lib.new(opts.config),

    requestJobs: components,
    local storage = if $._config.thanos.enabled then [link('Object storage', 'object-store')] else [],
    links: {
      health: [
        link('Writes', 'writes'),
        link('Reads', 'reads'),
        link('Recording rules', 'recording-rules'),
      ] + storage,
      write: [
        link('Writes', 'writes'),
        link('Writes resources', 'writes-resources'),
        link('Retention', 'retention'),
      ],
      read: [link('Reads', 'reads'), link('Reads resources', 'reads-resources')],
      rules: [link('Recording rules', 'recording-rules')],
      storage: storage + [link('Retention', 'retention')],
    },

    // Override individual panels within a section, e.g. panels+: { reads+: { latency+: ... } }.
    panels:: buildPanels(
      database=opts.database,
      jobLabel=$._config.per_job_label,
      components=components,
      requestJobs=opts.requestJobs,
      links=opts.links,
    ),

    rows:: {
      local p = opts.panels,
      local overview = opts.database.overview,
      health: overview.row(
        'Loki cluster health',
        [p.health.links, p.health.status, p.health.alerts],
        widths=[6, 12, 6],
      ),
      writes: overview.row(
        'Writes',
        [p.writes.links, p.writes.requests, p.writes.latency, p.writes.ingestion],
      ),
      reads: overview.row(
        'Reads',
        [p.reads.links, p.reads.requests, p.reads.latency, p.reads.queries],
      ),
      rules: overview.row(
        'Recording and alerting rules',
        [p.rules.links, p.rules.evaluations, p.rules.latency, p.rules.notifications],
      ),
      storage: overview.row(
        'Long-term storage (object storage)',
        [p.storage.links, p.storage.requests, p.storage.operations, p.storage.chunks],
      ),
    },
  },

  grafanaDashboards+: {
    local rows = $._overview.rows,
    [filename]:
      $._overview.database.overview.dashboard(
        uid=std.md5(filename),
        title='Loki / Overview',
        rows=[rows.health, rows.writes, rows.reads, rows.rules, rows.storage],
      ) + dash.spec.withTags($._config.tags),
  },
}
