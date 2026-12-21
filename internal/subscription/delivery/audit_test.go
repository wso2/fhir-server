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
	"os"
	"path/filepath"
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

func TestAuditFilePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "audit.log")
	a, err := newAuditFile(path, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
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
}

func TestAuditAppendConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	a, err := newAuditFile(path, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := a.Append(context.Background(), []byte(strconv.Itoa(i)+"\n")); err != nil {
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

func TestAuditAppendHonoursCanceledContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	a, err := newAuditFile(path, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.Append(ctx, []byte("x\n")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Append err = %v, want context.Canceled", err)
	}
	if data, _ := os.ReadFile(path); len(data) != 0 {
		t.Fatalf("audit file = %q, want empty", data)
	}
}
