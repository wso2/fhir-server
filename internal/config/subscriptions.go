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
	"os"
	"regexp"
	"strings"
	"time"
)

type SubscriptionsConfig struct {
	Enabled             bool
	DeleteNotifications bool
	Broker              SubscriptionBrokerConfig
	Topics              SubscriptionNames
	ConsumerGroups      SubscriptionNames
}

type SubscriptionBrokerConfig struct {
	Type  string
	Kafka KafkaConfig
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

type fileSubscriptions struct {
	Enabled             *bool `yaml:"enabled"`
	DeleteNotifications *bool `yaml:"deleteNotifications"`
	Broker              struct {
		Type  string    `yaml:"type"`
		Kafka fileKafka `yaml:"kafka"`
	} `yaml:"broker"`
	Topics         SubscriptionNames `yaml:"topics"`
	ConsumerGroups SubscriptionNames `yaml:"consumerGroups"`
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
		f.Broker.Type, "kafka", []string{"kafka"}); err != nil {
		return s, err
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
	return s, validateSubscriptionNames(s)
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

func subscriptionDuration(envVar, fileKey, raw string, def time.Duration) (time.Duration, error) {
	d, err := resolveTimeout(envVar, fileKey, raw, def)
	if err == nil && d == 0 {
		err = fmt.Errorf("%s or %s must be positive", envVar, fileKey)
	}
	return d, err
}
