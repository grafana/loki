local mixin = import 'mixin.libsonnet';
local meta = (import 'config.libsonnet') + (import 'mixin-meta-monitoring.libsonnet');

local rows(config, dashboard, title) = [
  row
  for row in config.grafanaDashboards[dashboard].rows
  if row.title == title
];

local checkSelectors(row, isMeta, zoneAware, includeHelm=true) =
  local prefix = 'job=~"($namespace)/(';
  local checkTarget(expr) =
    local parts = std.split(expr, prefix);
    assert std.length(parts) > 1 : expr;
    std.all([
      local jobs = std.split(std.split(part, ')"')[0], '|');
      std.member(jobs, '[^/]+-ingester') == includeHelm &&
      std.member(jobs, if zoneAware then 'ingester-zone.*' else 'ingester.*') &&
      std.member(jobs, if zoneAware then 'partition-ingester-.*' else 'partition-ingester.*') &&
      std.member(jobs, 'loki-single-binary') == isMeta
      for part in parts[1:]
    ]);
  assert std.length(row.panels) == 3;
  std.all([
    std.length(panel.targets) > 0 && std.all([checkTarget(target.expr) for target in panel.targets])
    for panel in row.panels
  ]);

local check(config, dashboard, isMeta) =
  local disabled = config { _config+:: { show_zone_aware_ingesters: false } };
  local zone = rows(config, dashboard, 'Ingester (zone aware)');
  local ordinary = rows(disabled, dashboard, 'Ingester');
  assert config._config.meta_monitoring.enabled == isMeta;
  assert std.length(zone) == 1;
  assert checkSelectors(zone[0], isMeta, true) : dashboard;
  assert checkSelectors(rows(config, dashboard, 'Ingester')[0], isMeta, false, includeHelm=false) : dashboard;
  assert std.length(rows(disabled, dashboard, 'Ingester (zone aware)')) == 0;
  assert std.length(ordinary) == 1;
  assert checkSelectors(ordinary[0], isMeta, false) : dashboard;
  true;

[
  assert check(mixin, dashboard, false) : dashboard;
  assert check(meta, dashboard, true) : dashboard;
  dashboard
  for dashboard in ['loki-reads.json', 'loki-writes.json']
]
