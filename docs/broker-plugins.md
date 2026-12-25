# External subscription broker plugins

External broker plugins connect the FHIR server's subscription workers to another
message broker. The server runs the plugin as a subprocess and communicates over
gRPC using [HashiCorp go-plugin](https://github.com/hashicorp/go-plugin). Kafka
support is built into the server.

## 1. Implement a Go plugin

Implement [`brokerplugin.Broker`](../pkg/brokerplugin/broker.go) and call
`brokerplugin.Serve` from the executable's `main`. In `Consume`, canceling the
`context.Context` passed to `brokerplugin.Handler` aborts only if it is
observed before the send starts; once sending begins, the handler blocks until the host acknowledges it
or the stream ends.

The optional `brokerplugin.Configurable` interface declares
`Configure(ctx context.Context, cfg map[string]any) error`. The server
serializes `subscriptions.broker.plugin.config` as a JSON object. The Go SDK
decodes JSON numbers as `json.Number`, including numbers inside nested objects
and arrays.

The [in-memory example](../examples/brokerplugin-memory/main.go) keeps logs and
consumer-group offsets in one plugin process. It rejects a second active consumer
for the same topic and group. Run it with a single server instance for local
testing. Restarting the process clears its state.

## 2. Handshake and gRPC

`brokerplugin.Serve` configures the Go plugin handshake and transport. A non-Go
implementation needs the following settings and services.

| Setting | Value |
| --- | --- |
| Application protocol version | `1` |
| Magic cookie environment variable | `FHIR_SERVER_BROKER_PLUGIN` |
| Magic cookie value | `wso2-fhir-server-broker-plugin-v1` |
| Registered plugin name | `broker` |
| Transport | gRPC with go-plugin AutoMTLS |
| gRPC health service name | `plugin` |

Read the PEM client certificate from `PLUGIN_CLIENT_CERT` and require it during
the TLS handshake. Generate a server certificate for `localhost` and include
its unpadded standard-base64 DER encoding in field 6 of the pipe-separated go-plugin
handshake on stdout. Implement the go-plugin controller and serve the
[`fhirserver.broker.plugin.v1.Broker` service](../pkg/brokerplugin/brokerpb/broker.proto).
The Go host and SDK accept messages up to 64 MiB in each direction. The limit
covers the serialized protobuf request or response, including its metadata.

The host calls `Configure` once before processing traffic. `Publish` returns
after the underlying broker acknowledges the write. The host calls `Close`
during shutdown and gives draining and process exit up to 5 seconds in total
before force-killing the plugin. After the kill, `Close` waits up to 1 more
second for process cleanup; slower cleanup can finish after `Close` returns.

## 3. Partition ownership and acknowledgements

Keep messages with the same key on the same partition and deliver them in publish
order. Matching events use the tenant as the key. Delivery jobs use
`tenant + "/" + resourceType`. Use the Kafka murmur2 partitioner convention.

Each partition must have one consumer owner per topic and group across all
`Consume` calls and server replicas. Handlers for different partitions may run
concurrently.

1. The host starts a stream with `ConsumeStart{topic, group}`. The plugin sends
   deliveries with unique IDs. Send at most one unacknowledged delivery per
   partition and at most 32 outstanding deliveries per stream. The host closes
   the stream on a protocol violation.
2. The host retries handler errors on the same delivery with exponential backoff
   from 250 ms to 5 s. Other partitions can continue. A matching event that uses up
   `subscriptions.matching.maxRetries` is skipped and acknowledged like a success. On success the host sends
   `ConsumeAck{delivery_id, ack: true}`, and the plugin can commit the offset.
3. On cancellation the host stops dispatching deliveries and drains successful
   ACKs before half-closing. The plugin must apply those ACKs before returning
   from `Consume`, even if its consume context has been canceled. A negative
   ACK or a stream ending without an ACK leaves the offset uncommitted.
   Redeliver it before delivering any later offset on that partition. Plugin
   shutdown and stream failure cancel running handler contexts.

An unexpected stream end is an error. The host does not restart a crashed
plugin. Restart the FHIR server to launch a fresh process. A crash can leave a
publish result uncertain if the external broker accepted the write before the
host received the response. Retrying can duplicate the record.

## 4. Logging

Write one JSON object per line to stderr with `hashicorp/go-hclog` and
`LoggerOptions{JSONFormat: true}`. The host writes each line as one `slog` Info
message whose text holds the plugin's level tag and fields. Debug lines, and plain
or malformed ones, appear only when the server logs at Debug. Reserve stdout for
the go-plugin handshake.

## 5. Server configuration

Deploy a trusted executable. It runs with the FHIR server's OS user and can
access files and network resources available to that user. The child receives
`PATH`, `HOME`, and the go-plugin handshake variables. Supply any other settings
through the plugin configuration. Limit write access to the executable and its
parent directories. Set the optional SHA-256 digest to check the executable
before startup.

```yaml
subscriptions:
  enabled: true
  broker:
    type: plugin
    plugin:
      path: /usr/local/bin/my-broker
      sha256: ""
      config:
        partitions: 4
```

| Environment variable | YAML field |
| --- | --- |
| `SUBSCRIPTIONS_ENABLED` | `subscriptions.enabled` |
| `SUBSCRIPTIONS_BROKER_TYPE` | `subscriptions.broker.type` |
| `SUBSCRIPTIONS_BROKER_PLUGIN_PATH` | `subscriptions.broker.plugin.path` |
| `SUBSCRIPTIONS_BROKER_PLUGIN_SHA256` | `subscriptions.broker.plugin.sha256` |
