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

package brokerplugin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wso2/fhir-server/pkg/brokerplugin/brokerpb"
)

type configCapture struct {
	Broker
	config map[string]any
}

func (c *configCapture) Configure(_ context.Context, cfg map[string]any) error {
	c.config = cfg
	return nil
}

func TestConfigurePreservesJSONNumbers(t *testing.T) {
	impl := &configCapture{}
	server := &grpcServer{impl: impl}
	_, err := server.Configure(context.Background(), &brokerpb.ConfigureRequest{
		ConfigJson: []byte(`{"big":9007199254740993,"nested":[{"offset":18446744073709551615}]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"big":    json.Number("9007199254740993"),
		"nested": []any{map[string]any{"offset": json.Number("18446744073709551615")}},
	}
	if !reflect.DeepEqual(impl.config, want) {
		t.Fatalf("Configure received %#v, want %#v", impl.config, want)
	}

	_, err = server.Configure(context.Background(), &brokerpb.ConfigureRequest{ConfigJson: []byte(`{} {}`)})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Configure accepted trailing JSON: %v", err)
	}
}

func TestEncodeDeliveryWireRoundTrip(t *testing.T) {
	msg := Message{
		Topic: "topic", Key: "key", Value: []byte{1, 2, 3},
		Headers: map[string]string{"tenant": "t1"}, Partition: 3, Offset: 100,
	}
	wire, err := proto.Marshal(encodeDelivery(5, msg))
	if err != nil {
		t.Fatal(err)
	}
	var got brokerpb.Delivery
	if err := proto.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	want := &brokerpb.Delivery{
		DeliveryId: 5, Topic: msg.Topic, Key: msg.Key, Value: msg.Value,
		Headers: msg.Headers, Partition: msg.Partition, Offset: msg.Offset,
	}
	if !proto.Equal(&got, want) {
		t.Fatalf("decoded %v, want %v", &got, want)
	}
}

type fakeConsumeStream struct {
	brokerpb.Broker_ConsumeServer
	ctx  context.Context
	recv chan *brokerpb.ConsumeRequest
	sent chan *brokerpb.ConsumeResponse
}

func newFakeConsumeStream(ctx context.Context) *fakeConsumeStream {
	return &fakeConsumeStream{
		ctx:  ctx,
		recv: make(chan *brokerpb.ConsumeRequest, MaxInFlightDeliveries+4),
		sent: make(chan *brokerpb.ConsumeResponse, MaxInFlightDeliveries+4),
	}
}

func (s *fakeConsumeStream) Context() context.Context { return s.ctx }

func (s *fakeConsumeStream) Send(resp *brokerpb.ConsumeResponse) error {
	s.sent <- resp
	return nil
}

func (s *fakeConsumeStream) Recv() (*brokerpb.ConsumeRequest, error) {
	select {
	case req, ok := <-s.recv:
		if !ok {
			return nil, io.EOF
		}
		return req, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

type fakeConsumeBroker struct {
	Broker
	consume func(context.Context, string, string, Handler) error
}

func (b fakeConsumeBroker) Consume(ctx context.Context, topic, group string, h Handler) error {
	return b.consume(ctx, topic, group, h)
}

func TestConsumeIgnoresMsgCancelAfterSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		streamCtx, cancelStream := context.WithCancel(context.Background())
		defer cancelStream()
		stream := newFakeConsumeStream(streamCtx)
		stream.recv <- &brokerpb.ConsumeRequest{
			Payload: &brokerpb.ConsumeRequest_Start{
				Start: &brokerpb.ConsumeStart{Topic: "topic", Group: "group"},
			},
		}

		msgCtx0, cancelMsg0 := context.WithCancel(context.Background())
		defer cancelMsg0()
		firstDone := make(chan error, 1)
		secondSent := make(chan error, 1)
		preCanceled := make(chan error, 1)
		startValid := make(chan struct{})
		sendExtras := make(chan struct{})
		extraSends := make(chan error, MaxInFlightDeliveries)

		server := &grpcServer{impl: fakeConsumeBroker{
			consume: func(consumeCtx context.Context, _, _ string, h Handler) error {
				canceledCtx, cancelImmediate := context.WithCancel(consumeCtx)
				cancelImmediate()
				preCanceled <- h(canceledCtx, Message{Topic: "topic", Partition: 0, Offset: 0})

				<-startValid
				var wg sync.WaitGroup
				wg.Add(1)
				go func() {
					defer wg.Done()
					err := h(msgCtx0, Message{Topic: "topic", Partition: 0, Offset: 1})
					firstDone <- err
					secondSent <- h(consumeCtx, Message{Topic: "topic", Partition: 0, Offset: 2})
				}()

				<-sendExtras
				for i := 1; i <= MaxInFlightDeliveries; i++ {
					part := int32(i)
					wg.Add(1)
					go func() {
						defer wg.Done()
						extraSends <- h(consumeCtx, Message{Topic: "topic", Partition: part, Offset: 1})
					}()
				}
				wg.Wait()
				return nil
			},
		}}

		consumeDone := make(chan error, 1)
		go func() { consumeDone <- server.Consume(stream) }()

		if err := <-preCanceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled handler returned %v, want context.Canceled", err)
		}
		if got := len(stream.sent); got != 0 {
			t.Fatalf("pre-canceled delivery sent %d messages, want 0", got)
		}

		close(startValid)
		d0 := (<-stream.sent).GetDelivery()
		if d0.GetPartition() != 0 {
			t.Fatalf("first delivery partition = %d, want 0", d0.GetPartition())
		}

		cancelMsg0()
		synctest.Wait()

		select {
		case err := <-firstDone:
			t.Fatalf("handler returned %v on msgCtx cancel after send", err)
		default:
		}
		close(sendExtras)
		synctest.Wait()
		if got := len(stream.sent); got != MaxInFlightDeliveries-1 {
			t.Fatalf("sent %d additional deliveries while slot 0 held, want %d", got, MaxInFlightDeliveries-1)
		}
		for range MaxInFlightDeliveries - 1 {
			d := (<-stream.sent).GetDelivery()
			if d.GetPartition() == 0 {
				t.Fatalf("sent second partition-0 delivery %d before ack", d.GetDeliveryId())
			}
			stream.recv <- &brokerpb.ConsumeRequest{
				Payload: &brokerpb.ConsumeRequest_Ack{
					Ack: &brokerpb.ConsumeAck{DeliveryId: d.GetDeliveryId(), Ack: true},
				},
			}
		}

		stream.recv <- &brokerpb.ConsumeRequest{
			Payload: &brokerpb.ConsumeRequest_Ack{
				Ack: &brokerpb.ConsumeAck{DeliveryId: d0.GetDeliveryId(), Ack: true},
			},
		}
		if err := <-firstDone; err != nil {
			t.Fatalf("first handler returned %v after ack, want nil", err)
		}

		for range 2 {
			d := (<-stream.sent).GetDelivery()
			stream.recv <- &brokerpb.ConsumeRequest{
				Payload: &brokerpb.ConsumeRequest_Ack{
					Ack: &brokerpb.ConsumeAck{DeliveryId: d.GetDeliveryId(), Ack: true},
				},
			}
		}
		if err := <-secondSent; err != nil {
			t.Fatalf("second partition-0 handler returned %v", err)
		}
		for range MaxInFlightDeliveries {
			if err := <-extraSends; err != nil {
				t.Fatalf("extra handler returned %v", err)
			}
		}
		if err := <-consumeDone; err != nil {
			t.Fatalf("server.Consume returned %v", err)
		}
	})
}
