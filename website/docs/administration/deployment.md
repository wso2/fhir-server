---
title: Deployment
description: Best practices for running the server and PostgreSQL in production.
---

# Deployment best practices

The server ships as a Go binary and container image. A production deployment also needs PostgreSQL, schema provisioning, ingress and identity controls, backups, secrets, monitoring, and a deliberate tenant model. The practices below cover each of those.

## Deployment checklist

1. Build an immutable binary or container from a reviewed commit.
2. Provision a supported PostgreSQL version and apply `internal/db/schema.sql` with a controlled DDL role.
3. Create a least-privileged runtime database role.
4. Store database credentials and other secrets outside the image and repository.
5. Set `BASE_URL` to the canonical externally reachable FHIR base URL.
6. Configure read, write, idle, client, ingress, and database timeouts coherently.
7. Put TLS and authenticated authorization enforcement in front of the service.
8. Configure liveness (`/health/live`) and readiness (`/health/ready`) probes separately.
9. Establish backup, restore, retention, and disaster-recovery procedures.
10. For multi-replica deployments, set `SEARCH_PARAM_WATCH=true` so search-parameter changes reach every replica.
11. If you enable Prometheus metrics (`METRICS_ENABLED=true`), keep `/metrics` reachable only by your scraper, not through the public gateway.
12. Run smoke, search, tenancy, and restore tests before accepting traffic.

## Container

Tag images with a reviewed commit or release version rather than a mutable tag, and deploy by immutable digest:

```bash
docker build -t "fhir-server:$(git rev-parse --short HEAD)" .
```

Pass runtime configuration through environment variables or mount a YAML configuration file. Do not bake credentials into the image.

## Database provisioning

Apply the schema separately:

```bash
psql "$DATABASE_URL" -f internal/db/schema.sql
```

`FHIR_CREATE_TABLES` remains off by default. `FHIR_CREATE_TABLES=true` is intended for controlled
first-start or local workflows, not as a default runtime privilege.

When upgrading to a version with `$reindex`, reapply `internal/db/schema.sql` with the schema owner
before starting the new runtime. It adds `reindex_jobs` and `reindex_queue` without rewriting
resource data. Grant the runtime role access to the new tables; earlier
`GRANT ... ON ALL TABLES` commands do not cover tables created afterward:

```sql
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE reindex_jobs, reindex_queue TO fhir_app;
```

Likewise, a version with `$export` adds `export_jobs`, `export_files`, `export_queue`, and
`export_tasks`:

```sql
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE export_jobs, export_files, export_queue, export_tasks TO fhir_app;
```

When upgrading an existing database to a version with the numeric equality covering indexes, run
the upgrade script as the table owner. Reapplying `internal/db/schema.sql` or starting with
`FHIR_CREATE_TABLES=true` does not replace indexes that already exist. The script builds the new
indexes concurrently, so writes continue during the upgrade. Allow disk space for both sets of
indexes while it runs:

```bash
psql "$DATABASE_URL" -X -f scripts/upgrade-numeric-search-indexes.sql
```

Until the script runs, number and quantity searches return correct results but read more table
pages, and the server logs a warning listing the indexes that still need the upgrade.

## Network and identity boundary

The FHIR server handles FHIR resources and tenant-scoped storage. Deploy an API gateway, service mesh, or equivalent enforcement point for:

- TLS termination and certificate policy.
- Authentication and token validation.
- Tenant binding and authorization.
- Rate limits and abuse controls.
- Network allowlists and request-size controls.
- Security audit integration.

## Timeouts

`SERVER_WRITE_TIMEOUT` is a deadline on the HTTP connection, not on the work: when it expires,
Go closes the connection but does **not** cancel the handler or its request context — the
handler runs to completion, so a transaction Bundle may still commit after the client has seen a
bare `EOF` (not a `504`). Large transaction Bundles can exceed the default. Measure the largest
supported request under expected concurrency, then coordinate the server, proxy, client, and
database timeout budgets — and keep the server timeout above the client's, so the client governs
abandonment.

:::warning
A client-side `EOF` during a long transaction Bundle is an **indeterminate** outcome: the
database result is independent of the HTTP result, so the transaction may have committed after
the connection closed. Reconcile resource state before retrying — an unconditional retry may
apply the bundle twice.
:::

## Multiple replicas

Search-parameter definitions live in each process. Enable `SEARCH_PARAM_WATCH` (off by default) when
running more than one replica: the replicas then keep those definitions in sync over PostgreSQL
`LISTEN/NOTIFY`, so a `SearchParameter` created on one replica reaches the others and keeps their
write-time search indexing consistent. A single-node deployment needs no setting change.

