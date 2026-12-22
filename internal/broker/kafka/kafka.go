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

package kafka

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/config"
)

const (
	publishTimeout      = 10 * time.Second
	defaultPingInterval = 10 * time.Second
	defaultPingTimeout  = 5 * time.Second
	defaultHealthGrace  = 30 * time.Second
)

type consumerKey struct {
	topic, group string
}

type Broker struct {
	opts     []kgo.Opt
	producer *kgo.Client
	ctx      context.Context
	cancel   context.CancelFunc

	pingInterval time.Duration
	pingTimeout  time.Duration
	healthGrace  time.Duration
	now          func() time.Time

	mu              sync.Mutex
	consumers       sync.WaitGroup
	activeConsumers map[consumerKey][]*groupConsumer
	closeOnce       sync.Once
}

var (
	_ broker.Broker         = (*Broker)(nil)
	_ broker.HealthReporter = (*Broker)(nil)
)

func New(cfg config.KafkaConfig) (*Broker, error) {
	opts, err := clientOptions(cfg)
	if err != nil {
		return nil, err
	}
	producerOpts := append([]kgo.Opt{}, opts...)
	producer, err := kgo.NewClient(append(producerOpts,
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProducerLinger(0), // Publish waits for each ack, so lingering for a batch only adds latency.
		kgo.RecordDeliveryTimeout(publishTimeout),
	)...)
	if err != nil {
		return nil, fmt.Errorf("configure Kafka producer: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &Broker{
		opts:            opts,
		producer:        producer,
		ctx:             ctx,
		cancel:          cancel,
		pingInterval:    defaultPingInterval,
		pingTimeout:     defaultPingTimeout,
		healthGrace:     defaultHealthGrace,
		now:             time.Now,
		activeConsumers: make(map[consumerKey][]*groupConsumer),
	}, nil
}

func (b *Broker) Publish(ctx context.Context, topic, key string, value []byte, headers map[string]string) error {
	record := &kgo.Record{Topic: topic, Key: []byte(key), Value: bytes.Clone(value)}
	for name, header := range headers {
		record.Headers = append(record.Headers, kgo.RecordHeader{Key: name, Value: []byte(header)})
	}
	// An idempotent in-flight produce can complete after the caller's deadline.
	ack := make(chan error, 1)
	b.producer.Produce(ctx, record, func(_ *kgo.Record, err error) { ack <- err })
	var err error
	select {
	case err = <-ack:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("publish Kafka record to %q: %w", topic, err)
	}
	return nil
}

func (b *Broker) Close() error {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.cancel()
		b.mu.Unlock()

		b.consumers.Wait()
		b.producer.Close()
	})
	return nil
}
