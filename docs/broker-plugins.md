# External Subscription Broker Plugins

`wso2/fhir-server` uses Apache Kafka (`franz-go`) as its built-in subscription
broker, and supports external brokers (RabbitMQ, NATS JetStream, Azure Service
Bus, AWS SQS/SNS, etc.) as out-of-process plugins via
[`hashicorp/go-plugin`](https://github.com/hashicorp/go-plugin) over gRPC.

Plugin authors import `github.com/wso2/fhir-server/pkg/brokerplugin` (Go) or
implement the gRPC contract in `pkg/brokerplugin/brokerpb/broker.proto` (any
language). See [`examples/brokerplugin-memory`](../examples/brokerplugin-memory/main.go)
for a complete working example.

---

## 1. Go interface (`pkg/brokerplugin`)

Implement `brokerplugin.Broker` and pass it to `brokerplugin.Serve`:

```go
package main

import "github.com/wso2/fhir-server/pkg/brokerplugin"

type Broker interface {
	Publish(ctx context.Context, topic, key string, value []byte, headers map[string]string) error
	Consume(ctx context.Context, topic, group string, h Handler) error
	Close() error
}
```

`brokerplugin.Message`, `brokerplugin.Handler`, and `brokerplugin.Broker` mirror
`internal/broker` (which Go forbids external modules from importing):

- `Message`: `{Topic, Key string; Value []byte; Headers map[string]string; Partition int32; Offset int64}`
- `Handler`: `func(ctx context.Context, m Message) error`

If your plugin accepts operator configuration from `subscriptions.broker.plugin.config`,
implement the optional `brokerplugin.Configurable` interface:

```go
type Configurable interface {
	Configure(ctx context.Context, cfg map[string]any) error
}
```

Start the plugin in `main()`:

```go
func main() {
	brokerplugin.Serve(newMyBroker())
}
```

---

## 2. Handshake and gRPC protocol

`brokerplugin.Serve` configures the `go-plugin` handshake automatically. Non-Go
plugin implementations must match these values:

| Setting | Value |
| --- | --- |
| Protocol version | `1` |
| Magic cookie env key | `FHIR_SERVER_BROKER_PLUGIN` |
| Magic cookie env value | `wso2-fhir-server-broker-plugin-v1` |
| Registered plugin name | `broker` |
| Transport | gRPC (`AutoMTLS` supported) |

The protobuf contract lives in
[`pkg/brokerplugin/brokerpb/broker.proto`](../pkg/brokerplugin/brokerpb/broker.proto)
(`fhirserver.broker.plugin.v1.Broker`):

1. `Configure(ConfigureRequest{config_json}) -> ConfigureResponse` — called once
   immediately after startup with `subscriptions.broker.plugin.config` serialized
   as JSON (`{}` when unset).
2. `Publish(PublishRequest{topic, key, value, headers}) -> PublishResponse` —
   must block until the underlying broker acknowledges persistence.
3. `Consume(stream ConsumeRequest) -> stream ConsumeResponse` — bidirectional
   stream for ordered delivery and per-message acknowledgement.
4. `Close(CloseRequest) -> CloseResponse` — called when the host shuts down,
   followed by process termination.

---

## 3. Ordering and acknowledgement contract

1. **Publish durability:** `Publish` must not return `nil` until the broker has
   acknowledged the message.
2. **Key ordering:** Messages published with the same `key` must land on the same
   `partition` (`murmur2(key) % partitionCount` by convention) and be delivered in
   publish order.
   - Matching events are keyed by `tenant`.
   - Delivery jobs are keyed by `tenant + "/" + resourceType`.
3. **Streamed ack/nack:** On `Consume`:
   - The host sends `ConsumeStart{topic, group}` as the first stream message.
   - The plugin streams `Delivery{delivery_id, topic, key, value, headers, partition, offset}`
     messages, assigning a unique `delivery_id` per delivery attempt.
   - The host runs `Handler` sequentially per `partition` and sends back
     `ConsumeAck{delivery_id, ack, error}`.
   - If `ack == true`, the plugin's `Handler` returns `nil` and the plugin may
     commit the offset for `(topic, group, partition)`.
   - If `ack == false` (or the stream closes before an ack arrives), the
     plugin's `Handler` returns an error. Do **not** commit the offset; stop the
     partition so the unacknowledged message is redelivered before any later
     offset in that partition.

---

## 4. Logging

Output written by the plugin to `stderr` is piped by `go-plugin` into the FHIR
server's `slog` logger. Structured `hashicorp/go-hclog` JSON lines preserve log
levels and fields; plain `stderr` lines (such as Go's default `slog` handler)
are forwarded as structured host log entries.

---

## 5. Server configuration

Configure the FHIR server to launch your compiled plugin binary:

```yaml
subscriptions:
  enabled: true
  broker:
    type: plugin                       # SUBSCRIPTIONS_BROKER_TYPE
    plugin:
      path: /usr/local/bin/my-broker   # SUBSCRIPTIONS_BROKER_PLUGIN_PATH
      config:                          # passed verbatim to Configure as JSON
        partitions: 4
```

Environment variables override YAML:

```bash
export SUBSCRIPTIONS_ENABLED=true
export SUBSCRIPTIONS_BROKER_TYPE=plugin
export SUBSCRIPTIONS_BROKER_PLUGIN_PATH=/usr/local/bin/my-broker
```
