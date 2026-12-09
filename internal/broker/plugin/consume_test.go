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

package plugin

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/pkg/brokerplugin"
	"github.com/wso2/fhir-server/pkg/brokerplugin/brokerpb"
)

type scriptedClient struct {
	brokerpb.BrokerClient
	stream      *scriptedStream
	openStarted chan struct{}
	blockOpen   bool
	allowOpen   bool
}

func (c scriptedClient) Consume(ctx context.Context, _ ...grpc.CallOption) (brokerpb.Broker_ConsumeClient, error) {
	if c.openStarted != nil {
		close(c.openStarted)
	}
	if c.blockOpen {
		<-ctx.Done()
		if c.allowOpen {
			c.stream.ctx = ctx
			return c.stream, nil
		}
		return nil, ctx.Err()
	}
	c.stream.ctx = ctx
	return c.stream, nil
}

type scriptedStream struct {
	brokerpb.Broker_ConsumeClient
	ctx        context.Context
	received   chan *brokerpb.ConsumeResponse
	sent       chan *brokerpb.ConsumeRequest
	halfClosed chan struct{}
	blockAck   bool
}

func newScriptedStream() *scriptedStream {
	return &scriptedStream{
		received:   make(chan *brokerpb.ConsumeResponse, brokerplugin.MaxInFlightDeliveries+1),
		sent:       make(chan *brokerpb.ConsumeRequest, brokerplugin.MaxInFlightDeliveries+1),
		halfClosed: make(chan struct{}),
	}
}

func (s *scriptedStream) Send(req *brokerpb.ConsumeRequest) error {
	s.sent <- req
	if s.blockAck && req.GetAck() != nil {
		<-s.ctx.Done()
		return s.ctx.Err()
	}
	return nil
}

func (s *scriptedStream) Recv() (*brokerpb.ConsumeResponse, error) {
	select {
	case delivery, ok := <-s.received:
		if !ok {
			return nil, io.EOF
		}
		return delivery, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *scriptedStream) CloseSend() error {
	close(s.halfClosed)
	return nil
}

func (s *scriptedStream) deliver(id uint64, partition int32) {
	s.received <- &brokerpb.ConsumeResponse{
		Delivery: &brokerpb.Delivery{DeliveryId: id, Topic: "topic", Partition: partition},
	}
}

func (s *scriptedStream) consume(ctx context.Context, h broker.Handler) <-chan error {
	b := &pluginBroker{ctx: context.Background(), grpc: scriptedClient{stream: s}}
	done := make(chan error, 1)
	go func() { done <- b.Consume(ctx, "topic", "group", h) }()
	return done
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for test signal")
		var zero T
		return zero
	}
}

func TestConsumeDrainsWhileNewDeliveriesArrive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stream := newScriptedStream()
		started := make(chan int32, 3)
		release := make(chan struct{})
		done := stream.consume(ctx, func(ctx context.Context, m broker.Message) error {
			started <- m.Partition
			<-ctx.Done()
			if m.Partition == 2 {
				return ctx.Err()
			}
			<-release
			return nil
		})
		await(t, stream.sent)
		stream.deliver(1, 1)
		stream.deliver(2, 2)
		first, second := await(t, started), await(t, started)
		if first == second {
			t.Fatalf("want two concurrent partitions, got %d twice", first)
		}
		cancel()
		stream.deliver(3, 2)
		synctest.Wait()
		if len(started) != 0 {
			t.Fatal("delivery dispatched after cancellation")
		}

		close(release)
		ack := await(t, stream.sent).GetAck()
		if ack.GetDeliveryId() != 1 || !ack.GetAck() {
			t.Fatalf("unexpected ack %v", ack)
		}
		await(t, stream.halfClosed)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("returned before the plugin confirmed drain: %v", err)
		default:
		}
		close(stream.received)
		if err := await(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("Consume returned %v", err)
		}
	})
}

func TestConsumeCancellationUnblocksAckSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stream := newScriptedStream()
		stream.blockAck = true
		done := stream.consume(ctx, func(context.Context, broker.Message) error { return nil })
		await(t, stream.sent)
		stream.deliver(1, 1)
		if ack := await(t, stream.sent).GetAck(); !ack.GetAck() {
			t.Fatalf("unexpected ack %v", ack)
		}
		start := time.Now()
		cancel()
		err := await(t, done)
		if !errors.Is(err, errDrainTimeout) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Consume returned %v, want cancellation and drain timeout", err)
		}
		if elapsed := time.Since(start); elapsed != closeTimeout {
			t.Fatalf("drain took %v, want %v", elapsed, closeTimeout)
		}
	})
}

