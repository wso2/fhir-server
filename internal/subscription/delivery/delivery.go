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

// Package delivery runs the rest-hook delivery stage of the subscription
// pipeline: it consumes DeliveryJob messages, re-reads the Subscription, POSTs
// the notification to its channel endpoint, retries transient failures with
// backoff, and appends unrecoverable failures to the audit file before acking.
package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/fhirxml"
	"github.com/wso2/fhir-server/internal/subscription"
)

// Options configure delivery. Values map one-to-one onto the subscriptions
// config block; the integrator resolves env > YAML > defaults.
type Options struct {
	Timeout             time.Duration
	MaxRetries          int
	InitialDelay        time.Duration
	MaxDelay            time.Duration
	Multiplier          float64
	Jitter              float64
	AuditPath           string
	AuditMaxSizeMB      int
	AuditMaxBackups     int
	DeleteNotifications bool
}

// SubscriptionLookup fetches one Subscription in its tenant, as the stored
// resource body. found is false when the Subscription does not exist.
type SubscriptionLookup interface {
	Get(ctx context.Context, tenant, id string) (sub map[string]any, found bool, err error)
}

// Deliverer is a broker.Handler for the delivery topic.
type Deliverer struct {
	opts   Options
	lookup SubscriptionLookup
	client *http.Client
	log    *slog.Logger
	audit  auditSink

	now      func() time.Time
	sleep    func(ctx context.Context, d time.Duration) error
	randFrac func() float64
}

// New builds a Deliverer. client may be nil to use http.DefaultClient.
func New(opts Options, lookup SubscriptionLookup, client *http.Client, log *slog.Logger) *Deliverer {
	if client == nil {
		client = http.DefaultClient
	}
	if log == nil {
		log = slog.Default()
	}
	d := &Deliverer{
		opts:     opts,
		lookup:   lookup,
		client:   client,
		log:      log,
		now:      time.Now,
		sleep:    sleepContext,
		randFrac: rand.Float64,
	}
	if opts.AuditPath != "" {
		d.audit = newRotatingFile(opts.AuditPath, opts.AuditMaxSizeMB, opts.AuditMaxBackups)
	}
	return d
}

// Close releases the audit file, if any.
func (d *Deliverer) Close() error {
	if d.audit == nil {
		return nil
	}
	return d.audit.Close()
}

// Handle processes one DeliveryJob. It returns nil to acknowledge the message.
func (d *Deliverer) Handle(ctx context.Context, m broker.Message) error {
	var job subscription.DeliveryJob
	if err := json.Unmarshal(m.Value, &job); err != nil {
		d.log.Error("delivery: decode job", "err", err)
		return fmt.Errorf("delivery: decode job: %w", err)
	}
	return d.handle(ctx, &job)
}

func (d *Deliverer) handle(ctx context.Context, job *subscription.DeliveryJob) error {
	start := d.now()

	sub, found, err := d.lookup.Get(ctx, job.Tenant, job.SubscriptionID)
	if err != nil {
		return err
	}
	if !found {
		return d.discard(job, "missing")
	}
	if status, _ := sub["status"].(string); status != "active" {
		return d.discard(job, "not-active")
	}
	if end, _ := sub["end"].(string); end != "" && pastEnd(end, d.now()) {
		return d.discard(job, "expired")
	}

	channel, _ := sub["channel"].(map[string]any)
	if channelType(channel) != "rest-hook" {
		return d.discard(job, "unsupported-channel")
	}
	endpoint, _ := channel["endpoint"].(string)
	if endpoint == "" {
		return d.discard(job, "no-endpoint")
	}

	body, contentType := d.payload(channel, job)

	maxAttempts := d.opts.MaxRetries + 1
	var lastStatus int
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attemptCtx, cancel := attemptTimeout(ctx, d.opts.Timeout)
		req, err := d.request(attemptCtx, job, endpoint, body, contentType, channel)
		if err != nil {
			cancel()
			d.log.Error("delivery: build request", "tenant", job.Tenant, "subscription", job.SubscriptionID, "err", err)
			return d.writeAudit(job, endpoint, attempt, 0, err.Error())
		}
		status, retryAfter, err := d.send(req)
		cancel()
		lastStatus, lastErr = status, err
		d.logAttempt(job, attempt, status, err, start)

		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && status >= 200 && status < 300 {
			deliveredTotal.Inc()
			d.observeLatency(job)
			return nil
		}
		if err == nil && !retryable(status) {
			return d.writeAudit(job, endpoint, attempt, status, "")
		}
		if attempt < maxAttempts {
			retriedTotal.Inc()
			if err := d.sleep(ctx, d.backoff(attempt-1, retryAfter)); err != nil {
				return err
			}
		}
	}
	return d.writeAudit(job, endpoint, maxAttempts, lastStatus, errString(lastErr))
}

func (d *Deliverer) request(ctx context.Context, job *subscription.DeliveryJob, endpoint string, body []byte, contentType string, channel map[string]any) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for _, h := range headerList(channel) {
		req.Header.Add(h.name, h.value)
	}
	if job.Op == subscription.OpDelete {
		req.Header.Set("X-FHIR-Event", "delete")
	}
	return req, nil
}

// send performs one POST, returning the response status, the Retry-After value
// (for 429) and any network-level error.
func (d *Deliverer) send(req *http.Request) (int, time.Duration, error) {
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusTooManyRequests {
		return resp.StatusCode, d.retryAfter(resp), nil
	}
	return resp.StatusCode, 0, nil
}

