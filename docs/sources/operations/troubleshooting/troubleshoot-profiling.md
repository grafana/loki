---
title: Capture Go pprof profiles
menuTitle: Capture pprof profiles
description: Describes how to capture Go pprof profiles from Grafana Loki components to troubleshoot performance issues and include in bug reports.
weight: 600
---

# Capture Go pprof profiles

Grafana Loki exposes Go `pprof` runtime profiling endpoints on each component's HTTP server. When troubleshooting high CPU usage, memory growth, OOM kills, goroutine leaks, or lock contention, capturing `pprof` profiles helps pinpoint the bottleneck and gives maintainers the diagnostic data needed to investigate performance issues.

## Before you begin

Verify the following before capturing profiles:

- **Instrumentation is enabled**: Loki exposes `/debug/pprof` endpoints when `server.register_instrumentation` (`-server.register-instrumentation`) is `true`, which is the default.
- **HTTP port and path prefix**: Each Loki component listens on `server.http_listen_port` (`-server.http-listen-port`, default `3100`). If `server.http_path_prefix` (`-server.path-prefix`) is configured, prepend that prefix to `/debug/pprof` (for example, `/loki/debug/pprof/heap`).
- **Direct component access**: In microservices or simple scalable deployments, connect directly to the specific component instance experiencing the issue (such as an ingester, querier, distributor, or compactor) rather than through a reverse proxy or gateway that might route to an unrelated component or time out on long-running profile captures.

{{< admonition type="note" >}}
For security reasons, Loki disables the `/debug/pprof/cmdline` endpoint and returns `404 Not Found`. All other standard Go `net/http/pprof` endpoints are available.
{{< /admonition >}}

## Connect to a Loki component

If you run Loki in Kubernetes, use `kubectl port-forward` to reach a specific pod's HTTP server locally:

```bash
kubectl -n <namespace> port-forward pod/<loki-pod-name> 3100:3100
```

Replace `<namespace>` and `<loki-pod-name>` with your Loki namespace and target pod, and adjust `3100` if your component uses a custom `http_listen_port`.

## Available profile types

| Profile | Endpoint | Use case |
| --- | --- | --- |
| CPU | `/debug/pprof/profile?seconds=30` | Identify hot functions during high CPU usage. |
| Heap | `/debug/pprof/heap` | Inspect live in-use memory objects and memory growth. |
| Allocations | `/debug/pprof/allocs` | Inspect cumulative memory allocations since process start. |
| Goroutine | `/debug/pprof/goroutine` | Diagnose goroutine leaks, blocked requests, or deadlocks. |
| Block | `/debug/pprof/block` | Find where goroutines spend time waiting on synchronization primitives. |
| Mutex | `/debug/pprof/mutex` | Identify lock contention across goroutines. |
| Trace | `/debug/pprof/trace?seconds=5` | Capture a Go runtime execution trace for scheduler and latency analysis. |

## Capture profiles

Use `curl` (or `go tool pprof`) against the component's HTTP address to save binary `.pprof` files for analysis or attachment to a bug report.

### CPU profile

Capture a 30-second CPU profile while the component is under load:

```bash
curl -sS "http://localhost:3100/debug/pprof/profile?seconds=30" -o cpu.pprof
```

If you connect through a proxy with a short request timeout, lower `seconds` (for example, `seconds=15`) or connect directly to the component port.

### Heap and allocation profiles

Capture live heap memory usage and cumulative allocations:

```bash
curl -sS "http://localhost:3100/debug/pprof/heap" -o heap.pprof
curl -sS "http://localhost:3100/debug/pprof/allocs" -o allocs.pprof
```

To observe memory growth over time, capture two `heap.pprof` snapshots a few minutes apart while memory usage is climbing.

### Goroutine profile

Capture the binary goroutine profile for `go tool pprof`, or request `debug=2` for human-readable stack traces of every goroutine:

```bash
curl -sS "http://localhost:3100/debug/pprof/goroutine" -o goroutine.pprof
curl -sS "http://localhost:3100/debug/pprof/goroutine?debug=2" -o goroutines.txt
```

### Block and mutex profiles

Block and mutex profiling are disabled by default (`0`). If you capture `/debug/pprof/block` or `/debug/pprof/mutex` without enabling them first, the profiles will be empty.

To enable them, configure the `profiling` block in your Loki configuration file:

```yaml
profiling:
  # Sample blocking events (in nanoseconds; 0 disables block profiling).
  block_profile_rate: 1000000
  # Sample 1 in N mutex contention events (0 disables mutex profiling).
  mutex_profile_fraction: 10
```

Or pass the equivalent CLI flags when starting Loki:

```bash
-profiling.block-profile-rate=1000000 -profiling.mutex-profile-fraction=10
```

{{< admonition type="warning" >}}
Setting `block_profile_rate` or `mutex_profile_fraction` to `1` records every event and can add noticeable CPU and memory overhead on busy clusters. Start with higher sampling values (such as `1000000` nanoseconds for block profiling and `10` for mutex profiling) and revert both options to `0` after capturing your profiles.
{{< /admonition >}}

Once enabled and Loki is restarted, capture the profiles:

```bash
curl -sS "http://localhost:3100/debug/pprof/block" -o block.pprof
curl -sS "http://localhost:3100/debug/pprof/mutex" -o mutex.pprof
```

## Inspect profiles locally

If you have Go installed, you can inspect any captured `.pprof` file interactively or in a browser:

```bash
go tool pprof -http=:8080 heap.pprof
```

To print the top resource consumers directly in your terminal:

```bash
go tool pprof -top cpu.pprof
```

## Include profiles in a bug report

When opening a performance-related [Loki bug report](https://github.com/grafana/loki/issues/new?template=bug_report.md), include:

- **Captured profile files**: Attach the `.pprof` files (for example, `cpu.pprof`, `heap.pprof`, or `goroutine.pprof`, compressed as `.tar.gz` or `.zip` if needed).
- **Target component and version**: Note which Loki component was profiled (such as `ingester`, `querier`, or `compactor`), its Loki version or commit SHA, and your deployment mode.
- **Workload context**: Include the approximate time window, query or ingestion rate, and whether any specific LogQL query or operation triggered the issue.
- **Configuration and logs**: Share relevant configuration snippets and component logs from the same time window, redacting any credentials, tokens, or sensitive tenant data.
