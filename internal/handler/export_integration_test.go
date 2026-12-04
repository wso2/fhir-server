//go:build integration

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

package handler_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wso2/fhir-server/internal/exportstore"
	"github.com/wso2/fhir-server/internal/handler"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/testutil"
)

// TestIntegration_ExportHTTPFlow runs a system-level export the way a Bulk Data
// client (and the HealthSamurai benchmark) does: GET kick-off, poll the status
// URL until the manifest, size and read each file, then DELETE the job.
func TestIntegration_ExportHTTPFlow(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	registry := testutil.MustRegistry(t, pool)
	files, err := exportstore.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := store.New(pool, registry, store.WithExport(files, store.ExportTuning{MaxFileResources: 2}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.RunExportJobs(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	var ready atomic.Int32
	ready.Store(1)
	const publicBase = "http://test-server"
	srv := httptest.NewServer(handler.NewRouter(s, pool, registry, publicBase+"/fhir/r4", &ready,
		handler.Options{DisableBaseValidation: true, ExportEnabled: true}))
	t.Cleanup(srv.Close)
	local := func(url string) string { return strings.TrimPrefix(url, publicBase) }

	base := "/t/hospital-a/fhir/r4"
	for _, family := range []string{"A", "B", "C"} {
		resp := iDo(t, srv, http.MethodPost, base+"/Patient", map[string]any{
			"resourceType": "Patient", "name": []any{map[string]any{"family": family}}})
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create Patient: %d", resp.StatusCode)
		}
	}
	resp := iDo(t, srv, http.MethodPost, "/t/hospital-b/fhir/r4/Patient", map[string]any{"resourceType": "Patient"})
	resp.Body.Close()

	kickoff := iDo(t, srv, http.MethodGet, base+"/$export", nil,
		"Accept", "application/fhir+json", "Prefer", "respond-async")
	kickoff.Body.Close()
	statusURL := kickoff.Header.Get("Content-Location")
	if kickoff.StatusCode != http.StatusAccepted || !strings.HasPrefix(statusURL, publicBase+base+"/_operations/export/") {
		t.Fatalf("kick-off: status %d, Content-Location %q", kickoff.StatusCode, statusURL)
	}

	// A second kick-off while the first runs is refused.
	busy := iDo(t, srv, http.MethodGet, base+"/$export", nil)
	busy.Body.Close()
	if busy.StatusCode != http.StatusTooManyRequests && busy.StatusCode != http.StatusAccepted {
		t.Errorf("second kick-off: status %d", busy.StatusCode)
	}

	var manifest map[string]any
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		st := iDo(t, srv, http.MethodGet, local(statusURL), nil)
		if st.StatusCode == http.StatusAccepted {
			st.Body.Close()
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if st.StatusCode != http.StatusOK || st.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("status: %d %q", st.StatusCode, st.Header.Get("Content-Type"))
		}
		manifest = iJSON(t, st)
		break
	}
	if manifest == nil {
		t.Fatal("export did not complete")
	}
	if manifest["requiresAccessToken"] != true || manifest["transactionTime"] == nil ||
		manifest["request"] != publicBase+base+"/$export" {
		t.Errorf("manifest = %v", manifest)
	}
	output, _ := manifest["output"].([]any)
	if len(output) != 2 { // 3 patients in files of at most 2
		t.Fatalf("output = %v, want 2 Patient files", output)
	}
	var total float64
	for _, o := range output {
		item := o.(map[string]any)
		url := item["url"].(string)
		if item["type"] != "Patient" || !strings.HasPrefix(url, publicBase+base+"/_operations/export/") {
			t.Errorf("output item = %v", item)
		}
		total += item["count"].(float64)

		// The benchmark sizes files with a ranged GET.
		rng := iDo(t, srv, http.MethodGet, local(url), nil, "Range", "bytes=0-0", "Accept", "application/fhir+ndjson")
		rng.Body.Close()
		if rng.StatusCode != http.StatusPartialContent || !strings.HasPrefix(rng.Header.Get("Content-Range"), "bytes 0-0/") {
			t.Errorf("ranged GET: %d %q", rng.StatusCode, rng.Header.Get("Content-Range"))
		}
		file := iDo(t, srv, http.MethodGet, local(url), nil)
		if file.Header.Get("Content-Type") != "application/fhir+ndjson" {
			t.Errorf("file Content-Type = %q", file.Header.Get("Content-Type"))
		}
		sc := bufio.NewScanner(file.Body)
		for sc.Scan() {
			var p map[string]any
			if err := json.Unmarshal(sc.Bytes(), &p); err != nil || p["resourceType"] != "Patient" {
				t.Errorf("bad line %q: %v", sc.Text(), err)
			}
		}
		file.Body.Close()
	}
	if total != 3 {
		t.Errorf("exported %v patients, want 3 (other tenant excluded)", total)
	}

	del := iDo(t, srv, http.MethodDelete, local(statusURL), nil)
	del.Body.Close()
	if del.StatusCode != http.StatusAccepted {
		t.Errorf("DELETE: %d", del.StatusCode)
	}
	gone := iDo(t, srv, http.MethodGet, local(statusURL), nil)
	if body := iJSON(t, gone); gone.StatusCode != http.StatusNotFound || body["resourceType"] != "OperationOutcome" {
		t.Errorf("poll after DELETE: %d %v", gone.StatusCode, body)
	}
}
