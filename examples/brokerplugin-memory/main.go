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

// Command brokerplugin-memory is an example external broker plugin using
// pkg/brokerplugin. It stores keyed messages in partitioned in-memory logs and
// tracks committed consumer-group offsets per partition.
package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"

	"github.com/hashicorp/go-hclog"

	"github.com/wso2/fhir-server/pkg/brokerplugin"
)

const defaultPartitions = 4

type memoryBroker struct {
	mu         sync.Mutex
	partitions int
	topics     map[string]*topicLog
	offsets    map[groupKey][]int64
	active     map[groupKey]struct{}
	logger     hclog.Logger
	notify     chan struct{}
	closed     bool
}

type groupKey struct {
	topic string
	group string
}

type topicLog struct {
	partitions [][]brokerplugin.Message
}

func newMemoryBroker() *memoryBroker {
	return &memoryBroker{
		partitions: defaultPartitions,
		topics:     make(map[string]*topicLog),
		offsets:    make(map[groupKey][]int64),
		notify:     make(chan struct{}),
		active:     make(map[groupKey]struct{}),
		logger:     hclog.New(&hclog.LoggerOptions{JSONFormat: true}),
	}
}

// Configure applies optional settings from subscriptions.broker.plugin.config.
func (b *memoryBroker) Configure(_ context.Context, cfg map[string]any) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if raw, ok := cfg["partitions"]; ok {
		number, ok := raw.(json.Number)
		if !ok {
			return fmt.Errorf("partitions must be an integer, got %T", raw)
		}
		n, err := strconv.ParseInt(string(number), 10, 32)
		if err != nil || n <= 0 {
			return fmt.Errorf("partitions must be a positive 32-bit integer, got %s", number)
		}
		b.partitions = int(n)
	}

	b.logger.Info("memory broker plugin configured", "partitions", b.partitions)
	return nil
}

func (b *memoryBroker) Publish(_ context.Context, topic, key string, value []byte, headers map[string]string) error {
	if topic == "" {
		return errors.New("topic must not be empty")
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return errors.New("broker is closed")
	}

	tl := b.ensureTopicLocked(topic)
	part := int32(murmur2([]byte(key))&0x7fffffff) % int32(len(tl.partitions))
	offset := int64(len(tl.partitions[part]))

	valCopy := append([]byte(nil), value...)
	var hdrCopy map[string]string
	if headers != nil {
		hdrCopy = maps.Clone(headers)
	}

	tl.partitions[part] = append(tl.partitions[part], brokerplugin.Message{
		Topic:     topic,
		Key:       key,
		Value:     valCopy,
		Headers:   hdrCopy,
		Partition: part,
		Offset:    offset,
	})

	close(b.notify)
	b.notify = make(chan struct{})
	return nil
}

func (b *memoryBroker) Consume(ctx context.Context, topic, group string, h brokerplugin.Handler) error {
	if topic == "" || group == "" || h == nil {
		return errors.New("topic, group, and handler are required")
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errors.New("broker is closed")
	}
	b.ensureTopicLocked(topic)
	numParts := len(b.topics[topic].partitions)
	gk := groupKey{topic: topic, group: group}
	if _, ok := b.active[gk]; ok {
		b.mu.Unlock()
		return fmt.Errorf("consumer already active for topic %q group %q", topic, group)
	}
	b.active[gk] = struct{}{}
	if _, ok := b.offsets[gk]; !ok {
		b.offsets[gk] = make([]int64, numParts)
	}
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		delete(b.active, gk)
		b.mu.Unlock()
	}()

	pCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg     sync.WaitGroup
		errMu  sync.Mutex
		retErr error
	)
	setErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if retErr == nil {
			retErr = err
		}
		errMu.Unlock()
		cancel()
	}

	for p := range numParts {
		wg.Add(1)
		go func(partition int) {
			defer wg.Done()
			if err := b.consumePartition(pCtx, topic, group, partition, h); err != nil {
				setErr(err)
			}
		}(p)
	}

	wg.Wait()

	errMu.Lock()
	err := retErr
	errMu.Unlock()
	if err != nil {
		return err
	}
	return ctx.Err()
}

func (b *memoryBroker) consumePartition(ctx context.Context, topic, group string, partition int, h brokerplugin.Handler) error {
	gk := groupKey{topic: topic, group: group}

	for ctx.Err() == nil {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return errors.New("broker is closed")
		}
		tl := b.topics[topic]
		nextOff := b.offsets[gk][partition]
		recs := tl.partitions[partition]
		if nextOff < int64(len(recs)) {
			msg := recs[nextOff]
			b.mu.Unlock()

			if err := h(ctx, msg); err != nil {
				return fmt.Errorf("partition %d offset %d handler failed: %w", partition, nextOff, err)
			}

			b.mu.Lock()
			if b.offsets[gk][partition] == nextOff {
				b.offsets[gk][partition] = nextOff + 1
			}
			b.mu.Unlock()
			continue
		}
		waitCh := b.notify
		b.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil
		case <-waitCh:
		}
	}
	return ctx.Err()
}

func (b *memoryBroker) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		close(b.notify)
	}
	return nil
}

func (b *memoryBroker) ensureTopicLocked(topic string) *topicLog {
	tl, ok := b.topics[topic]
	if !ok {
		tl = &topicLog{
			partitions: make([][]brokerplugin.Message, b.partitions),
		}
		b.topics[topic] = tl
	}
	return tl
}

// murmur2 matches Apache Kafka's Utils.murmur2 partitioning hash.
func murmur2(data []byte) uint32 {
	const (
		seed = uint32(0x9747b28c)
		m    = uint32(0x5bd1e995)
		r    = 24
	)

	h := seed ^ uint32(len(data))
	i := 0
	for len(data)-i >= 4 {
		k := binary.LittleEndian.Uint32(data[i : i+4])
		k *= m
		k ^= k >> r
		k *= m
		h *= m
		h ^= k
		i += 4
	}

	switch len(data) - i {
	case 3:
		h ^= uint32(data[i+2]) << 16
		fallthrough
	case 2:
		h ^= uint32(data[i+1]) << 8
		fallthrough
	case 1:
		h ^= uint32(data[i])
		h *= m
	}

	h ^= h >> 13
	h *= m
	h ^= h >> 15
	return h
}

func main() {
	brokerplugin.Serve(newMemoryBroker())
}
