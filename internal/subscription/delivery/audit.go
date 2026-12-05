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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

type malformedAuditRecord struct {
	Time           time.Time `json:"time"`
	Topic          string    `json:"topic"`
	Partition      int32     `json:"partition"`
	Offset         int64     `json:"offset"`
	Error          string    `json:"error"`
	RawValueBase64 string    `json:"rawValueBase64"`
}

// auditSink receives audit lines. Append must not return until the line is
// durable; that guarantee is what lets the handler ack after a failed delivery.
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

func newRotatingFile(path string, maxSizeMB, maxBackups int) (*rotatingFile, error) {
	maxSize := int64(maxSizeMB) << 20
	if maxSize <= 0 {
		maxSize = 100 << 20
	}
	r := &rotatingFile{path: path, maxSize: maxSize, maxBackups: max(maxBackups, 0)}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *rotatingFile) Append(line []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		if err := r.open(); err != nil {
			return err
		}
	}
	if r.size > 0 && r.size+int64(len(line)) > r.maxSize {
		if err := r.rotate(); err != nil {
			return err
		}
	}
	previousSize := r.size
	n, err := r.f.Write(line)
	r.size += int64(n)
	if err == nil && n != len(line) {
		err = io.ErrShortWrite
	}
	if err != nil {
		r.size = previousSize
		if truncateErr := r.f.Truncate(previousSize); truncateErr != nil {
			return errors.Join(err, fmt.Errorf("delivery: roll back partial audit write: %w", truncateErr))
		}
		return err
	}
	return r.f.Sync()
}

func (r *rotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.close()
}

func (r *rotatingFile) close() error {
	if r.f == nil {
		r.size = 0
		return nil
	}
	err := r.f.Close()
	r.f = nil
	r.size = 0
	return err
}

func (r *rotatingFile) open() error {
	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_, statErr := os.Stat(r.path)
	created := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !created {
		return statErr
	}
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	r.f = f
	r.size = info.Size()
	if err := r.repairPartialTail(); err != nil {
		r.close()
		return err
	}
	if created {
		if err := syncParentDir(r.path); err != nil {
			r.close()
			return err
		}
	}
	return nil
}

func (r *rotatingFile) repairPartialTail() error {
	if r.size == 0 {
		return nil
	}
	last := []byte{0}
	if _, err := r.f.ReadAt(last, r.size-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}
	n, err := r.f.Write([]byte{'\n'})
	r.size += int64(n)
	if err != nil {
		return err
	}
	return r.f.Sync()
}

func (r *rotatingFile) rotate() error {
	if err := r.close(); err != nil {
		return err
	}
	if r.maxBackups == 0 {
		if err := os.Remove(r.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return r.open()
	}
	for i := r.maxBackups; i >= 1; i-- {
		src := r.path
		if i > 1 {
			src = fmt.Sprintf("%s.%d", r.path, i-1)
		}
		dst := fmt.Sprintf("%s.%d", r.path, i)
		if i == r.maxBackups {
			if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := os.Rename(src, dst); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
	}
	if err := r.open(); err != nil {
		return err
	}
	return syncParentDir(r.path)
}

func syncParentDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
