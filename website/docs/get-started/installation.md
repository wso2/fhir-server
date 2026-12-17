---
title: Installation
description: Build and run WSO2 FHIR Server as a binary or container.
---

# Install and run the server

All commands run from a clone of the repository:

```bash
git clone https://github.com/wso2/fhir-server.git
cd fhir-server
```

## Build a binary

**Prerequisite:** Go 1.26 or later.

```bash
go build -o fhir-server ./cmd/server
```

## Build a container image

```bash
docker build -t fhir-server:latest .
```

## Use a published image

Instead of building, you can pull an image from
[`ghcr.io/wso2/fhir-server`](https://github.com/wso2/fhir-server/pkgs/container/fhir-server):

| Tag | What it is |
| --- | --- |
| `latest`, `v<version>` (e.g. `v2.3.0`) | A release. Use these in production. |
| `<next>-dev.YYYYMMDD` (e.g. `2.4.0-dev.20261217`) | The nightly build of `main`, published only when all tests pass. Only the newest nightly is kept. |
| `<next>-snapshot.YYYYMMDD-<commit>` (e.g. `2.4.0-snapshot.20261217-a2d6564`) | A dev build of a branch or commit, made on request to try a fix before it is released. |

`<next>` is the release that `main` is heading for, so `2.4.0-dev.20261217` is newer than `v2.3.0`
and older than `v2.4.0`. These tags are never `latest`: `docker pull ghcr.io/wso2/fhir-server`
without a tag still gets the newest release.

Nightly and dev builds are not releases: use them for testing only.

## Prepare PostgreSQL

The server supports PostgreSQL 14 through 18. The commands below set up a **local development** database; the `fhir`/`fhir` credentials and `sslmode=disable` must not be reused outside a local environment. Production deployments need unique credentials injected from a secret manager and TLS on the database connection.

Create the runtime role and database as a PostgreSQL superuser:

```bash
psql -U postgres -c "CREATE ROLE fhir LOGIN PASSWORD 'fhir'"
psql -U postgres -c "CREATE DATABASE fhirdb OWNER fhir"
```

Then apply the idempotent schema with a role that holds DDL privileges (for local use the owner created above is fine; production should use a separate DDL role):

```bash
psql "postgres://fhir:fhir@localhost:5432/fhirdb?sslmode=disable" \
  -f internal/db/schema.sql
```

Alternatively, set `FHIR_CREATE_TABLES=true` for a one-time startup using a role with DDL privileges.

:::warning
Keep DDL privileges out of the steady-state runtime role. Provision the schema separately for production deployments.
:::

## Run with a configuration file

[`config.example.yaml`](https://github.com/wso2/fhir-server/blob/main/config.example.yaml) ships in the repository root and documents every available key:

```bash
cp config.example.yaml config.yaml
./fhir-server --config ./config.yaml
```

## Run with environment variables

```bash
export DATABASE_URL="postgres://fhir:fhir@localhost:5432/fhirdb?sslmode=disable"
export SERVER_PORT=9090
export BASE_URL="http://localhost:9090/fhir/r4"
./fhir-server
```

Configuration precedence is:

```text
environment variable > configuration file > built-in default
```

See the complete [configuration reference](../administration/configuration.md) before deploying the server.
