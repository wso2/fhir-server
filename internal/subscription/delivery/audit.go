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

package delivery

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/wso2/fhir-server/internal/subscription"
	"gopkg.in/natefinch/lumberjack.v2"
)

// auditRecord is one JSON line appended when a notification cannot be
// delivered. Job carries the full DeliveryJob so the failed notification can
// be replayed.
type auditRecord struct {
	Time           time.Time                `json:"time"`
	Tenant         string                   `json:"tenant"`
	SubscriptionID string                   `json:"subscriptionId"`
	ResourceType   string                   `json:"resourceType"`
	ID             string                   `json:"id"`
	VersionID      int64                    `json:"versionId"`
	Op             subscription.Op          `json:"op"`
	Endpoint       string                   `json:"endpoint"`
	Attempts       int                      `json:"attempts"`
	LastStatus     int                      `json:"lastStatus"`
	LastError      string                   `json:"lastError"`
	Job            subscription.DeliveryJob `json:"job"`
}

type malformedAuditRecord struct {
	Time           time.Time `json:"time"`
	Topic          string    `json:"topic"`
	Partition      int32     `json:"partition"`
	Offset         int64     `json:"offset"`
	Error          string    `json:"error"`
	RawValueBase64 string    `json:"rawValueBase64"`
}

// auditSink receives audit lines; the handler acks the message once Append returns.
type auditSink interface {
	Append(ctx context.Context, line []byte) error
	Close() error
}

// auditFile appends audit lines to a size-rotated file. Writes reach the OS but are not fsynced.
type auditFile struct {
	l *lumberjack.Logger
}

// Fixed caps bound the audit file to about 600 MB; lumberjack's default would keep every backup.
const (
	auditMaxSizeMB  = 100
	auditMaxBackups = 5
)

func newAuditFile(path string) (*auditFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	a := &auditFile{l: &lumberjack.Logger{Filename: path, MaxSize: auditMaxSizeMB, MaxBackups: auditMaxBackups}}
	// lumberjack opens lazily; an empty write surfaces a bad path at startup.
	if _, err := a.l.Write(nil); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *auditFile) Append(ctx context.Context, line []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := a.l.Write(line)
	return err
}

func (a *auditFile) Close() error { return a.l.Close() }
