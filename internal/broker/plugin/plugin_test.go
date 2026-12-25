//go:build integration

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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/pkg/brokerplugin"
	"github.com/wso2/fhir-server/pkg/brokerplugin/brokerpb"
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

func (h *captureHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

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
		if r.level == slog.LevelInfo && strings.Contains(r.msg, substr) {
			return true
		}
	}
	return false
}

func TestOpenValidationAndConfigureError(t *testing.T) {
	if _, err := OpenWithChecksum("", nil, ""); err == nil {
		t.Fatal("expected error for empty plugin path")
	}
	if _, err := OpenWithChecksum(filepath.Join(t.TempDir(), "missing-plugin"), nil, ""); err == nil {
		t.Fatal("expected error for missing plugin binary")
	}

	bin := buildMemoryPlugin(t)
	if _, err := OpenWithChecksum(bin, map[string]any{"partitions": "invalid"}, ""); err == nil {
		t.Fatal("expected Configure error for invalid partitions config")
	}
}

func TestPluginBrokerLifecycleAndSemantics(t *testing.T) {
	bin := buildMemoryPlugin(t)

	t.Run("PublishConsumeAckAndLogPiping", func(t *testing.T) {
		capHandler := &captureHandler{}
		b, err := openPlugin(bin, map[string]any{"partitions": 4}, "", slog.New(capHandler))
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

		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		if !capHandler.contains("memory broker plugin configured") {
			t.Fatal("expected plugin log line to be piped into slog")
		}
	})

	t.Run("RetriesInPlaceUntilSuccess", func(t *testing.T) {
		b, err := OpenWithChecksum(bin, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, value := range []string{"first", "second"} {
			if err := b.Publish(ctx, "delivery", "key", []byte(value), nil); err != nil {
				t.Fatal(err)
			}
		}

		var attempts []string
		err = b.Consume(ctx, "delivery", "group", func(_ context.Context, m broker.Message) error {
			attempts = append(attempts, string(m.Value))
			if len(attempts) == 1 {
				return errors.New("transient failure")
			}
			if string(m.Value) == "second" {
				cancel()
			}
			return nil
		})
		if !errors.Is(err, context.Canceled) || strings.Join(attempts, ",") != "first,first,second" {
			t.Fatalf("Consume returned %v after handler attempts %v", err, attempts)
		}
	})

	t.Run("CloseCancelsHandlerAndRejectsSecondConsumer", func(t *testing.T) {
		b, err := OpenWithChecksum(bin, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := b.Publish(ctx, "topic", "key", []byte("value"), nil); err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		stopped := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- b.Consume(ctx, "topic", "group", func(ctx context.Context, _ broker.Message) error {
				close(started)
				<-ctx.Done()
				close(stopped)
				return ctx.Err()
			})
		}()
		await(t, started)

		var duplicate atomic.Bool
		err = b.Consume(ctx, "topic", "group", func(context.Context, broker.Message) error {
			duplicate.Store(true)
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "consumer already active") || duplicate.Load() {
			t.Fatalf("second Consumer returned %v, duplicate delivery %v", err, duplicate.Load())
		}

		closed := make(chan error, 1)
		go func() { closed <- b.Close() }()
		await(t, stopped)
		if err := await(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("Consume returned %v", err)
		}
		if err := await(t, closed); err != nil {
			t.Fatalf("Close returned %v", err)
		}
	})

	t.Run("OrderingByKey", func(t *testing.T) {
		b, err := OpenWithChecksum(bin, map[string]any{"partitions": 4}, "")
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
		b, err := OpenWithChecksum(bin, nil, "")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		pb := b.(*pluginBroker)
		process := pb.process.runner.cmd.Process

		if err := b.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := b.Close(); err != nil {
			t.Fatalf("second Close should be idempotent, got: %v", err)
		}
		if !pb.process.client.Exited() {
			t.Fatal("expected go-plugin client to report Exited after Close")
		}
		if err := process.Signal(syscall.Signal(0)); err == nil {
			t.Fatalf("expected plugin PID %d to be terminated after Close", process.Pid)
		}

		if err := b.Publish(context.Background(), "t", "k", []byte("v"), nil); err == nil {
			t.Fatal("expected Publish after Close to return an error")
		}
		if err := b.Consume(context.Background(), "t", "g", func(context.Context, broker.Message) error { return nil }); err == nil {
			t.Fatal("expected Consume after Close to return an error")
		}
	})

	t.Run("CrashedPluginSurfacesError", func(t *testing.T) {
		b, err := OpenWithChecksum(bin, nil, "")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })

		pb := b.(*pluginBroker)
		process := pb.process.runner.cmd.Process

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := b.Publish(ctx, "crash-topic", "key", []byte("value"), nil); err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		consumeErr := make(chan error, 1)
		go func() {
			consumeErr <- b.Consume(ctx, "crash-topic", "g-crash", func(ctx context.Context, _ broker.Message) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			})
		}()

		await(t, started)
		if err := process.Kill(); err != nil {
			t.Fatalf("kill plugin PID %d: %v", process.Pid, err)
		}

		select {
		case err := <-consumeErr:
			if status.Code(err) != codes.Unavailable || ctx.Err() != nil {
				t.Fatalf("Consume returned %v, want live-context transport error", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Consume to fail after plugin crash")
		}

		if err := b.Publish(ctx, "crash-topic", "k", []byte("v"), nil); err == nil {
			t.Fatal("expected Publish to return an error after plugin crash")
		}
	})

	t.Run("MessageSizeLimit", func(t *testing.T) {
		b, err := OpenWithChecksum(bin, map[string]any{"partitions": 1}, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		const topic, key = "large", "key"
		value := make([]byte, brokerplugin.MaxMessageBytes)
		publish := &brokerpb.PublishRequest{Topic: topic, Key: key, Value: value}
		overLimit := value[:len(value)-(proto.Size(publish)-len(value))+1]
		if err := b.Publish(ctx, topic, key, overLimit, nil); status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("oversize Publish returned %v", err)
		}
		delivery := &brokerpb.ConsumeResponse{Delivery: &brokerpb.Delivery{
			DeliveryId: 1, Topic: topic, Key: key, Value: value,
		}}
		atLimit := value[:len(value)-(proto.Size(delivery)-len(value))]
		atLimit[0], atLimit[len(atLimit)-1] = 1, 2
		if err := b.Publish(ctx, topic, key, atLimit, nil); err != nil {
			t.Fatal(err)
		}
		var size int
		err = b.Consume(ctx, topic, "group", func(_ context.Context, m broker.Message) error {
			size = len(m.Value)
			if size != len(atLimit) || m.Value[0] != 1 || m.Value[size-1] != 2 {
				t.Error("large message changed in transport")
			}
			cancel()
			return nil
		})
		if !errors.Is(err, context.Canceled) || size != len(atLimit) {
			t.Fatalf("Consume returned %v with size %d", err, size)
		}
	})
}

const privateTestEnv = "FHIR_BROKER_PLUGIN_PRIVATE_TEST_ENV"

func TestMain(m *testing.M) {
	if os.Getenv(brokerplugin.MagicCookieKey) == brokerplugin.MagicCookieValue {
		serveProcessFixture()
		return
	}
	os.Exit(m.Run())
}

type fixturePlugin struct {
	goplugin.NetRPCUnsupportedPlugin
	rpc *fixtureRPC
}

type fixtureRPC struct {
	brokerpb.UnimplementedBrokerServer
	stall atomic.Bool
}

func (p fixturePlugin) GRPCServer(_ *goplugin.GRPCBroker, s *grpc.Server) error {
	brokerpb.RegisterBrokerServer(s, p.rpc)
	return nil
}

func (p fixturePlugin) GRPCClient(context.Context, *goplugin.GRPCBroker, *grpc.ClientConn) (any, error) {
	return nil, errors.New("server-side fixture")
}

func (r *fixtureRPC) Configure(_ context.Context, req *brokerpb.ConfigureRequest) (*brokerpb.ConfigureResponse, error) {
	if _, present := os.LookupEnv(privateTestEnv); present {
		return nil, status.Error(codes.Internal, "inherited the server's environment")
	}
	var cfg struct {
		Stall   bool
		PIDFile string
	}
	if err := json.Unmarshal(req.GetConfigJson(), &cfg); err != nil {
		return nil, err
	}
	r.stall.Store(cfg.Stall)
	if cfg.PIDFile != "" {
		if err := os.WriteFile(cfg.PIDFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			return nil, err
		}
		return nil, status.Error(codes.InvalidArgument, "reject fixture configuration")
	}
	return &brokerpb.ConfigureResponse{}, nil
}

func (r *fixtureRPC) Close(context.Context, *brokerpb.CloseRequest) (*brokerpb.CloseResponse, error) {
	return &brokerpb.CloseResponse{}, nil
}

func serveProcessFixture() {
	_, _ = fmt.Fprintln(os.Stderr, `{"@level": 5, "@message": 1, "@timestamp": null}`)
	rpc := &fixtureRPC{}
	goplugin.Serve(&goplugin.ServeConfig{
		HandshakeConfig: brokerplugin.Handshake,
		Plugins:         goplugin.PluginSet{brokerplugin.PluginName: fixturePlugin{rpc: rpc}},
		GRPCServer: func(opts []grpc.ServerOption) *grpc.Server {
			return grpc.NewServer(append(opts, grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
				if strings.HasSuffix(info.FullMethod, "/Shutdown") && rpc.stall.Load() {
					select {}
				}
				return h(ctx, req)
			}))...)
		},
	})
}

