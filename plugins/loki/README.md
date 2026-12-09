# Grafana Loki agent plugin

Agent-agnostic skills that help coding agents contribute to Grafana Loki and
query Loki deployments. The skills are shared by the Codex and Claude Code
plugin manifests under this directory.

## Install

Add this repository as a plugin marketplace, then install `loki@loki`.

Codex:

```sh
codex plugin marketplace add grafana/loki
```

Then open the plugin browser (`/plugins`), select the Grafana Loki marketplace,
and install the `loki` plugin.

Claude Code:

```sh
claude plugin marketplace add grafana/loki
claude plugin install loki@loki
```

## Skills

| Skill | Use when |
| --- | --- |
| `loki-contribute` | Building, testing, linting, or opening a PR against this repo |
| `logql` | Writing or explaining LogQL log and metric queries |
| `logcli` | Querying Loki from the command line |
| `loki-http-api` | Calling Loki HTTP ingest, query, or status endpoints |
