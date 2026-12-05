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

func consumeGroup(t *testing.T, ctx context.Context, b *kafka.Broker, topic, group string, h broker.Handler) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- b.Consume(ctx, topic, group, h) }()
	return done
}

func TestKafkaGracefulDrainAndDeadline(t *testing.T) {
	addrs := testutil.MustKafka(t, 2, "drain-ok", "drain-deadline", "drain-rebalance", "drain-retry")
	newBroker := func(t *testing.T) *kafka.Broker {
		t.Helper()
		b, err := kafka.New(config.KafkaConfig{Brokers: addrs})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return b
	}

	t.Run("completes in-flight handler, stops queued batch admission, and avoids redelivery", func(t *testing.T) {
		const topic, group = "drain-ok", "drain-ok-group"
		b := newBroker(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		for _, v := range []string{"first", "second"} {
			if err := b.Publish(ctx, topic, "same-key", []byte(v), nil); err != nil {
				t.Fatal(err)
			}
		}

		admissionCtx, stopAdmission := context.WithCancel(ctx)
		defer stopAdmission()
		hardCtx, cancelHard := context.WithCancel(ctx)
		defer cancelHard()

		inFlight := make(chan struct{})
		release := make(chan struct{})
		var handlerErrDuringDrain atomic.Value
		done := consumeGroup(t, broker.WithDrainContext(admissionCtx, hardCtx), b, topic, group, func(hctx context.Context, m broker.Message) error {
			if string(m.Value) != "first" {
				t.Errorf("unexpected record %q dispatched during drain", m.Value)
				return nil
			}
			close(inFlight)
			select {
			case <-release:
			case <-hctx.Done():
			}
			handlerErrDuringDrain.Store(hctx.Err() == nil)
			return hctx.Err()
		})

		receive(t, ctx, inFlight)
		stopAdmission()
		time.Sleep(150 * time.Millisecond)
		close(release)

		if err := receive(t, ctx, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("Consume returned %v, want context.Canceled", err)
		}
		if ok, _ := handlerErrDuringDrain.Load().(bool); !ok {
			t.Fatal("handler ctx was canceled before in-flight record finished draining")
		}

		rejoinCtx, stopRejoin := context.WithCancel(ctx)
		defer stopRejoin()
		redelivered := make(chan string, 2)
		done2 := consumeGroup(t, rejoinCtx, b, topic, group, func(_ context.Context, m broker.Message) error {
			redelivered <- string(m.Value)
			return nil
		})
		if got := receive(t, ctx, redelivered); got != "second" {
			t.Fatalf("first message after restart = %q, want %q (first must not redeliver)", got, "second")
		}
		stopRejoin()
		if err := receive(t, ctx, done2); !errors.Is(err, context.Canceled) {
			t.Fatalf("rejoined Consume returned %v", err)
		}
	})

	t.Run("cancels in-flight handler at drain deadline and redelivers", func(t *testing.T) {
		const topic, group = "drain-deadline", "drain-deadline-group"
		b := newBroker(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		if err := b.Publish(ctx, topic, "same-key", []byte("slow"), nil); err != nil {
			t.Fatal(err)
		}

		admissionCtx, stopAdmission := context.WithCancel(ctx)
		defer stopAdmission()
		hardCtx, cancelHard := context.WithCancel(ctx)
		defer cancelHard()

		inFlight := make(chan struct{})
		handlerDone := make(chan error, 1)
		done := consumeGroup(t, broker.WithDrainContext(admissionCtx, hardCtx), b, topic, group, func(hctx context.Context, _ broker.Message) error {
			close(inFlight)
			<-hctx.Done()
			handlerDone <- hctx.Err()
			return hctx.Err()
		})

		receive(t, ctx, inFlight)
		stopAdmission()
		select {
		case err := <-handlerDone:
			t.Fatalf("handler canceled before drain deadline: %v", err)
		case <-time.After(150 * time.Millisecond):
		}

		cancelHard()
		if err := receive(t, ctx, handlerDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("handler err = %v, want context.Canceled", err)
		}
		if err := receive(t, ctx, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("Consume returned %v, want context.Canceled", err)
		}

		rejoinCtx, stopRejoin := context.WithCancel(ctx)
		defer stopRejoin()
		redelivered := make(chan string, 1)
		done2 := consumeGroup(t, rejoinCtx, b, topic, group, func(_ context.Context, m broker.Message) error {
			redelivered <- string(m.Value)
			return nil
		})
		if got := receive(t, ctx, redelivered); got != "slow" {
			t.Fatalf("redelivered = %q, want %q", got, "slow")
		}
		stopRejoin()
		if err := receive(t, ctx, done2); !errors.Is(err, context.Canceled) {
			t.Fatalf("rejoined Consume returned %v", err)
		}
	})

	t.Run("rebalance during drain cancels revoked partition immediately", func(t *testing.T) {
		const topic, group = "drain-rebalance", "drain-rebalance-group"
		b1 := newBroker(t)
		b2 := newBroker(t)
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()

		var keys [2]string
		for i := 0; keys[0] == "" || keys[1] == ""; i++ {
			key := fmt.Sprint(i)
			keys[broker.Murmur2Partition([]byte(key), 2)] = key
		}
		for _, k := range keys {
			if err := b1.Publish(ctx, topic, k, []byte("msg-"+k), nil); err != nil {
				t.Fatal(err)
			}
		}

		admission1, stopAdmission1 := context.WithCancel(ctx)
		defer stopAdmission1()
		hard1, cancelHard1 := context.WithCancel(ctx)
		defer cancelHard1()

		started1 := make(chan int32, 2)
		revoked1 := make(chan int32, 2)
		retained1 := make(chan int32, 2)
		release1 := make(chan struct{})
		done1 := consumeGroup(t, broker.WithDrainContext(admission1, hard1), b1, topic, group, func(hctx context.Context, m broker.Message) error {
			started1 <- m.Partition
			select {
			case <-hctx.Done():
				revoked1 <- m.Partition
				return hctx.Err()
			case <-release1:
				if err := hctx.Err(); err != nil {
					t.Errorf("retained partition %d handler ctx canceled: %v", m.Partition, err)
					return err
				}
				retained1 <- m.Partition
				return nil
			}
		})

		p0, p1 := receive(t, ctx, started1), receive(t, ctx, started1)
		if p0 == p1 {
			t.Fatal("expected member 1 to handle both partitions")
		}

		stopAdmission1()

		ctx2, stop2 := context.WithCancel(ctx)
		defer stop2()
		transferred := make(chan int32, 2)
		done2 := consumeGroup(t, ctx2, b2, topic, group, func(_ context.Context, m broker.Message) error {
			transferred <- m.Partition
			return nil
		})

		revokedPart := receive(t, ctx, revoked1)
		if got := receive(t, ctx, transferred); got != revokedPart {
			t.Fatalf("member 2 got partition %d, member 1 revoked %d", got, revokedPart)
		}
		if len(revoked1) != 0 {
			t.Fatalf("expected only 1 revoked partition, got %d extra", len(revoked1))
		}

		close(release1)
		if err := receive(t, ctx, done1); !errors.Is(err, context.Canceled) {
			t.Fatalf("member 1 Consume returned %v", err)
		}
		if len(revoked1) != 0 {
			t.Fatalf("unexpected revoked partition after drain: %d", <-revoked1)
		}
		if len(retained1) != 1 {
			t.Fatalf("retained partitions = %d, want 1", len(retained1))
		}
		if retainedPart := <-retained1; retainedPart == revokedPart {
			t.Fatalf("retained partition %d == revoked partition %d", retainedPart, revokedPart)
		}
		stop2()
		if err := receive(t, ctx, done2); !errors.Is(err, context.Canceled) {
			t.Fatalf("member 2 Consume returned %v", err)
		}
	})

	t.Run("stops retrying in backoff on admission stop and redelivers", func(t *testing.T) {
		const topic, group = "drain-retry", "drain-retry-group"
		b := newBroker(t)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		if err := b.Publish(ctx, topic, "same-key", []byte("retry-me"), nil); err != nil {
			t.Fatal(err)
		}

		admissionCtx, stopAdmission := context.WithCancel(ctx)
		defer stopAdmission()
		hardCtx, cancelHard := context.WithCancel(ctx)
		defer cancelHard()

		var attempts atomic.Int32
		failed := make(chan struct{})
		done := consumeGroup(t, broker.WithDrainContext(admissionCtx, hardCtx), b, topic, group, func(context.Context, broker.Message) error {
			if attempts.Add(1) == 1 {
				close(failed)
			}
			return errors.New("transient")
		})

		receive(t, ctx, failed)
		stopAdmission()
		drainCtx, drainCancel := context.WithTimeout(ctx, 5*time.Second)
		defer drainCancel()
		if err := receive(t, drainCtx, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("Consume returned %v, want context.Canceled", err)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("handler attempts = %d, want 1", got)
		}

		rejoinCtx, stopRejoin := context.WithCancel(ctx)
		defer stopRejoin()
		redelivered := make(chan string, 1)
		done2 := consumeGroup(t, rejoinCtx, b, topic, group, func(_ context.Context, m broker.Message) error {
			redelivered <- string(m.Value)
			return nil
		})
		if got := receive(t, ctx, redelivered); got != "retry-me" {
			t.Fatalf("redelivered = %q, want %q", got, "retry-me")
		}
		stopRejoin()
		if err := receive(t, ctx, done2); !errors.Is(err, context.Canceled) {
			t.Fatalf("rejoined Consume returned %v", err)
		}
	})
}

func TestKafkaConsumerHealthyAfterJoin(t *testing.T) {
	const topic = "health-join"
	b := testBroker(t, topic, 1)
	if b.ConsumerHealthy(topic, "group") {
		t.Fatal("expected unhealthy before Consume starts")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	consumeCtx, stop := context.WithCancel(ctx)
	done := consume(t, consumeCtx, b, topic, func(context.Context, broker.Message) error { return nil })

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && !b.ConsumerHealthy(topic, "group") {
		time.Sleep(25 * time.Millisecond)
	}
	if !b.ConsumerHealthy(topic, "group") {
		stop()
		<-done
		t.Fatal("expected ConsumerHealthy to return true after joining real Kafka group")
	}

	stop()
	if err := receive(t, ctx, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Consume returned %v, want context.Canceled", err)
	}
	if b.ConsumerHealthy(topic, "group") {
		t.Fatal("expected unhealthy after Consume exited")
	}
}
