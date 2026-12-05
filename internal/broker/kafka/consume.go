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
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/wso2/fhir-server/internal/broker"
)

const (
	pollBatchSize = 256
	revokeTimeout = 5 * time.Second
)

var stuckPartitions = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "fhir_subscription_kafka_stuck_partitions",
	Help: "Number of Kafka consumer partitions waiting for a failed handler to succeed.",
})

type consumerHealth struct {
	mu               sync.Mutex
	joined           bool
	pingUnhealthyAt  time.Time
	groupUnhealthyAt time.Time
	grace            time.Duration
	now              func() time.Time
}

func (h *consumerHealth) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func (h *consumerHealth) onAssigned() {
	h.mu.Lock()
	h.joined = true
	h.pingUnhealthyAt = time.Time{}
	h.groupUnhealthyAt = time.Time{}
	h.mu.Unlock()
}

func (h *consumerHealth) onPingOK() {
	h.mu.Lock()
	h.pingUnhealthyAt = time.Time{}
	h.mu.Unlock()
}

func (h *consumerHealth) onPingError() {
	h.mu.Lock()
	if h.pingUnhealthyAt.IsZero() {
		h.pingUnhealthyAt = h.clock()
	}
	h.mu.Unlock()
}

func (h *consumerHealth) onGroupError() {
	h.mu.Lock()
	if h.groupUnhealthyAt.IsZero() {
		h.groupUnhealthyAt = h.clock()
	}
	h.mu.Unlock()
}

func (h *consumerHealth) healthy() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.joined {
		return false
	}
	grace := h.grace
	if grace <= 0 {
		grace = defaultHealthGrace
	}
	now := h.clock()
	if !h.pingUnhealthyAt.IsZero() && now.Sub(h.pingUnhealthyAt) > grace {
		return false
	}
	if !h.groupUnhealthyAt.IsZero() && now.Sub(h.groupUnhealthyAt) > grace {
		return false
	}
	return true
}

type consumerHooks struct {
	health *consumerHealth
}

func (h *consumerHooks) OnGroupManageError(error) {
	h.health.onGroupError()
}

type partitionConsumer struct {
	cancel context.CancelFunc
	done   chan struct{}
	work   chan []*kgo.Record
}

type groupConsumer struct {
	topic        string
	admissionCtx context.Context
	handlerCtx   context.Context
	handler      broker.Handler
	health       consumerHealth

	mu         sync.Mutex
	partitions map[int32]*partitionConsumer
	draining   bool
	active     int
	idle       chan struct{}
}

func (b *Broker) registerConsumer(topic, group string, c *groupConsumer) {
	k := consumerKey{topic: topic, group: group}
	b.mu.Lock()
	if b.activeConsumers == nil {
		b.activeConsumers = make(map[consumerKey][]*groupConsumer)
	}
	b.activeConsumers[k] = append(b.activeConsumers[k], c)
	b.mu.Unlock()
}

