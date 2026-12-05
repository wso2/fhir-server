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

type consumerKey struct {
	topic, group string
}

type pluginBroker struct {
	grpc    brokerpb.BrokerClient
	process *pluginProcess

	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	active    int
	idle      chan struct{}
	sessions  map[consumerKey][]*consumeSession
	closeOnce sync.Once
	closeErr  error
}

var (
	_ broker.Broker         = (*pluginBroker)(nil)
	_ broker.HealthReporter = (*pluginBroker)(nil)
)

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

func (b *pluginBroker) Close() error {
	b.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()

		b.mu.Lock()
		b.cancel()
		idle := make(chan struct{})
		b.idle = idle
		if b.active == 0 {
			close(idle)
		}
		b.mu.Unlock()

		b.closeErr = b.process.stop(ctx, func() error {
			select {
			case <-idle:
			case <-ctx.Done():
				return ctx.Err()
			}
			if _, err := b.grpc.Close(ctx, &brokerpb.CloseRequest{}); err != nil {
				return fmt.Errorf("close plugin broker: %w", err)
			}
			return nil
		})
	})
	return b.closeErr
}
