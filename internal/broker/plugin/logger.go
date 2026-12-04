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
	"context"
	"io"
	"log"
	"log/slog"
	"sync/atomic"

	"github.com/hashicorp/go-hclog"
)

const slogLevelTrace = slog.LevelDebug - 4

// slogHCLogger adapts go-plugin's hclog.Logger to Go's standard slog.Logger so
// plugin lifecycle and stderr logs flow through the server's structured logger.
type slogHCLogger struct {
	logger      *slog.Logger
	name        string
	impliedArgs []any
	level       *atomic.Int32
}

var _ hclog.Logger = (*slogHCLogger)(nil)

func newSlogHCLogger(logger *slog.Logger) *slogHCLogger {
	if logger == nil {
		logger = slog.Default()
	}
	lvl := &atomic.Int32{}
	// Allow Trace through hclog so the underlying slog handler controls filtering.
	lvl.Store(int32(hclog.Trace))
	return &slogHCLogger{
		logger: logger,
		level:  lvl,
	}
}

func (l *slogHCLogger) Log(level hclog.Level, msg string, args ...any) {
	if level == hclog.Off || level < l.GetLevel() {
		return
	}
	sl := toSlogLevel(level)
	if !l.logger.Enabled(context.Background(), sl) {
		return
	}
	if l.name != "" {
		args = append([]any{"plugin", l.name}, args...)
	}
	l.logger.Log(context.Background(), sl, msg, args...)
}

func (l *slogHCLogger) Trace(msg string, args ...any) { l.Log(hclog.Trace, msg, args...) }
func (l *slogHCLogger) Debug(msg string, args ...any) { l.Log(hclog.Debug, msg, args...) }
func (l *slogHCLogger) Info(msg string, args ...any)  { l.Log(hclog.Info, msg, args...) }
func (l *slogHCLogger) Warn(msg string, args ...any)  { l.Log(hclog.Warn, msg, args...) }
func (l *slogHCLogger) Error(msg string, args ...any) { l.Log(hclog.Error, msg, args...) }

func (l *slogHCLogger) IsTrace() bool { return l.enabled(hclog.Trace) }
func (l *slogHCLogger) IsDebug() bool { return l.enabled(hclog.Debug) }
func (l *slogHCLogger) IsInfo() bool  { return l.enabled(hclog.Info) }
func (l *slogHCLogger) IsWarn() bool  { return l.enabled(hclog.Warn) }
func (l *slogHCLogger) IsError() bool { return l.enabled(hclog.Error) }

func (l *slogHCLogger) enabled(level hclog.Level) bool {
	if level < l.GetLevel() {
		return false
	}
	return l.logger.Enabled(context.Background(), toSlogLevel(level))
}

func (l *slogHCLogger) ImpliedArgs() []any {
	return append([]any(nil), l.impliedArgs...)
}

func (l *slogHCLogger) With(args ...any) hclog.Logger {
	combined := make([]any, 0, len(l.impliedArgs)+len(args))
	combined = append(combined, l.impliedArgs...)
	combined = append(combined, args...)
	return &slogHCLogger{
		logger:      l.logger.With(args...),
		name:        l.name,
		impliedArgs: combined,
		level:       l.level,
	}
}

func (l *slogHCLogger) Name() string { return l.name }

func (l *slogHCLogger) Named(name string) hclog.Logger {
	full := name
	if l.name != "" && name != "" {
		full = l.name + "." + name
	} else if l.name != "" {
		full = l.name
	}
	return l.ResetNamed(full)
}

func (l *slogHCLogger) ResetNamed(name string) hclog.Logger {
	return &slogHCLogger{
		logger:      l.logger,
		name:        name,
		impliedArgs: l.impliedArgs,
		level:       l.level,
	}
}

func (l *slogHCLogger) SetLevel(level hclog.Level) {
	l.level.Store(int32(level))
}

func (l *slogHCLogger) GetLevel() hclog.Level {
	return hclog.Level(l.level.Load())
}

func (l *slogHCLogger) StandardLogger(opts *hclog.StandardLoggerOptions) *log.Logger {
	if opts == nil {
		opts = &hclog.StandardLoggerOptions{}
	}
	return log.New(l.StandardWriter(opts), "", 0)
}

func (l *slogHCLogger) StandardWriter(opts *hclog.StandardLoggerOptions) io.Writer {
	level := hclog.Info
	if opts != nil && opts.ForceLevel != hclog.NoLevel {
		level = opts.ForceLevel
	}
	return &slogWriter{logger: l, level: level}
}

type slogWriter struct {
	logger *slogHCLogger
	level  hclog.Level
}

func (w *slogWriter) Write(p []byte) (int, error) {
	msg := string(bytes.TrimRight(p, "\r\n"))
	if msg != "" {
		w.logger.Log(w.level, msg)
	}
	return len(p), nil
}

func toSlogLevel(level hclog.Level) slog.Level {
	switch level {
	case hclog.Trace:
		return slogLevelTrace
	case hclog.Debug:
		return slog.LevelDebug
	case hclog.Info, hclog.NoLevel:
		return slog.LevelInfo
	case hclog.Warn:
		return slog.LevelWarn
	case hclog.Error:
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