func (b *Broker) unregisterConsumer(topic, group string, c *groupConsumer) {
	k := consumerKey{topic: topic, group: group}
	b.mu.Lock()
	list := b.activeConsumers[k]
	for i, item := range list {
		if item == c {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(b.activeConsumers, k)
	} else {
		b.activeConsumers[k] = list
	}
	b.mu.Unlock()
}

// ConsumerHealthy reports whether the active Kafka consumers for topic/group have
// joined their group and have not observed sustained broker errors past grace.
func (b *Broker) ConsumerHealthy(topic, group string) bool {
	b.mu.Lock()
	if b.ctx.Err() != nil {
		b.mu.Unlock()
		return false
	}
	list := b.activeConsumers[consumerKey{topic: topic, group: group}]
	if len(list) == 0 {
		b.mu.Unlock()
		return false
	}
	consumers := append([]*groupConsumer(nil), list...)
	b.mu.Unlock()

	for _, c := range consumers {
		if c.admissionCtx.Err() != nil || !c.health.healthy() {
			return false
		}
	}
	return true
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

	admissionCtx, cancelAdmission := context.WithCancel(ctx)
	stopAdmission := context.AfterFunc(b.ctx, cancelAdmission)
	defer stopAdmission()
	defer cancelAdmission()

	handlerCtx, cancelHandlers := context.WithCancel(broker.HardCancelContext(ctx))
	stopHandlers := context.AfterFunc(b.ctx, cancelHandlers)
	defer stopHandlers()
	defer cancelHandlers()

	c := &groupConsumer{
		topic:        topic,
		admissionCtx: admissionCtx,
		handlerCtx:   handlerCtx,
		handler:      h,
		health:       consumerHealth{grace: b.healthGrace, now: b.now},
		partitions:   make(map[int32]*partitionConsumer),
	}
	opts := append([]kgo.Opt{}, b.opts...)
	cl, err := kgo.NewClient(append(opts,
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.AutoCommitMarks(),
		kgo.BlockRebalanceOnPoll(),
		kgo.WithHooks(&consumerHooks{health: &c.health}),
		kgo.OnPartitionsAssigned(c.assigned),
		kgo.OnPartitionsRevoked(c.revoked),
		kgo.OnPartitionsLost(c.lost),
	)...)
	if err != nil {
		return fmt.Errorf("configure Kafka consumer for group %q: %w", group, err)
	}
	b.registerConsumer(topic, group, c)
	defer b.unregisterConsumer(topic, group, c)
	defer func() {
		cancelHandlers()
		cl.CloseAllowingRebalance()
	}()

	pingInterval := b.pingInterval
	if pingInterval <= 0 {
		pingInterval = defaultPingInterval
	}
	pingTimeout := b.pingTimeout
	if pingTimeout <= 0 {
		pingTimeout = defaultPingTimeout
	}
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-admissionCtx.Done():
				return
			case <-ticker.C:
				pctx, pcancel := context.WithTimeout(admissionCtx, pingTimeout)
				err := cl.Ping(pctx)
				pcancel()
				if admissionCtx.Err() != nil {
					return
				}
				if err != nil {
					c.health.onPingError()
				} else {
					c.health.onPingOK()
				}
			}
		}
	}()
	defer func() {
		cancelAdmission()
		<-pingDone
	}()

	for admissionCtx.Err() == nil {
		fetches := cl.PollRecords(admissionCtx, pollBatchSize)
		if admissionCtx.Err() != nil {
			cl.AllowRebalance()
			break
		}
		err := c.dispatch(cl, fetches)
		cl.AllowRebalance()
		if admissionCtx.Err() != nil {
			break
		}
		if err != nil {
			return fmt.Errorf("consume Kafka topic %q in group %q: %w", topic, group, err)
		}
	}

	c.drain(cl)
	return admissionCtx.Err()
}

func (c *groupConsumer) dispatch(cl *kgo.Client, fetches kgo.Fetches) error {
	errs := fetches.Errors()
	for _, failure := range errs {
		if fatalFetchError(failure.Err) {
			return fmt.Errorf("fetch partition %d: %w", failure.Partition, failure.Err)
		}
		slog.WarnContext(c.admissionCtx, "Kafka fetch will retry", "topic", failure.Topic, "partition", failure.Partition, "err", failure.Err)
	}
	if len(errs) > 0 {
		c.health.onPingError()
	} else if fetches.NumRecords() > 0 {
		c.health.onPingOK()
	}

	// Pausing each dispatched partition bounds its queue while other partitions continue polling.
	fetches.EachPartition(func(p kgo.FetchTopicPartition) {
		if len(p.Records) == 0 || c.admissionCtx.Err() != nil {
			return
		}
		c.mu.Lock()
		pc := c.partitions[p.Partition]
		c.mu.Unlock()
		if pc == nil {
			return
		}
		cl.PauseFetchPartitions(map[string][]int32{p.Topic: {p.Partition}})
		select {
		case pc.work <- p.Records:
		case <-c.admissionCtx.Done():
		case <-c.handlerCtx.Done():
		}
	})
	return nil
}

