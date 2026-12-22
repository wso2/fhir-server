---
title: Subscriptions
description: Deliver FHIR Subscription notifications from committed changes through Kafka or an external broker plugin.
---

# Subscriptions

R4 `Subscription` resources with `channel.type` set to `rest-hook` are matched against committed
changes and delivered as webhooks. The pipeline has two stages joined by a broker. The matching
stage evaluates subscription criteria and fans out delivery jobs. The delivery stage sends the HTTP
request, retries transient failures, and writes notifications it cannot deliver to an audit file.

Supported today:

- `rest-hook` notifications for create and update, plus delete when `deleteNotifications` is on.
- Criteria matching with the same search parameters, modifiers, chains and `_has` the search API
  accepts. Predicates that cannot be decided in memory fall back to a bounded database search.
- Multi-tenant matching and delivery. A notification is only sent for a subscription in the same
  tenant as the changed resource.
- Kafka, or an external broker plugin (see [Broker plugins](https://github.com/wso2/fhir-server/blob/main/docs/broker-plugins.md)).

Not supported:

- `$status` and `$events` operations, and messaging capability in the CapabilityStatement.
- `websocket`, `email`, `sms` and `message` channels.
- `SubscriptionTopic` and R5 notification Bundles. This is the R4 criteria-based model only.

## How a notification flows

1. The store publishes one matching event after a write commits, so a rolled-back write never
   notifies. Only resource types that have a matching tree publish.
2. The matching worker reads the subscription tree for the event's tenant and resource type and
   tests each subscription's `criteria`. It publishes one delivery job per match, keyed by
   `tenant/resourceType` so delivery order per tenant and type is preserved.
3. The delivery worker reloads the `Subscription` before every attempt. A subscription that was
   deleted, is no longer `active`, or has passed `end` stops receiving notifications immediately.
4. The worker sends the request. Permanent failures and exhausted retries are appended to the audit
   file, and the event is acknowledged.

## Matching

A matching event is tested against the tree for its tenant and resource type.

- Criteria use the same search parameters and modifiers the search API accepts.
- Most predicates are decided in memory from the resource's index values.
- Chains, `_has`, `_text`, `_content`, `_filter`, `_list` and terminology modifiers (`:in`,
  `:not-in`, `:above`, `:below`) fall back to a bounded database query for the subscriptions the
  tree has not already ruled out. The query only runs while the event's version is still the
  current one. If a newer version or a delete has already been written, the query is skipped and
  those subscriptions do not match the older version.
- A subscription only matches a resource in its own tenant.

Each pod keeps matching trees in an in-memory cache. Postgres `LISTEN`/`NOTIFY` invalidates the
cache when a Subscription write changes a tree.

Matching limits:

- An event processed before the cache invalidates sees the previous tree and can miss a
  subscription that just started matching.
- Opt-in delete notifications are not produced when the criteria need the database fallback. The
  deleted version can no longer be searched. In-memory criteria match deletes normally.
- An event that fails to match, for example during a database or terminology outage, is retried with
  a backoff of 250 ms to 5 s, `matching.maxRetries` times (default 20, about 80 seconds). The event
  is then skipped, logged and counted under
  `fhir_subscription_matching_skipped_total{reason="retries-exhausted"}`, and no further
  subscriptions are notified of it. While it is retried, later events on the same partition wait,
  including those of other tenants on that partition. Raise the setting to ride out longer outages.

## Delivery guarantee

Delivery is at least once after a matching event reaches the broker. A crash after the subscriber
accepts a request but before the offset commits repeats that notification. Subscribers must be
idempotent: use the resource id with `versionId` or `meta.lastUpdated`.

The guarantee starts at the broker. If a write commits but its matching event cannot be published,
the failure is logged and counted and the event is not retried, so that write produces no
notification. This window is the cost of not writing an outbox in the resource transaction. The write
waits up to 2 seconds for each acknowledgement and stops at the first failure, so an outage delays a
request, including a whole Bundle, by about 2 seconds.

Delivery jobs for one tenant and resource type are sent one at a time to keep their order, so an
endpoint that times out holds up the other subscriptions for that type while its retries run.

## Enable

```yaml title="config.yaml"
subscriptions:
  enabled: true
  broker:
    type: kafka
    kafka:
      brokers: ["kafka:9092"]
```

`SUBSCRIPTIONS_ENABLED=true` and `SUBSCRIPTIONS_KAFKA_BROKERS=kafka:9092` do the same through the
environment. The Helm chart sets `SUBSCRIPTIONS_ENABLED` and `SUBSCRIPTIONS_AUDIT_PATH` under
`config.env`.

Both broker topics must exist. The Kafka client does not ask the broker to create them. Matching and delivery use
separate consumer groups, so each stage scales independently. Run more than one replica to spread
consumer partitions; delivery order per partition is still one at a time.

`workers.matching` and `workers.delivery` cap how many of its partitions one pod handles at the same
time. They never add parallelism: a pod runs the smaller of the cap and the partitions it owns, so
add partitions and replicas for throughput. Lower the caps to limit load per pod. A delivery keeps
its slot while it waits to retry.

Subscription settings are validated at startup even when `enabled` is false. A malformed retry value
or allowlist fails startup; disabling subscriptions does not bypass validation.

While subscriptions are disabled, `Subscription` resources are stored exactly as sent. They are not
validated or activated, and no matching tree is written. After enabling:

- Re-save one `active` Subscription per resource type. The first Subscription write for a type builds
  its tree from every stored `active` one. Until then, writes to that type publish nothing.
- Re-save each `requested` Subscription so it is validated and activated.
- If subscriptions were enabled before, stop the servers and run `TRUNCATE subscription_trees` as the
  schema owner first. Trees are not updated while the feature is off, so the old ones are out of date.

The runtime role also needs access to `subscription_trees`; see [Deployment](./deployment.md).

Locally, `SUBSCRIPTIONS_ENABLED=true docker compose --profile subscriptions up` starts Kafka and
creates both topics.

## Notification request

Saving a `requested` or `active` Subscription fails with `400` when its channel can never be delivered
to: a type other than `rest-hook`, an endpoint that is not an `http` or `https` URL, a payload type
other than the two below, or a header that is malformed or not allowed.

| `channel.payload` | Create or update | Delete |
| --- | --- | --- |
| absent | Empty `POST` to `channel.endpoint` | Empty `POST` with `X-FHIR-Event: delete` |
| `application/fhir+json` or `application/json` | `PUT [endpoint]/[type]/[id]` with the resource | `DELETE [endpoint]/[type]/[id]` with no body |

- Headers in `channel.header` are added to the request. Hop-by-hop headers and `Proxy-*` headers are
  rejected.
- `user:password@` in the endpoint is sent as HTTP Basic auth, unless `channel.header` already sets
  `Authorization`.
- There is no FHIR notification Bundle. With no payload the request is a bare ping, as R4 allows.

### Retries

| Response | Behavior |
| --- | --- |
| `2xx` | Delivered |
| `408`, `429`, `503` | Retried with backoff; `429` and `503` honor `Retry-After` |
| Other `5xx`, network error, timeout | Retried with exponential backoff |
| Other `4xx` | Permanent failure, audited |

Defaults: 5 retries, 1s initial delay, multiplier 2, 16s maximum delay, 20% jitter, 10s per attempt.
`Retry-After: 0` is honored.

## Security

Delivery is guarded against server-side request forgery:

- Only `http` and `https`, with ports 1 through 65535.
- IP literals and every address a hostname resolves to must be public, unless
  `allowPrivateNetworks` is on or the address is allowlisted.
- Redirects are not followed. A `3xx` is a permanent failure.
- `allowedEndpoints` accepts exact hosts, `*.suffix` patterns, IP addresses and CIDR blocks.
- The dial connects to the exact IP that was checked, so a second DNS answer cannot swap it.

Known limits:

- Matching events and delivery jobs carry the full resource, so both broker topics and the audit file
  contain patient data. Protect them like the database: enable Kafka TLS and authentication, restrict
  topic access, and set topic retention to match your policy.
- The allowlist matches hosts, not ports. Allowing a host allows every port on it.
- URL userinfo, the query string and the fragment are removed from the endpoint before it is logged
  or audited, but tokens in the path stay visible. Prefer Basic auth or a header.
- Delivery ignores `HTTP_PROXY` and `HTTPS_PROXY` and always connects to the endpoint directly.
- A committed write whose matching event cannot be published is not retried. See the delivery
  guarantee above.
- Concurrent writers can publish a later version of a resource before an earlier one. Subscribers
  should apply notifications by `versionId` and ignore an older version that arrives late.

## Audit file

Undeliverable notifications are appended as one JSON object per line to `audit.path`
(`SUBSCRIPTIONS_AUDIT_PATH`, default `./subscription-audit.log`) before the event is acknowledged.
Appends are not fsynced, so a host crash can lose the last records. The file rotates at
100 MB and keeps 5 timestamped backups, so it uses at most about 600 MB.
The mount must be writable.

The Helm chart mounts `/data/subscriptions` as an `emptyDir`, so audit records do not survive pod
replacement. Mount durable storage at that path in production if the records are part of your
delivery guarantee.

Each record contains the tenant, subscription id, resource type and id, version, operation, sanitized
endpoint, attempts, last status, last error, and the full delivery job. Replay is manual: publish the
`job` value to the delivery topic with the `tenant/resourceType` key.

The `job.resource` field is redacted for Subscription payload deliveries. Those records can be
replayed as notifications, but not as an exact resource replay. Fetch the original version from
resource history if the subscriber needs the body.

## Health and metrics

`GET /health/subscriptions` reports the matching loop, delivery loop and Postgres listener. It
returns `200` with `status: ok`, `503` with `status: unhealthy`, or `200` with `status: disabled` when
subscriptions are off.

Readiness deliberately does not include subscription health. A Kafka or plugin outage stops
notifications but does not take the FHIR API out of the load balancer. Alert on
`fhir_subscription_worker_healthy{component="matching"}`,
`fhir_subscription_worker_healthy{component="delivery"}` and
`fhir_subscription_worker_healthy{component="listener"}` instead. See
[Health checks](./health-checks.md).

Additional metrics:

| Metric | Type | Meaning |
| --- | --- | --- |
| `fhir_subscription_matching_events_total` | counter | Matching events by result (`matched`, `empty`, `skipped`, `error`) |
| `fhir_subscription_matching_matches_per_event` | histogram | Subscriptions matched per event |
| `fhir_subscription_matching_duration_seconds` | histogram | Matching latency, including publishing delivery jobs |
| `fhir_subscription_matching_fallback_calls_total` | counter | Matches that needed a database fallback query |
| `fhir_subscription_matching_skipped_total` | counter | Events acknowledged without matching, by reason |
| `fhir_subscription_publish_failures_total` | counter | Committed writes whose matching event was not published |
| `fhir_subscription_delivery_delivered_total` | counter | Successful webhook deliveries |
| `fhir_subscription_delivery_retries_total` | counter | Retried delivery attempts |
| `fhir_subscription_delivery_discarded_total` | counter | Delivery jobs dropped, by reason |
| `fhir_subscription_delivery_audited_total` | counter | Notifications written to the audit file |
| `fhir_subscription_delivery_e2e_published_seconds` | histogram | Delivery latency from event publication |
| `fhir_subscription_delivery_e2e_matched_seconds` | histogram | Delivery latency from subscription match |
| `fhir_subscription_kafka_stuck_partitions` | gauge | Partitions waiting on a failed handler |

## Configuration reference

Every setting has a YAML key under `subscriptions:` and an environment variable.

| Setting | Env var | Default |
| --- | --- | --- |
| `enabled` | `SUBSCRIPTIONS_ENABLED` | `false` |
| `deleteNotifications` | `SUBSCRIPTIONS_DELETE_NOTIFICATIONS` | `false` |
| `broker.type` | `SUBSCRIPTIONS_BROKER_TYPE` | `kafka` (`kafka` or `plugin`) |
| `broker.plugin.path` | `SUBSCRIPTIONS_BROKER_PLUGIN_PATH` | empty |
| `broker.plugin.sha256` | `SUBSCRIPTIONS_BROKER_PLUGIN_SHA256` | empty |
| `topics.matching` | `SUBSCRIPTIONS_TOPICS_MATCHING` | `fhir.subscriptions.matching` |
| `topics.delivery` | `SUBSCRIPTIONS_TOPICS_DELIVERY` | `fhir.subscriptions.delivery` |
| `consumerGroups.matching` | `SUBSCRIPTIONS_CONSUMER_GROUPS_MATCHING` | `fhir-subscriptions-matching` |
| `consumerGroups.delivery` | `SUBSCRIPTIONS_CONSUMER_GROUPS_DELIVERY` | `fhir-subscriptions-delivery` |
| `workers.matching` | `SUBSCRIPTIONS_WORKERS_MATCHING` | `4` |
| `workers.delivery` | `SUBSCRIPTIONS_WORKERS_DELIVERY` | `8` |
| `matching.maxRetries` | `SUBSCRIPTIONS_MATCHING_MAX_RETRIES` | `20` |
| `delivery.timeout` | `SUBSCRIPTIONS_DELIVERY_TIMEOUT` | `10s` |
| `delivery.allowedEndpoints` | `SUBSCRIPTIONS_DELIVERY_ALLOWED_ENDPOINTS` | empty (no allowlist) |
| `delivery.allowPrivateNetworks` | `SUBSCRIPTIONS_DELIVERY_ALLOW_PRIVATE_NETWORKS` | `false` |
| `delivery.retry.maxRetries` | `SUBSCRIPTIONS_DELIVERY_RETRY_MAX_RETRIES` | `5` |
| `delivery.retry.initialDelay` | `SUBSCRIPTIONS_DELIVERY_RETRY_INITIAL_DELAY` | `1s` |
| `delivery.retry.multiplier` | `SUBSCRIPTIONS_DELIVERY_RETRY_MULTIPLIER` | `2` |
| `delivery.retry.maxDelay` | `SUBSCRIPTIONS_DELIVERY_RETRY_MAX_DELAY` | `16s` |
| `delivery.retry.jitter` | `SUBSCRIPTIONS_DELIVERY_RETRY_JITTER` | `0.2` |
| `audit.path` | `SUBSCRIPTIONS_AUDIT_PATH` | `./subscription-audit.log` |

Kafka TLS and SASL are configured under `subscriptions.broker.kafka.tls` and
`subscriptions.broker.kafka.sasl` with `SUBSCRIPTIONS_KAFKA_*` variables. See
`config.example.yaml` for the full block.
