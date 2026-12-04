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
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/wso2/fhir-server/internal/subscription"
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

// auditSink receives audit lines. Append must not return until the line is
// durable; that guarantee is what lets the handler ack after a failed audit.
type auditSink interface {
	Append(line []byte) error
	Close() error
}

// rotatingFile is a size-based rotating audit file. It fsyncs every append so
// an audited notification survives a crash; lumberjack is not used because it
// does not expose a sync.
type rotatingFile struct {
	mu         sync.Mutex
	path       string
	maxSize    int64
	maxBackups int

	f    *os.File
	size int64
}

func newRotatingFile(path string, maxSizeMB, maxBackups int) *rotatingFile {
	maxSize := int64(maxSizeMB) << 20
	if maxSize <= 0 {
		maxSize = 100 << 20
	}
	return &rotatingFile{path: path, maxSize: maxSize, maxBackups: maxBackups}
}

func (r *rotatingFile) Append(line []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		if err := r.open(); err != nil {
			return err
		}
	}
	if r.size+int64(len(line)) > r.maxSize {
		if err := r.rotate(); err != nil {
			return err
		}
	}
	n, err := r.f.Write(line)
	r.size += int64(n)
	if err != nil {
		return err
	}
	return r.f.Sync()
}

func (r *rotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

func (r *rotatingFile) open() error {
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	r.f = f
	r.size = info.Size()
	return nil
}

func (r *rotatingFile) rotate() error {
	if r.f != nil {
		if err := r.f.Close(); err != nil {
			return err
		}
		r.f = nil
		r.size = 0
	}
	for i := r.maxBackups; i >= 1; i-- {
		src := r.path
		if i > 1 {
			src = fmt.Sprintf("%s.%d", r.path, i-1)
		}
		dst := fmt.Sprintf("%s.%d", r.path, i)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if i == r.maxBackups {
			_ = os.Remove(dst)
		}
		_ = os.Rename(src, dst)
	}
	return r.open()
}
