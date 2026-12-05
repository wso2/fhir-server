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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestNewRequiresWritableAuditPath(t *testing.T) {
	opts := testOptions()
	if _, err := New(opts, &fakeLookup{}, nil, nil); err == nil {
		t.Fatal("New accepted an empty audit path")
	}
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts.AuditPath = filepath.Join(parent, "audit.log")
	if _, err := New(opts, &fakeLookup{}, nil, nil); err == nil {
		t.Fatal("New accepted an unwritable audit path")
	}
}

func TestAuditPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "audit.log")
	r, err := newRotatingFile(path, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("audit mode = %#o, want 0600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("audit directory mode = %#o, want 0700", dirInfo.Mode().Perm())
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = newRotatingFile(path, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("reopened audit mode = %#o, want 0600", info.Mode().Perm())
	}
}

func TestAuditPermissionsTightensBackupsOnOpenAndRotate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	for _, suffix := range []string{".1", ".2"} {
		if err := os.WriteFile(path+suffix, []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path+suffix, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r, err := newRotatingFile(path, 1, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, suffix := range []string{".1", ".2"} {
		info, err := os.Stat(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("backup%s mode after open = %#o, want 0600", suffix, info.Mode().Perm())
		}
	}
	if err := os.Chmod(path+".1", 0o644); err != nil {
		t.Fatal(err)
	}
	r.maxSize = 2
	if err := r.Append(context.Background(), []byte("1\n")); err != nil {
		t.Fatal(err)
	}
	if err := r.Append(context.Background(), []byte("2\n")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path, path + ".1", path + ".2"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode after rotate = %#o, want 0600", name, info.Mode().Perm())
		}
	}
}

func TestRotatingFile(t *testing.T) {
	for _, backups := range []int{0, 2} {
		t.Run(strconv.Itoa(backups), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.log")
			r, err := newRotatingFile(path, 1, backups, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			r.maxSize = 2
			for i := 1; i <= 4; i++ {
				if err := r.Append(context.Background(), []byte(fmt.Sprintf("%d\n", i))); err != nil {
					t.Fatal(err)
				}
			}
			files, err := filepath.Glob(path + "*")
			if err != nil {
				t.Fatal(err)
			}
			var contents []string
			for _, name := range files {
				data, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				contents = append(contents, string(data))
			}
			want := []string{"4\n"}
			if backups == 2 {
				want = []string{"4\n", "3\n", "2\n"}
			}
			if !slices.Equal(contents, want) {
				t.Fatalf("contents = %q, want %q", contents, want)
			}
		})
	}
}

func TestOversizeRecordDoesNotRotateEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	r, err := newRotatingFile(path, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.maxSize = 2
	if err := r.Append(context.Background(), []byte("first\n")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "first\n" || r.size != 6 {
		t.Fatalf("audit = %q, size = %d", data, r.size)
	}
	if _, err := os.Stat(path + ".1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty file rotated: %v", err)
	}
}

func TestRotationPropagatesRenameErrors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
	})
	path := filepath.Join(dir, "audit.log")
	r, err := newRotatingFile(path, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.maxSize = 2
	if err := r.Append(context.Background(), []byte("1\n")); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		// With audit.log.1 absent, os.Remove gets ENOENT and os.Rename fails with EACCES.
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
	} else {
		r.renameFile = func(oldpath, newpath string) error {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrPermission}
		}
	}
	err = r.Append(context.Background(), []byte("2\n"))
	var linkErr *os.LinkError
	if !errors.As(err, &linkErr) || linkErr.Op != "rename" {
		t.Fatalf("rotation error = %v, want rename *os.LinkError", err)
	}
}

func TestRotationRenameFailureKeepsNewestRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	r, err := newRotatingFile(path, 2, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.maxSize = 2
	for _, line := range []string{"1\n", "2\n"} {
		if err := r.Append(context.Background(), []byte(line)); err != nil {
			t.Fatalf("append %q: %v", line, err)
		}
	}
	renamed := 0
	r.renameFile = func(oldpath, newpath string) error {
		renamed++
		if newpath == r.path+".1" && oldpath == r.path+".rotating" {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrPermission}
		}
		return os.Rename(oldpath, newpath)
	}
	if err := r.Append(context.Background(), []byte("3\n")); err == nil {
		t.Fatal("append across a failed rotation must return the rename error")
	}
	if renamed == 0 {
		t.Fatal("test did not exercise a rename failure")
	}
	active, err := os.ReadFile(r.path)
	if err != nil {
		t.Fatalf("active file: %v", err)
	}
	if string(active) != "2\n" {
		t.Fatalf("active file = %q, want the pre-rotation contents %q", active, "2\n")
	}
	r.renameFile = nil
	if err := r.Append(context.Background(), []byte("3\n")); err != nil {
		t.Fatalf("append after restoring rename: %v", err)
	}
	backup, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("newest backup: %v", err)
	}
	if string(backup) != "2\n" {
		t.Fatalf("newest backup = %q, want %q", backup, "2\n")
	}
}