func TestConsumeRejectsProtocolViolations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    string
		deliver func(*scriptedStream)
	}{
		{
			name: "same partition", want: "before acknowledgement",
			deliver: func(s *scriptedStream) { s.deliver(2, 0) },
		},
		{
			name: "outstanding limit", want: "outstanding deliveries",
			deliver: func(s *scriptedStream) {
				for i := 1; i <= brokerplugin.MaxInFlightDeliveries; i++ {
					s.deliver(uint64(i+1), int32(i))
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				stream := newScriptedStream()
				extra := make(chan struct{}, brokerplugin.MaxInFlightDeliveries+1)
				done := stream.consume(ctx, func(ctx context.Context, _ broker.Message) error {
					extra <- struct{}{}
					<-ctx.Done()
					return ctx.Err()
				})
				await(t, stream.sent)
				stream.deliver(1, 0)
				await(t, extra)
				tc.deliver(stream)

				err := await(t, done)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Consume returned %v, want %q", err, tc.want)
				}
				if tc.name == "same partition" && len(extra) != 0 {
					t.Fatal("second delivery reached the same partition handler")
				}
				if len(extra) >= brokerplugin.MaxInFlightDeliveries {
					t.Fatal("more handlers started than the outstanding limit")
				}
			})
		})
	}
}

func TestConsumeUnexpectedEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stream := newScriptedStream()
		done := stream.consume(ctx, func(context.Context, broker.Message) error { return nil })
		await(t, stream.sent)
		close(stream.received)
		if err := await(t, done); err == nil || !strings.Contains(err.Error(), "ended the consume stream") {
			t.Fatalf("Consume returned %v, want unexpected end of stream", err)
		}
	})
}

func TestDeliveryMessageFieldParity(t *testing.T) {
	want := brokerplugin.Message{
		Topic: "topic", Key: "key", Value: []byte{1, 2, 3},
		Headers: map[string]string{"tenant": "t1"}, Partition: 3, Offset: 100,
	}
	got := decodeDelivery(&brokerpb.Delivery{
		DeliveryId: 5, Topic: want.Topic, Key: want.Key, Value: want.Value,
		Headers: want.Headers, Partition: want.Partition, Offset: want.Offset,
	})
	if !reflect.DeepEqual(got, broker.Message(want)) {
		t.Fatalf("decoded %+v, want %+v", got, want)
	}
}

func TestConsumeCancelDuringOpen(t *testing.T) {
	for _, tc := range []struct {
		name      string
		allowOpen bool
	}{
		{name: "OpenErrorsOnCancel"},
		{name: "OpenRacesWithCancel", allowOpen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				openStarted := make(chan struct{})
				b := &pluginBroker{
					ctx: context.Background(),
					grpc: scriptedClient{
						stream:      newScriptedStream(),
						openStarted: openStarted,
						blockOpen:   true,
						allowOpen:   tc.allowOpen,
					},
				}
				done := make(chan error, 1)
				go func() {
					done <- b.Consume(ctx, "topic", "group", func(context.Context, broker.Message) error { return nil })
				}()

				<-openStarted
				synctest.Wait()
				cancel()

				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("Consume returned %v, want context.Canceled", err)
				}
			})
		})
	}
}

