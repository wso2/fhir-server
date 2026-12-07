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

	// The transaction time is truncated to milliseconds; leave the last
	// write's millisecond so the fixtures precede the kick-off.
	time.Sleep(2 * time.Millisecond)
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

// TestIntegration_ExportGroupAndPatientLevels runs Group/[id]/$export and
// Patient/[id]/$export end to end, and checks the CapabilityStatement
// advertises them on their resources.
func TestIntegration_ExportGroupAndPatientLevels(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	registry := testutil.MustRegistry(t, pool)
	files, err := exportstore.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := store.New(pool, registry, store.WithExport(files, store.ExportTuning{}))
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

	create := func(rt string, body map[string]any) string {
		body["resourceType"] = rt
		resp := iDo(t, srv, http.MethodPost, "/fhir/r4/"+rt, body)
		m := iJSON(t, resp)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s: %d %v", rt, resp.StatusCode, m)
		}
		return m["id"].(string)
	}
	a, b := create("Patient", map[string]any{}), create("Patient", map[string]any{})
	for _, p := range []string{a, b} {
		create("Observation", map[string]any{"status": "final", "code": map[string]any{"text": "x"},
			"subject": map[string]any{"reference": "Patient/" + p}})
	}
	group := create("Group", map[string]any{"type": "person", "actual": true,
		"member": []any{map[string]any{"entity": map[string]any{"reference": "Patient/" + a}}}})

	// export runs one export to completion and returns resource counts by type.
	export := func(path string) map[string]float64 {
		time.Sleep(2 * time.Millisecond) // see TestIntegration_ExportHTTPFlow
		kick := iDo(t, srv, http.MethodGet, path, nil, "Prefer", "respond-async")
		kick.Body.Close()
		status := strings.TrimPrefix(kick.Header.Get("Content-Location"), publicBase)
		if kick.StatusCode != http.StatusAccepted || status == "" {
			t.Fatalf("%s kick-off: %d", path, kick.StatusCode)
		}
		for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); {
			resp := iDo(t, srv, http.MethodGet, status, nil)
			if resp.StatusCode == http.StatusAccepted {
				resp.Body.Close()
				time.Sleep(200 * time.Millisecond)
				continue
			}
			m := iJSON(t, resp)
			counts := map[string]float64{}
			for _, o := range m["output"].([]any) {
				item := o.(map[string]any)
				counts[item["type"].(string)] += item["count"].(float64)
			}
			del := iDo(t, srv, http.MethodDelete, status, nil)
			del.Body.Close()
			return counts
		}
		t.Fatalf("%s did not complete", path)
		return nil
	}

	if got := export("/fhir/r4/Group/" + group + "/$export"); got["Patient"] != 1 || got["Observation"] != 1 || len(got) != 2 {
		t.Errorf("Group export counts = %v, want 1 Patient and 1 Observation", got)
	}
	if got := export("/fhir/r4/Patient/" + b + "/$export"); got["Patient"] != 1 || got["Observation"] != 1 || len(got) != 2 {
		t.Errorf("Patient instance export counts = %v, want 1 Patient and 1 Observation", got)
	}
	if got := export("/fhir/r4/Patient/$export"); got["Patient"] != 2 || got["Observation"] != 2 || got["Group"] != 0 {
		t.Errorf("Patient export counts = %v, want 2 Patients, 2 Observations, no Group", got)
	}
	if resp := iDo(t, srv, http.MethodGet, "/fhir/r4/Group/missing/$export", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown Group: status %d, want 404", resp.StatusCode)
	}

	cs := iJSON(t, iDo(t, srv, http.MethodGet, "/fhir/r4/metadata", nil))
	defs := map[string]string{}
	for _, r := range cs["rest"].([]any)[0].(map[string]any)["resource"].([]any) {
		rm := r.(map[string]any)
		if ops, ok := rm["operation"].([]any); ok {
			for _, op := range ops {
				om := op.(map[string]any)
				if om["name"] == "export" {
					defs[rm["type"].(string)] = om["definition"].(string)
				}
			}
		}
	}
	if !strings.HasSuffix(defs["Patient"], "/patient-export") || !strings.HasSuffix(defs["Group"], "/group-export") {
		t.Errorf("resource-level export operations = %v", defs)
	}
}
