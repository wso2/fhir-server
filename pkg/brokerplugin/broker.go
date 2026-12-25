// Copyright (c) 2026, WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied. See the License for the
// specific language governing permissions and limitations
// under the License.

// Package brokerplugin defines the public contract and gRPC server harness for
// external subscription broker plugins loaded by wso2/fhir-server via
// hashicorp/go-plugin.
package brokerplugin

import (
	"context"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
)

const (
	// ProtocolVersion is the go-plugin protocol version for broker plugins.
	ProtocolVersion = 1
	// MagicCookieKey is the environment variable name checked during plugin handshake.
	MagicCookieKey = "FHIR_SERVER_BROKER_PLUGIN"
	// MagicCookieValue is the expected handshake cookie value.
	MagicCookieValue = "wso2-fhir-server-broker-plugin-v1"
	// PluginName is the registered go-plugin plugin map key.
	PluginName            = "broker"
	MaxMessageBytes       = 64 << 20
	MaxInFlightDeliveries = 32
)

// Handshake is the go-plugin handshake configuration shared by the host and plugins.
var Handshake = goplugin.HandshakeConfig{
	ProtocolVersion:  ProtocolVersion,
	MagicCookieKey:   MagicCookieKey,
	MagicCookieValue: MagicCookieValue,
}

// Message is one record read from or written to a topic.
// Mirrors internal/broker.Message, without its host-only Attempt field, because
// internal packages cannot be imported by external plugin modules.
type Message struct {
	Topic     string
	Key       string
	Value     []byte
	Headers   map[string]string
	Partition int32
	Offset    int64
}

// Handler processes one message. Returning nil acknowledges it; an error stops
// the partition so the message is redelivered. Canceling ctx aborts only if
// observed before the send starts; once sending begins, Handler waits for the
// host acknowledgement or stream end.
type Handler func(ctx context.Context, m Message) error

// Broker publishes and consumes keyed messages. Messages with the same key go
// to the same partition, chosen as murmur2(key) % partition count, and are
// handled in order.
// Kept identical to internal/broker.Broker because internal packages cannot be
// imported by external plugin modules.
type Broker interface {
	// Publish returns once the broker has acknowledged the message.
	Publish(ctx context.Context, topic, key string, value []byte, headers map[string]string) error
	// Consume reads topic as consumer group, calling h for each message, and
	// blocks until ctx is done or a fatal error occurs.
	Consume(ctx context.Context, topic, group string, h Handler) error
	Close() error
}

// Configurable is an optional interface a Broker plugin may implement to receive
// the host's subscriptions.broker.plugin.config map before Publish or Consume.
type Configurable interface {
	Configure(ctx context.Context, cfg map[string]any) error
}

// Serve runs the go-plugin gRPC server loop for b and blocks until the host
// shuts the plugin down. Call Serve from the plugin binary's main function.
func Serve(b Broker) {
	if b == nil {
		panic("brokerplugin: Serve called with nil Broker")
	}
	goplugin.Serve(&goplugin.ServeConfig{
		HandshakeConfig: Handshake,
		Plugins: map[string]goplugin.Plugin{
			PluginName: &grpcPlugin{Impl: b},
		},
		GRPCServer: func(opts []grpc.ServerOption) *grpc.Server {
			return goplugin.DefaultGRPCServer(append(opts,
				grpc.MaxRecvMsgSize(MaxMessageBytes),
				grpc.MaxSendMsgSize(MaxMessageBytes),
			))
		},
	})
}
