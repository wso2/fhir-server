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
	"bytes"
	"encoding/json"

	"github.com/hashicorp/go-hclog"
)

const maxPluginLogBytes = 64 << 10

type pluginLogWriter struct {
	logger    hclog.Logger
	line      []byte
	truncated bool
}

func (w *pluginLogWriter) Write(p []byte) (int, error) {
	size := len(p)
	for len(p) > 0 {
		line, rest, complete := bytes.Cut(p, []byte{'\n'})
		remaining := maxPluginLogBytes - len(w.line)
		w.line = append(w.line, line[:min(len(line), remaining)]...)
		w.truncated = w.truncated || len(line) > remaining
		if complete {
			w.flush()
		}
		p = rest
	}
	return size, nil
}

func (w *pluginLogWriter) flush() {
	line := bytes.TrimRight(w.line, "\r")
	switch {
	case len(line) == 0:
	case w.truncated:
		w.logger.Debug(string(line), "truncated", true)
	case !w.logJSON(line):
		w.logger.Debug(string(line))
	}
	w.line = w.line[:0]
	w.truncated = false
}

func (w *pluginLogWriter) logJSON(line []byte) bool {
	var fields map[string]any
	if err := json.Unmarshal(line, &fields); err != nil {
		return false
	}
	rawLevel, ok := fields["@level"].(string)
	if !ok {
		return false
	}
	level := hclog.LevelFromString(rawLevel)
	msg, ok := fields["@message"].(string)
	if !ok || level < hclog.Trace || level > hclog.Error {
		return false
	}

	args := make([]any, 0, len(fields)*2)
	for key, value := range fields {
		switch key {
		case "@level", "@message":
			continue
		case "@timestamp":
			key = "timestamp"
		}
		args = append(args, key, value)
	}
	w.logger.Log(level, msg, args...)
	return true
}
