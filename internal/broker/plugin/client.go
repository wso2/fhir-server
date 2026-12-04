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
	"fmt"
	"io"
	"sync"
	"time"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/pkg/brokerplugin/brokerpb"
)

const closeTimeout = 5 * time.Second

type clientPlugin struct {
	goplugin.NetRPCUnsupportedPlugin
}

func (p *clientPlugin) GRPCServer(_ *goplugin.GRPCBroker, _ *grpc.Server) error {
	return errors.New("broker plugin host cannot serve gRPC plugin")
}

func (p *clientPlugin) GRPCClient(_ context.Context, _ *goplugin.GRPCBroker, c *grpc.ClientConn) (any, error) {
	return brokerpb.NewBrokerClient(c), nil
}

type pluginBroker struct {
	client *goplugin.Client
	grpc   brokerpb.BrokerClient

	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	consumers sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

var _ broker.Broker = (*pluginBroker)(nil)

func (b *pluginBroker) Publish(ctx context.Context, topic, key string, value []byte, headers map[string]string) error {
	if b.ctx.Err() != nil {
		return fmt.Errorf("publish to plugin broker: %w", errors.New("broker is closed"))
	}
	_, err := b.grpc.Publish(ctx, &brokerpb.PublishRequest{
		Topic:   topic,
		Key:     key,
		Value:   value,
		Headers: headers,
	})
	if err != nil {
		return fmt.Errorf("publish to plugin broker topic %q: %w", topic, err)
	}
	return nil
}

func (b *pluginBroker) Consume(ctx context.Context, topic, group string, h broker.Handler) error {
	if topic == "" || group == "" || h == nil {
		return errors.New("plugin broker consumption requires a topic, group, and handler")
	}

	b.mu.Lock()
	if b.ctx.Err() != nil {
		b.mu.Unlock()
		return errors.New("plugin broker is closed")
	}
	b.consumers.Add(1)
	b.mu.Unlock()
	defer b.consumers.Done()

	// Derive the gRPC stream context from b.ctx so in-flight handlers that cancel
	// ctx after processing a message can still send their final Ack before the
	// stream closes.
	streamCtx, streamCancel := context.WithCancel(b.ctx)
	defer streamCancel()

	stream, err := b.grpc.Consume(streamCtx)
	if err != nil {
		return fmt.Errorf("open consume stream for topic %q group %q: %w", topic, group, err)
	}

	if err := stream.Send(&brokerpb.ConsumeRequest{
		Payload: &brokerpb.ConsumeRequest_Start{
			Start: &brokerpb.ConsumeStart{
				Topic: topic,
				Group: group,
			},
		},
	}); err != nil {
		return fmt.Errorf("start consume stream for topic %q group %q: %w", topic, group, err)
	}

	var (
		sendMu     sync.Mutex
		stateMu    sync.Mutex
		stopping   bool
		inFlightWg sync.WaitGroup
		workerWg   sync.WaitGroup
		workers    = make(map[int32]chan *brokerpb.Delivery)
	)

	// When the caller cancels ctx, stop dispatching new deliveries, wait for
	// active handlers to send their Ack/Nack, then half-close the stream so the
	// ordered Ack frames reach the plugin before cancellation.
	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		select {
		case <-ctx.Done():
			stateMu.Lock()
			stopping = true
			stateMu.Unlock()
			inFlightWg.Wait()
			sendMu.Lock()
			_ = stream.CloseSend()
			sendMu.Unlock()
			select {
			case <-watchDone:
			case <-time.After(closeTimeout):
				streamCancel()
			}
		case <-watchDone:
		}
	}()

	stopWorkers := func() {
		stateMu.Lock()
		stopping = true
		stateMu.Unlock()
		for _, ch := range workers {
			close(ch)
		}
		workerWg.Wait()
	}

	dispatch := func(d *brokerpb.Delivery) bool {
		stateMu.Lock()
		if stopping {
			stateMu.Unlock()
			return false
		}
		inFlightWg.Add(1)
		stateMu.Unlock()

		ch, ok := workers[d.GetPartition()]
		if !ok {
			ch = make(chan *brokerpb.Delivery, 1)
			workers[d.GetPartition()] = ch
			workerWg.Add(1)
			go func(deliveries <-chan *brokerpb.Delivery) {
				defer workerWg.Done()
				b.runPartitionWorker(ctx, streamCtx, stream, &sendMu, &inFlightWg, deliveries, h)
			}(ch)
		}
		select {
		case ch <- d:
			return true
		case <-streamCtx.Done():
			inFlightWg.Done()
			return false
		}
	}

	for {
		resp, recvErr := stream.Recv()
		if recvErr != nil {
			stopWorkers()
			if b.ctx.Err() != nil && ctx.Err() == nil {
				return errors.New("plugin broker closed")
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(recvErr, io.EOF) {
				return nil
			}
			return fmt.Errorf("consume from plugin broker topic %q group %q: %w", topic, group, recvErr)
		}

		d := resp.GetDelivery()
		if d == nil {
			continue
		}
		if !dispatch(d) {
			stopWorkers()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("plugin broker closed")
		}
	}
}

func (b *pluginBroker) runPartitionWorker(
	handlerCtx context.Context,
	streamCtx context.Context,
	stream brokerpb.Broker_ConsumeClient,
	sendMu *sync.Mutex,
	inFlightWg *sync.WaitGroup,
	deliveries <-chan *brokerpb.Delivery,
	h broker.Handler,
) {
	for d := range deliveries {
		b.handleDelivery(handlerCtx, streamCtx, stream, sendMu, inFlightWg, d, h)
	}
}

func (b *pluginBroker) handleDelivery(
	handlerCtx context.Context,
	streamCtx context.Context,
	stream brokerpb.Broker_ConsumeClient,
	sendMu *sync.Mutex,
	inFlightWg *sync.WaitGroup,
	d *brokerpb.Delivery,
	h broker.Handler,
) {
	defer inFlightWg.Done()

	if handlerCtx.Err() != nil || streamCtx.Err() != nil {
		return
	}

	msg := broker.Message{
		Topic:     d.GetTopic(),
		Key:       d.GetKey(),
		Value:     d.GetValue(),
		Headers:   d.GetHeaders(),
		Partition: d.GetPartition(),
		Offset:    d.GetOffset(),
	}
	err := h(handlerCtx, msg)
	if streamCtx.Err() != nil {
		return
	}

	ack := &brokerpb.ConsumeAck{
		DeliveryId: d.GetDeliveryId(),
		Ack:        err == nil,
	}
	if err != nil {
		ack.Error = err.Error()
	}

	sendMu.Lock()
	_ = stream.Send(&brokerpb.ConsumeRequest{
		Payload: &brokerpb.ConsumeRequest_Ack{Ack: ack},
	})
	sendMu.Unlock()
}

func (b *pluginBroker) Close() error {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.cancel()
		b.mu.Unlock()

		b.consumers.Wait()

		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		if _, err := b.grpc.Close(ctx, &brokerpb.CloseRequest{}); err != nil {
			b.closeErr = fmt.Errorf("close plugin broker: %w", err)
		}
		b.client.Kill()
	})
	return b.closeErr
}
