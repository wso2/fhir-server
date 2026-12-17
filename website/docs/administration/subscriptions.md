---
title: Subscriptions
description: How the server stores R4 Subscription criteria and publishes committed changes for rest-hook notifications.
---

# Subscriptions

Support for R4 `Subscription` resources with `channel.type` set to `rest-hook` is being added in
stages. This page covers what the current version does. Changes are published to Kafka, but nothing
consumes them and no notifications are sent yet.

## Criteria validation

Creating or updating a `Subscription` with `status` `requested` or `active` parses its `criteria` as
a search on one resource type, for example `Observation?code=http://loinc.org|1234-5`. Criteria the
server cannot parse are rejected with `400` and an `OperationOutcome`, on single writes and in Bundle
entries. Subscriptions with any other status are stored without validation.

## Matching trees

For each tenant and resource type the server keeps one matching tree in the `subscription_trees`
table. It indexes the criteria of every `requested` and `active` Subscription on that type so a
changed resource can later be tested against all of them at once.

- The tree is rewritten in the same transaction as the Subscription write, so a rolled-back write
  never changes it.
- Concurrent writes to Subscriptions on the same resource type are applied one at a time.
- A tree that does not exist yet is built from every stored Subscription for that type the first
  time a Subscription for that type is written.

This runs on every Subscription write, whether or not anything else about subscriptions is
configured. Grant the runtime role access to `subscription_trees` before upgrading. See
[Deployment](./deployment.md).

## Publishing changes

When subscriptions are enabled, a committed create, update or patch publishes one matching event to
the `topics.matching` topic. Deletes publish only when `deleteNotifications` is on. Only resource
types that have a matching tree publish, so writes to types no Subscription has ever targeted cost
one extra lookup and nothing else.

- The event is published after the transaction commits, so a rolled-back write never produces one.
- Events are keyed by tenant.
- A write that commits but whose event cannot be published is logged and counted in
  `fhir_subscription_publish_failures_total`. The event is not retried, and the write still succeeds.
  Not writing an outbox in the resource transaction is what leaves this window open.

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
environment. Both topics must exist, or the broker must auto-create them. Locally,
`SUBSCRIPTIONS_ENABLED=true docker compose --profile subscriptions up` starts Kafka and creates them.

Subscription settings are validated at startup even when `enabled` is false.

## Configuration reference

Every setting has a YAML key under `subscriptions:` and an environment variable.

| Setting | Env var | Default |
| --- | --- | --- |
| `enabled` | `SUBSCRIPTIONS_ENABLED` | `false` |
| `deleteNotifications` | `SUBSCRIPTIONS_DELETE_NOTIFICATIONS` | `false` |
| `broker.type` | `SUBSCRIPTIONS_BROKER_TYPE` | `kafka` |
| `topics.matching` | `SUBSCRIPTIONS_TOPICS_MATCHING` | `fhir.subscriptions.matching` |
| `topics.delivery` | `SUBSCRIPTIONS_TOPICS_DELIVERY` | `fhir.subscriptions.delivery` |
| `consumerGroups.matching` | `SUBSCRIPTIONS_CONSUMER_GROUPS_MATCHING` | `fhir-subscriptions-matching` |
| `consumerGroups.delivery` | `SUBSCRIPTIONS_CONSUMER_GROUPS_DELIVERY` | `fhir-subscriptions-delivery` |

Kafka TLS and SASL are configured under `subscriptions.broker.kafka.tls` and
`subscriptions.broker.kafka.sasl` with `SUBSCRIPTIONS_KAFKA_*` variables. See
`config.example.yaml` for the full block.
