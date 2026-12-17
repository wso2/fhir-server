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
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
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
		cfg.Broker.Kafka.MetadataRefresh != time.Minute || cfg.Delivery.Retry.MaxRetries != 5 ||
		len(cfg.Delivery.AllowedEndpoints) != 0 || cfg.Delivery.AllowPrivateNetworks || cfg.Delivery.Proxy != "" {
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
    plugin:
      path: /yaml/plugin
      config:
        options: {url: "amqp://localhost"}
    kafka:
      brokers: [yaml:9092]
      tls: {enabled: true, certFile: /yaml/cert, keyFile: /yaml/key}
      sasl: {mechanism: SCRAM-SHA-256, username: configured, password: configured}
      metadataRefresh: 2m
  delivery:
    allowedEndpoints: [yaml.example.org, "10.0.0.0/8"]
    allowPrivateNetworks: true
    proxy: http://yaml-proxy.internal:3128
    retry: {maxRetries: 4, jitter: 0.3}
  audit: {maxBackups: 4}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBSCRIPTIONS_ENABLED", "false")
	t.Setenv("SUBSCRIPTIONS_BROKER_TYPE", "plugin")
	t.Setenv("SUBSCRIPTIONS_BROKER_PLUGIN_PATH", "/env/plugin")
	t.Setenv("SUBSCRIPTIONS_KAFKA_BROKERS", "kafka-a:9092, kafka-b:9092")
	t.Setenv("SUBSCRIPTIONS_KAFKA_TLS_ENABLED", "false")
	t.Setenv("SUBSCRIPTIONS_KAFKA_SASL_MECHANISM", "SCRAM-SHA-512")
	t.Setenv("SUBSCRIPTIONS_KAFKA_METADATA_REFRESH", "45s")
	t.Setenv("SUBSCRIPTIONS_DELIVERY_ALLOWED_ENDPOINTS", "*.example.org, 192.0.2.0/24")
	t.Setenv("SUBSCRIPTIONS_DELIVERY_ALLOW_PRIVATE_NETWORKS", "false")
	t.Setenv("SUBSCRIPTIONS_DELIVERY_PROXY", "https://proxyuser:proxypass@env-proxy.internal:8443")
	t.Setenv("SUBSCRIPTIONS_DELIVERY_RETRY_MAX_RETRIES", "0")
	t.Setenv("SUBSCRIPTIONS_DELIVERY_RETRY_JITTER", "0")
	t.Setenv("SUBSCRIPTIONS_AUDIT_MAX_BACKUPS", "0")

	cfg, err := config.LoadFromPath(path)
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Subscriptions
	pluginCfg := map[string]any{"options": map[string]any{"url": "amqp://localhost"}}
	if s.Enabled || s.Broker.Type != "plugin" || s.Broker.Plugin.Path != "/env/plugin" ||
		!reflect.DeepEqual(s.Broker.Plugin.Config, pluginCfg) {
		t.Fatal("plugin configuration was not resolved as expected")
	}
	t.Setenv("SUBSCRIPTIONS_ENABLED", "true")
	t.Setenv("SUBSCRIPTIONS_BROKER_TYPE", "kafka")
	active, err := config.LoadFromPath(path)
	if err != nil {
		t.Fatal(err)
	}
	k := active.Subscriptions.Broker.Kafka
	if !reflect.DeepEqual(k.Brokers, []string{"kafka-a:9092", "kafka-b:9092"}) ||
		k.TLS.Enabled || k.SASL.Mechanism != "SCRAM-SHA-512" || k.MetadataRefresh != 45*time.Second {
		t.Fatal("Kafka configuration was not resolved as expected")
	}
	if s.Delivery.Retry.MaxRetries != 0 || s.Delivery.Retry.Jitter != 0 || s.Audit.MaxBackups != 0 {
		t.Fatal("zero-valued overrides were not applied")
	}
	if !reflect.DeepEqual(s.Delivery.AllowedEndpoints, []string{"*.example.org", "192.0.2.0/24"}) ||
		s.Delivery.AllowPrivateNetworks || s.Delivery.Proxy != "https://proxyuser:proxypass@env-proxy.internal:8443" {
		t.Fatal("delivery network policy overrides were not resolved as expected")
	}
}

