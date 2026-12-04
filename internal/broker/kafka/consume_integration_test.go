//go:build integration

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

package kafka_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/broker/kafka"
	"github.com/wso2/fhir-server/internal/config"
	"github.com/wso2/fhir-server/internal/testutil"
)

func consume(t *testing.T, ctx context.Context, b *kafka.Broker, topic string, h broker.Handler) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- b.Consume(ctx, topic, "group", h) }()
	return done
}

func receive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}

func testBroker(t *testing.T, topic string, partitions int32) *kafka.Broker {
	t.Helper()
	b, err := kafka.New(config.KafkaConfig{Brokers: testutil.MustKafka(t, partitions, topic)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func TestKafkaRedeliveryAfterStop(t *testing.T) {
	const topic = "redelivery"
	b := testBroker(t, topic, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	headers := map[string]string{"source": "store", "trace": "123"}
	for _, value := range []string{"ack", "fail", "next"} {
		if err := b.Publish(ctx, topic, "key", []byte(value), headers); err != nil {
			t.Fatal(err)
		}
	}
	first, stop := context.WithCancel(ctx)
	defer stop()
	failed := make(chan int64, 2)
	done := consume(t, first, b, topic, func(ctx context.Context, m broker.Message) error {
		if m.Offset == 0 {
			return nil
		}
		select {
		case failed <- m.Offset:
		case <-ctx.Done():
		}
		return errors.New("handler failed")
	})
	for range 2 {
		if offset := receive(t, ctx, failed); offset != 1 {
			t.Fatalf("retried offset %d before stop", offset)
		}
	}
	stop()
	if err := receive(t, ctx, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	rejoined, stopAgain := context.WithCancel(ctx)
	defer stopAgain()
	handled := make(chan broker.Message, 3)
	done = consume(t, rejoined, b, topic, func(_ context.Context, m broker.Message) error { handled <- m; return nil })
	for i, value := range []string{"fail", "next"} {
		m := receive(t, ctx, handled)
		if m.Offset != int64(i+1) || string(m.Value) != value || !reflect.DeepEqual(m.Headers, headers) {
			t.Fatalf("redelivered %+v, want %s with headers", m, value)
		}
	}
	stopAgain()
	if err := receive(t, ctx, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestKafkaRebalanceDuringRetry(t *testing.T) {
	const topic = "rebalance"
	b := testBroker(t, topic, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	keys := [2]string{}
	for i := 0; keys[0] == "" || keys[1] == ""; i++ {
		key := fmt.Sprint(i)
		keys[broker.Murmur2Partition([]byte(key), 2)] = key
	}
	publish := func(value string) {
		t.Helper()
		for _, key := range keys {
			if err := b.Publish(ctx, topic, key, []byte(value), nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	publish("retry")
	publish("next")
	var active, attempts [2]atomic.Int32
	retrying := make(chan int32, 2)
	transferred := make(chan int32, 2)
	handled := make(chan broker.Message, 8)
	release := make(chan struct{})
	handler := func(original bool) broker.Handler {
		return func(ctx context.Context, m broker.Message) error {
			p := m.Partition
			if active[p].Add(1) != 1 {
				t.Errorf("concurrent handlers for partition %d", p)
			}
			defer active[p].Add(-1)
			if m.Offset == 0 && original {
				if attempts[p].Add(1) == 1 {
					return errors.New("retry before rebalance")
				}
				retrying <- p
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
				}
			}
			if m.Offset == 0 && !original {
				transferred <- p
			}
			handled <- m
			return nil
		}
	}
	members, stop := context.WithCancel(ctx)
	defer stop()
	first := consume(t, members, b, topic, handler(true))
	p0, p1 := receive(t, ctx, retrying), receive(t, ctx, retrying)
	if p0 == p1 {
		t.Fatal("expected both partitions to retry")
	}
	second := consume(t, members, b, topic, handler(false))
	receive(t, ctx, transferred)
	close(release)
	var next [2]int64
	for range 4 {
		m := receive(t, ctx, handled)
		if next[m.Partition] != m.Offset {
			t.Fatalf("partition %d: handled offset %d, want %d", m.Partition, m.Offset, next[m.Partition])
		}
		next[m.Partition]++
	}
	if next != [2]int64{2, 2} {
		t.Fatalf("handled offsets %v", next)
	}
	stop()
	for _, member := range []<-chan error{first, second} {
		if err := receive(t, ctx, member); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
	publish("after-rebalance")
	rejoined, stopAgain := context.WithCancel(ctx)
	defer stopAgain()
	third := consume(t, rejoined, b, topic, func(_ context.Context, m broker.Message) error { handled <- m; return nil })
	for range keys {
		m := receive(t, ctx, handled)
		if m.Offset != 2 || string(m.Value) != "after-rebalance" {
			t.Fatalf("unexpected committed position on rejoin: %+v", m)
		}
	}
	stopAgain()
	if err := receive(t, ctx, third); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