func TestPluginLaunchChecks(t *testing.T) {
	t.Setenv(privateTestEnv, "reserved for server process")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenWithChecksum(bin, nil, fmt.Sprintf("%x", sha256.Sum256(data)))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	for _, checksum := range []string{"invalid", strings.Repeat("0", 64)} {
		if _, err := OpenWithChecksum(bin, nil, checksum); err == nil {
			t.Fatalf("expected rejection for digest %q", checksum)
		}
	}
}

func TestPluginProcessDeadline(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("Close", func(t *testing.T) {
		socketTmp := t.TempDir()
		t.Setenv("TMPDIR", socketTmp)
		b, err := OpenWithChecksum(bin, map[string]any{"stall": true}, "")
		if err != nil {
			t.Fatal(err)
		}
		pb := b.(*pluginBroker)
		socketDir := pb.process.socketDir
		done := make(chan error, 1)
		go func() { done <- b.Close() }()
		if err := await(t, done); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close returned %v, want deadline", err)
		}
		if !pb.process.client.Exited() {
			t.Fatal("expected go-plugin client to report Exited right after Close returned")
		}
		if _, err := os.Stat(socketDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("socket dir %q not removed right after Close returned: %v", socketDir, err)
		}
		select {
		case <-pb.process.runner.done:
			if _, ok := pb.process.runner.waitErr.(*exec.ExitError); !ok {
				t.Fatalf("plugin process returned %v, want killed process", pb.process.runner.waitErr)
			}
		default:
			t.Fatal("plugin process not reaped right after Close returned")
		}
	})
	t.Run("ConfigureFailure", func(t *testing.T) {
		pidPath := filepath.Join(t.TempDir(), "pid")
		socketTmp := t.TempDir()
		t.Setenv("TMPDIR", socketTmp)
		done := make(chan error, 1)
		go func() {
			_, err := OpenWithChecksum(bin, map[string]any{"stall": true, "pidFile": pidPath}, "")
			done <- err
		}()
		if err := await(t, done); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("Open returned %v, want configure failure", err)
		}
		rawPID, err := os.ReadFile(pidPath)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(string(rawPID))
		if err != nil || pid <= 0 {
			t.Fatalf("invalid plugin PID %q", rawPID)
		}
		if syscall.Kill(pid, 0) == nil {
			t.Fatalf("plugin process %d survived startup cleanup", pid)
		}
		entries, err := os.ReadDir(socketTmp)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("socket dir leaked after failed Open: %v", entries)
		}
	})
}
