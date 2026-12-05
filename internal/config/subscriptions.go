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

package config

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type SubscriptionsConfig struct {
	Enabled             bool
	DeleteNotifications bool
	Broker              SubscriptionBrokerConfig
	Topics              SubscriptionNames
	ConsumerGroups      SubscriptionNames
	Workers             SubscriptionWorkers
	Delivery            SubscriptionDeliveryConfig
	Audit               SubscriptionAuditConfig
}

type SubscriptionBrokerConfig struct {
	Type   string
	Plugin SubscriptionPluginConfig
	Kafka  KafkaConfig
}

type SubscriptionPluginConfig struct {
	Path   string         `yaml:"path"`
	SHA256 string         `yaml:"sha256"`
	Config map[string]any `yaml:"config"`
}

type KafkaConfig struct {
	Brokers         []string
	ClientID        string
	TLS             KafkaTLSConfig
	SASL            KafkaSASLConfig
	MetadataRefresh time.Duration
}

type KafkaTLSConfig struct {
	Enabled            bool
	CAFile             string
	CertFile           string
	KeyFile            string
	InsecureSkipVerify bool
}

type KafkaSASLConfig struct {
	Mechanism string `yaml:"mechanism"`
	Username  string `yaml:"username"`
	Password  string `yaml:"password"`
}

type SubscriptionNames struct {
	Matching string `yaml:"matching"`
	Delivery string `yaml:"delivery"`
}

type SubscriptionWorkers struct {
	Matching int
	Delivery int
}

// SubscriptionDeliveryConfig configures rest-hook delivery; when Proxy is set,
// the proxy resolves destinations again and owns final egress policy.
type SubscriptionDeliveryConfig struct {
	Timeout              time.Duration
	AllowedEndpoints     []string
	AllowPrivateNetworks bool
	Proxy                string
	Retry                SubscriptionRetryConfig
}

type SubscriptionRetryConfig struct {
	MaxRetries   int
	InitialDelay time.Duration
	Multiplier   float64
	MaxDelay     time.Duration
	Jitter       float64
}

type SubscriptionAuditConfig struct {
	Path       string
	MaxSizeMB  int
	MaxBackups int
}

type fileSubscriptions struct {
	Enabled             *bool `yaml:"enabled"`
	DeleteNotifications *bool `yaml:"deleteNotifications"`
	Broker              struct {
		Type   string                   `yaml:"type"`
		Plugin SubscriptionPluginConfig `yaml:"plugin"`
		Kafka  fileKafka                `yaml:"kafka"`
	} `yaml:"broker"`
	Topics         SubscriptionNames `yaml:"topics"`
	ConsumerGroups SubscriptionNames `yaml:"consumerGroups"`
	Workers        struct {
		Matching *int `yaml:"matching"`
		Delivery *int `yaml:"delivery"`
	} `yaml:"workers"`
	Delivery struct {
		Timeout              string   `yaml:"timeout"`
		AllowedEndpoints     []string `yaml:"allowedEndpoints"`
		AllowPrivateNetworks *bool    `yaml:"allowPrivateNetworks"`
		Proxy                string   `yaml:"proxy"`
		Retry                struct {
			MaxRetries   *int     `yaml:"maxRetries"`
			InitialDelay string   `yaml:"initialDelay"`
			Multiplier   *float64 `yaml:"multiplier"`
			MaxDelay     string   `yaml:"maxDelay"`
			Jitter       *float64 `yaml:"jitter"`
		} `yaml:"retry"`
	} `yaml:"delivery"`
	Audit struct {
		Path       string `yaml:"path"`
		MaxSizeMB  *int   `yaml:"maxSizeMB"`
		MaxBackups *int   `yaml:"maxBackups"`
	} `yaml:"audit"`
}

