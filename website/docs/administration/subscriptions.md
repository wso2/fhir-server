---
title: Subscriptions
description: How the server stores and validates R4 Subscription criteria for rest-hook notifications.
---

# Subscriptions

Support for R4 `Subscription` resources with `channel.type` set to `rest-hook` is being added in
stages. This page covers what the current version does. Notifications are not sent yet.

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
