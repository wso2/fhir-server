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
	"log/slog"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/broker"
)

func buildMemoryPlugin(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "brokerplugin-memory")
	cmd := exec.Command("go", "build", "-o", binPath, "github.com/wso2/fhir-server/examples/brokerplugin-memory")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build example plugin: %v\n%s", err, out)
	}
	return binPath
}

type capturedRecord struct {
	level slog.Level
	msg   string
}

type captureHandler struct {
	mu      sync.Mutex
	records []capturedRecord
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, capturedRecord{level: r.Level, msg: r.Message})
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) contains(substr string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if strings.Contains(r.msg, substr) {
			return true
		}
	}
	return false
}

func TestOpenValidationAndConfigureError(t *testing.T) {
	if _, err := Open("", nil); err == nil {
		t.Fatal("expected error for empty plugin path")
	}
	if _, err := Open(filepath.Join(t.TempDir(), "missing-plugin"), nil); err == nil {
		t.Fatal("expected error for missing plugin binary")
	}

	bin := buildMemoryPlugin(t)
	if _, err := Open(bin, map[string]any{"partitions": "invalid"}); err == nil {
		t.Fatal("expected Configure error for invalid partitions config")
	}
}

func TestPluginBrokerLifecycleAndSemantics(t *testing.T) {
	bin := buildMemoryPlugin(t)

	t.Run("PublishConsumeAckAndLogPiping", func(t *testing.T) {
		capHandler := &captureHandler{}
		prev := slog.Default()
		slog.SetDefault(slog.New(capHandler))
		t.Cleanup(func() { slog.SetDefault(prev) })

		b, err := Open(bin, map[string]any{"partitions": 4})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		headers := map[string]string{"X-FHIR-Event": "create", "X-Tenant": "t1"}
		if err := b.Publish(ctx, "fhir.subscriptions.matching", "t1", []byte(`{"id":"1"}`), headers); err != nil {
			t.Fatalf("Publish: %v", err)
		}

		consumeCtx, consumeCancel := context.WithCancel(ctx)
		var got []broker.Message
		var mu sync.Mutex
		done := make(chan error, 1)
		go func() {
			done <- b.Consume(consumeCtx, "fhir.subscriptions.matching", "g1", func(_ context.Context, m broker.Message) error {
				mu.Lock()
				got = append(got, m)
				mu.Unlock()
				consumeCancel()
				return nil
			})
		}()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Consume returned %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Consume")
		}

		if len(got) != 1 {
			t.Fatalf("got %d messages, want 1", len(got))
		}
		if got[0].Topic != "fhir.subscriptions.matching" || got[0].Key != "t1" || string(got[0].Value) != `{"id":"1"}` {
			t.Fatalf("unexpected message: %+v", got[0])
		}
		if got[0].Headers["X-FHIR-Event"] != "create" || got[0].Headers["X-Tenant"] != "t1" {
			t.Fatalf("unexpected headers: %+v", got[0].Headers)
		}

		// Same group should not receive the already-acked message again.
		recheckCtx, recheckCancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer recheckCancel()
		var redelivered int
		err = b.Consume(recheckCtx, "fhir.subscriptions.matching", "g1", func(_ context.Context, _ broker.Message) error {
			redelivered++
			return nil
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("recheck Consume returned %v, want DeadlineExceeded", err)
		}
		if redelivered != 0 {
			t.Fatalf("expected 0 redelivered messages for acked offset, got %d", redelivered)
		}

		if !capHandler.contains("memory broker plugin configured") {
			t.Fatal("expected plugin log line to be piped into slog")
		}
	})

	t.Run("NackPreventsCommitAndRedeliversInOrder", func(t *testing.T) {
		b, err := Open(bin, map[string]any{"partitions": 4})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		for _, v := range []string{"first", "second"} {
			if err := b.Publish(ctx, "delivery", "tenant-a/Patient", []byte(v), nil); err != nil {
				t.Fatalf("Publish %s: %v", v, err)
			}
		}

		// First consume rejects "first" so the partition stops without committing.
		err = b.Consume(ctx, "delivery", "g-nack", func(_ context.Context, m broker.Message) error {
			return fmt.Errorf("transient failure on %s", string(m.Value))
		})
		if err == nil || !strings.Contains(err.Error(), "transient failure on first") {
			t.Fatalf("expected nack error from Consume, got %v", err)
		}

		// Second consume with same group must redeliver "first", then "second".
		c2, c2Cancel := context.WithCancel(ctx)
		var vals []string
		var mu sync.Mutex
		done := make(chan error, 1)
		go func() {
			done <- b.Consume(c2, "delivery", "g-nack", func(_ context.Context, m broker.Message) error {
				mu.Lock()
				vals = append(vals, string(m.Value))
				count := len(vals)
				mu.Unlock()
				if count == 2 {
					c2Cancel()
				}
				return nil
			})
		}()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("second Consume returned %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for redelivery")
		}

		if len(vals) != 2 || vals[0] != "first" || vals[1] != "second" {
			t.Fatalf("redelivery order = %v, want [first second]", vals)
		}
	})

	t.Run("OrderingByKey", func(t *testing.T) {
		b, err := Open(bin, map[string]any{"partitions": 4})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		const perKey = 20
		keys := []string{"tenant-alpha", "tenant-beta", "tenant-gamma"}
		for i := range perKey {
			for _, k := range keys {
				if err := b.Publish(ctx, "ordered", k, []byte(strconv.Itoa(i)), nil); err != nil {
					t.Fatalf("Publish: %v", err)
				}
			}
		}

		cCtx, cCancel := context.WithCancel(ctx)
		total := perKey * len(keys)
		byKey := make(map[string][]broker.Message)
		var mu sync.Mutex
		seen := 0

		done := make(chan error, 1)
		go func() {
			done <- b.Consume(cCtx, "ordered", "g-order", func(_ context.Context, m broker.Message) error {
				mu.Lock()
				byKey[m.Key] = append(byKey[m.Key], m)
				seen++
				if seen == total {
					cCancel()
				}
				mu.Unlock()
				return nil
			})
		}()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Consume returned %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ordered messages")
		}

		for _, k := range keys {
			msgs := byKey[k]
			if len(msgs) != perKey {
				t.Fatalf("key %s got %d messages, want %d", k, len(msgs), perKey)
			}
			part := msgs[0].Partition
			for i, m := range msgs {
				if m.Partition != part {
					t.Fatalf("key %s message %d landed on partition %d, want %d", k, i, m.Partition, part)
				}
				if got := string(m.Value); got != strconv.Itoa(i) {
					t.Fatalf("key %s message %d value = %q, want %q", k, i, got, strconv.Itoa(i))
				}
				if i > 0 && m.Offset <= msgs[i-1].Offset {
					t.Fatalf("key %s offset not strictly increasing: %d <= %d", k, m.Offset, msgs[i-1].Offset)
				}
			}
		}
	})

	t.Run("CloseShutsDownProcess", func(t *testing.T) {
		b, err := Open(bin, nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		pb := b.(*pluginBroker)
		pid := pb.client.ReattachConfig().Pid

		if err := b.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := b.Close(); err != nil {
			t.Fatalf("second Close should be idempotent, got: %v", err)
		}
		if !pb.client.Exited() {
			t.Fatal("expected go-plugin client to report Exited after Close")
		}
		if err := syscall.Kill(pid, 0); err == nil {
			t.Fatalf("expected plugin PID %d to be terminated after Close", pid)
		}

		if err := b.Publish(context.Background(), "t", "k", []byte("v"), nil); err == nil {
			t.Fatal("expected Publish after Close to return an error")
		}
		if err := b.Consume(context.Background(), "t", "g", func(context.Context, broker.Message) error { return nil }); err == nil {
			t.Fatal("expected Consume after Close to return an error")
		}
	})

	t.Run("CrashedPluginSurfacesError", func(t *testing.T) {
		b, err := Open(bin, nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })

		pb := b.(*pluginBroker)
		pid := pb.client.ReattachConfig().Pid

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		consumeErr := make(chan error, 1)
		go func() {
			consumeErr <- b.Consume(ctx, "crash-topic", "g-crash", func(context.Context, broker.Message) error {
				return nil
			})
		}()

		// Give the Consume stream a moment to establish before killing the plugin.
		time.Sleep(100 * time.Millisecond)
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatalf("SIGKILL plugin PID %d: %v", pid, err)
		}

		select {
		case err := <-consumeErr:
			if err == nil {
				t.Fatal("expected Consume to return an error when plugin crashes")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Consume to fail after plugin crash")
		}

		if err := b.Publish(ctx, "crash-topic", "k", []byte("v"), nil); err == nil {
			t.Fatal("expected Publish to return an error after plugin crash")
		}
	})
}
