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
// pipeline, including retries, revocation checks, and terminal-failure audits.
package delivery

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/subscription"
	"golang.org/x/net/http/httpguts"
)

const maxResponseDrainBytes = 64 << 10

// Options configure delivery. Values map one-to-one onto the subscriptions
// config block; the integrator resolves env > YAML > defaults.
type Options struct {
	Timeout              time.Duration
	MaxRetries           int
	InitialDelay         time.Duration
	MaxDelay             time.Duration
	Multiplier           float64
	Jitter               float64
	AllowedEndpoints     []string
	AllowPrivateNetworks bool
	Proxy                string
	AuditPath            string
	AuditMaxSizeMB       int
	AuditMaxBackups      int
	DeleteNotifications  bool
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
	policy *endpointPolicy
	log    *slog.Logger
	audit  auditSink

	now      func() time.Time
	sleep    func(ctx context.Context, d time.Duration) error
	randFrac func() float64
}

// New builds a Deliverer and opens its audit sink. Callers must share one
// Deliverer per AuditPath because independent instances would race on rotation.
func New(opts Options, lookup SubscriptionLookup, client *http.Client, log *slog.Logger) (*Deliverer, error) {
	if lookup == nil {
		return nil, fmt.Errorf("delivery: subscription lookup must not be nil")
	}
	opts.MaxRetries = max(opts.MaxRetries, 0)
	opts.InitialDelay = max(opts.InitialDelay, 0)
	if math.IsNaN(opts.Jitter) {
		opts.Jitter = 0
	}
	opts.Jitter = min(max(opts.Jitter, 0), 1)
	if strings.TrimSpace(opts.AuditPath) == "" {
		return nil, fmt.Errorf("delivery: audit path must not be blank")
	}
	policy, err := newEndpointPolicy(opts.AllowedEndpoints, opts.AllowPrivateNetworks, opts.Proxy)
	if err != nil {
		return nil, err
	}
	client, err = secureHTTPClient(client, policy)
	if err != nil {
		return nil, err
	}
	if client.Timeout > 0 && (opts.Timeout <= 0 || client.Timeout < opts.Timeout) {
		opts.Timeout = client.Timeout
	}
	if log == nil {
		log = slog.Default()
	}
	audit, err := newRotatingFile(opts.AuditPath, opts.AuditMaxSizeMB, opts.AuditMaxBackups, log)
	if err != nil {
		return nil, fmt.Errorf("delivery: open audit sink: %w", err)
	}
	return &Deliverer{
		opts:     opts,
		lookup:   lookup,
		client:   client,
		policy:   policy,
		log:      log,
		audit:    audit,
		now:      time.Now,
		sleep:    sleepContext,
		randFrac: rand.Float64,
	}, nil
}

// Close releases the audit file.
func (d *Deliverer) Close() error {
	d.client.CloseIdleConnections()
	return d.audit.Close()
}

// Handle processes one DeliveryJob. It returns nil to acknowledge the message.
func (d *Deliverer) Handle(ctx context.Context, m broker.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var job subscription.DeliveryJob
	if err := json.Unmarshal(m.Value, &job); err != nil {
		d.log.Error("delivery: decode job", "topic", m.Topic, "partition", m.Partition, "offset", m.Offset, "err", err)
		return d.auditMalformedMessage(ctx, m, err)
	}
	return d.handle(ctx, &job)
}

