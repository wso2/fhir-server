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

package exportstore

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestLocal_FileIsVisibleOnlyAfterCommit(t *testing.T) {
	ctx := context.Background()
	l, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := Key("default", "job1", "f1")

	w, err := l.Create(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("{\"resourceType\":\"Patient\"}\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Open(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open before Commit: err = %v, want ErrNotFound", err)
	}
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}

	f, err := l.Open(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	if string(b) != "{\"resourceType\":\"Patient\"}\n" || f.Size() != int64(len(b)) {
		t.Errorf("content = %q, size = %d", b, f.Size())
	}
}

func TestLocal_AbortLeavesNothing(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	l, _ := NewLocal(dir)
	w, err := l.Create(ctx, Key("default", "job1", "f1"))
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("x\n"))
	if err := w.Abort(); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "default", "job1"))
	if len(entries) != 0 {
		t.Errorf("aborted write left %d entries", len(entries))
	}
}

func TestLocal_DeleteJobRemovesOnlyThatJob(t *testing.T) {
	ctx := context.Background()
	l, _ := NewLocal(t.TempDir())
	for _, k := range []string{Key("default", "job1", "a"), Key("default", "job2", "b")} {
		w, _ := l.Create(ctx, k)
		w.Commit()
	}
	if err := l.DeleteJob(ctx, "default", "job1"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Open(ctx, Key("default", "job1", "a")); !errors.Is(err, ErrNotFound) {
		t.Errorf("job1 file still there: %v", err)
	}
	if f, err := l.Open(ctx, Key("default", "job2", "b")); err != nil {
		t.Errorf("job2 file removed: %v", err)
	} else {
		f.Close()
	}
}

func TestLocal_RejectsEscapingKeys(t *testing.T) {
	l, _ := NewLocal(t.TempDir())
	for _, k := range []string{"../x", "/etc/passwd", "a/../../b", `a\b`, "", "a//b", "a/./b"} {
		if _, err := l.Create(context.Background(), k); err == nil {
			t.Errorf("Create(%q) succeeded, want error", k)
		}
	}
}

// tenant.Valid accepts ids with consecutive dots; their keys must work.
func TestLocal_TenantWithDots(t *testing.T) {
	ctx := context.Background()
	l, _ := NewLocal(t.TempDir())
	key := Key("clinic..east", "job1", "f1")
	w, err := l.Create(ctx, key)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := w.Commit(); err != nil {
		t.Fatal(err)
	}
	if f, err := l.Open(ctx, key); err != nil {
		t.Errorf("Open: %v", err)
	} else {
		f.Close()
	}
	if err := l.DeleteJob(ctx, "clinic..east", "job1"); err != nil {
		t.Errorf("DeleteJob: %v", err)
	}
}

func TestLocal_DeleteRemovesFileAndEmptyDir(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	l, _ := NewLocal(dir)
	key := Key("default", "job1", "f1")
	w, _ := l.Create(ctx, key)
	w.Commit()
	if err := l.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "default", "job1")); !os.IsNotExist(err) {
		t.Errorf("job directory left behind: %v", err)
	}
	if err := l.Delete(ctx, key); err != nil {
		t.Errorf("deleting a missing file: %v", err)
	}
}
