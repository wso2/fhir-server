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
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/wso2/fhir-server/internal/broker"
)

const (
	pollBatchSize  = 256
	initialBackoff = 250 * time.Millisecond
	maxBackoff     = 5 * time.Second
	revokeTimeout  = 5 * time.Second
)

type partitionConsumer struct {
	cancel context.CancelFunc
	done   chan struct{}
	work   chan []*kgo.Record
}

type groupConsumer struct {
	ctx        context.Context
	handler    broker.Handler
	partitions map[int32]*partitionConsumer
}

func (b *Broker) Consume(ctx context.Context, topic, group string, h broker.Handler) error {
	if topic == "" || group == "" || h == nil {
		return fmt.Errorf("consume Kafka: topic, group and handler are required")
	}

	b.mu.Lock()
	if err := b.ctx.Err(); err != nil {
		b.mu.Unlock()
		return fmt.Errorf("consume Kafka after broker close: %w", err)
	}
	b.consumers.Add(1)
	b.mu.Unlock()
	defer b.consumers.Done()

	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(b.ctx, cancel)
	defer stop()
	defer cancel()

	c := groupConsumer{ctx: ctx, handler: h, partitions: make(map[int32]*partitionConsumer)}
	opts := append([]kgo.Opt{}, b.opts...)
	cl, err := kgo.NewClient(append(opts,
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.AutoCommitMarks(),
		kgo.BlockRebalanceOnPoll(),
		kgo.OnPartitionsAssigned(c.assigned),
		kgo.OnPartitionsRevoked(c.revoked),
		kgo.OnPartitionsLost(c.lost),
	)...)
	if err != nil {
		return fmt.Errorf("configure Kafka consumer for group %q: %w", group, err)
	}
	defer func() {
		cancel()
		cl.CloseAllowingRebalance()
	}()

	for ctx.Err() == nil {
		fetches := cl.PollRecords(ctx, pollBatchSize)
		err := c.dispatch(cl, fetches)
		cl.AllowRebalance()
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			return fmt.Errorf("consume Kafka topic %q in group %q: %w", topic, group, err)
		}
	}
	return ctx.Err()
}

func (c *groupConsumer) dispatch(cl *kgo.Client, fetches kgo.Fetches) error {
	for _, failure := range fetches.Errors() {
		var session *kgo.ErrGroupSession
		if errors.As(failure.Err, &session) && kerr.IsRetriable(session.Err) {
			slog.Warn("retrying Kafka group session", "err", session)
			continue
		}
		if kerr.IsRetriable(failure.Err) {
			continue
		}
		return fmt.Errorf("fetch partition %d: %w", failure.Partition, failure.Err)
	}

	// Pausing each dispatched partition bounds its queue while other partitions continue polling.
	fetches.EachPartition(func(p kgo.FetchTopicPartition) {
		if len(p.Records) == 0 {
			return
		}
		cl.PauseFetchPartitions(map[string][]int32{p.Topic: {p.Partition}})
		c.partitions[p.Partition].work <- p.Records
	})
	return nil
}

func (c *groupConsumer) assigned(_ context.Context, cl *kgo.Client, assigned map[string][]int32) {
	for topic, partitions := range assigned {
		for _, partition := range partitions {
			ctx, cancel := context.WithCancel(c.ctx)
			w := &partitionConsumer{cancel: cancel, done: make(chan struct{}), work: make(chan []*kgo.Record, 1)}
			c.partitions[partition] = w
			go w.run(ctx, cl, topic, partition, c.handler)
		}
	}
}

func (c *groupConsumer) revoked(ctx context.Context, cl *kgo.Client, revoked map[string][]int32) {
	c.stop(cl, revoked)
	ctx, cancel := context.WithTimeout(ctx, revokeTimeout)
	defer cancel()
	if err := cl.CommitMarkedOffsets(ctx); err != nil {
		slog.Error("commit Kafka offsets on partition revoke", "err", err)
	}
}

func (c *groupConsumer) lost(_ context.Context, cl *kgo.Client, lost map[string][]int32) {
	c.stop(cl, lost)
}

func (c *groupConsumer) stop(cl *kgo.Client, assignments map[string][]int32) {
	var stopped []*partitionConsumer
	for _, partitions := range assignments {
		for _, partition := range partitions {
			if p := c.partitions[partition]; p != nil {
				p.cancel()
				delete(c.partitions, partition)
				stopped = append(stopped, p)
			}
		}
	}
	for _, p := range stopped {
		<-p.done
	}
	cl.ResumeFetchPartitions(assignments)
}

func (w *partitionConsumer) run(ctx context.Context, cl *kgo.Client, topic string, partition int32, handler broker.Handler) {
	defer close(w.done)
	for {
		select {
		case <-ctx.Done():
			return
		case records := <-w.work:
			for _, record := range records {
				if !handleRecord(ctx, handler, record) {
					return
				}
				cl.MarkCommitRecords(record)
			}
			cl.ResumeFetchPartitions(map[string][]int32{topic: {partition}})
		}
	}
}

func handleRecord(ctx context.Context, h broker.Handler, record *kgo.Record) bool {
	msg := broker.Message{
		Topic: record.Topic, Key: string(record.Key), Value: record.Value,
		Partition: record.Partition, Offset: record.Offset,
	}
	if len(record.Headers) > 0 {
		msg.Headers = make(map[string]string, len(record.Headers))
		for _, header := range record.Headers {
			msg.Headers[header.Key] = string(header.Value)
		}
	}
	for delay := initialBackoff; ctx.Err() == nil; delay = min(delay*2, maxBackoff) {
		err := h(ctx, msg)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		slog.WarnContext(ctx, "retrying Kafka record", "topic", msg.Topic, "partition", msg.Partition, "offset", msg.Offset, "err", err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return false
}
