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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/hashicorp/go-hclog"
	goplugin "github.com/hashicorp/go-plugin"
	"github.com/hashicorp/go-plugin/runner"
	"google.golang.org/grpc"

	"github.com/wso2/fhir-server/internal/broker"
	"github.com/wso2/fhir-server/pkg/brokerplugin"
	"github.com/wso2/fhir-server/pkg/brokerplugin/brokerpb"
)

const configureTimeout = 30 * time.Second

// Open starts the broker plugin binary at path, passes cfg to its Configure
// RPC as JSON, and returns a Broker backed by the plugin subprocess.
func Open(path string, cfg map[string]any) (broker.Broker, error) {
	return OpenWithChecksum(path, cfg, "")
}

func OpenWithChecksum(path string, cfg map[string]any, checksum string) (broker.Broker, error) {
	return openPlugin(path, cfg, checksum, slog.Default())
}

func openPlugin(path string, cfg map[string]any, checksum string, logger *slog.Logger) (broker.Broker, error) {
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

	secure, err := pluginChecksum(checksum)
	if err != nil {
		return nil, err
	}

	if logger == nil {
		logger = slog.Default()
	}
	level := hclog.Info
	if logger.Enabled(context.Background(), slog.LevelDebug) {
		level = hclog.Debug
	}
	// hclog lines, including their level tag and fields, arrive as one slog Info message.
	log := hclog.FromStandardLogger(slog.NewLogLogger(logger.Handler(), slog.LevelInfo), &hclog.LoggerOptions{Level: level})
	process := &pluginProcess{}
	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig: brokerplugin.Handshake,
		Plugins: goplugin.PluginSet{
			brokerplugin.PluginName: &clientPlugin{},
		},
		SkipHostEnv: true,
		RunnerFunc: func(l hclog.Logger, spec *exec.Cmd, socketDir string) (runner.Runner, error) {
			process.socketDir = socketDir
			cmd := exec.Command(path)
			if cmd.Err != nil {
				return nil, cmd.Err
			}
			if err := verifyExecutable(secure, cmd.Path); err != nil {
				return nil, err
			}
			cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, spec.Env...)
			cmd.Stdin = spec.Stdin
			process.runner = newPluginRunner(cmd, l.Named(filepath.Base(path)))
			return process.runner, nil
		},
		SyncStderr: &pluginLogWriter{logger: log.Named(filepath.Base(path))},
		GRPCDialOptions: []grpc.DialOption{grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(brokerplugin.MaxMessageBytes),
			grpc.MaxCallSendMsgSize(brokerplugin.MaxMessageBytes),
		)},
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		Logger:           log,
		AutoMTLS:         true,
	})

	process.client = client
	opened := false
	defer func() {
		if !opened {
			ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
			defer cancel()
			if err := process.stop(ctx, nil); err != nil {
				log.Warn("clean up broker plugin", "err", err)
			}
		}
	}()

	rpcClient, err := client.Client()
	if err != nil {
		return nil, fmt.Errorf("start broker plugin %q: %w", path, err)
	}

	raw, err := rpcClient.Dispense(brokerplugin.PluginName)
	if err != nil {
		return nil, fmt.Errorf("dispense broker plugin %q: %w", path, err)
	}

	grpcClient, ok := raw.(brokerpb.BrokerClient)
	if !ok {
		return nil, fmt.Errorf("unexpected plugin client type %T", raw)
	}

	ctx, cancel := context.WithTimeout(context.Background(), configureTimeout)
	defer cancel()
	if _, err := grpcClient.Configure(ctx, &brokerpb.ConfigureRequest{ConfigJson: cfgJSON}); err != nil {
		return nil, fmt.Errorf("configure broker plugin %q: %w", path, err)
	}

	opened = true
	bCtx, bCancel := context.WithCancel(context.Background())
	return &pluginBroker{
		process: process,
		grpc:    grpcClient,
		ctx:     bCtx,
		cancel:  bCancel,
	}, nil
}

func pluginChecksum(raw string) (*goplugin.SecureConfig, error) {
	if raw == "" {
		return nil, nil
	}
	sum, err := hex.DecodeString(raw)
	if err != nil || len(sum) != sha256.Size {
		return nil, errors.New("subscriptions.broker.plugin.sha256 or SUBSCRIPTIONS_BROKER_PLUGIN_SHA256 must be a 64-digit hexadecimal digest")
	}
	return &goplugin.SecureConfig{Checksum: sum, Hash: sha256.New()}, nil
}

func verifyExecutable(checksum *goplugin.SecureConfig, path string) error {
	if checksum == nil {
		return nil
	}
	valid, err := checksum.Check(path)
	if err != nil {
		return fmt.Errorf("verify plugin checksum: %w", err)
	}
	if !valid {
		return goplugin.ErrChecksumsDoNotMatch
	}
	return nil
}