func (d *Deliverer) auditMalformedMessage(ctx context.Context, m broker.Message, decodeErr error) error {
	rec := malformedAuditRecord{
		Time:           d.now(),
		Topic:          m.Topic,
		Partition:      m.Partition,
		Offset:         m.Offset,
		Error:          decodeErr.Error(),
		RawValueBase64: base64.StdEncoding.EncodeToString(m.Value),
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("delivery: encode malformed-message audit record: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.audit.Append(ctx, append(line, '\n')); err != nil {
		return fmt.Errorf("delivery: append malformed-message audit record: %w", err)
	}
	auditedTotal.Inc()
	return nil
}

func (d *Deliverer) handle(ctx context.Context, job *subscription.DeliveryJob) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.Op == subscription.OpDelete && !d.opts.DeleteNotifications {
		return d.discard(ctx, job, "deletes-disabled")
	}

	maxAttempts := d.opts.MaxRetries + 1
	var lastEndpoint string
	var lastStatus int
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		sub, found, err := d.lookup.Get(ctx, job.Tenant, job.SubscriptionID)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if reason := d.inactiveReason(sub, found, job, d.now()); reason != "" {
			return d.discard(ctx, job, reason)
		}
		channel, _ := sub["channel"].(map[string]any)
		if channelType(channel) != "rest-hook" {
			return d.discard(ctx, job, "unsupported-channel")
		}
		endpoint, _ := channel["endpoint"].(string)
		lastEndpoint = sanitizeURL(endpoint)
		if endpoint == "" {
			return d.discard(ctx, job, "no-endpoint")
		}

		attemptStart := d.now()
		attemptCtx, cancel := attemptTimeout(ctx, d.opts.Timeout)
		req, err := d.request(attemptCtx, job, channel)
		if err != nil {
			cancel()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			d.log.Error("delivery: build request", "tenant", job.Tenant, "subscription", job.SubscriptionID, "err", safeErrorString(err))
			return d.writeAudit(ctx, job, endpoint, attempt, 0, safeErrorString(err))
		}
		status, retryAfter, hasRetryAfter, err := d.send(req)
		cancel()
		lastStatus, lastErr = status, err
		d.logAttempt(job, attempt, status, err, attemptStart)

		if err == nil && status >= 200 && status < 300 {
			deliveredTotal.Inc()
			d.observeLatency(job)
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err == nil && !retryable(status) || err != nil && permanentFailure(err) {
			return d.writeAudit(ctx, job, endpoint, attempt, status, safeErrorString(err))
		}
		if attempt == maxAttempts {
			break
		}
		if err := d.sleep(ctx, d.backoff(attempt-1, retryAfter, hasRetryAfter)); err != nil {
			return err
		}
		retriedTotal.Inc()
	}
	return d.writeAudit(ctx, job, lastEndpoint, maxAttempts, lastStatus, safeErrorString(lastErr))
}

func (d *Deliverer) inactiveReason(sub map[string]any, found bool, job *subscription.DeliveryJob, now time.Time) string {
	if !found {
		return "missing"
	}
	if status, _ := sub["status"].(string); status != "active" {
		return "not-active"
	}
	end, _ := sub["end"].(string)
	if end == "" {
		return ""
	}
	expired, err := pastEnd(end, now)
	if err != nil {
		d.log.Warn("delivery: invalid subscription end", "tenant", job.Tenant, "subscription", job.SubscriptionID)
	}
	if expired {
		return "expired"
	}
	return ""
}

func (d *Deliverer) request(ctx context.Context, job *subscription.DeliveryJob, channel map[string]any) (*http.Request, error) {
	endpoint, _ := channel["endpoint"].(string)
	target, err := url.Parse(endpoint)
	if err != nil || target.Hostname() == "" || target.Scheme != "http" && target.Scheme != "https" {
		return nil, permanentError{errors.New("delivery: invalid HTTP endpoint")}
	}
	if port := target.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, permanentError{errors.New("delivery: invalid endpoint port")}
		}
	}
	payload, _ := channel["payload"].(string)
	method := http.MethodPost
	var body []byte
	contentType := ""
	if payload != "" {
		mediaType, _, err := mime.ParseMediaType(payload)
		if err != nil {
			return nil, permanentError{errors.New("delivery: invalid payload content type")}
		}
		if mediaType != "application/fhir+json" && mediaType != "application/json" {
			return nil, permanentError{fmt.Errorf("delivery: unsupported payload content type %q", mediaType)}
		}
		if job.ResourceType == "" || job.ID == "" {
			return nil, permanentError{errors.New("delivery: missing resource type or id for payload delivery")}
		}
		rawBase := strings.TrimRight(target.EscapedPath(), "/")
		trimmed := len(target.EscapedPath()) - len(rawBase)
		basePath := target.Path[:len(target.Path)-trimmed]
		target.Path = basePath + "/" + job.ResourceType + "/" + job.ID
		target.RawPath = rawBase + "/" + url.PathEscape(job.ResourceType) + "/" + url.PathEscape(job.ID)
		method = http.MethodPut
		if job.Op == subscription.OpDelete {
			method = http.MethodDelete
		} else {
			body = job.Resource
			contentType = mediaType
		}
	}
	headers, err := headerList(channel, payload != "")
	if err != nil {
		return nil, permanentError{err}
	}
	// RoundTrip does not translate URL userinfo into Basic auth like http.Client.Do.
	user := target.User
	target.User = nil
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bodyReader)
	if err != nil {
		return nil, permanentError{errors.New("delivery: invalid HTTP request")}
	}
	for _, h := range headers {
		req.Header.Add(h.name, h.value)
	}
	if user != nil && len(req.Header.Values("Authorization")) == 0 {
		password, _ := user.Password()
		req.SetBasicAuth(user.Username(), password)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if payload == "" && job.Op == subscription.OpDelete {
		req.Header.Set("X-FHIR-Event", "delete")
	}
	return req, nil
}

