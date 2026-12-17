local lib = import 'grafana-databases-lib/main.libsonnet';
local dash = (import 'grafonnet-latest/main.libsonnet').apps.dashboard.v2;
local buildPanels = import './panels/overview.libsonnet';

local filename = 'loki-overview.json';
local components = {
  write: '(distributor|loki|loki-write.*|loki-single-binary)',
  read: '(query-frontend|querier|loki|loki-read.*|loki-single-binary)',
};

local link(title, uid) = { title: title, uid: uid };

{
  _lib:: lib.new({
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
      ],
    },
  }) {
    overview+: {
      local overview = self,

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
      panels+:: buildPanels(
        database=$._lib,
        jobLabel=$._config.per_job_label,
        components=components,
        requestJobs=overview.requestJobs,
        links=overview.links,
      ),

      rows:: {
        local p = overview.panels,
        health: overview.row(
          'Loki cluster health',
          [p.clusterHealth.links, p.clusterHealth.status, p.clusterHealth.alerts],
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
          [p.ruleEvaluations.links, p.ruleEvaluations.evaluations, p.ruleEvaluations.latency, p.ruleEvaluations.notifications],
        ),
        storage: overview.row(
          'Long-term storage (object storage)',
          [p.objectStorage.links, p.objectStorage.requests, p.objectStorage.operations, p.objectStorage.chunks],
        ),
      },
    },
  },

  grafanaDashboards+: {
    local overview = $._lib.overview,
    local rows = overview.rows,
    [filename]:
      overview.dashboard(
        uid=std.md5(filename),
        title='Loki / Overview',
        rows=[rows.health, rows.writes, rows.reads, rows.rules, rows.storage],
      ) + dash.spec.withTags($._config.tags),
  },
}