// payload resolves the request body and content type from channel.payload.
// An absent payload sends an empty body; fhir+xml is converted via fhirxml,
// falling back to JSON with a warning when the conversion fails.
func (d *Deliverer) payload(channel map[string]any, job *subscription.DeliveryJob) ([]byte, string) {
	pt, _ := channel["payload"].(string)
	switch pt {
	case "":
		return nil, ""
	case "application/fhir+xml", "application/xml":
		var m map[string]any
		if err := json.Unmarshal(job.Resource, &m); err == nil {
			if b, err := fhirxml.ToXML(m); err == nil {
				return b, pt
			}
		}
		d.log.Warn("delivery: xml conversion failed, sending json", "tenant", job.Tenant, "subscription", job.SubscriptionID)
		return job.Resource, "application/fhir+json"
	default:
		return job.Resource, pt
	}
}

// backoff computes the sleep before retry n (0-based), honoring Retry-After
// for 429 responses. Delay is min(InitialDelay*Multiplier^n, MaxDelay) with
// +/- Jitter fraction.
func (d *Deliverer) backoff(n int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return d.jittered(retryAfter)
	}
	mult := d.opts.Multiplier
	if mult <= 0 {
		mult = 1
	}
	base := d.opts.InitialDelay
	for i := 0; i < n; i++ {
		base = time.Duration(float64(base) * mult)
	}
	if d.opts.MaxDelay > 0 && base > d.opts.MaxDelay {
		base = d.opts.MaxDelay
	}
	return d.jittered(base)
}

func (d *Deliverer) jittered(delay time.Duration) time.Duration {
	if d.opts.Jitter <= 0 {
		return delay
	}
	f := (d.randFrac()*2 - 1) * d.opts.Jitter
	return time.Duration(float64(delay) * (1 + f))
}

func (d *Deliverer) retryAfter(resp *http.Response) time.Duration {
	ra := resp.Header.Get("Retry-After")
	if ra == "" {
		return 0
	}
	var delay time.Duration
	if secs, err := strconv.Atoi(ra); err == nil {
		delay = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(ra); err == nil {
		delay = time.Until(t)
	}
	if delay <= 0 {
		return 0
	}
	if d.opts.MaxDelay > 0 && delay > d.opts.MaxDelay {
		delay = d.opts.MaxDelay
	}
	return delay
}

func (d *Deliverer) discard(job *subscription.DeliveryJob, reason string) error {
	discardedTotal.WithLabelValues(reason).Inc()
	d.log.Warn("delivery: discard", "tenant", job.Tenant, "subscription", job.SubscriptionID, "reason", reason)
	return nil
}

func (d *Deliverer) writeAudit(job *subscription.DeliveryJob, endpoint string, attempts, lastStatus int, lastErr string) error {
	auditedTotal.Inc()
	rec := auditRecord{
		Time:           d.now(),
		Tenant:         job.Tenant,
		SubscriptionID: job.SubscriptionID,
		ResourceType:   job.ResourceType,
		ID:             job.ID,
		VersionID:      job.VersionID,
		Op:             job.Op,
		Endpoint:       endpoint,
		Attempts:       attempts,
		LastStatus:     lastStatus,
		LastError:      lastErr,
		Job:            *job,
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("delivery: encode audit record: %w", err)
	}
	line = append(line, '\n')
	if d.audit == nil {
		d.log.Warn("delivery: no audit sink configured", "tenant", job.Tenant, "subscription", job.SubscriptionID)
		return nil
	}
	if err := d.audit.Append(line); err != nil {
		return fmt.Errorf("delivery: append audit record: %w", err)
	}
	return nil
}

func (d *Deliverer) logAttempt(job *subscription.DeliveryJob, attempt, status int, err error, start time.Time) {
	attrs := []any{
		"tenant", job.Tenant,
		"subscription", job.SubscriptionID,
		"resource", job.ResourceType + "/" + job.ID,
		"attempt", attempt,
		"status", status,
		"latency", d.now().Sub(start),
	}
	if err != nil {
		attrs = append(attrs, "err", err)
	}
	d.log.Info("delivery: attempt", attrs...)
}

func (d *Deliverer) observeLatency(job *subscription.DeliveryJob) {
	now := d.now()
	if !job.PublishedAt.IsZero() {
		e2ePublishedSeconds.Observe(now.Sub(job.PublishedAt).Seconds())
	}
	if !job.MatchedAt.IsZero() {
		e2eMatchedSeconds.Observe(now.Sub(job.MatchedAt).Seconds())
	}
}

type header struct {
	name  string
	value string
}

func channelType(channel map[string]any) string {
	t, _ := channel["type"].(string)
	return t
}

func headerList(channel map[string]any) []header {
	raw, _ := channel["header"].([]any)
	out := make([]header, 0, len(raw))
	for _, r := range raw {
		s, ok := r.(string)
		if !ok {
			continue
		}
		name, value, found := strings.Cut(s, ":")
		if !found {
			continue
		}
		out = append(out, header{strings.TrimSpace(name), strings.TrimSpace(value)})
	}
	return out
}

// pastEnd reports whether end (an FHIR instant) is before now.
func pastEnd(end string, now time.Time) bool {
	t, err := time.Parse(time.RFC3339Nano, end)
	if err != nil {
		return false
	}
	return now.After(t)
}

func retryable(status int) bool {
	return status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests ||
		status >= 500
}

func attemptTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
