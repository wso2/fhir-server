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
	"crypto/tls"
	"path/filepath"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"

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