func (d *Deliverer) send(req *http.Request) (int, time.Duration, bool, error) {
	if d.policy.hasProxy() {
		if err := d.policy.checkDestination(req.Context(), req.URL.Hostname()); err != nil {
			return 0, 0, false, err
		}
	}
	// Use Transport.RoundTrip directly so malformed 3xx Location headers are neither parsed nor retried.
	resp, err := d.client.Transport.RoundTrip(req)
	if err != nil {
		return 0, 0, false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDrainBytes))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		delay, ok := d.retryAfter(resp)
		return resp.StatusCode, delay, ok, nil
	}
	return resp.StatusCode, 0, false, nil
}

// backoff caps exponential growth before multiplication and uses server hints
// without jitter so their upper bound remains exact.
func (d *Deliverer) backoff(n int, retryAfter time.Duration, hasRetryAfter bool) time.Duration {
	if hasRetryAfter {
		if retryAfter <= 0 {
			return 0
		}
		if d.opts.MaxDelay > 0 && retryAfter > d.opts.MaxDelay {
			return d.opts.MaxDelay
		}
		return retryAfter
	}
	multiplier := d.opts.Multiplier
	if multiplier <= 0 {
		multiplier = 1
	}
	limit := d.opts.MaxDelay
	if limit <= 0 {
		limit = time.Duration(math.MaxInt64)
	}
	base := min(max(d.opts.InitialDelay, 0), limit)
	if base <= 0 {
		return 0
	}
	for i := 0; i < n && base < limit; i++ {
		next := float64(base) * multiplier
		if math.IsInf(next, 0) || next >= float64(limit) {
			base = limit
			break
		}
		base = time.Duration(next)
	}
	return d.jittered(base)
}

func (d *Deliverer) jittered(delay time.Duration) time.Duration {
	if delay <= 0 {
		return 0
	}
	if d.opts.Jitter > 0 {
		factor := 1 + (d.randFrac()*2-1)*d.opts.Jitter
		if factor <= 0 {
			return 0
		}
		scaled := float64(delay) * factor
		if math.IsInf(scaled, 0) || scaled >= float64(math.MaxInt64) {
			delay = time.Duration(math.MaxInt64)
		} else {
			delay = time.Duration(scaled)
		}
	}
	if d.opts.MaxDelay > 0 && delay > d.opts.MaxDelay {
		return d.opts.MaxDelay
	}
	return delay
}

func (d *Deliverer) retryAfter(resp *http.Response) (time.Duration, bool) {
	value := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if value == "" {
		return 0, false
	}
	var delay time.Duration
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds < 0 {
			return 0, false
		}
		if seconds > math.MaxInt64/int64(time.Second) {
			delay = time.Duration(math.MaxInt64)
		} else {
			delay = time.Duration(seconds) * time.Second
		}
	} else if at, err := http.ParseTime(value); err == nil {
		delay = max(at.Sub(d.now()), 0)
	} else {
		return 0, false
	}
	if d.opts.MaxDelay > 0 && delay > d.opts.MaxDelay {
		return d.opts.MaxDelay, true
	}
	return delay, true
}

func (d *Deliverer) discard(ctx context.Context, job *subscription.DeliveryJob, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	discardedTotal.WithLabelValues(reason).Inc()
	d.log.Warn("delivery: discard", "tenant", job.Tenant, "subscription", job.SubscriptionID, "reason", reason)
	return nil
}