func fatalFetchError(err error) bool {
	var session *kgo.ErrGroupSession
	if !errors.As(err, &session) && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return true
	}
	for _, fatal := range []error{
		kgo.ErrClientClosed,
		kerr.GroupAuthorizationFailed, kerr.TopicAuthorizationFailed, kerr.ClusterAuthorizationFailed,
		kerr.InvalidGroupID, kerr.UnsupportedSaslMechanism, kerr.IllegalSaslState, kerr.SaslAuthenticationFailed,
	} {
		if errors.Is(err, fatal) {
			return true
		}
	}
	return false
}

func (c *groupConsumer) assigned(_ context.Context, cl *kgo.Client, assigned map[string][]int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.draining || c.admissionCtx.Err() != nil {
		return
	}
	c.health.onAssigned()
	for topic, partitions := range assigned {
		for _, partition := range partitions {
			ctx, cancel := context.WithCancel(c.handlerCtx)
			w := &partitionConsumer{cancel: cancel, done: make(chan struct{}), work: make(chan []*kgo.Record, 1)}
			c.partitions[partition] = w
			c.active++
			go func(topic string, partition int32, w *partitionConsumer) {
				defer c.partitionDone()
				w.run(ctx, c.admissionCtx, cl, topic, partition, c.handler)
			}(topic, partition, w)
		}
	}
}

func (c *groupConsumer) partitionDone() {
	c.mu.Lock()
	c.active--
	if c.active == 0 && c.idle != nil {
		close(c.idle)
	}
	c.mu.Unlock()
}

func (c *groupConsumer) drain(cl *kgo.Client) {
	cl.PauseFetchTopics(c.topic)
	c.mu.Lock()
	c.draining = true
	idle := make(chan struct{})
	c.idle = idle
	if c.active == 0 {
		close(idle)
	}
	c.mu.Unlock()

	select {
	case <-idle:
		commitCtx, cancel := context.WithTimeout(c.handlerCtx, revokeTimeout)
		defer cancel()
		if err := cl.CommitMarkedOffsets(commitCtx); err != nil && c.handlerCtx.Err() == nil {
			slog.Error("commit Kafka offsets on shutdown drain", "err", err)
		}
	case <-c.handlerCtx.Done():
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
	c.mu.Lock()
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
	c.mu.Unlock()
	for _, p := range stopped {
		<-p.done
	}
	cl.ResumeFetchPartitions(assignments)
}

func (w *partitionConsumer) run(ctx, admissionCtx context.Context, cl *kgo.Client, topic string, partition int32, handler broker.Handler) {
	defer close(w.done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-admissionCtx.Done():
			return
		case records := <-w.work:
			for _, record := range records {
				if ctx.Err() != nil || admissionCtx.Err() != nil {
					return
				}
				if !handleRecord(ctx, admissionCtx, handler, record) {
					return
				}
				cl.MarkCommitRecords(record)
			}
			if admissionCtx.Err() == nil {
				cl.ResumeFetchPartitions(map[string][]int32{topic: {partition}})
			}
		}
	}
}

func handleRecord(ctx, admissionCtx context.Context, h broker.Handler, record *kgo.Record) bool {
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
	stuck := false
	defer func() {
		if stuck {
			stuckPartitions.Dec()
		}
	}()
	return broker.HandleWithRetry(ctx, admissionCtx, func(ctx context.Context, msg broker.Message) error {
		err := h(ctx, msg)
		if err != nil && ctx.Err() == nil && admissionCtx.Err() == nil && !stuck {
			stuckPartitions.Inc()
			stuck = true
		}
		return err
	}, msg) == nil
}
