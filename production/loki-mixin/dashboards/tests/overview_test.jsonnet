local contains(s, term) = std.length(std.findSubstr(term, s)) > 0;
local mixin = import '../../mixin.libsonnet';
local filename = 'loki-overview.json';
local dashboard(m) = m.grafanaDashboards[filename];
local oss = dashboard(mixin { _config+: { thanos+: { enabled: false } } }).spec;
local custom = dashboard(mixin {
  _lib+: {
    overview+: {
      panels+: { reads+: { latency+: { spec+: { title: 'Custom latency' } } } },
      rows+: {
        writes+: { spec+: { title: 'Custom writes' } },
        health+: { panels:: [super.panels[2], super.panels[1], super.panels[0]] },
      },
      requestJobs+: { read: 'read-proxy' },
      links+: { read+: [{ title: 'Details', uid: 'details' }] },
    },
  },
}).spec;
local expr(spec, panel) = spec.elements[panel].spec.data.spec.queries[0].spec.query.spec.expr;
local links = custom.elements['read-links'].spec.vizConfig.spec.options.content;
local datasource = oss.variables[0].spec;
assert datasource.label == 'Data source';
assert oss.elements['read-requests'].spec.data.spec.queries[0].spec.query.datasource.name == '$' + datasource.name;
local cluster = oss.variables[1].spec;
local regional = dashboard(mixin {
  _config+: { per_cluster_label: 'region', per_namespace_label: 'ns', per_job_label: 'service' },
  _lib+: { config+: { datasource: 'metrics-uid' } },
}).spec;
assert regional.variables[2].spec.query.spec.query == 'label_values(loki_build_info{region=~"$cluster"}, ns)';
assert regional.variables[2].spec.query.datasource.name == 'metrics-uid';
assert regional.elements.status.spec.data.spec.queries[0].spec.query.datasource.name == 'metrics-uid';
local reads = oss.elements['read-latency'].spec.data.spec.queries;
assert std.length(reads) == 3;
assert std.all([contains(q.spec.query.spec.expr, ' or ') for q in reads]);
assert contains(expr(oss, 'read-latency'), 'rate(loki_request_duration_seconds{');
assert contains(expr(oss, 'read-latency'), 'cluster_job_route:loki_request_duration_seconds_bucket:sum_rate');
assert contains(reads[2].spec.query.spec.expr, 'histogram_avg(');
assert contains(expr(regional, 'write-latency'), 'rate(loki_request_duration_seconds_bucket{');
local queries(panel) = [q.spec.query.spec.expr for q in oss.elements[panel].spec.data.spec.queries];
local handle = '/httpgrpc[.]HTTP/Handle';
assert std.all([contains(q, handle) for q in queries('write-requests') + queries('write-latency')]);
assert !contains(expr(oss, 'read-requests'), handle);
local storage = queries('status')[3];
assert contains(storage, 'chunks_flush_requests_total') && contains(storage, '> 0)') && contains(storage, 'or vector(-1)');
local rules = [queries('status')[2]] + queries('evaluations') + queries('evaluation-latency') + queries('notifications');
assert std.all([contains(q, 'loki_prometheus_') && contains(q, 'cortex_prometheus_') for q in rules]);
local chunks = expr(regional, 'chunks');
assert contains(chunks, 'sum by (region, ns) (increase(loki_ingester_chunks_flushed_total');
assert contains(chunks, 'max by (region, ns) (loki_distributor_replication_factor');
assert cluster.multi && cluster.includeAll && cluster.current.value == ['$__all'];
assert contains(oss.variables[2].spec.query.spec.query, 'cluster=~"$cluster"');
assert dashboard(mixin).metadata.name == std.md5(filename);
assert !contains(oss.elements['health-links'].spec.vizConfig.spec.options.content, '/d/object-store');
assert contains(expr(oss, 'read-requests'), 'query-frontend');
assert contains(expr(custom, 'read-latency'), 'read-proxy');
assert contains(expr(custom, 'queries'), 'read-proxy');
assert contains(expr(custom, 'write-requests'), 'distributor');
assert custom.elements['read-latency'].spec.title == 'Custom latency';
assert custom.elements['write-latency'] == oss.elements['write-latency'];
assert custom.layout.spec.rows[1].spec.title == 'Custom writes';
assert custom.layout.spec.rows[0].spec.layout.spec.items[0].spec.element.name == 'alerts';
assert custom.elements.status == oss.elements.status;
assert contains(links, '/d/details?') && contains(links, '/d/reads?');
assert contains(expr(regional, 'write-latency'), 'service=~');
true