func TestConsumeGracefulDrainAndDeadline(t *testing.T) {
	t.Run("completes in-flight handler past closeTimeout and stops new admission", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			admissionCtx, cancelAdmission := context.WithCancel(context.Background())
			defer cancelAdmission()
			hardCtx, cancelHard := context.WithCancel(context.Background())
			defer cancelHard()

			stream := newScriptedStream()
			started := make(chan int32, 2)
			release := make(chan struct{})
			handlerErr := make(chan error, 1)
			done := stream.consume(broker.WithDrainContext(admissionCtx, hardCtx), func(ctx context.Context, m broker.Message) error {
				started <- m.Partition
				<-release
				handlerErr <- ctx.Err()
				return ctx.Err()
			})
			await(t, stream.sent)
			stream.deliver(1, 1)
			if p := await(t, started); p != 1 {
				t.Fatalf("started partition = %d, want 1", p)
			}

			cancelAdmission()
			stream.deliver(2, 2)
			synctest.Wait()
			if len(started) != 0 {
				t.Fatal("dispatched delivery after admission stopped")
			}

			// Wait past closeTimeout (5s) to prove the drain budget is not cut short by closeTimeout.
			time.Sleep(closeTimeout + 2*time.Second)
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("Consume exited while handler still running: %v", err)
			default:
			}

			close(release)
			if err := await(t, handlerErr); err != nil {
				t.Fatalf("handler ctx canceled prematurely during drain: %v", err)
			}
			ack := await(t, stream.sent).GetAck()
			if ack.GetDeliveryId() != 1 || !ack.GetAck() {
				t.Fatalf("unexpected ack %v", ack)
			}
			await(t, stream.halfClosed)
			close(stream.received)
			if err := await(t, done); !errors.Is(err, context.Canceled) {
				t.Fatalf("Consume returned %v, want context.Canceled", err)
			}
		})
	})

	t.Run("cancels in-flight handler at drain deadline without ack", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			admissionCtx, cancelAdmission := context.WithCancel(context.Background())
			defer cancelAdmission()
			hardCtx, cancelHard := context.WithCancel(context.Background())
			defer cancelHard()

			stream := newScriptedStream()
			started := make(chan struct{})
			handlerErr := make(chan error, 1)
			done := stream.consume(broker.WithDrainContext(admissionCtx, hardCtx), func(ctx context.Context, _ broker.Message) error {
				close(started)
				<-ctx.Done()
				handlerErr <- ctx.Err()
				return ctx.Err()
			})
			await(t, stream.sent)
			stream.deliver(1, 1)
			await(t, started)

			cancelAdmission()
			synctest.Wait()
			select {
			case err := <-handlerErr:
				t.Fatalf("handler canceled before drain deadline: %v", err)
			default:
			}

			cancelHard()
			if err := await(t, handlerErr); !errors.Is(err, context.Canceled) {
				t.Fatalf("handler err = %v, want context.Canceled", err)
			}
			await(t, stream.halfClosed)
			if len(stream.sent) != 0 {
				t.Fatalf("unexpected ack sent after hard-cancel: %v", <-stream.sent)
			}
			close(stream.received)
			if err := await(t, done); !errors.Is(err, context.Canceled) {
				t.Fatalf("Consume returned %v, want context.Canceled", err)
			}
		})
	})

	t.Run("stops retrying in backoff when admission stops without ack", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			admissionCtx, cancelAdmission := context.WithCancel(context.Background())
			defer cancelAdmission()
			hardCtx, cancelHard := context.WithCancel(context.Background())
			defer cancelHard()

			stream := newScriptedStream()
			failed := make(chan struct{})
			var attempts atomic.Int32
			done := stream.consume(broker.WithDrainContext(admissionCtx, hardCtx), func(context.Context, broker.Message) error {
				if attempts.Add(1) == 1 {
					close(failed)
				}
				return errors.New("transient failure")
			})
			await(t, stream.sent)
			stream.deliver(1, 1)
			await(t, failed)

			cancelAdmission()
			await(t, stream.halfClosed)
			if got := attempts.Load(); got != 1 {
				t.Fatalf("handler attempts = %d, want 1", got)
			}
			if len(stream.sent) != 0 {
				t.Fatalf("unexpected ack sent after failed drain: %v", <-stream.sent)
			}
			close(stream.received)
			if err := await(t, done); !errors.Is(err, context.Canceled) {
				t.Fatalf("Consume returned %v, want context.Canceled", err)
			}
		})
	})
}

func TestPluginBrokerHealthReporter(t *testing.T) {
	t.Run("unhealthy while Consume stream open is blocked", func(t *testing.T) {
		stream := newScriptedStream()
		openStarted := make(chan struct{})
		b := &pluginBroker{
			ctx: context.Background(),
			grpc: scriptedClient{
				stream:      stream,
				openStarted: openStarted,
				blockOpen:   true,
			},
		}
		if b.ConsumerHealthy("topic", "group") {
			t.Fatal("expected unhealthy before Consume starts")
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- b.Consume(ctx, "topic", "group", func(context.Context, broker.Message) error { return nil })
		}()
		<-openStarted
		if b.ConsumerHealthy("topic", "group") {
			cancel()
			<-done
			t.Fatal("expected unhealthy while Consume stream open is still blocked")
		}
		cancel()
		if err := await(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("Consume returned %v, want context.Canceled", err)
		}
	})

	t.Run("healthy once stream opened and unhealthy after exit", func(t *testing.T) {
		stream := newScriptedStream()
		b := &pluginBroker{
			ctx:  context.Background(),
			grpc: scriptedClient{stream: stream},
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- b.Consume(ctx, "topic", "group", func(context.Context, broker.Message) error { return nil })
		}()

		await(t, stream.sent)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) && !b.ConsumerHealthy("topic", "group") {
			time.Sleep(time.Millisecond)
		}
		if !b.ConsumerHealthy("topic", "group") {
			cancel()
			<-done
			t.Fatal("expected healthy after ConsumeStart sent on stream")
		}

		cancel()
		await(t, stream.halfClosed)
		close(stream.received)
		if err := await(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("Consume returned %v, want context.Canceled", err)
		}
		if b.ConsumerHealthy("topic", "group") {
			t.Fatal("expected unhealthy after Consume exited")
		}
	})
}
