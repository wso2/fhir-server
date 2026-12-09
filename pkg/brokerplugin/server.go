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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wso2/fhir-server/pkg/brokerplugin/brokerpb"
)

type grpcPlugin struct {
	goplugin.NetRPCUnsupportedPlugin
	Impl Broker
}

func (p *grpcPlugin) GRPCServer(_ *goplugin.GRPCBroker, s *grpc.Server) error {
	brokerpb.RegisterBrokerServer(s, &grpcServer{impl: p.Impl})
	return nil
}

func (p *grpcPlugin) GRPCClient(_ context.Context, _ *goplugin.GRPCBroker, _ *grpc.ClientConn) (any, error) {
	return nil, errors.New("brokerplugin: server-side plugin cannot act as gRPC client")
}

type grpcServer struct {
	brokerpb.UnimplementedBrokerServer
	impl Broker
}

func (s *grpcServer) Configure(ctx context.Context, req *brokerpb.ConfigureRequest) (*brokerpb.ConfigureResponse, error) {
	cfg := make(map[string]any)
	if len(req.GetConfigJson()) > 0 {
		dec := json.NewDecoder(bytes.NewReader(req.GetConfigJson()))
		dec.UseNumber()
		if err := dec.Decode(&cfg); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "decode plugin config JSON: %v", err)
		}
		if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
			return nil, status.Error(codes.InvalidArgument, "plugin config must contain one JSON object")
		}
		if cfg == nil {
			cfg = make(map[string]any)
		}
	}

	if configurable, ok := s.impl.(Configurable); ok {
		if err := configurable.Configure(ctx, cfg); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "configure broker plugin: %v", err)
		}
	}
	return &brokerpb.ConfigureResponse{}, nil
}

func (s *grpcServer) Publish(ctx context.Context, req *brokerpb.PublishRequest) (*brokerpb.PublishResponse, error) {
	if err := s.impl.Publish(ctx, req.GetTopic(), req.GetKey(), req.GetValue(), req.GetHeaders()); err != nil {
		return nil, status.Errorf(codes.Internal, "publish: %v", err)
	}
	return &brokerpb.PublishResponse{}, nil
}

func (s *grpcServer) Consume(stream brokerpb.Broker_ConsumeServer) error {
	first, err := stream.Recv()
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "receive consume start: %v", err)
	}
	start := first.GetStart()
	if start == nil || start.GetTopic() == "" || start.GetGroup() == "" {
		return status.Error(codes.InvalidArgument, "consume stream must begin with start topic and group")
	}

	consumeCtx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	var (
		nextID  atomic.Uint64
		sendMu  sync.Mutex
		ackMu   sync.Mutex
		pending = make(map[uint64]chan *brokerpb.ConsumeAck)
		slots   = make(chan struct{}, MaxInFlightDeliveries)
	)

	go func() {
		for {
			in, recvErr := stream.Recv()
			if recvErr != nil {
				cancel()
				ackMu.Lock()
				for id, ch := range pending {
					close(ch)
					delete(pending, id)
				}
				ackMu.Unlock()
				return
			}
			ack := in.GetAck()
			if ack == nil {
				continue
			}
			ackMu.Lock()
			ch, ok := pending[ack.GetDeliveryId()]
			if ok {
				delete(pending, ack.GetDeliveryId())
			}
			ackMu.Unlock()
			if ok {
				ch <- ack
				close(ch)
			}
		}
	}()

	handler := func(msgCtx context.Context, m Message) error {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-msgCtx.Done():
			return msgCtx.Err()
		case <-consumeCtx.Done():
			return consumeCtx.Err()
		}
		id := nextID.Add(1)
		ch := make(chan *brokerpb.ConsumeAck, 1)

		ackMu.Lock()
		if consumeCtx.Err() != nil {
			ackMu.Unlock()
			return consumeCtx.Err()
		}
		pending[id] = ch
		ackMu.Unlock()

		removePending := func() {
			ackMu.Lock()
			delete(pending, id)
			ackMu.Unlock()
		}

		sendMu.Lock()
		if err := consumeCtx.Err(); err != nil {
			sendMu.Unlock()
			removePending()
			return err
		}
		if err := msgCtx.Err(); err != nil {
			sendMu.Unlock()
			removePending()
			return err
		}
		sendErr := stream.Send(&brokerpb.ConsumeResponse{Delivery: encodeDelivery(id, m)})
		sendMu.Unlock()
		if sendErr != nil {
			removePending()
			return fmt.Errorf("send delivery to host: %w", sendErr)
		}

		// Once sent, the host owns the delivery; keep the slot and caller blocked until ack or stream end.
		select {
		case ack, ok := <-ch:
			return ackResult(ack, ok, consumeCtx)
		case <-consumeCtx.Done():
			select {
			case ack, ok := <-ch:
				return ackResult(ack, ok, consumeCtx)
			default:
			}
			removePending()
			return consumeCtx.Err()
		}
	}

	if err := s.impl.Consume(consumeCtx, start.GetTopic(), start.GetGroup(), handler); err != nil {
		if consumeCtx.Err() != nil && errors.Is(err, consumeCtx.Err()) {
			return status.Error(codes.Canceled, err.Error())
		}
		return status.Error(codes.Internal, err.Error())
	}
	return nil
}

func ackResult(ack *brokerpb.ConsumeAck, ok bool, consumeCtx context.Context) error {
	if !ok || ack == nil {
		if err := consumeCtx.Err(); err != nil {
			return err
		}
		return errors.New("consume stream closed before host acknowledgement")
	}
	if !ack.GetAck() {
		if ack.GetError() != "" {
			return errors.New(ack.GetError())
		}
		return errors.New("message rejected by host handler")
	}
	return nil
}

func (s *grpcServer) Close(_ context.Context, _ *brokerpb.CloseRequest) (*brokerpb.CloseResponse, error) {
	if err := s.impl.Close(); err != nil {
		return nil, status.Errorf(codes.Internal, "close broker: %v", err)
	}
	return &brokerpb.CloseResponse{}, nil
}

func encodeDelivery(id uint64, m Message) *brokerpb.Delivery {
	return &brokerpb.Delivery{
		DeliveryId: id, Topic: m.Topic, Key: m.Key, Value: m.Value,
		Headers: m.Headers, Partition: m.Partition, Offset: m.Offset,
	}
}
