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

// Package plugin hosts external message brokers over hashicorp/go-plugin.
package plugin

import (
	"errors"

	"github.com/wso2/fhir-server/internal/broker"
)

// Open starts the broker plugin binary at path, configures it with cfg, and
// returns a Broker backed by the plugin process.
func Open(path string, cfg map[string]any) (broker.Broker, error) {
	return nil, errors.New("broker plugin: not implemented")
}