Propagation is best-effort and eventual — a replica learns of a change when it receives the
notification or reconnects, with no fixed lag bound — but it does not backfill resources already
written without the new parameter. See
[Custom search parameters](../api/search.md#custom-search-parameters).

## Reindex jobs

Reindexing is off by default. Set `REINDEX_ENABLED=true` to expose the
[`$reindex` routes](../api/operations.md#reindex) and start the worker; the
CapabilityStatement advertises the operation only when it is enabled. The server has no built-in
roles, so restrict `$reindex` to administrators in the external authorization layer described in the
deployment checklist.

Start a [`$reindex` job](../api/operations.md#reindex) for each affected tenant after changing custom
or IG search parameters. Jobs do not start on definition changes. Choose an optional resource type
to restrict the pass and a batch size from 1 to 1000 resources (default 100).

Each replica runs one worker, and PostgreSQL locks coordinate work across replicas. A worker
commits each batch's index replacement and progress together. Jobs resume from the last committed
batch after a restart, including when another replica takes over. The server accepts one unfinished
job per tenant.

Requests remain available during a pass. Writes to resources in the current batch can wait for
its locks; affected searches can return incomplete results until completion. Larger batches hold
locks longer and use more memory. The worker also holds a lock on search definitions during a
batch, so configuration writes can wait for the batch to finish.

Before starting a job, let the write replicas converge through `SEARCH_PARAM_WATCH=true` or
restart replicas with stale definitions. The reindex worker reads current definitions from
PostgreSQL, but a later resource write on a stale replica can omit new indexes. If definitions
change after a job starts, the worker fails it; poll the status for its error and start a new job
once the definitions have settled. A failed batch rolls back, while prior committed work remains.

Job status reports committed resource counts without a total or percentage. Include `reindex_jobs`
and `reindex_queue` in database backups alongside resource and index tables so restore preserves
job progress.

## Bulk Data export

Export is off by default. Set `EXPORT_ENABLED=true` to expose the
[`$export` routes](../api/operations.md#export) and start the export workers; the
CapabilityStatement advertises the operation, and `instantiates` the Bulk Data CapabilityStatement,
only when it is enabled. An export returns every resource of a tenant and its files are downloaded
from this server, so restrict the `$export`, status, and file routes in the external authorization
layer described in the deployment checklist.

- **Client binding.** By default a job is visible to every client of its tenant that knows its URL.
  To restrict a job to the client that started it, have the gateway set a header from the
  validated token (for example the `client_id` or `sub` claim) and name it in
  `EXPORT_CLIENT_ID_HEADER`, for example `X-Client-Id`. The gateway must also strip any value the
  caller sends in that header. Every export request must then carry it: a request without it gets
  `401`, and another client's job, status, or file is not found (`404`). Each client can then run
  its own export; the one-at-a-time limit applies per client.
- **Storage.** Files are written under `EXPORT_DIR`. With several replicas, mount the same volume on
  every replica: any replica may write a file, and any replica may serve its download. The
  one-at-a-time limit covers only queued and running jobs: completed and failed jobs keep their
  files until `EXPORT_RETENTION` passes, so one tenant can hold several exports at once. Size the
  volume for every export retained at the same time, in progress, completed, and failed, across all
  tenants and clients.
- **Workers.** Each replica runs `EXPORT_WORKERS` tasks at once (one resource type each), and
  replicas share the work through PostgreSQL. A task holds no long transaction: it reads in pages
  and renews a lease, so a replica that stops mid-export has its tasks taken over after two minutes.
- **Consistency.** Before exporting, a job waits until no database transaction that started before
  its `transactionTime` is still open, so a write in flight at that moment is not missed. If such
  transactions are still open after five minutes, the job fails with an explanation rather than
  publish a snapshot that might miss their writes; start a new export once they finish. A
  long-running transaction of any kind (a backup, a report, a session left idle in a transaction)
  delays exports this way. The check reads `pg_stat_activity`, which shows other roles' transactions only to a
  role with `pg_read_all_stats`. If other roles write FHIR data, grant it to the runtime role.
  `transactionTime` is taken from the clock of the replica that receives the kick-off, the same
  clock family that stamps `meta.lastUpdated` on writes, so keep replica clocks synchronized (NTP).
- **Retention.** Completed files are deleted after `EXPORT_RETENTION` (default 24 hours), or shortly
  after a client sends `DELETE` to the status URL. Files of a failed job are kept for the same period
  for inspection.

## After bulk loading

Run `VACUUM (ANALYZE)` on `resources` and on every search-parameter table after a bulk import, executing each statement outside a transaction. This refreshes visibility maps and planner statistics before serving search traffic. See [Performance tuning](https://github.com/wso2/fhir-server/blob/main/docs/performance-tuning.md) for the full procedure.
