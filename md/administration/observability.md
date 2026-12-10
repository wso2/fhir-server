---
title: Observability
description: Scrape Prometheus metrics, read the structured logs, and decide what to alert on.
---

# Observability

The server can emit Prometheus metrics, and writes structured JSON logs. Neither carries resource
content; logs can carry identifiers — see the warning at the end of this page.

## Metrics

Metrics are off by default. Set `METRICS_ENABLED=true` (or `metrics.enabled: true`) to serve them
at `/metrics` and record per-request metrics; with metrics off, the endpoint returns `404` and no
per-request metrics are kept. See [Configuration](./configuration.md#metrics).

`/metrics` has no authentication of its own and sits outside the FHIR base path. Let only your
Prometheus scraper reach it — over the cluster network or a separate ingress rule — and do not route
it through the public API gateway.

```bash title="Request"
curl -sS http://localhost:9090/metrics | grep fhir_
```

```text title="Response"
# HELP fhir_request_total Total number of FHIR HTTP requests.
# TYPE fhir_request_total counter
fhir_request_total{method="GET",resource_type="Patient",route="/fhir/r4/{resourceType}",status_code="200"} 1
fhir_request_total{method="GET",resource_type="Observation",route="/fhir/r4/{resourceType}/{id}",status_code="404"} 1
fhir_request_total{method="GET",resource_type="Patient",route="/t/{tenant}/fhir/r4/{resourceType}",status_code="200"} 2
fhir_request_total{method="GET",resource_type="",route="/fhir/r4/metadata",status_code="200"} 1
fhir_request_total{method="GET",resource_type="",route="unmatched",status_code="404"} 1
```

| Metric | Type | Labels |
| --- | --- | --- |
| `fhir_request_total` | counter | `method`, `route`, `resource_type`, `status_code` |
| `http_request_duration_seconds` | histogram | `method`, `route`, `resource_type`, `status_code` |

The `route` label is the route pattern the request matched, never the raw URL: resource types, ids
and tenant names appear as `{resourceType}`, `{id}` and `{tenant}`, and a request that matched no
route is counted as `unmatched`. `resource_type` carries the resource type of the request
(`Patient`, `Observation`, ...) so you can break traffic and latency down per type; it is `other`
for a name that is not an R4 resource type, and empty for routes without one, such as `/metadata`.
`method` is the HTTP method, or `OTHER` for a non-standard one.
The number of series is therefore bounded by the server's routes, the HTTP methods and the R4 resource types,
whatever URLs clients send, and the metrics do not reveal tenant names. Break traffic down per
tenant from your gateway or access logs instead.

Alongside them, `/metrics` exposes the standard Go runtime and process collectors — `go_goroutines`,
`go_memstats_*`, `go_gc_duration_seconds`, `process_resident_memory_bytes`, and so on.

A minimal scrape config:

```yaml
scrape_configs:
  - job_name: fhir-server
    metrics_path: /metrics
    static_configs:
      - targets: ['fhir-server:9090']
```

## Structured logs

The server writes JSON to standard output. Set verbosity with `LOG_LEVEL` (`debug`, `info`, `warn`,
`error`; default `info`) — see [Configuration](./configuration.md).

```bash title="Request"
LOG_LEVEL=info ./fhir-server
```

```json title="Response"
{"time":"2026-09-03T08:55:01Z","level":"INFO","msg":"server listening","addr":":9090","baseURL":"http://localhost:9090/fhir/r4"}
```

Startup logs are worth capturing on every deploy, because they report the **effective**
configuration after environment overrides are applied:

```json title="Response"
{"level":"INFO","msg":"search tuning","probeCap":5000,"defaultPageSize":20,"maxPageSize":0,"maxChainDepth":5,"planCacheMode":"force_custom_plan"}
{"level":"INFO","msg":"write tuning","maxRowsPerStatement":1000,"maxRowsPerBundle":100000}
{"level":"INFO","msg":"FHIR router initialized","baseURL":"http://localhost:9090/fhir/r4","validateOnWrite":false,"baseValidation":true,"igPackages":0}
```

Confirm those logged values match what you intended rather than assuming an environment variable
took effect.

## What to monitor

| Signal | Where it comes from | Why |
| --- | --- | --- |
| Request volume and status classes | `fhir_request_total` | Detect error spikes and traffic shifts |
| Request latency | `http_request_duration_seconds`, or ingress / APM | Track p95/p99 per route and resource type |
| Readiness state and restart count | `/health/ready`, orchestrator | Distinguish crash loops from slow startup |
| PostgreSQL connections, lock waits, statement latency, disk, autovacuum | Database monitoring | The database is the capacity limit for search and writes |
| Transaction Bundle duration and rejection counts | Logs, `fhir_request_total` by status | Large Bundles are the most common timeout source |
| Implementation Guide load failures | Startup logs | A failed package silently reduces validation coverage |
| Terminology latency and failures | Logs | Terminology-backed search modifiers fail closed |
| Cross-tenant access-denial checks | Your own probes | Verify isolation continuously in shared deployments |

## Correlation

Preserve a request correlation identifier at the ingress and propagate it, so a single FHIR request
can be traced across the gateway, the server logs, and the database.

:::warning[PHI]
FHIR resources and search parameters can contain protected health information. Search values may
appear in URLs, and URLs commonly reach access logs, traces, and metrics labels. Apply data
minimisation and access controls to every telemetry sink, and avoid logging request or response
bodies by default.
:::
