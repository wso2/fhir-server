// Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
//
// Choreo Labs licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

// Package exportstore holds the NDJSON files written by Bulk Data $export jobs.
//
// Keys are "<tenant>/<job>/<file>.ndjson". A file becomes visible under its key
// only when its writer is committed, so a reader never sees a partial file and
// an interrupted write leaves nothing a manifest could point at.
package exportstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Storage is where export files live.
type Storage interface {
	// Create starts a new file at key. Nothing is visible at key until the
	// returned writer's Commit succeeds; Abort discards it.
	Create(ctx context.Context, key string) (Writer, error)
	// Open returns the committed file at key for reading.
	Open(ctx context.Context, key string) (File, error)
	// Delete removes the committed file at key; a missing file is not an error.
	Delete(ctx context.Context, key string) error
	// DeleteJob removes every file of one job, committed or not.
	DeleteJob(ctx context.Context, tenantID, jobID string) error
}

// Writer is one file being written.
type Writer interface {
	io.Writer
	// Commit flushes the file and makes it visible at its key.
	Commit() error
	// Abort discards the file. It is safe to call after Commit (no-op).
	Abort() error
}

// File is a committed file opened for reading.
type File interface {
	io.ReadSeekCloser
	Size() int64
	ModTime() time.Time
}

// Key is the storage key of one export file.
func Key(tenantID, jobID, fileID string) string {
	return tenantID + "/" + jobID + "/" + fileID + ".ndjson"
}

// ErrNotFound is returned by Open when no committed file exists at key.
var ErrNotFound = errors.New("export file not found")

// Local stores files under a directory on the server's filesystem. It suits a
// single replica, or several replicas sharing one volume.
type Local struct {
	Dir string
}

// NewLocal returns a Local store rooted at dir, creating it if needed.
func NewLocal(dir string) (*Local, error) {
	if dir == "" {
		return nil, errors.New("export directory is empty")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create export directory: %w", err)
	}
	return &Local{Dir: dir}, nil
}

// path maps a key to a file under Dir, rejecting keys that would escape it.
// Components are checked whole, so a tenant id such as "clinic..east" (which
// tenant.Valid accepts) is fine while "..", "." and empty components are not.
func (l *Local) path(key string) (string, error) {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, `\`) {
		return "", fmt.Errorf("invalid export key %q", key)
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid export key %q", key)
		}
	}
	return filepath.Join(l.Dir, filepath.FromSlash(key)), nil
}

func (l *Local) Create(_ context.Context, key string) (Writer, error) {
	final, err := l.path(key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o750); err != nil {
		return nil, fmt.Errorf("create export job directory: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(final), filepath.Base(final)+".*.part")
	if err != nil {
		return nil, fmt.Errorf("create export file: %w", err)
	}
	return &localWriter{f: f, final: final}, nil
}

func (l *Local) Open(_ context.Context, key string) (File, error) {
	p, err := l.path(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &localFile{File: f, info: info}, nil
}

func (l *Local) Delete(_ context.Context, key string) error {
	p, err := l.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// The job directory may have been recreated just for this file; drop it
	// when it is empty again.
	_ = os.Remove(filepath.Dir(p))
	return nil
}

func (l *Local) DeleteJob(_ context.Context, tenantID, jobID string) error {
	dir, err := l.path(tenantID + "/" + jobID)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

type localWriter struct {
	f     *os.File
	final string
	done  bool
}

func (w *localWriter) Write(p []byte) (int, error) { return w.f.Write(p) }

func (w *localWriter) Commit() error {
	if w.done {
		return errors.New("export file already finished")
	}
	w.done = true
	if err := w.f.Close(); err != nil {
		os.Remove(w.f.Name())
		return err
	}
	if err := os.Rename(w.f.Name(), w.final); err != nil {
		os.Remove(w.f.Name())
		return err
	}
	return nil
}

func (w *localWriter) Abort() error {
	if w.done {
		return nil
	}
	w.done = true
	w.f.Close()
	return os.Remove(w.f.Name())
}

type localFile struct {
	*os.File
	info os.FileInfo
}

func (f *localFile) Size() int64        { return f.info.Size() }
func (f *localFile) ModTime() time.Time { return f.info.ModTime() }
