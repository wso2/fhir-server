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

package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"
	goplugin "github.com/hashicorp/go-plugin"
)

const processPipeTimeout = time.Second

type pluginProcess struct {
	client    *goplugin.Client
	runner    *pluginRunner
	socketDir string
}

func (p *pluginProcess) stop(ctx context.Context, graceful func() error) error {
	done := make(chan error, 1)
	go func() {
		var err error
		if graceful != nil {
			err = graceful()
		}
		p.client.Kill()
		if p.socketDir != "" && (p.runner == nil || p.runner.ID() == "") {
			_ = os.Remove(p.socketDir)
		}
		done <- err
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		var killErr error
		if p.runner != nil {
			killErr = p.runner.Kill(context.Background())
		}
		// Wait briefly for client.Kill() to close the conn, reap the child, and remove socketDir.
		timer := time.NewTimer(processPipeTimeout)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
		return fmt.Errorf("terminate broker plugin: %w", errors.Join(ctx.Err(), killErr))
	}
}

type pluginRunner struct {
	cmd          *exec.Cmd
	stdout       *io.PipeReader
	stdoutWriter *io.PipeWriter
	stderr       *pluginLogWriter
	done         chan struct{}
	waitErr      error
}

func newPluginRunner(cmd *exec.Cmd, logger hclog.Logger) *pluginRunner {
	stdout, writer := io.Pipe()
	stderr := &pluginLogWriter{logger: logger}
	cmd.Stdout = writer
	cmd.Stderr = stderr
	cmd.WaitDelay = processPipeTimeout
	return &pluginRunner{cmd: cmd, stdout: stdout, stdoutWriter: writer, stderr: stderr, done: make(chan struct{})}
}

func (r *pluginRunner) Start(_ context.Context) error {
	if err := r.cmd.Start(); err != nil {
		_ = r.stdoutWriter.Close()
		return err
	}
	go func() {
		r.waitErr = r.cmd.Wait()
		r.stderr.flush()
		_ = r.stdoutWriter.Close()
		close(r.done)
	}()
	return nil
}

func (r *pluginRunner) Wait(ctx context.Context) error {
	select {
	case <-r.done:
		return r.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *pluginRunner) Kill(_ context.Context) error {
	_ = r.stdoutWriter.Close()
	if r.cmd.Process == nil {
		return nil
	}
	err := r.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func (r *pluginRunner) ID() string {
	if r.cmd.Process == nil {
		return ""
	}
	return strconv.Itoa(r.cmd.Process.Pid)
}

func (r *pluginRunner) Name() string { return r.cmd.Path }

func (r *pluginRunner) Diagnose(_ context.Context) string { return "" }

func (r *pluginRunner) Stdout() io.ReadCloser { return r.stdout }

// go-plugin's stderr parser assumes reserved JSON fields are strings.
func (r *pluginRunner) Stderr() io.ReadCloser { return io.NopCloser(strings.NewReader("")) }

func (r *pluginRunner) PluginToHost(network, address string) (string, string, error) {
	return network, address, nil
}

func (r *pluginRunner) HostToPlugin(network, address string) (string, string, error) {
	return network, address, nil
}
