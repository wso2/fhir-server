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

// Package worker runs the subscription pipeline in the server process: a
// matching consumer evaluates write events against cached per-tenant trees and
// publishes delivery jobs, and a delivery consumer rest-hooks the matched
// subscriptions. workers.matching and workers.delivery cap the number of
// concurrent handlers per pod; each broker partition stays sequential, so
// per-key ordering is preserved.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/config"
	"github.com/wso2/fhir-server/internal/index"
	"github.com/wso2/fhir-server/internal/searchparam"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription/delivery"
	"github.com/wso2/fhir-server/internal/subscription/treecache"
)

const (
	minConsumeBackoff     = 250 * time.Millisecond
	maxConsumeBackoff     = 30 * time.Second
	minHealthyUptime      = 5 * time.Second
	defaultListenerGrace  = 30 * time.Second
	healthMetricsInterval = time.Second
)

// Options wires the pipeline. Config is the resolved subscriptions block.
type Options struct {
	Config   config.SubscriptionsConfig
	Broker   broker.Broker
	Store    *store.Store
	Pool     *pgxpool.Pool
	Registry *searchparam.Registry
	Logger   *slog.Logger
	Client   *http.Client
}

// ListenerHealth describes the Postgres NOTIFY listener connectivity state.
type ListenerHealth struct {
	Healthy         bool
	Listening       bool
	DisconnectedFor time.Duration
}

// HealthStatus summarizes subscription worker loops and listener health.
type HealthStatus struct {
	Healthy  bool
	Loops    map[string]bool
	Listener ListenerHealth
}

// Runtime owns the running loops and the deliverer. Healthy reports whether
// every loop is running and the cache listener is connected (or within its
// disconnect grace period); Shutdown cancels and drains the loops before
// closing the deliverer.
type Runtime struct {
	cancel         context.CancelFunc
	hardCancel     context.CancelFunc
	loops          *loopGroup
	deliverer      *delivery.Deliverer
	listenerState  func() (bool, time.Duration)
	listenerGrace  time.Duration
	matchingTopic  string
	matchingGroup  string
	deliveryTopic  string
	deliveryGroup  string
	healthReporter broker.HealthReporter
	metricsDone    chan struct{}

	closeOnce sync.Once
	closeErr  error
	closeWait sync.Once
	closeMu   sync.Mutex
	closeDone chan struct{}
	closeFn   func() error // nil uses deliverer.Close; overridable in tests
}