func TestSubscriptionSkipsInactiveKafkaSettings(t *testing.T) {
	t.Setenv("SUBSCRIPTIONS_KAFKA_METADATA_REFRESH", "invalid")
	t.Setenv("SUBSCRIPTIONS_KAFKA_SASL_MECHANISM", "invalid")
	t.Setenv("SUBSCRIPTIONS_TOPICS_MATCHING", "plugin/topic")
	for _, enabled := range []string{"false", "true"} {
		t.Setenv("SUBSCRIPTIONS_ENABLED", enabled)
		if enabled == "true" {
			t.Setenv("SUBSCRIPTIONS_BROKER_TYPE", "plugin")
			t.Setenv("SUBSCRIPTIONS_BROKER_PLUGIN_PATH", "plugin")
		}
		if _, err := config.LoadFromPath(""); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSubscriptionRejectsInvalidSettings(t *testing.T) {
	t.Setenv("SUBSCRIPTIONS_ENABLED", "true")
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"SUBSCRIPTIONS_ENABLED": "yes", "SUBSCRIPTIONS_BROKER_TYPE": "plugin"}, "SUBSCRIPTIONS_BROKER_PLUGIN_PATH"},
		{map[string]string{"SUBSCRIPTIONS_KAFKA_BROKERS": "kafka:9092,"}, "SUBSCRIPTIONS_KAFKA_BROKERS"},
		{map[string]string{"SUBSCRIPTIONS_KAFKA_TLS_ENABLED": "true", "SUBSCRIPTIONS_KAFKA_TLS_CERT_FILE": "cert.pem"}, "SUBSCRIPTIONS_KAFKA_TLS_KEY_FILE"},
		{map[string]string{"SUBSCRIPTIONS_KAFKA_SASL_MECHANISM": "invalid"}, "must be one of PLAIN, SCRAM-SHA-256, SCRAM-SHA-512"},
		{map[string]string{"SUBSCRIPTIONS_KAFKA_SASL_MECHANISM": "PLAIN"}, "SUBSCRIPTIONS_KAFKA_SASL_PASSWORD"},
		{map[string]string{"SUBSCRIPTIONS_KAFKA_METADATA_REFRESH": "0s"}, "SUBSCRIPTIONS_KAFKA_METADATA_REFRESH"},
		{map[string]string{"SUBSCRIPTIONS_TOPICS_MATCHING": "contains spaces"}, "SUBSCRIPTIONS_TOPICS_MATCHING"},
		{map[string]string{"SUBSCRIPTIONS_WORKERS_DELIVERY": "0"}, "SUBSCRIPTIONS_WORKERS_DELIVERY"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_RETRY_MAX_DELAY": "500ms"}, "subscriptions.delivery.retry.maxDelay"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_RETRY_JITTER": "NaN"}, "SUBSCRIPTIONS_DELIVERY_RETRY_JITTER"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_RETRY_MAX_RETRIES": strconv.Itoa(math.MaxInt)}, "SUBSCRIPTIONS_DELIVERY_RETRY_MAX_RETRIES"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_ALLOWED_ENDPOINTS": "example.org,"}, "SUBSCRIPTIONS_DELIVERY_ALLOWED_ENDPOINTS"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_ALLOWED_ENDPOINTS": "https://example.org"}, "SUBSCRIPTIONS_DELIVERY_ALLOWED_ENDPOINTS"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_ALLOW_PRIVATE_NETWORKS": "maybe"}, "SUBSCRIPTIONS_DELIVERY_ALLOW_PRIVATE_NETWORKS"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_PROXY": "socks5://proxy.internal:1080"}, "SUBSCRIPTIONS_DELIVERY_PROXY"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_PROXY": "proxy.internal:3128"}, "SUBSCRIPTIONS_DELIVERY_PROXY"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_PROXY": "http:///path"}, "SUBSCRIPTIONS_DELIVERY_PROXY"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_PROXY": "http://:3128"}, "SUBSCRIPTIONS_DELIVERY_PROXY"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_PROXY": "http://proxy.internal:"}, "SUBSCRIPTIONS_DELIVERY_PROXY"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_PROXY": "http://proxy.internal:70000"}, "SUBSCRIPTIONS_DELIVERY_PROXY"},
		{map[string]string{"SUBSCRIPTIONS_DELIVERY_PROXY": "   "}, "SUBSCRIPTIONS_DELIVERY_PROXY"},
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

func TestSubscriptionDeliveryProxyValidationNeverEchoesUserinfo(t *testing.T) {
	for _, raw := range []string{
		"socks5://proxyuser:super-secret@proxy.internal:1080",
		"http://proxyuser:super-secret@bad host:3128",
		"http://proxyuser:super-secret@",
		"http://proxyuser:super-secret@proxy.internal:99999",
		"http://proxyuser:super-secret@proxy.internal:",
	} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("SUBSCRIPTIONS_DELIVERY_PROXY", raw)
			_, err := config.LoadFromPath("")
			if err == nil {
				t.Fatalf("accepted invalid proxy %q", raw)
			}
			for _, secret := range []string{"proxyuser", "super-secret"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error echoed %q: %v", secret, err)
				}
			}
		})
	}
}

func TestSubscriptionDeliveryProxyAcceptsValidURLs(t *testing.T) {
	for _, raw := range []string{
		"http://proxy.internal:3128",
		"https://proxy.internal",
		"http://user:pass@127.0.0.1:3128",
		"http://[::1]:3128",
	} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("SUBSCRIPTIONS_DELIVERY_PROXY", raw)
			cfg, err := config.LoadFromPath("")
			if err != nil {
				t.Fatalf("rejected valid proxy %q: %v", raw, err)
			}
			if cfg.Subscriptions.Delivery.Proxy != raw {
				t.Fatalf("Proxy = %q, want %q", cfg.Subscriptions.Delivery.Proxy, raw)
			}
		})
	}
}