func TestPartialTailRepair(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, []byte(`{"partial":`), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := newRotatingFile(path, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.Append(context.Background(), []byte("{\"ok\":true}\n")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"partial\":\n{\"ok\":true}\n"
	if string(data) != want {
		t.Fatalf("audit = %q, want %q", data, want)
	}
}

func TestAuditAppendConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	r, err := newRotatingFile(path, 1, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			line := []byte(strconv.Itoa(i) + "\n")
			if err := r.Append(context.Background(), line); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := bytes.Count(data, []byte("\n")); got != 64 {
		t.Fatalf("lines = %d, want 64", got)
	}
}

func TestRotationMissingSourceIsNotAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	r, err := newRotatingFile(path, 1, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.maxSize = 2
	if err := r.Append(context.Background(), []byte("1\n")); err != nil {
		t.Fatal(err)
	}
	if err := r.Append(context.Background(), []byte("2\n")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestAuditDirSyncRequiredAfterCreateFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	syncCalls := 0
	failSync := true
	r := &rotatingFile{
		path:       path,
		maxSize:    1 << 20,
		maxBackups: 1,
		syncDir: func(string) error {
			syncCalls++
			if failSync {
				return errors.New("dir fsync failed")
			}
			return nil
		},
	}
	defer r.Close()

	if err := r.open(); err == nil {
		t.Fatal("open succeeded despite dir fsync failure")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected file to exist after failed dir sync: %v", err)
	}
	if err := r.Append(context.Background(), []byte("{\"n\":1}\n")); err == nil {
		t.Fatal("Append succeeded while dir entry was still unsynced")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 0 {
		t.Fatalf("audit file written before dir sync succeeded: %q", data)
	}

	failSync = false
	if err := r.Append(context.Background(), []byte("{\"n\":1}\n")); err != nil {
		t.Fatalf("Append after dir sync recovery: %v", err)
	}
	if syncCalls != 3 {
		t.Fatalf("syncDir calls = %d, want 3", syncCalls)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\"n\":1}\n" {
		t.Fatalf("audit = %q", data)
	}
}

func TestAuditRotationDirSyncFailureClosesFileAndBlocksAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	r, err := newRotatingFile(path, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.maxSize = 2
	if err := r.Append(context.Background(), []byte("1\n")); err != nil {
		t.Fatal(err)
	}

	failSync := true
	r.syncDir = func(string) error {
		if failSync {
			return errors.New("dir fsync failed")
		}
		return nil
	}
	if err := r.Append(context.Background(), []byte("2\n")); err == nil {
		t.Fatal("Append succeeded despite dir sync failure on rotation")
	}
	if r.f != nil {
		t.Fatal("rotation dir sync failure left file open")
	}
	if err := r.Append(context.Background(), []byte("2\n")); err == nil {
		t.Fatal("retry Append succeeded while rotated dir entry was still unsynced")
	}

	failSync = false
	if err := r.Append(context.Background(), []byte("2\n")); err != nil {
		t.Fatalf("Append after dir sync recovery: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "2\n" {
		t.Fatalf("audit = %q, want 2\\n", data)
	}
}

func TestAuditAppendChecksContextAfterAcquiringLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	r, err := newRotatingFile(path, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- r.Append(ctx, []byte("{\"canceled\":true}\n"))
	}()
	cancel()
	r.mu.Unlock()

	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Append = %v, want context.Canceled", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 0 {
		t.Fatalf("canceled Append wrote %q", data)
	}
}

func TestAuditRollbackFailureClosesAndRepairsTailOnReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	r, err := newRotatingFile(path, 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	r.writeFile = func(f *os.File, p []byte) (int, error) {
		n, _ := f.Write(p[:5])
		return n, io.ErrShortWrite
	}
	r.truncateFile = func(*os.File, int64) error {
		return errors.New("truncate failed")
	}
	err = r.Append(context.Background(), []byte("{\"broken\":true}\n"))
	if err == nil || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Append = %v, want short write + rollback error", err)
	}
	if r.f != nil {
		t.Fatal("failed rollback left audit file open")
	}

	r.writeFile = nil
	r.truncateFile = nil
	if err := r.Append(context.Background(), []byte("{\"ok\":true}\n")); err != nil {
		t.Fatalf("Append after rollback reopen: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"bro\n{\"ok\":true}\n"
	if string(data) != want {
		t.Fatalf("audit = %q, want %q", data, want)
	}
	if r.size != int64(len(want)) {
		t.Fatalf("r.size = %d, want %d", r.size, len(want))
	}
}

func TestAuditChmodBackupsUnreadableDirDoesNotBlockAppend(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory mode 0300")
	}
	dir := filepath.Join(t.TempDir(), "writeonly")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
	})
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	path := filepath.Join(dir, "audit.log")
	r, err := newRotatingFile(path, 1, 2, log)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	if err := r.Append(context.Background(), []byte("{\"ok\":true}\n")); err != nil {
		t.Fatalf("Append with 0300 dir = %v, want nil", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\"ok\":true}\n" {
		t.Fatalf("audit = %q, want {\"ok\":true}\\n", data)
	}
	if !strings.Contains(logs.String(), "list audit backups") {
		t.Fatalf("expected warning log on unreadable dir, got %q", logs.String())
	}
}

func TestAuditChmodBackupsChmodErrorIsBestEffort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path+".1", []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path+".1", 0o644); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	r := &rotatingFile{
		path:       path,
		maxSize:    2,
		maxBackups: 2,
		log:        slog.New(slog.NewTextHandler(&logs, nil)),
		chmodFile: func(*os.File, os.FileMode) error {
			return os.ErrPermission
		},
	}
	defer r.Close()

	if err := r.open(); err != nil {
		t.Fatalf("open with backup chmod EPERM = %v, want nil", err)
	}
	if err := r.Append(context.Background(), []byte("1\n")); err != nil {
		t.Fatalf("first Append = %v", err)
	}
	if err := r.Append(context.Background(), []byte("2\n")); err != nil {
		t.Fatalf("Append across rotate with backup chmod EPERM = %v, want nil", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "2\n" {
		t.Fatalf("audit = %q, want 2\\n", data)
	}
	if !strings.Contains(logs.String(), "tighten audit backup permissions") {
		t.Fatalf("expected warning log on backup chmod failure, got %q", logs.String())
	}
}

func TestAuditChmodBackupsSkipsSymlinksAndUsesOpenedFD(t *testing.T) {
	t.Run("skips symlink and non-regular backup", func(t *testing.T) {
		dir := t.TempDir()
		victim := filepath.Join(dir, "victim.txt")
		if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(victim, 0o644); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "audit.log")
		symlinkBackup := path + ".1"
		if err := os.Symlink(victim, symlinkBackup); err != nil {
			t.Fatal(err)
		}
		dirBackup := path + ".2"
		if err := os.Mkdir(dirBackup, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dirBackup, 0o755); err != nil {
			t.Fatal(err)
		}
		regBackup := path + ".3"
		if err := os.WriteFile(regBackup, []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(regBackup, 0o644); err != nil {
			t.Fatal(err)
		}

		if f, err := openBackupNoFollow(symlinkBackup); f != nil {
			f.Close()
			t.Fatal("openBackupNoFollow followed symlink")
		} else if err != nil && !isSymlinkOpenError(err) {
			t.Fatalf("openBackupNoFollow(symlink) err = %v, want symlink error", err)
		}

		r, err := newRotatingFile(path, 1, 3, nil)
		if err != nil {
			t.Fatalf("newRotatingFile = %v", err)
		}
		defer r.Close()

		victimInfo, err := os.Stat(victim)
		if err != nil {
			t.Fatal(err)
		}
		if victimInfo.Mode().Perm() != 0o644 {
			t.Fatalf("symlink target mode = %#o, want 0644", victimInfo.Mode().Perm())
		}
		dirInfo, err := os.Stat(dirBackup)
		if err != nil {
			t.Fatal(err)
		}
		if dirInfo.Mode().Perm() != 0o755 {
			t.Fatalf("directory backup mode = %#o, want 0755", dirInfo.Mode().Perm())
		}
		regInfo, err := os.Stat(regBackup)
		if err != nil {
			t.Fatal(err)
		}
		if regInfo.Mode().Perm() != 0o600 {
			t.Fatalf("regular backup mode = %#o, want 0600", regInfo.Mode().Perm())
		}
	})

	t.Run("chmod acts on opened fd rather than path", func(t *testing.T) {
		dir := t.TempDir()
		victim := filepath.Join(dir, "victim.txt")
		if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(victim, 0o644); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "audit.log")
		backup := path + ".1"
		if err := os.WriteFile(backup, []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(backup, 0o644); err != nil {
			t.Fatal(err)
		}

		var fdMode os.FileMode
		r := &rotatingFile{
			path:       path,
			maxSize:    1 << 20,
			maxBackups: 1,
			chmodFile: func(f *os.File, mode os.FileMode) error {
				if err := os.Remove(backup); err != nil {
					return err
				}
				if err := os.Symlink(victim, backup); err != nil {
					return err
				}
				if err := f.Chmod(mode); err != nil {
					return err
				}
				info, err := f.Stat()
				if err != nil {
					return err
				}
				fdMode = info.Mode().Perm()
				return nil
			},
		}
		defer r.Close()

		if err := r.open(); err != nil {
			t.Fatalf("open = %v", err)
		}
		if fdMode != 0o600 {
			t.Fatalf("opened fd mode = %#o, want 0600", fdMode)
		}
		victimInfo, err := os.Stat(victim)
		if err != nil {
			t.Fatal(err)
		}
		if victimInfo.Mode().Perm() != 0o644 {
			t.Fatalf("symlink target mode = %#o, want 0644", victimInfo.Mode().Perm())
		}
	})
}

func TestAuditSyncFailureTruncatesAndClosesHandle(t *testing.T) {
	t.Run("truncates and poisons handle", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "audit.log")
		r, err := newRotatingFile(path, 1, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		if err := r.Append(context.Background(), []byte("{\"n\":1}\n")); err != nil {
			t.Fatal(err)
		}
		syncErr := errors.New("fsync failed")
		r.syncFile = func(*os.File) error { return syncErr }

		err = r.Append(context.Background(), []byte("{\"n\":2}\n"))
		if !errors.Is(err, syncErr) {
			t.Fatalf("Append = %v, want %v", err, syncErr)
		}
		if r.f != nil {
			t.Fatal("failed fsync left audit file handle open")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "{\"n\":1}\n" {
			t.Fatalf("audit after failed fsync = %q, want {\"n\":1}\\n", data)
		}

		r.syncFile = nil
		if err := r.Append(context.Background(), []byte("{\"n\":2}\n")); err != nil {
			t.Fatalf("Append after fsync recovery = %v", err)
		}
		data, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "{\"n\":1}\n{\"n\":2}\n"
		if string(data) != want {
			t.Fatalf("audit after recovery = %q, want %q", data, want)
		}
		if r.size != int64(len(want)) {
			t.Fatalf("r.size = %d, want %d", r.size, len(want))
		}
	})

	t.Run("rollback failure still closes and repairs tail on reopen", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "audit.log")
		r, err := newRotatingFile(path, 1, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		syncErr := errors.New("fsync failed")
		truncateErr := errors.New("truncate failed")
		r.syncFile = func(*os.File) error { return syncErr }
		r.truncateFile = func(*os.File, int64) error { return truncateErr }

		err = r.Append(context.Background(), []byte("{\"unsynced\":1"))
		if !errors.Is(err, syncErr) || !errors.Is(err, truncateErr) {
			t.Fatalf("Append = %v, want both syncErr and truncateErr", err)
		}
		if r.f != nil {
			t.Fatal("failed fsync rollback left audit file handle open")
		}

		r.syncFile = nil
		r.truncateFile = nil
		if err := r.Append(context.Background(), []byte("{\"ok\":true}\n")); err != nil {
			t.Fatalf("Append after reopen = %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "{\"unsynced\":1\n{\"ok\":true}\n"
		if string(data) != want {
			t.Fatalf("audit = %q, want %q", data, want)
		}
		if r.size != int64(len(want)) {
			t.Fatalf("r.size = %d, want %d", r.size, len(want))
		}
	})
}