// Start launches the cache listener and one consumer per stage. Shutdown must
// be called to bound the drain of in-flight handlers and release resources;
// canceling ctx stops admission but leaves that drain unbounded.
func Start(ctx context.Context, opts Options) (*Runtime, error) {
	if opts.Broker == nil || opts.Store == nil || opts.Pool == nil || opts.Registry == nil {
		return nil, errors.New("subscription workers require a broker, store, pool and registry")
	}
	cfg := opts.Config
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	cache := treecache.New(opts.Pool)
	matcher := NewMatcher(MatcherConfig{
		Publisher:           opts.Broker,
		Cache:               cache,
		Extractor:           index.New(opts.Registry),
		Fallback:            opts.Store.NewSubscriptionFallback,
		Topic:               cfg.Topics.Delivery,
		DeleteNotifications: cfg.DeleteNotifications,
		Logger:              log,
	})
	deliverer, err := delivery.New(delivererOptions(cfg), newStoreLookup(opts.Store, log), opts.Client, log)
	if err != nil {
		return nil, fmt.Errorf("build subscription deliverer: %w", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	hardCtx, hardCancel := context.WithCancel(context.Background())
	reporter, _ := opts.Broker.(broker.HealthReporter)
	r := &Runtime{
		cancel:         cancel,
		hardCancel:     hardCancel,
		loops:          newLoopGroup(log),
		deliverer:      deliverer,
		listenerState:  cache.Listening,
		listenerGrace:  defaultListenerGrace,
		matchingTopic:  cfg.Topics.Matching,
		matchingGroup:  cfg.ConsumerGroups.Matching,
		deliveryTopic:  cfg.Topics.Delivery,
		deliveryGroup:  cfg.ConsumerGroups.Delivery,
		healthReporter: reporter,
		metricsDone:    make(chan struct{}),
	}
	matching := newLimiter(cfg.Workers.Matching)
	deliveryLim := newLimiter(cfg.Workers.Delivery)

	r.loops.start(runCtx, "cache", cache.Run)
	r.loops.setHealthy("matching", false)
	r.loops.start(runCtx, "matching", func(ctx context.Context) error {
		return runConsumeLoop(ctx, r.loops, log, "matching", minConsumeBackoff, maxConsumeBackoff, minHealthyUptime, reporter != nil, func(ctx context.Context) error {
			return opts.Broker.Consume(broker.WithDrainContext(ctx, hardCtx), cfg.Topics.Matching, cfg.ConsumerGroups.Matching, matching.wrap(matcher.Handle))
		})
	})
	r.loops.setHealthy("delivery", false)
	r.loops.start(runCtx, "delivery", func(ctx context.Context) error {
		return runConsumeLoop(ctx, r.loops, log, "delivery", minConsumeBackoff, maxConsumeBackoff, minHealthyUptime, reporter != nil, func(ctx context.Context) error {
			return opts.Broker.Consume(broker.WithDrainContext(ctx, hardCtx), cfg.Topics.Delivery, cfg.ConsumerGroups.Delivery, deliveryLim.wrap(deliverer.Handle))
		})
	})
	r.Health()
	go r.runHealthMetrics(runCtx, healthMetricsInterval)
	log.Info("subscription workers started",
		"broker", cfg.Broker.Type, "matchingWorkers", cfg.Workers.Matching,
		"deliveryWorkers", cfg.Workers.Delivery, "deleteNotifications", cfg.DeleteNotifications)
	return r, nil
}

func delivererOptions(cfg config.SubscriptionsConfig) delivery.Options {
	return delivery.Options{
		Timeout:              cfg.Delivery.Timeout,
		MaxRetries:           cfg.Delivery.Retry.MaxRetries,
		InitialDelay:         cfg.Delivery.Retry.InitialDelay,
		MaxDelay:             cfg.Delivery.Retry.MaxDelay,
		Multiplier:           cfg.Delivery.Retry.Multiplier,
		Jitter:               cfg.Delivery.Retry.Jitter,
		AllowedEndpoints:     cfg.Delivery.AllowedEndpoints,
		AllowPrivateNetworks: cfg.Delivery.AllowPrivateNetworks,
		Proxy:                cfg.Delivery.Proxy,
		AuditPath:            cfg.Audit.Path,
		AuditMaxSizeMB:       cfg.Audit.MaxSizeMB,
		AuditMaxBackups:      cfg.Audit.MaxBackups,
		DeleteNotifications:  cfg.DeleteNotifications,
	}
}

func consumeLoop(
	ctx context.Context,
	loops *loopGroup,
	log *slog.Logger,
	name string,
	minBackoff, maxBackoff, healthyAfter time.Duration,
	consume func(context.Context) error,
) error {
	return runConsumeLoop(ctx, loops, log, name, minBackoff, maxBackoff, healthyAfter, false, consume)
}

func runConsumeLoop(
	ctx context.Context,
	loops *loopGroup,
	log *slog.Logger,
	name string,
	minBackoff, maxBackoff, healthyAfter time.Duration,
	useReporter bool,
	consume func(context.Context) error,
) error {
	loops.setHealthy(name, false)
	backoff := minBackoff
	for ctx.Err() == nil {
		var mu sync.Mutex
		exited := false
		var healthyTimer *time.Timer
		if useReporter || healthyAfter <= 0 {
			loops.setHealthy(name, true)
		} else {
			healthyTimer = time.AfterFunc(healthyAfter, func() {
				mu.Lock()
				defer mu.Unlock()
				if !exited && ctx.Err() == nil {
					loops.setHealthy(name, true)
				}
			})
		}
		start := time.Now()
		err := consume(ctx)
		mu.Lock()
		exited = true
		if healthyTimer != nil {
			healthyTimer.Stop()
		}
		mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		loops.setHealthy(name, false)
		if err == nil {
			err = errors.New("consumer exited unexpectedly")
		}
		if time.Since(start) >= maxBackoff {
			backoff = minBackoff
		}
		log.Warn("subscription consumer disconnected, retrying", "loop", name, "err", err, "backoff", backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
	return ctx.Err()
}

func (r *Runtime) runHealthMetrics(ctx context.Context, interval time.Duration) {
	defer close(r.metricsDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.Health()
		}
	}
}

func (r *Runtime) loopHealthy(name, topic, group string) bool {
	if !r.loops.isHealthy(name) {
		return false
	}
	if r.healthReporter != nil && topic != "" && group != "" {
		return r.healthReporter.ConsumerHealthy(topic, group)
	}
	return true
}

// Health evaluates worker loop and listener health and updates the Prometheus
// worker-health gauge.
func (r *Runtime) Health() HealthStatus {
	matchingOK := r.loopHealthy("matching", r.matchingTopic, r.matchingGroup)
	deliveryOK := r.loopHealthy("delivery", r.deliveryTopic, r.deliveryGroup)
	cacheOK := r.loops.isHealthy("cache")
	listener := ListenerHealth{Healthy: true, Listening: true}
	if r.listenerState != nil {
		listening, disconnectedFor := r.listenerState()
		listener.Listening = listening
		listener.DisconnectedFor = disconnectedFor
		if !listening && disconnectedFor > r.listenerGrace {
			listener.Healthy = false
		}
	}
	if !cacheOK {
		listener.Healthy = false
	}

	setComponentHealthy("matching", matchingOK)
	setComponentHealthy("delivery", deliveryOK)
	setComponentHealthy("listener", listener.Healthy)

	return HealthStatus{
		Healthy: matchingOK && deliveryOK && cacheOK && listener.Healthy,
		Loops: map[string]bool{
			"cache":    cacheOK,
			"matching": matchingOK,
			"delivery": deliveryOK,
		},
		Listener: listener,
	}
}

// Healthy reports whether every loop is running and the cache listener has not
// stayed disconnected past its grace period.
func (r *Runtime) Healthy() bool {
	return r.Health().Healthy
}

func (r *Runtime) closeDeliverer() error {
	r.closeOnce.Do(func() {
		if r.closeFn != nil {
			r.closeErr = r.closeFn()
			return
		}
		if r.deliverer != nil {
			r.closeErr = r.deliverer.Close()
		}
	})
	return r.closeErr
}

// Shutdown stops consumer admission, waits for active handlers to drain until
// ctx is done, force-cancels any remaining handlers at the deadline, and closes
// the deliverer only after loops have stopped.
func (r *Runtime) Shutdown(ctx context.Context) error {
	r.cancel()
	if r.metricsDone != nil {
		<-r.metricsDone
	}
	if err := r.loops.wait(ctx); err != nil {
		if r.hardCancel != nil {
			r.hardCancel()
		}
		r.closeWait.Do(func() {
			done := make(chan struct{})
			r.closeMu.Lock()
			r.closeDone = done
			r.closeMu.Unlock()
			go func() {
				defer close(done)
				_ = r.loops.wait(context.Background())
				if cerr := r.closeDeliverer(); cerr != nil {
					log := slog.Default()
					if r.loops != nil && r.loops.log != nil {
						log = r.loops.log
					}
					log.Error("close subscription deliverer after shutdown timeout", "err", cerr)
				}
			}()
		})
		return err
	}
	if r.hardCancel != nil {
		r.hardCancel()
	}
	return r.closeDeliverer()
}

// WaitClosed waits for the deliverer close started by a timed-out Shutdown to
// finish or for ctx to expire.
func (r *Runtime) WaitClosed(ctx context.Context) error {
	r.closeMu.Lock()
	done := r.closeDone
	r.closeMu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
