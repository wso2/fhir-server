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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
	Append(ctx context.Context, line []byte) error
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
	log        *slog.Logger

	f         *os.File
	size      int64
	dirSynced bool

	syncDir      func(path string) error
	syncFile     func(f *os.File) error
	writeFile    func(f *os.File, p []byte) (int, error)
	truncateFile func(f *os.File, size int64) error
	renameFile   func(oldpath, newpath string) error
	chmodFile    func(f *os.File, mode os.FileMode) error
}

func newRotatingFile(path string, maxSizeMB, maxBackups int, log *slog.Logger) (*rotatingFile, error) {
	maxSize := int64(maxSizeMB) << 20
	if maxSize <= 0 {
		maxSize = 100 << 20
	}
	r := &rotatingFile{path: path, maxSize: maxSize, maxBackups: max(maxBackups, 0), log: log}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *rotatingFile) Append(ctx context.Context, line []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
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
	if !r.dirSynced {
		if err := r.syncParent(); err != nil {
			return err
		}
		r.dirSynced = true
	}
	previousSize := r.size
	n, err := r.write(line)
	r.size += int64(n)
	if err == nil && n != len(line) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if truncateErr := r.truncate(previousSize); truncateErr != nil {
			// Force a reopen on the next append so Stat + repairPartialTail recover the torn tail.
			closeErr := r.close()
			return errors.Join(err, fmt.Errorf("delivery: roll back partial audit write: %w", truncateErr), closeErr)
		}
		r.size = previousSize
		return err
	}
	if err := r.sync(); err != nil {
		truncateErr := r.truncate(previousSize)
		// Poison the handle so the next append reopens, restats, and repairs any unrolled tail.
		closeErr := r.close()
		if truncateErr != nil {
			return errors.Join(err, fmt.Errorf("delivery: roll back unsynced audit write: %w", truncateErr), closeErr)
		}
		return errors.Join(err, closeErr)
	}
	return nil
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
	if created {
		r.dirSynced = false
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
	r.chmodBackups()
	if err := r.repairPartialTail(); err != nil {
		_ = r.close()
		return err
	}
	if !r.dirSynced {
		if err := r.syncParent(); err != nil {
			_ = r.close()
			return err
		}
		r.dirSynced = true
	}
	return nil
}

func (r *rotatingFile) chmodBackups() {
	dir := filepath.Dir(r.path)
	prefix := filepath.Base(r.path) + "."
	entries, err := os.ReadDir(dir)
	if err != nil {
		r.logger().Warn("delivery: list audit backups", "dir", dir, "err", err)
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if n, err := strconv.Atoi(name[len(prefix):]); err != nil || n < 1 {
			continue
		}
		backup := filepath.Join(dir, name)
		if err := r.tightenBackup(backup); err != nil {
			r.logger().Warn("delivery: tighten audit backup permissions", "path", backup, "err", err)
		}
	}
}

func (r *rotatingFile) tightenBackup(path string) error {
	f, err := openBackupNoFollow(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || isSymlinkOpenError(err) {
			return nil
		}
		return err
	}
	if f == nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() == 0o600 {
		return nil
	}
	return r.chmod(f, 0o600)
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
	// Terminating a torn tail leaves that line unparseable; readers must skip invalid JSON lines.
	n, err := r.write([]byte{'\n'})
	r.size += int64(n)
	if err != nil {
		return err
	}
	return r.sync()
}

func (r *rotatingFile) rotate() error {
	if err := r.close(); err != nil {
		return err
	}
	r.dirSynced = false
	if r.maxBackups == 0 {
		if err := os.Remove(r.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return r.open()
	}
	// Move the active file aside first so a failed backup shift can restore it
	// instead of leaving the newest records unreachable.
	tmp := r.path + ".rotating"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := r.rename(r.path, tmp); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return r.open()
		}
		return err
	}
	restore := func() error { return r.rename(tmp, r.path) }
	if err := os.Remove(fmt.Sprintf("%s.%d", r.path, r.maxBackups)); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = restore()
		return err
	}
	for i := r.maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", r.path, i)
		dst := fmt.Sprintf("%s.%d", r.path, i+1)
		if err := r.rename(src, dst); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			_ = restore()
			return err
		}
	}
	if err := r.rename(tmp, fmt.Sprintf("%s.1", r.path)); err != nil {
		_ = restore()
		return err
	}
	return r.open()
}

func (r *rotatingFile) syncParent() error {
	if r.syncDir != nil {
		return r.syncDir(r.path)
	}
	return syncParentDir(r.path)
}

func (r *rotatingFile) sync() error {
	if r.syncFile != nil {
		return r.syncFile(r.f)
	}
	return r.f.Sync()
}

func (r *rotatingFile) write(p []byte) (int, error) {
	if r.writeFile != nil {
		return r.writeFile(r.f, p)
	}
	return r.f.Write(p)
}

func (r *rotatingFile) truncate(size int64) error {
	if r.truncateFile != nil {
		return r.truncateFile(r.f, size)
	}
	return r.f.Truncate(size)
}

func (r *rotatingFile) rename(oldpath, newpath string) error {
	if r.renameFile != nil {
		return r.renameFile(oldpath, newpath)
	}
	return os.Rename(oldpath, newpath)
}

func (r *rotatingFile) chmod(f *os.File, mode os.FileMode) error {
	if r.chmodFile != nil {
		return r.chmodFile(f, mode)
	}
	return f.Chmod(mode)
}

func (r *rotatingFile) logger() *slog.Logger {
	if r.log != nil {
		return r.log
	}
	return slog.Default()
}

func syncParentDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
