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

// Package broker is the messaging interface the subscription workers use.
// Kafka is built in; other brokers plug in through hashicorp/go-plugin.
package broker

import "context"

// Message is one record read from or written to a topic.
type Message struct {
	Topic     string
	Key       string
	Value     []byte
	Headers   map[string]string
	Partition int32
	Offset    int64
	// Attempt is the 1-based delivery attempt, set by HandleWithRetry.
	Attempt int
}

// Handler processes one message. Returning nil acknowledges it; an error stops
// the partition so the message is redelivered.
type Handler func(ctx context.Context, m Message) error

// Broker publishes and consumes keyed messages. Messages with the same key go
// to the same partition, chosen as murmur2(key) % partition count, and are
// handled in order.
type Broker interface {
	// Publish returns once the broker has acknowledged the message.
	Publish(ctx context.Context, topic, key string, value []byte, headers map[string]string) error
	// Consume reads topic as consumer group, calling h for each message, and
	// blocks until ctx is done or a fatal error occurs.
	Consume(ctx context.Context, topic, group string, h Handler) error
	Close() error
}

// HealthReporter is an optional interface a Broker may implement to report
// live consumer connectivity instead of relying on Consume uptime heuristics.
type HealthReporter interface {
	ConsumerHealthy(topic, group string) bool
}

type drainContextKey struct{}

// WithDrainContext separates admission stop (ctx) from handler cancellation (hardCtx) during Consume; unset falls back to ctx.
func WithDrainContext(ctx, hardCtx context.Context) context.Context {
	if ctx == nil || hardCtx == nil {
		return ctx
	}
	return context.WithValue(ctx, drainContextKey{}, hardCtx)
}

// HardCancelContext returns the handler cancellation context attached by WithDrainContext, or ctx when unset.
func HardCancelContext(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	if hardCtx, ok := ctx.Value(drainContextKey{}).(context.Context); ok && hardCtx != nil {
		return hardCtx
	}
	return ctx
}