type fileKafka struct {
	Brokers  []string `yaml:"brokers"`
	ClientID string   `yaml:"clientId"`
	TLS      struct {
		Enabled            *bool  `yaml:"enabled"`
		CAFile             string `yaml:"caFile"`
		CertFile           string `yaml:"certFile"`
		KeyFile            string `yaml:"keyFile"`
		InsecureSkipVerify *bool  `yaml:"insecureSkipVerify"`
	} `yaml:"tls"`
	SASL            KafkaSASLConfig `yaml:"sasl"`
	MetadataRefresh string          `yaml:"metadataRefresh"`
}

func resolveSubscriptions(f fileSubscriptions) (SubscriptionsConfig, error) {
	var s SubscriptionsConfig
	var err error
	if s.Enabled, err = resolveBoolSetting(false, f.Enabled, "SUBSCRIPTIONS_ENABLED"); err != nil {
		return s, err
	}
	if s.DeleteNotifications, err = resolveBoolSetting(false, f.DeleteNotifications, "SUBSCRIPTIONS_DELETE_NOTIFICATIONS"); err != nil {
		return s, err
	}
	if s.Broker.Type, err = resolveEnumTunable("SUBSCRIPTIONS_BROKER_TYPE", "subscriptions.broker.type",
		f.Broker.Type, "kafka", []string{"kafka", "plugin"}); err != nil {
		return s, err
	}
	s.Broker.Plugin = f.Broker.Plugin
	s.Broker.Plugin.Path = pick(os.Getenv("SUBSCRIPTIONS_BROKER_PLUGIN_PATH"), f.Broker.Plugin.Path)
	s.Broker.Plugin.SHA256 = pick(os.Getenv("SUBSCRIPTIONS_BROKER_PLUGIN_SHA256"), f.Broker.Plugin.SHA256)
	if s.Broker.Plugin.Config == nil {
		s.Broker.Plugin.Config = map[string]any{}
	}
	if s.Enabled && s.Broker.Type == "plugin" && strings.TrimSpace(s.Broker.Plugin.Path) == "" {
		return s, fmt.Errorf("set SUBSCRIPTIONS_BROKER_PLUGIN_PATH or subscriptions.broker.plugin.path for the plugin broker")
	}
	s.Broker.Kafka = KafkaConfig{Brokers: []string{"localhost:9092"}, ClientID: "fhir-server", MetadataRefresh: time.Minute}
	if s.Enabled && s.Broker.Type == "kafka" {
		if err := resolveKafka(&s.Broker.Kafka, f.Broker.Kafka); err != nil {
			return s, err
		}
	}

	s.Topics = SubscriptionNames{
		Matching: pick(os.Getenv("SUBSCRIPTIONS_TOPICS_MATCHING"), f.Topics.Matching, "fhir.subscriptions.matching"),
		Delivery: pick(os.Getenv("SUBSCRIPTIONS_TOPICS_DELIVERY"), f.Topics.Delivery, "fhir.subscriptions.delivery"),
	}
	s.ConsumerGroups = SubscriptionNames{
		Matching: pick(os.Getenv("SUBSCRIPTIONS_CONSUMER_GROUPS_MATCHING"), f.ConsumerGroups.Matching, "fhir-subscriptions-matching"),
		Delivery: pick(os.Getenv("SUBSCRIPTIONS_CONSUMER_GROUPS_DELIVERY"), f.ConsumerGroups.Delivery, "fhir-subscriptions-delivery"),
	}
	if err := validateSubscriptionNames(s); err != nil {
		return s, err
	}

	if s.Workers.Matching, err = resolveIntTunable("SUBSCRIPTIONS_WORKERS_MATCHING", "subscriptions.workers.matching", f.Workers.Matching, 4, 1, math.MaxInt); err != nil {
		return s, err
	}
	if s.Workers.Delivery, err = resolveIntTunable("SUBSCRIPTIONS_WORKERS_DELIVERY", "subscriptions.workers.delivery", f.Workers.Delivery, 8, 1, math.MaxInt); err != nil {
		return s, err
	}
	if s.Delivery, err = resolveSubscriptionDelivery(f); err != nil {
		return s, err
	}

	s.Audit.Path = pick(os.Getenv("SUBSCRIPTIONS_AUDIT_PATH"), f.Audit.Path, "./subscription-audit.log")
	if strings.TrimSpace(s.Audit.Path) == "" {
		return s, fmt.Errorf("SUBSCRIPTIONS_AUDIT_PATH or subscriptions.audit.path must not be blank")
	}
	if s.Audit.MaxSizeMB, err = resolveIntTunable("SUBSCRIPTIONS_AUDIT_MAX_SIZE_MB", "subscriptions.audit.maxSizeMB", f.Audit.MaxSizeMB, 100, 1, math.MaxInt); err != nil {
		return s, err
	}
	s.Audit.MaxBackups, err = resolveIntTunable("SUBSCRIPTIONS_AUDIT_MAX_BACKUPS", "subscriptions.audit.maxBackups", f.Audit.MaxBackups, 5, 0, math.MaxInt)
	return s, err
}

