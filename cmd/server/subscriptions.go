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

package main

import (
	"fmt"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/internal/broker/kafka"
	brokerplugin "github.com/wso2/fhir-server/internal/broker/plugin"
	"github.com/wso2/fhir-server/internal/config"
)

func openSubscriptionBroker(cfg config.SubscriptionBrokerConfig) (broker.Broker, error) {
	switch cfg.Type {
	case "kafka":
		return kafka.New(cfg.Kafka)
	case "plugin":
		b, err := brokerplugin.OpenWithChecksum(cfg.Plugin.Path, cfg.Plugin.Config, cfg.Plugin.SHA256)
		if err != nil {
			return nil, fmt.Errorf("open subscription broker plugin: %w", err)
		}
		return b, nil
	default:
		return nil, fmt.Errorf("unsupported subscription broker type %q", cfg.Type)
	}
}
