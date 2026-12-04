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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"time"

	goplugin "github.com/hashicorp/go-plugin"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/pkg/brokerplugin"
	"github.com/wso2/fhir-server/pkg/brokerplugin/brokerpb"
)

const configureTimeout = 30 * time.Second

// Open starts the broker plugin binary at path, passes cfg to its Configure
// RPC as JSON, and returns a Broker backed by the plugin subprocess.
func Open(path string, cfg map[string]any) (broker.Broker, error) {
	return openWithLogger(path, cfg, slog.Default())
}

func openWithLogger(path string, cfg map[string]any, logger *slog.Logger) (broker.Broker, error) {
	if path == "" {
		return nil, errors.New("broker plugin path must not be empty")
	}

	var cfgJSON []byte
	if cfg != nil {
		var err error
		cfgJSON, err = json.Marshal(cfg)
		if err != nil {
			return nil, fmt.Errorf("encode broker plugin config: %w", err)
		}
	} else {
		cfgJSON = []byte("{}")
	}

	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig: brokerplugin.Handshake,
		Plugins: goplugin.PluginSet{
			brokerplugin.PluginName: &clientPlugin{},
		},
		Cmd:              exec.Command(path),
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		Logger:           newSlogHCLogger(logger),
		AutoMTLS:         true,
	})

	rpcClient, err := client.Client()
	if err != nil {
		client.Kill()
		return nil, fmt.Errorf("start broker plugin %q: %w", path, err)
	}

	raw, err := rpcClient.Dispense(brokerplugin.PluginName)
	if err != nil {
		client.Kill()
		return nil, fmt.Errorf("dispense broker plugin %q: %w", path, err)
	}

	grpcClient, ok := raw.(brokerpb.BrokerClient)
	if !ok {
		client.Kill()
		return nil, fmt.Errorf("unexpected plugin client type %T", raw)
	}

	ctx, cancel := context.WithTimeout(context.Background(), configureTimeout)
	defer cancel()
	if _, err := grpcClient.Configure(ctx, &brokerpb.ConfigureRequest{ConfigJson: cfgJSON}); err != nil {
		client.Kill()
		return nil, fmt.Errorf("configure broker plugin %q: %w", path, err)
	}

	bCtx, bCancel := context.WithCancel(context.Background())
	return &pluginBroker{
		client: client,
		grpc:   grpcClient,
		ctx:    bCtx,
		cancel: bCancel,
	}, nil
}
