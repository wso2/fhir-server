//go:build unix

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
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestAuditChmodBackupsSkipsFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.log")
	fifoBackup := path + ".1"
	if err := syscall.Mkfifo(fifoBackup, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fifoBackup, 0o644); err != nil {
		t.Fatal(err)
	}
	regBackup := path + ".2"
	if err := os.WriteFile(regBackup, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(regBackup, 0o644); err != nil {
		t.Fatal(err)
	}

	type result struct {
		r   *rotatingFile
		err error
	}
	done := make(chan result, 1)
	go func() {
		r, err := newRotatingFile(path, 1, 2, nil)
		done <- result{r: r, err: err}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("newRotatingFile = %v", res.err)
		}
		defer res.r.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("newRotatingFile blocked on FIFO backup")
	}

	fifoInfo, err := os.Lstat(fifoBackup)
	if err != nil {
		t.Fatal(err)
	}
	if fifoInfo.Mode().Perm() != 0o644 {
		t.Fatalf("FIFO backup mode = %#o, want 0644", fifoInfo.Mode().Perm())
	}
	regInfo, err := os.Stat(regBackup)
	if err != nil {
		t.Fatal(err)
	}
	if regInfo.Mode().Perm() != 0o600 {
		t.Fatalf("regular backup mode = %#o, want 0600", regInfo.Mode().Perm())
	}
}
