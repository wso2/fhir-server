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
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/config"
)

func TestProducerOptions(t *testing.T) {
	for _, mechanism := range []string{"PLAIN", "SCRAM-SHA-256", "SCRAM-SHA-512"} {
		t.Run(mechanism, func(t *testing.T) {
			cfg := config.KafkaConfig{
				Brokers: []string{"localhost:9092"}, MetadataRefresh: time.Second,
				TLS:  config.KafkaTLSConfig{Enabled: true},
				SASL: config.KafkaSASLConfig{Mechanism: mechanism, Username: "test", Password: "test"},
			}
			b, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = b.Close() })

			if b.producer.OptValue(kgo.MetadataMaxAge) != cfg.MetadataRefresh ||
				b.producer.OptValue(kgo.RequiredAcks) != kgo.AllISRAcks() ||
				b.producer.OptValue(kgo.AllowAutoTopicCreation) != false {
				t.Fatal("unexpected Kafka producer options")
			}
			saslMechanisms, ok := b.producer.OptValue(kgo.SASL).([]sasl.Mechanism)
			if !ok || len(saslMechanisms) != 1 || saslMechanisms[0].Name() != mechanism {
				t.Fatalf("Kafka SASL mechanism %s was not configured", mechanism)
			}
			tlsCfg, ok := b.producer.OptValue(kgo.DialTLSConfig).(*tls.Config)
			if !ok || tlsCfg == nil || tlsCfg.MinVersion != tls.VersionTLS12 || tlsCfg.InsecureSkipVerify {
				t.Fatal("Kafka TLS verification was not enabled")
			}
		})
	}
}

func TestKafkaNewRejectsMissingCA(t *testing.T) {
	_, err := New(config.KafkaConfig{
		Brokers: []string{"localhost:9092"},
		TLS:     config.KafkaTLSConfig{Enabled: true, CAFile: filepath.Join(t.TempDir(), "missing.pem")},
	})
	if err == nil {
		t.Fatal("expected missing TLS CA to fail startup")
	}
}

func TestKafkaFetchErrors(t *testing.T) {
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		if !fatalFetchError(err) || fatalFetchError(&kgo.ErrGroupSession{Err: err}) {
			t.Errorf("group session and poll cancellation both classified alike: %v", err)
		}
	}
	for _, err := range []error{kerr.UnknownMemberID, kerr.IllegalGeneration, &kgo.ErrDataLoss{}, io.EOF,
		&net.OpError{Op: "read", Err: io.ErrUnexpectedEOF}, kerr.NotCoordinator} {
		if fatalFetchError(err) || fatalFetchError(&kgo.ErrGroupSession{Err: err}) {
			t.Errorf("should continue on %v", err)
		}
	}
	for _, err := range []error{kgo.ErrClientClosed, kerr.SaslAuthenticationFailed,
		kerr.GroupAuthorizationFailed, kerr.TopicAuthorizationFailed, kerr.ClusterAuthorizationFailed, kerr.InvalidGroupID, kerr.UnsupportedSaslMechanism, kerr.IllegalSaslState} {
		if !fatalFetchError(err) || !fatalFetchError(&kgo.ErrGroupSession{Err: err}) {
			t.Errorf("should stop on %v", err)
		}
	}
}

func TestKafkaTLS(t *testing.T) {
	makePair := func(n int64) (string, string) {
		t.Helper()
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cert := &x509.Certificate{SerialNumber: big.NewInt(n), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
		der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		write := func(kind string, der []byte) string {
			path := filepath.Join(dir, fmt.Sprintf("%d-%s.pem", n, kind))
			if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0600); err != nil {
				t.Fatal(err)
			}
			return path
		}
		return write("CERTIFICATE", der), write("PRIVATE KEY", keyDER)
	}
	cert, key := makePair(1)
	_, otherKey := makePair(2)
	cfg := config.KafkaTLSConfig{CAFile: cert, CertFile: cert, KeyFile: key, InsecureSkipVerify: true}
	got, err := kafkaTLS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, err := os.ReadFile(cert)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certPEM)
	if !got.RootCAs.Equal(roots) || len(got.Certificates) != 1 || !got.InsecureSkipVerify {
		t.Fatal("unexpected Kafka trust roots, client identity, or verification mode")
	}
	cfg.KeyFile = otherKey
	if _, err := kafkaTLS(cfg); err == nil {
		t.Fatal("accepted mismatched client key")
	}
	if _, err := kafkaTLS(config.KafkaTLSConfig{CAFile: key}); err == nil {
		t.Fatal("accepted a CA file without certificates")
	}
}

