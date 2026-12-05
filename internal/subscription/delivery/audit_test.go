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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	r, err := newRotatingFile(path, 1, 1)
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
	r, err = newRotatingFile(path, 1, 1)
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

func TestRotatingFile(t *testing.T) {
	for _, backups := range []int{0, 2} {
		t.Run(strconv.Itoa(backups), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.log")
			r, err := newRotatingFile(path, 1, backups)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			r.maxSize = 2
			for i := 1; i <= 4; i++ {
				if err := r.Append([]byte(fmt.Sprintf("%d\n", i))); err != nil {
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
	r, err := newRotatingFile(path, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.maxSize = 2
	if err := r.Append([]byte("first\n")); err != nil {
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
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.Mkdir(path+".1", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path+".1", "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := newRotatingFile(path, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.maxSize = 2
	if err := r.Append([]byte("1\n")); err != nil {
		t.Fatal(err)
	}
	if err := r.Append([]byte("2\n")); err == nil {
		t.Fatal("rotation succeeded despite a backup rename failure")
	}
}

func TestPartialTailRepair(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	if err := os.WriteFile(path, []byte(`{"partial":`), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := newRotatingFile(path, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.Append([]byte("{\"ok\":true}\n")); err != nil {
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
	r, err := newRotatingFile(path, 1, 2)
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
			if err := r.Append(line); err != nil {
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
	r, err := newRotatingFile(path, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.maxSize = 2
	if err := r.Append([]byte("1\n")); err != nil {
		t.Fatal(err)
	}
	if err := r.Append([]byte("2\n")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
