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

package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/config"
)

func TestSubscriptionDefaultsMatchExample(t *testing.T) {
	defaults, err := config.LoadFromPath("")
	if err != nil {
		t.Fatal(err)
	}
	example, err := config.LoadFromPath(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaults.Subscriptions
	if !reflect.DeepEqual(cfg, example.Subscriptions) {
		t.Fatal("subscription example and defaults differ")
	}
	if cfg.Enabled || cfg.DeleteNotifications || cfg.Broker.Type != "kafka" ||
		cfg.Broker.Kafka.MetadataRefresh != time.Minute {
		t.Fatal("unexpected subscription defaults")
	}
}

func TestSubscriptionEnvironmentOverridesYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `
subscriptions:
  enabled: true
  broker:
    type: kafka
    kafka:
      brokers: [yaml:9092]
      tls: {enabled: true, certFile: /yaml/cert, keyFile: /yaml/key}
      sasl: {mechanism: SCRAM-SHA-256, username: configured, password: configured}
      metadataRefresh: 2m
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBSCRIPTIONS_ENABLED", "false")
	t.Setenv("SUBSCRIPTIONS_KAFKA_BROKERS", "kafka-a:9092, kafka-b:9092")
	t.Setenv("SUBSCRIPTIONS_KAFKA_TLS_ENABLED", "false")
	t.Setenv("SUBSCRIPTIONS_KAFKA_SASL_MECHANISM", "SCRAM-SHA-512")
	t.Setenv("SUBSCRIPTIONS_KAFKA_METADATA_REFRESH", "45s")

	cfg, err := config.LoadFromPath(path)
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Subscriptions
	if s.Enabled {
		t.Fatal("SUBSCRIPTIONS_ENABLED did not override YAML")
	}
	t.Setenv("SUBSCRIPTIONS_ENABLED", "true")
	active, err := config.LoadFromPath(path)
	if err != nil {
		t.Fatal(err)
	}
	k := active.Subscriptions.Broker.Kafka
	if !reflect.DeepEqual(k.Brokers, []string{"kafka-a:9092", "kafka-b:9092"}) ||
		k.TLS.Enabled || k.SASL.Mechanism != "SCRAM-SHA-512" || k.MetadataRefresh != 45*time.Second {
		t.Fatal("Kafka configuration was not resolved as expected")
	}
}

func TestSubscriptionSkipsInactiveKafkaSettings(t *testing.T) {
	t.Setenv("SUBSCRIPTIONS_KAFKA_METADATA_REFRESH", "invalid")
	t.Setenv("SUBSCRIPTIONS_KAFKA_SASL_MECHANISM", "invalid")
	t.Setenv("SUBSCRIPTIONS_ENABLED", "false")
	if _, err := config.LoadFromPath(""); err != nil {
		t.Fatal(err)
	}
}

func TestSubscriptionRejectsInvalidSettings(t *testing.T) {
	t.Setenv("SUBSCRIPTIONS_ENABLED", "true")
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"SUBSCRIPTIONS_BROKER_TYPE": "plugin"}, "SUBSCRIPTIONS_BROKER_TYPE"},
		{map[string]string{"SUBSCRIPTIONS_KAFKA_BROKERS": "kafka:9092,"}, "SUBSCRIPTIONS_KAFKA_BROKERS"},
		{map[string]string{"SUBSCRIPTIONS_KAFKA_TLS_ENABLED": "true", "SUBSCRIPTIONS_KAFKA_TLS_CERT_FILE": "cert.pem"}, "SUBSCRIPTIONS_KAFKA_TLS_KEY_FILE"},
		{map[string]string{"SUBSCRIPTIONS_KAFKA_SASL_MECHANISM": "invalid"}, "must be one of PLAIN, SCRAM-SHA-256, SCRAM-SHA-512"},
		{map[string]string{"SUBSCRIPTIONS_KAFKA_SASL_MECHANISM": "PLAIN"}, "SUBSCRIPTIONS_KAFKA_SASL_PASSWORD"},
		{map[string]string{"SUBSCRIPTIONS_KAFKA_METADATA_REFRESH": "0s"}, "SUBSCRIPTIONS_KAFKA_METADATA_REFRESH"},
		{map[string]string{"SUBSCRIPTIONS_TOPICS_MATCHING": "contains spaces"}, "SUBSCRIPTIONS_TOPICS_MATCHING"},
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := config.LoadFromPath("")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error naming %s", err, tc.want)
			}
		})
	}
}