func TestKafkaStuckPartitionGauge(t *testing.T) {
	read := func() float64 {
		t.Helper()
		var metric dto.Metric
		if err := stuckPartitions.Write(&metric); err != nil {
			t.Fatal(err)
		}
		return metric.GetGauge().GetValue()
	}
	before := read()
	first := true
	var during float64
	ok := handleRecord(t.Context(), t.Context(), func(_ context.Context, _ broker.Message) error {
		if first {
			first = false
			return io.ErrUnexpectedEOF
		}
		during = read()
		return nil
	}, &kgo.Record{})
	if !ok || during != before+1 || read() != before {
		t.Fatalf("stuck partitions before/during/after retry = %g/%g/%g", before, during, read())
	}
}

func TestKafkaPublishDeadline(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	b, err := New(config.KafkaConfig{Brokers: []string{listener.Addr().String()}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.Publish(ctx, "matching", "key", nil, nil) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("publish: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("publish kept waiting for an acknowledgement after the deadline")
	}
}

func TestHandleRecordStopsRetryOnAdmissionCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handlerCtx, cancelHandler := context.WithCancel(context.Background())
		defer cancelHandler()
		admissionCtx, cancelAdmission := context.WithCancel(context.Background())
		defer cancelAdmission()

		var attempts atomic.Int32
		failed := make(chan struct{})
		done := make(chan bool, 1)
		go func() {
			done <- handleRecord(handlerCtx, admissionCtx, func(context.Context, broker.Message) error {
				if attempts.Add(1) == 1 {
					close(failed)
				}
				return errors.New("boom")
			}, &kgo.Record{Topic: "matching", Partition: 0, Offset: 1})
		}()

		<-failed
		synctest.Wait()
		start := time.Now()
		cancelAdmission()
		if ok := <-done; ok {
			t.Fatal("expected handleRecord to return false when aborted on admission cancel")
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("handleRecord waited %v after admission cancel, want 0", elapsed)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
	})
}

func TestGroupConsumerDrainPausesFetchTopic(t *testing.T) {
	cl, err := kgo.NewClient()
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	c := &groupConsumer{topic: "test-topic", handlerCtx: t.Context()}
	c.drain(cl)

	paused := cl.PauseFetchTopics()
	if len(paused) != 1 || paused[0] != "test-topic" {
		t.Fatalf("paused topics = %v, want [test-topic]", paused)
	}
}

func TestKafkaUnreachableReportsUnhealthy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	b, err := New(config.KafkaConfig{Brokers: []string{addr}})
	if err != nil {
		t.Fatal(err)
	}
	b.pingInterval = 15 * time.Millisecond
	b.pingTimeout = 15 * time.Millisecond
	b.healthGrace = 30 * time.Millisecond
	defer b.Close()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- b.Consume(ctx, "matching", "group", func(context.Context, broker.Message) error { return nil })
	}()

	deadline := time.Now().Add(150 * time.Millisecond)
	for time.Now().Before(deadline) {
		if b.ConsumerHealthy("matching", "group") {
			cancel()
			<-done
			t.Fatal("ConsumerHealthy reported true while Kafka was unreachable")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Consume returned %v, want context.Canceled", err)
	}
}

func TestConsumerHealthGraceAndRecovery(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h := consumerHealth{
		grace: 30 * time.Second,
		now:   func() time.Time { return now },
	}
	if h.healthy() {
		t.Fatal("expected unhealthy before partition assignment")
	}

	h.onAssigned()
	if !h.healthy() {
		t.Fatal("expected healthy after partition assignment")
	}

	h.onPingError()
	now = now.Add(29 * time.Second)
	if !h.healthy() {
		t.Fatal("expected healthy within broker error grace")
	}

	now = now.Add(2 * time.Second)
	if h.healthy() {
		t.Fatal("expected unhealthy once broker errors exceed grace")
	}

	h.onPingOK()
	if !h.healthy() {
		t.Fatal("expected healthy again after successful ping")
	}

	h.onGroupError()
	now = now.Add(31 * time.Second)
	h.onPingOK()
	if h.healthy() {
		t.Fatal("successful ping must not clear a group-management error past grace")
	}

	h.onAssigned()
	if !h.healthy() {
		t.Fatal("expected healthy again after rejoining the group")
	}
}
