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

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/config"
	"github.com/wso2/fhir-server/internal/index"
	"github.com/wso2/fhir-server/internal/searchparam"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription/delivery"
	"github.com/wso2/fhir-server/internal/subscription/treecache"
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

// Runtime owns the running loops and the deliverer. Healthy reports whether
// every loop is still running; Shutdown drains them after the caller cancels
// the Start context.
type Runtime struct {
	loops     *loopGroup
	matching  *limiter
	delivery  *limiter
	deliverer *delivery.Deliverer
}

// Start launches the cache listener and one consumer per stage. The loops run
// until ctx is canceled or a loop fails fatally (see Healthy).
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
	deliverer, err := delivery.New(delivery.Options{
		Timeout:              cfg.Delivery.Timeout,
		MaxRetries:           cfg.Delivery.Retry.MaxRetries,
		InitialDelay:         cfg.Delivery.Retry.InitialDelay,
		MaxDelay:             cfg.Delivery.Retry.MaxDelay,
		Multiplier:           cfg.Delivery.Retry.Multiplier,
		Jitter:               cfg.Delivery.Retry.Jitter,
		AllowedEndpoints:     cfg.Delivery.AllowedEndpoints,
		AllowPrivateNetworks: cfg.Delivery.AllowPrivateNetworks,
		AuditPath:            cfg.Audit.Path,
		AuditMaxSizeMB:       cfg.Audit.MaxSizeMB,
		AuditMaxBackups:      cfg.Audit.MaxBackups,
		DeleteNotifications:  cfg.DeleteNotifications,
	}, NewStoreLookup(opts.Store), opts.Client, log)
	if err != nil {
		return nil, fmt.Errorf("build subscription deliverer: %w", err)
	}

	r := &Runtime{
		loops:     newLoopGroup(log),
		matching:  newLimiter(cfg.Workers.Matching),
		delivery:  newLimiter(cfg.Workers.Delivery),
		deliverer: deliverer,
	}
	r.loops.start(ctx, "cache", cache.Run)
	r.loops.start(ctx, "matching", func(ctx context.Context) error {
		return opts.Broker.Consume(ctx, cfg.Topics.Matching, cfg.ConsumerGroups.Matching, r.matching.wrap(matcher.Handle))
	})
	r.loops.start(ctx, "delivery", func(ctx context.Context) error {
		return opts.Broker.Consume(ctx, cfg.Topics.Delivery, cfg.ConsumerGroups.Delivery, r.delivery.wrap(deliverer.Handle))
	})
	log.Info("subscription workers started",
		"broker", cfg.Broker.Type, "matchingWorkers", cfg.Workers.Matching,
		"deliveryWorkers", cfg.Workers.Delivery, "deleteNotifications", cfg.DeleteNotifications)
	return r, nil
}

// Healthy reports false once the cache listener or a consumer loop has failed.
func (r *Runtime) Healthy() bool { return r.loops.healthy() }

// Shutdown waits for in-flight handlers and consumer loops until ctx is done,
// then closes the deliverer. Cancel the Start context first; the broker is
// closed by its owner afterwards. Unacked events redeliver (at-least-once).
func (r *Runtime) Shutdown(ctx context.Context) error {
	var first error
	record := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	record(r.matching.wait(ctx))
	record(r.delivery.wait(ctx))
	record(r.loops.wait(ctx))
	record(r.deliverer.Close())
	return first
}