var kafkaTopicName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,249}$`)

func validateSubscriptionNames(s SubscriptionsConfig) error {
	for _, topic := range []string{s.Topics.Matching, s.Topics.Delivery} {
		if strings.TrimSpace(topic) == "" || (s.Enabled && s.Broker.Type == "kafka" && (!kafkaTopicName.MatchString(topic) || topic == "." || topic == "..")) {
			return fmt.Errorf("invalid subscription topic %q in SUBSCRIPTIONS_TOPICS_MATCHING/DELIVERY or subscriptions.topics", topic)
		}
	}
	if s.Topics.Matching == s.Topics.Delivery {
		return fmt.Errorf("matching and delivery must use distinct subscription topics")
	}
	if strings.TrimSpace(s.ConsumerGroups.Matching) == "" || strings.TrimSpace(s.ConsumerGroups.Delivery) == "" {
		return fmt.Errorf("subscription consumer groups must not be blank (SUBSCRIPTIONS_CONSUMER_GROUPS_MATCHING/DELIVERY or subscriptions.consumerGroups)")
	}
	return nil
}

func resolveKafka(k *KafkaConfig, f fileKafka) error {
	k.ClientID = pick(os.Getenv("SUBSCRIPTIONS_KAFKA_CLIENT_ID"), f.ClientID, k.ClientID)
	k.TLS.CAFile = pick(os.Getenv("SUBSCRIPTIONS_KAFKA_TLS_CA_FILE"), f.TLS.CAFile)
	k.TLS.CertFile = pick(os.Getenv("SUBSCRIPTIONS_KAFKA_TLS_CERT_FILE"), f.TLS.CertFile)
	k.TLS.KeyFile = pick(os.Getenv("SUBSCRIPTIONS_KAFKA_TLS_KEY_FILE"), f.TLS.KeyFile)
	k.SASL.Username = pick(os.Getenv("SUBSCRIPTIONS_KAFKA_SASL_USERNAME"), f.SASL.Username)
	k.SASL.Password = pick(os.Getenv("SUBSCRIPTIONS_KAFKA_SASL_PASSWORD"), f.SASL.Password)
	if raw := os.Getenv("SUBSCRIPTIONS_KAFKA_BROKERS"); raw != "" {
		k.Brokers = strings.Split(raw, ",")
	} else if f.Brokers != nil {
		k.Brokers = f.Brokers
	}
	if len(k.Brokers) == 0 {
		return fmt.Errorf("set at least one broker in SUBSCRIPTIONS_KAFKA_BROKERS or subscriptions.broker.kafka.brokers")
	}
	for i, address := range k.Brokers {
		k.Brokers[i] = strings.TrimSpace(address)
		if k.Brokers[i] == "" {
			return fmt.Errorf("empty address in SUBSCRIPTIONS_KAFKA_BROKERS or subscriptions.broker.kafka.brokers")
		}
	}

	var err error
	if k.TLS.Enabled, err = resolveBoolSetting(false, f.TLS.Enabled, "SUBSCRIPTIONS_KAFKA_TLS_ENABLED"); err != nil {
		return err
	}
	if k.TLS.InsecureSkipVerify, err = resolveBoolSetting(false, f.TLS.InsecureSkipVerify, "SUBSCRIPTIONS_KAFKA_TLS_INSECURE_SKIP_VERIFY"); err != nil {
		return err
	}
	if k.TLS.Enabled && (k.TLS.CertFile == "") != (k.TLS.KeyFile == "") {
		return fmt.Errorf("configure both certFile and keyFile for Kafka TLS (SUBSCRIPTIONS_KAFKA_TLS_CERT_FILE and SUBSCRIPTIONS_KAFKA_TLS_KEY_FILE)")
	}

	if pick(os.Getenv("SUBSCRIPTIONS_KAFKA_SASL_MECHANISM"), f.SASL.Mechanism) != "" {
		k.SASL.Mechanism, err = resolveEnumTunable("SUBSCRIPTIONS_KAFKA_SASL_MECHANISM", "subscriptions.broker.kafka.sasl.mechanism",
			f.SASL.Mechanism, "", []string{"PLAIN", "SCRAM-SHA-256", "SCRAM-SHA-512"})
		if err != nil {
			return err
		}
	}
	if k.SASL.Mechanism != "" && (k.SASL.Username == "" || k.SASL.Password == "") {
		return fmt.Errorf("configure both username and password for Kafka SASL (SUBSCRIPTIONS_KAFKA_SASL_USERNAME and SUBSCRIPTIONS_KAFKA_SASL_PASSWORD)")
	}
	k.MetadataRefresh, err = subscriptionDuration("SUBSCRIPTIONS_KAFKA_METADATA_REFRESH", "subscriptions.broker.kafka.metadataRefresh", f.MetadataRefresh, k.MetadataRefresh)
	if err != nil {
		return err
	}
	if k.MetadataRefresh < 10*time.Millisecond || k.MetadataRefresh > time.Hour {
		return fmt.Errorf("SUBSCRIPTIONS_KAFKA_METADATA_REFRESH or subscriptions.broker.kafka.metadataRefresh must be between 10ms and 1h")
	}
	return nil
}

func resolveSubscriptionDelivery(f fileSubscriptions) (SubscriptionDeliveryConfig, error) {
	var d SubscriptionDeliveryConfig
	var err error
	if d.Timeout, err = subscriptionDuration("SUBSCRIPTIONS_DELIVERY_TIMEOUT", "subscriptions.delivery.timeout", f.Delivery.Timeout, 10*time.Second); err != nil {
		return d, err
	}
	d.AllowedEndpoints = append([]string{}, f.Delivery.AllowedEndpoints...)
	if raw := os.Getenv("SUBSCRIPTIONS_DELIVERY_ALLOWED_ENDPOINTS"); raw != "" {
		d.AllowedEndpoints = strings.Split(raw, ",")
	}
	for i, endpoint := range d.AllowedEndpoints {
		d.AllowedEndpoints[i] = strings.TrimSpace(endpoint)
		if !validAllowedSubscriptionEndpoint(d.AllowedEndpoints[i]) {
			return d, fmt.Errorf("invalid endpoint %q in SUBSCRIPTIONS_DELIVERY_ALLOWED_ENDPOINTS or subscriptions.delivery.allowedEndpoints", endpoint)
		}
	}
	if d.AllowPrivateNetworks, err = resolveBoolSetting(false, f.Delivery.AllowPrivateNetworks, "SUBSCRIPTIONS_DELIVERY_ALLOW_PRIVATE_NETWORKS"); err != nil {
		return d, err
	}
	d.Proxy = pick(os.Getenv("SUBSCRIPTIONS_DELIVERY_PROXY"), f.Delivery.Proxy)
	if d.Proxy != "" {
		if err := validateDeliveryProxyURL(d.Proxy); err != nil {
			return d, err
		}
	}
	r := &d.Retry
	rf := f.Delivery.Retry
	if r.MaxRetries, err = resolveIntTunable("SUBSCRIPTIONS_DELIVERY_RETRY_MAX_RETRIES", "subscriptions.delivery.retry.maxRetries", rf.MaxRetries, 5, 0, math.MaxInt-1); err != nil {
		return d, err
	}
	if r.InitialDelay, err = subscriptionDuration("SUBSCRIPTIONS_DELIVERY_RETRY_INITIAL_DELAY", "subscriptions.delivery.retry.initialDelay", rf.InitialDelay, time.Second); err != nil {
		return d, err
	}
	if r.Multiplier, err = subscriptionFloat("SUBSCRIPTIONS_DELIVERY_RETRY_MULTIPLIER", "subscriptions.delivery.retry.multiplier", rf.Multiplier, 2, 1, math.MaxFloat64); err != nil {
		return d, err
	}
	if r.MaxDelay, err = subscriptionDuration("SUBSCRIPTIONS_DELIVERY_RETRY_MAX_DELAY", "subscriptions.delivery.retry.maxDelay", rf.MaxDelay, 16*time.Second); err != nil {
		return d, err
	}
	if r.MaxDelay < r.InitialDelay {
		return d, fmt.Errorf("SUBSCRIPTIONS_DELIVERY_RETRY_MAX_DELAY or subscriptions.delivery.retry.maxDelay must be at least initialDelay")
	}
	r.Jitter, err = subscriptionFloat("SUBSCRIPTIONS_DELIVERY_RETRY_JITTER", "subscriptions.delivery.retry.jitter", rf.Jitter, 0.2, 0, 1)
	return d, err
}

func validAllowedSubscriptionEndpoint(entry string) bool {
	if entry == "" {
		return false
	}
	if net.ParseIP(entry) != nil {
		return true
	}
	if _, _, err := net.ParseCIDR(entry); err == nil {
		return true
	}
	host := strings.TrimPrefix(entry, "*.")
	if host == "" || len(host) > 253 || strings.Contains(host, "*") || strings.ContainsAny(host, ":/@") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if r != '-' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
				return false
			}
		}
	}
	return true
}

func validateDeliveryProxyURL(raw string) error {
	// Never echo the raw URL or url.Parse error because proxy URLs may carry credentials.
	if strings.TrimSpace(raw) != raw {
		return fmt.Errorf("invalid SUBSCRIPTIONS_DELIVERY_PROXY or subscriptions.delivery.proxy: must be an http or https URL with a host")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Hostname() == "" {
		return fmt.Errorf("invalid SUBSCRIPTIONS_DELIVERY_PROXY or subscriptions.delivery.proxy: must be an http or https URL with a host")
	}
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("invalid SUBSCRIPTIONS_DELIVERY_PROXY or subscriptions.delivery.proxy: invalid port")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("invalid SUBSCRIPTIONS_DELIVERY_PROXY or subscriptions.delivery.proxy: invalid port")
		}
	}
	return nil
}

func subscriptionDuration(envVar, fileKey, raw string, def time.Duration) (time.Duration, error) {
	d, err := resolveTimeout(envVar, fileKey, raw, def)
	if err == nil && d == 0 {
		err = fmt.Errorf("%s or %s must be positive", envVar, fileKey)
	}
	return d, err
}

func subscriptionFloat(envVar, fileKey string, fileVal *float64, def, min, max float64) (float64, error) {
	v, source := def, fileKey
	if raw := os.Getenv(envVar); raw != "" {
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid %s %q: must be a number: %w", envVar, raw, err)
		}
		v, source = parsed, envVar
	} else if fileVal != nil {
		v = *fileVal
	}
	if math.IsNaN(v) || v < min || v > max {
		return 0, fmt.Errorf("%s (%g) out of range: must be between %g and %g", source, v, min, max)
	}
	return v, nil
}
