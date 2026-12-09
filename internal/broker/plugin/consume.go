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
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/pkg/brokerplugin"
	"github.com/wso2/fhir-server/pkg/brokerplugin/brokerpb"
)

var errDrainTimeout = errors.New("plugin consume drain deadline exceeded")

type consumeSession struct {
	stream       brokerpb.Broker_ConsumeClient
	ctx          context.Context
	admissionCtx context.Context
	handlerCtx   context.Context
	handler      broker.Handler
	cancelStream context.CancelCauseFunc

	sendMu     sync.Mutex
	stateMu    sync.Mutex
	stopping   bool
	active     map[int32]uint64
	pendingIDs map[uint64]struct{}
	workers    sync.WaitGroup
	halfClosed atomic.Bool
	open       atomic.Bool
}

func (b *pluginBroker) registerSession(topic, group string, s *consumeSession) {
	k := consumerKey{topic: topic, group: group}
	b.mu.Lock()
	if b.sessions == nil {
		b.sessions = make(map[consumerKey][]*consumeSession)
	}
	b.sessions[k] = append(b.sessions[k], s)
	b.mu.Unlock()
}

func (b *pluginBroker) unregisterSession(topic, group string, s *consumeSession) {
	k := consumerKey{topic: topic, group: group}
	b.mu.Lock()
	list := b.sessions[k]
	for i, item := range list {
		if item == s {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(b.sessions, k)
	} else {
		b.sessions[k] = list
	}
	b.mu.Unlock()
}

// ConsumerHealthy reports whether the plugin consume stream for topic/group is
// currently open and not draining.
func (b *pluginBroker) ConsumerHealthy(topic, group string) bool {
	if b.ctx.Err() != nil {
		return false
	}
	b.mu.Lock()
	list := b.sessions[consumerKey{topic: topic, group: group}]
	if len(list) == 0 {
		b.mu.Unlock()
		return false
	}
	sessions := append([]*consumeSession(nil), list...)
	b.mu.Unlock()

	for _, s := range sessions {
		if s.admissionCtx.Err() != nil || !s.open.Load() {
			return false
		}
	}
	return true
}

func (b *pluginBroker) Consume(ctx context.Context, topic, group string, h broker.Handler) error {
	if topic == "" || group == "" || h == nil {
		return errors.New("plugin broker consumption requires a topic, group, and handler")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	b.mu.Lock()
	if b.ctx.Err() != nil {
		b.mu.Unlock()
		return errors.New("plugin broker is closed")
	}
	b.active++
	b.mu.Unlock()
	defer b.consumerDone()

	admissionCtx, cancelAdmission := context.WithCancel(ctx)
	stopAdmission := context.AfterFunc(b.ctx, cancelAdmission)
	defer stopAdmission()
	defer cancelAdmission()

	handlerCtx, cancelHandlers := context.WithCancel(broker.HardCancelContext(ctx))
	stop := context.AfterFunc(b.ctx, cancelHandlers)
	defer stop()
	defer cancelHandlers()

	streamCtx, cancelStream := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancelStream(nil)
	// Tie caller/broker cancellation to Consume open until s.run() arms drain handling.
	stopOpen := context.AfterFunc(admissionCtx, func() { cancelStream(admissionCtx.Err()) })
	stream, err := b.grpc.Consume(streamCtx)
	if !stopOpen() {
		return admissionCtx.Err()
	}
	if err != nil {
		return fmt.Errorf("open plugin consume stream for topic %q group %q: %w", topic, group, err)
	}

	s := &consumeSession{
		stream: stream, ctx: streamCtx, admissionCtx: admissionCtx, handlerCtx: handlerCtx, handler: h, cancelStream: cancelStream,
		active: make(map[int32]uint64), pendingIDs: make(map[uint64]struct{}),
	}
	b.registerSession(topic, group, s)
	defer b.unregisterSession(topic, group, s)
	if err := s.run(topic, group, cancelHandlers); err != nil {
		return fmt.Errorf("consume from plugin broker topic %q group %q: %w", topic, group, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.ctx.Err()
}

func (b *pluginBroker) consumerDone() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.active--
	if b.active == 0 && b.idle != nil {
		close(b.idle)
	}
}

func (s *consumeSession) run(topic, group string, cancelHandlers context.CancelFunc) error {
	// Serialize Start with the drain's CloseSend, even if cancellation precedes the first delivery.
	s.sendMu.Lock()
	drainDone := make(chan struct{})
	stopDrain := context.AfterFunc(s.admissionCtx, func() {
		defer close(drainDone)
		s.drain()
	})
	defer func() {
		disarmed := stopDrain()
		cancelHandlers()
		s.cancelStream(nil)
		s.workers.Wait()
		if !disarmed {
			<-drainDone
		}
	}()

	err := s.stream.Send(&brokerpb.ConsumeRequest{
		Payload: &brokerpb.ConsumeRequest_Start{
			Start: &brokerpb.ConsumeStart{Topic: topic, Group: group},
		},
	})
	s.sendMu.Unlock()
	if err != nil && !errors.Is(err, io.EOF) {
		return s.streamError(err)
	}
	s.open.Store(true)
	defer s.open.Store(false)

	for {
		resp, err := s.stream.Recv()
		if err != nil {
			return s.streamError(err)
		}
		if err := s.dispatch(topic, resp.GetDelivery()); err != nil {
			return err
		}
	}
}

func (s *consumeSession) drain() {
	var (
		mu    sync.Mutex
		timer *time.Timer
	)
	armCloseTimeout := func() {
		mu.Lock()
		defer mu.Unlock()
		if timer == nil && s.ctx.Err() == nil {
			timer = time.AfterFunc(closeTimeout, func() { s.cancelStream(errDrainTimeout) })
		}
	}
	// Bound ack flush and stream teardown once handler cancellation takes effect.
	stopTimer := context.AfterFunc(s.handlerCtx, armCloseTimeout)
	defer func() {
		stopTimer()
		mu.Lock()
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
	}()

	s.stateMu.Lock()
	s.stopping = true
	s.stateMu.Unlock()
	s.workers.Wait()

	s.sendMu.Lock()
	s.halfClosed.Store(true)
	_ = s.stream.CloseSend()
	s.sendMu.Unlock()

	armCloseTimeout()
	<-s.ctx.Done()
}

func (s *consumeSession) streamError(err error) error {
	canceled := errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled
	if canceled && errors.Is(context.Cause(s.ctx), errDrainTimeout) {
		return errors.Join(s.handlerCtx.Err(), errDrainTimeout)
	}
	if canceled && s.ctx.Err() != nil {
		return context.Cause(s.ctx)
	}
	if s.halfClosed.Load() && (errors.Is(err, io.EOF) || canceled) {
		return nil
	}
	if errors.Is(err, io.EOF) {
		return errors.New("plugin ended the consume stream before the host finished")
	}
	return err
}

func (s *consumeSession) dispatch(topic string, d *brokerpb.Delivery) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.stopping || s.admissionCtx.Err() != nil || s.handlerCtx.Err() != nil {
		return nil
	}
	if d == nil || d.GetTopic() != topic || d.GetPartition() < 0 {
		return errors.New("invalid plugin delivery")
	}

	partition, id := d.GetPartition(), d.GetDeliveryId()
	if _, exists := s.active[partition]; exists {
		return fmt.Errorf("plugin delivered another message for partition %d before acknowledgement", partition)
	}
	if _, exists := s.pendingIDs[id]; exists {
		return fmt.Errorf("plugin reused pending delivery ID %d", id)
	}
	if len(s.active) >= brokerplugin.MaxInFlightDeliveries {
		return fmt.Errorf("plugin exceeded %d outstanding deliveries", brokerplugin.MaxInFlightDeliveries)
	}

	s.active[partition] = id
	s.pendingIDs[id] = struct{}{}
	s.workers.Add(1)
	go s.handleDelivery(d)
	return nil
}

func (s *consumeSession) handleDelivery(d *brokerpb.Delivery) {
	defer s.workers.Done()
	if err := broker.HandleWithRetry(s.handlerCtx, s.admissionCtx, s.handler, decodeDelivery(d)); err != nil {
		// Leave failed offsets pending until EOF so a nack cannot interrupt other partitions' successful acks.
		return
	}

	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.ctx.Err() != nil {
		return
	}

	// Release the partition as the ACK enters the transport. The peer can receive it before Send returns.
	s.stateMu.Lock()
	delete(s.active, d.GetPartition())
	delete(s.pendingIDs, d.GetDeliveryId())
	s.stateMu.Unlock()

	ack := &brokerpb.ConsumeAck{DeliveryId: d.GetDeliveryId(), Ack: true}
	if err := s.stream.Send(&brokerpb.ConsumeRequest{Payload: &brokerpb.ConsumeRequest_Ack{Ack: ack}}); err != nil && !errors.Is(err, io.EOF) {
		s.cancelStream(fmt.Errorf("send plugin acknowledgement: %w", err))
	}
}

func decodeDelivery(d *brokerpb.Delivery) broker.Message {
	return broker.Message{
		Topic: d.GetTopic(), Key: d.GetKey(), Value: d.GetValue(),
		Headers: d.GetHeaders(), Partition: d.GetPartition(), Offset: d.GetOffset(),
	}
}