func (d *Deliverer) writeAudit(ctx context.Context, job *subscription.DeliveryJob, endpoint string, attempts, lastStatus int, lastErr string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rec := auditRecord{
		Time:           d.now(),
		Tenant:         job.Tenant,
		SubscriptionID: job.SubscriptionID,
		ResourceType:   job.ResourceType,
		ID:             job.ID,
		VersionID:      job.VersionID,
		Op:             job.Op,
		Endpoint:       sanitizeURL(endpoint),
		Attempts:       attempts,
		LastStatus:     lastStatus,
		LastError:      lastErr,
		Job:            auditedJob(job),
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("delivery: encode audit record: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.audit.Append(ctx, append(line, '\n')); err != nil {
		return fmt.Errorf("delivery: append audit record: %w", err)
	}
	auditedTotal.Inc()
	return nil
}

func auditedJob(job *subscription.DeliveryJob) subscription.DeliveryJob {
	copy := *job
	if job.ResourceType != "Subscription" {
		return copy
	}
	var resource map[string]any
	if err := json.Unmarshal(job.Resource, &resource); err != nil {
		copy.Resource = json.RawMessage("null")
		return copy
	}
	if channel, _ := resource["channel"].(map[string]any); channel != nil {
		if _, ok := channel["header"]; ok {
			channel["header"] = []any{"[redacted]"}
		}
		if endpoint, ok := channel["endpoint"].(string); ok && endpoint != "" {
			channel["endpoint"] = sanitizeURL(endpoint)
		}
	}
	encoded, err := json.Marshal(resource)
	if err != nil {
		copy.Resource = json.RawMessage("null")
		return copy
	}
	copy.Resource = encoded
	return copy
}

func (d *Deliverer) logAttempt(job *subscription.DeliveryJob, attempt, status int, err error, start time.Time) {
	attrs := []any{
		"tenant", job.Tenant,
		"subscription", job.SubscriptionID,
		"resource", job.ResourceType + "/" + job.ID,
		"attempt", attempt,
		"status", status,
		"latency", max(d.now().Sub(start), 0),
	}
	if err != nil {
		attrs = append(attrs, "err", safeErrorString(err))
	}
	d.log.Info("delivery: attempt", attrs...)
}

func (d *Deliverer) observeLatency(job *subscription.DeliveryJob) {
	now := d.now()
	if !job.PublishedAt.IsZero() {
		e2ePublishedSeconds.Observe(max(now.Sub(job.PublishedAt), 0).Seconds())
	}
	if !job.MatchedAt.IsZero() {
		e2eMatchedSeconds.Observe(max(now.Sub(job.MatchedAt), 0).Seconds())
	}
}

type permanentError struct {
	err error
}

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

func permanentFailure(err error) bool {
	var permanent permanentError
	return errors.As(err, &permanent) || errors.Is(err, errDestinationNotAllowed)
}

func safeErrorString(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errDestinationNotAllowed) {
		return errDestinationNotAllowed.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded.Error()
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled.Error()
	}
	var permanent permanentError
	if errors.As(err, &permanent) {
		return permanent.err.Error()
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		switch {
		case dnsErr.IsTimeout:
			return "delivery: dns lookup timeout"
		case dnsErr.IsNotFound:
			return "delivery: dns host not found"
		default:
			return "delivery: dns lookup failed"
		}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Timeout() {
			return "delivery: network timeout"
		}
		var errno syscall.Errno
		if errors.As(opErr.Err, &errno) {
			return fmt.Sprintf("delivery: %s failed: %s", opErr.Op, errno)
		}
		return fmt.Sprintf("delivery: %s failed", opErr.Op)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "delivery: unexpected EOF"
	}
	var certErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	var unknownAuth x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var invalidCert x509.CertificateInvalidError
	if errors.As(err, &certErr) || errors.As(err, &recordErr) ||
		errors.As(err, &unknownAuth) || errors.As(err, &hostnameErr) || errors.As(err, &invalidCert) {
		return "delivery: tls error"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "delivery: network timeout"
	}
	return "delivery: transport error"
}

func sanitizeURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<invalid URL>"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String()
}

type header struct {
	name  string
	value string
}

func channelType(channel map[string]any) string {
	t, _ := channel["type"].(string)
	return t
}

var forbiddenChannelHeaders = map[string]struct{}{
	"host":                {},
	"content-length":      {},
	"transfer-encoding":   {},
	"connection":          {},
	"keep-alive":          {},
	"proxy-connection":    {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailer":             {},
	"upgrade":             {},
}

func headerList(channel map[string]any, hasPayload bool) ([]header, error) {
	raw, exists := channel["header"]
	if !exists || raw == nil {
		return nil, nil
	}
	entries, ok := raw.([]any)
	if !ok {
		return nil, errors.New("delivery: channel.header must be an array")
	}
	out := make([]header, 0, len(entries))
	for _, entry := range entries {
		value, ok := entry.(string)
		if !ok {
			return nil, errors.New("delivery: channel.header entries must be strings")
		}
		name, value, found := strings.Cut(value, ":")
		if !found {
			return nil, errors.New("delivery: channel.header entry must contain a colon")
		}
		h := header{strings.TrimSpace(name), strings.TrimSpace(value)}
		if !httpguts.ValidHeaderFieldName(h.name) {
			return nil, errors.New("delivery: invalid channel.header name")
		}
		if _, forbidden := forbiddenChannelHeaders[strings.ToLower(h.name)]; forbidden {
			return nil, errors.New("delivery: forbidden channel.header name")
		}
		if !httpguts.ValidHeaderFieldValue(h.value) {
			return nil, errors.New("delivery: invalid channel.header value")
		}
		if hasPayload && strings.EqualFold(h.name, "Content-Type") {
			continue
		}
		out = append(out, h)
	}
	return out, nil
}

func pastEnd(end string, now time.Time) (bool, error) {
	t, err := time.Parse(time.RFC3339Nano, end)
	if err != nil {
		return false, err
	}
	return !now.Before(t), nil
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

func sleepContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
