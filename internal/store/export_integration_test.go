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

package store

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/wso2/fhir-server/internal/exportstore"
	"github.com/wso2/fhir-server/internal/tenant"
	"github.com/wso2/fhir-server/internal/testutil"
)

// exportTestStore returns a store whose pool connects as a NOSUPERUSER,
// NOBYPASSRLS role, so tenant row-level security applies as in production,
// plus the admin pool and the export directory.
func exportTestStore(t *testing.T, st exportstore.Storage, tuning ExportTuning) (*Store, *pgxpool.Pool) {
	t.Helper()
	admin := testutil.MustSeededDB(t)
	for _, sql := range []string{
		`CREATE ROLE export_app LOGIN PASSWORD 'test' NOSUPERUSER NOBYPASSRLS`,
		`GRANT USAGE ON SCHEMA public TO export_app`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO export_app`,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO export_app`,
	} {
		if _, err := admin.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	cfg := admin.Config().Copy()
	cfg.ConnConfig.User = "export_app"
	cfg.ConnConfig.Password = "test"
	cfg.AfterConnect = nil
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return New(app, testutil.MustRegistry(t, app), WithExport(st, tuning)), admin
}

func localExportStorage(t *testing.T) (*exportstore.Local, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := exportstore.NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	return st, dir
}

func mustCreate(t *testing.T, s *Store, ctx context.Context, rt, id string, extra map[string]any) {
	t.Helper()
	body := map[string]any{"resourceType": rt, "id": id}
	for k, v := range extra {
		body[k] = v
	}
	if _, err := s.Create(ctx, rt, body); err != nil {
		t.Fatalf("create %s/%s: %v", rt, id, err)
	}
}

// startExport starts an export once the clock has left the millisecond of the
// test's last write. The transaction time is truncated to milliseconds, so a
// write in the kick-off's own millisecond counts as after it and is, correctly,
// not exported; the tests mean their fixtures to precede the kick-off.
func startExport(s *Store, ctx context.Context, opts ExportOptions) (ExportJob, error) {
	time.Sleep(2 * time.Millisecond)
	return s.StartExport(ctx, opts)
}

// drainExport runs export tasks until none is left, ignoring backoff delays.
func drainExport(t *testing.T, s *Store) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if _, err := s.pool.Exec(context.Background(), `UPDATE export_tasks SET scheduled_at = clock_timestamp()`); err != nil {
			t.Fatal(err)
		}
		worked, err := s.runExportTask(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			return
		}
	}
	t.Fatal("export tasks did not drain")
}

// exportedLines reads every output line of a completed job, by resource type.
func exportedLines(t *testing.T, s *Store, ctx context.Context, job ExportJob) map[string][]map[string]any {
	t.Helper()
	out := map[string][]map[string]any{}
	for _, f := range job.Files {
		if f.Kind != "output" {
			continue
		}
		file, err := s.OpenExportFile(ctx, job.ID, f.ID, "")
		if err != nil {
			t.Fatalf("open %s: %v", f.ID, err)
		}
		sc := bufio.NewScanner(file)
		sc.Buffer(make([]byte, 1<<20), 16<<20)
		var n int64
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("file %s: invalid NDJSON line %q: %v", f.ID, sc.Text(), err)
			}
			if m["resourceType"] != f.ResourceType {
				t.Errorf("file %s (%s) holds a %v", f.ID, f.ResourceType, m["resourceType"])
			}
			out[f.ResourceType] = append(out[f.ResourceType], m)
			n++
		}
		file.Close()
		if n != f.Count {
			t.Errorf("file %s: %d lines, manifest count %d", f.ID, n, f.Count)
		}
	}
	return out
}

func ids(rows []map[string]any) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r["id"].(string))
	}
	sort.Strings(out)
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestExportSystemRoundTrip(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	other := tenant.WithTenant(ctx, "other")

	for _, id := range []string{"p1", "p2", "p3"} {
		mustCreate(t, s, ctx, "Patient", id, map[string]any{"gender": "female"})
	}
	mustCreate(t, s, ctx, "Observation", "o1", map[string]any{"status": "final", "code": map[string]any{"text": "x"}})
	mustCreate(t, s, ctx, "Binary", "b1", map[string]any{"contentType": "text/plain", "data": "aGk="})
	if err := s.Delete(ctx, "Patient", "p3"); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s, other, "Patient", "other-p", nil)

	job, err := startExport(s, ctx, ExportOptions{RequestURL: "http://x/fhir/r4/$export"})
	if err != nil {
		t.Fatal(err)
	}
	drainExport(t, s)

	job, err = s.GetExport(ctx, job.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != ExportCompleted || job.ExpiresAt == nil || job.ResourcesExported != 3 {
		t.Fatalf("job = %+v, want completed with 3 resources", job)
	}
	lines := exportedLines(t, s, ctx, job)
	if got := ids(lines["Patient"]); !equal(got, []string{"p1", "p2"}) {
		t.Errorf("Patient ids = %v, want [p1 p2] (deleted and other-tenant excluded)", got)
	}
	if got := ids(lines["Observation"]); !equal(got, []string{"o1"}) {
		t.Errorf("Observation ids = %v", got)
	}
	if _, ok := lines["Binary"]; ok {
		t.Error("Binary exported by default")
	}
	meta, _ := lines["Patient"][0]["meta"].(map[string]any)
	if meta["versionId"] != "1" || meta["lastUpdated"] == nil {
		t.Errorf("meta = %v, want versionId and lastUpdated", meta)
	}

	// The other tenant sees neither the job nor its files.
	if _, err := s.GetExport(other, job.ID, ""); !errors.As(err, &NotFoundError{}) {
		t.Errorf("other tenant GetExport: err = %v, want NotFoundError", err)
	}
	if _, err := s.OpenExportFile(other, job.ID, job.Files[0].ID, ""); !errors.As(err, &NotFoundError{}) {
		t.Errorf("other tenant OpenExportFile: err = %v, want NotFoundError", err)
	}
}

// A resource changed after the transaction time is exported as it was at
// that time; one created after it is not exported.
func TestExportUsesStateAtTransactionTime(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	mustCreate(t, s, ctx, "Patient", "p1", map[string]any{"gender": "female"})
	mustCreate(t, s, ctx, "Patient", "p2", map[string]any{"gender": "male"})

	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(ctx, "Patient", "p1", map[string]any{"resourceType": "Patient", "id": "p1", "gender": "other"}, -1); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "Patient", "p2"); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s, ctx, "Patient", "p3", nil)
	drainExport(t, s)

	job, _ = s.GetExport(ctx, job.ID, "")
	patients := exportedLines(t, s, ctx, job)["Patient"]
	if got := ids(patients); !equal(got, []string{"p1", "p2"}) {
		t.Fatalf("Patient ids = %v, want [p1 p2]", got)
	}
	for _, p := range patients {
		if p["id"] == "p1" && (p["gender"] != "female" || p["meta"].(map[string]any)["versionId"] != "1") {
			t.Errorf("p1 = %v, want version 1 (gender female)", p)
		}
	}
}

func TestExportSplitsLargeTypesAcrossFiles(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{MaxFileResources: 2})
	ctx := context.Background()
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		mustCreate(t, s, ctx, "Patient", id, nil)
	}
	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	drainExport(t, s)
	job, _ = s.GetExport(ctx, job.ID, "")
	if len(job.Files) != 3 {
		t.Fatalf("files = %d, want 3", len(job.Files))
	}
	if got := ids(exportedLines(t, s, ctx, job)["Patient"]); !equal(got, []string{"a", "b", "c", "d", "e"}) {
		t.Errorf("ids = %v", got)
	}
}

// failingStorage fails Create from the given call number on (1-based).
type failingStorage struct {
	exportstore.Storage
	failFrom int64
	calls    atomic.Int64
}

func (f *failingStorage) Create(ctx context.Context, key string) (exportstore.Writer, error) {
	if n := f.calls.Add(1); f.failFrom > 0 && n >= f.failFrom {
		return nil, errors.New("storage unavailable")
	}
	return f.Storage.Create(ctx, key)
}

// A task that fails after writing a file resumes after that file: nothing is
// exported twice and nothing is lost.
func TestExportResumesAfterFailedTask(t *testing.T) {
	local, _ := localExportStorage(t)
	st := &failingStorage{Storage: local, failFrom: 2}
	s, _ := exportTestStore(t, st, ExportTuning{MaxFileResources: 2})
	ctx := context.Background()
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		mustCreate(t, s, ctx, "Patient", id, nil)
	}
	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if worked, err := s.runExportTask(ctx); !worked || err != nil { // plan
		t.Fatalf("plan: worked=%v err=%v", worked, err)
	}
	if _, err := s.runExportTask(ctx); err == nil { // first file, then a storage failure
		t.Fatal("expected the task to fail on the second file")
	}
	st.failFrom = 0
	drainExport(t, s)

	job, _ = s.GetExport(ctx, job.ID, "")
	if job.Status != ExportCompleted {
		t.Fatalf("status = %s", job.Status)
	}
	if got := ids(exportedLines(t, s, ctx, job)["Patient"]); !equal(got, []string{"a", "b", "c", "d", "e"}) {
		t.Errorf("ids = %v, want each patient exactly once", got)
	}
}

func TestExportFailsAfterMaxAttempts(t *testing.T) {
	local, _ := localExportStorage(t)
	s, _ := exportTestStore(t, &failingStorage{Storage: local, failFrom: 1}, ExportTuning{})
	ctx := context.Background()
	mustCreate(t, s, ctx, "Patient", "a", nil)
	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	s.runExportTask(ctx) // plan
	for i := 0; i < exportMaxAttempts; i++ {
		s.pool.Exec(ctx, `UPDATE export_tasks SET scheduled_at = clock_timestamp()`)
		if _, err := s.runExportTask(ctx); err == nil {
			t.Fatalf("attempt %d: expected an error", i+1)
		}
	}
	job, _ = s.GetExport(ctx, job.ID, "")
	if job.Status != ExportFailed || job.Error == "" {
		t.Fatalf("job = %+v, want failed with an error", job)
	}
	var tasks int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM export_tasks`).Scan(&tasks); err != nil {
		t.Fatal(err)
	}
	if tasks != 0 {
		t.Errorf("%d tasks left after failure", tasks)
	}
}

// One claim leases exactly one task, however many are due. A claim that leased
// several would leave all but the first unworked until their leases expired.
func TestExportClaimLeasesOneTask(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	for _, rt := range []string{"Patient", "Observation", "Encounter", "Condition", "Procedure", "Claim"} {
		mustCreate(t, s, ctx, rt, "x", nil)
	}
	if _, err := startExport(s, ctx, ExportOptions{RequestURL: "u"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.runExportTask(ctx); err != nil { // plan: queues one task per type
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		task, err := s.claimExportTask(ctx)
		if err != nil || task == nil {
			t.Fatalf("claim %d: task=%v err=%v", i, task, err)
		}
		var running int
		if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM export_tasks WHERE status = 'running'`).Scan(&running); err != nil {
			t.Fatal(err)
		}
		if running != i {
			t.Fatalf("after %d claims, %d tasks are leased", i, running)
		}
	}
}

// A job bound to a client is not found by another client of the same tenant:
// not for status, cancel, or download. The one-active-export limit is per
// client.
func TestExportClientBinding(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	mustCreate(t, s, ctx, "Patient", "a", nil)

	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u", ClientID: "client-a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := startExport(s, ctx, ExportOptions{RequestURL: "u", ClientID: "client-a"}); !errors.As(err, &ExportInProgressError{}) {
		t.Errorf("second export by client-a: err = %v, want ExportInProgressError", err)
	}
	other, err := startExport(s, ctx, ExportOptions{RequestURL: "u", ClientID: "client-b"})
	if err != nil {
		t.Fatalf("client-b blocked by client-a's export: %v", err)
	}
	drainExport(t, s)

	if _, err := s.GetExport(ctx, job.ID, "client-b"); !errors.As(err, &NotFoundError{}) {
		t.Errorf("client-b GetExport of client-a's job: err = %v, want NotFoundError", err)
	}
	if _, err := s.GetExport(ctx, job.ID, ""); !errors.As(err, &NotFoundError{}) {
		t.Errorf("unbound GetExport of client-a's job: err = %v, want NotFoundError", err)
	}
	job, err = s.GetExport(ctx, job.ID, "client-a")
	if err != nil || job.Status != ExportCompleted || len(job.Files) == 0 {
		t.Fatalf("client-a GetExport: job = %+v, err = %v", job, err)
	}
	if _, err := s.OpenExportFile(ctx, job.ID, job.Files[0].ID, "client-b"); !errors.As(err, &NotFoundError{}) {
		t.Errorf("client-b download of client-a's file: err = %v, want NotFoundError", err)
	}
	f, err := s.OpenExportFile(ctx, job.ID, job.Files[0].ID, "client-a")
	if err != nil {
		t.Fatalf("client-a download: %v", err)
	}
	f.Close()
	if err := s.CancelExport(ctx, job.ID, "client-b"); !errors.As(err, &NotFoundError{}) {
		t.Errorf("client-b cancel of client-a's job: err = %v, want NotFoundError", err)
	}
	if err := s.CancelExport(ctx, job.ID, "client-a"); err != nil {
		t.Errorf("client-a cancel: %v", err)
	}
	if j, err := s.GetExport(ctx, other.ID, "client-b"); err != nil || j.Status != ExportCompleted {
		t.Errorf("client-b's own job: job = %+v, err = %v", j, err)
	}
}

func TestExportOneActiveJobPerTenant(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	if _, err := startExport(s, ctx, ExportOptions{RequestURL: "u"}); err != nil {
		t.Fatal(err)
	}
	if _, err := startExport(s, ctx, ExportOptions{RequestURL: "u"}); !errors.As(err, &ExportInProgressError{}) {
		t.Errorf("second export: err = %v, want ExportInProgressError", err)
	}
	if _, err := startExport(s, tenant.WithTenant(ctx, "other"), ExportOptions{RequestURL: "u"}); err != nil {
		t.Errorf("other tenant: %v", err)
	}
}

// Planning waits while a transaction that began before the transaction time
// is still open, since it could still commit an older last_updated.
func TestExportPlanWaitsForOlderTransactions(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	open, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer open.Rollback(ctx)
	if _, err := open.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatal(err)
	}
	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.runExportTask(ctx); err != nil {
		t.Fatal(err)
	}
	if j, _ := s.GetExport(ctx, job.ID, ""); j.Status != ExportQueued {
		t.Fatalf("status = %s while an older transaction is open, want queued", j.Status)
	}
	open.Rollback(ctx)
	drainExport(t, s)
	if j, _ := s.GetExport(ctx, job.ID, ""); j.Status != ExportCompleted {
		t.Fatalf("status = %s after it closed, want completed", j.Status)
	}
}

func TestExportLenientIgnoredParamsGoToErrorFile(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u", Ignored: []string{"_since", "_type"}})
	if err != nil {
		t.Fatal(err)
	}
	drainExport(t, s)
	job, _ = s.GetExport(ctx, job.ID, "")
	if job.Status != ExportCompleted || len(job.Files) != 1 || job.Files[0].Kind != "error" || job.Files[0].Count != 2 {
		t.Fatalf("job = %+v, want completed with one error file of 2 lines", job)
	}
}

func TestExportCancelAndCleanup(t *testing.T) {
	st, dir := localExportStorage(t)
	s, admin := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	mustCreate(t, s, ctx, "Patient", "a", nil)
	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	drainExport(t, s)
	if _, err := os.Stat(filepath.Join(dir, "default", job.ID)); err != nil {
		t.Fatalf("job directory missing: %v", err)
	}

	if err := s.CancelExport(ctx, job.ID, ""); err != nil {
		t.Fatal(err)
	}
	if j, _ := s.GetExport(ctx, job.ID, ""); j.Status != ExportCancelled {
		t.Errorf("status = %s, want cancelled", j.Status)
	}
	if err := s.CancelExport(ctx, job.ID, ""); !errors.As(err, &NotFoundError{}) {
		t.Errorf("second cancel: err = %v, want NotFoundError", err)
	}
	// Cleanup waits one lease period after a cancel; skip ahead.
	if _, err := admin.Exec(ctx, `UPDATE export_queue SET cleanup_after = clock_timestamp()`); err != nil {
		t.Fatal(err)
	}
	if done, err := s.cleanupExportJob(ctx); !done || err != nil {
		t.Fatalf("cleanup: done=%v err=%v", done, err)
	}
	if _, err := s.GetExport(ctx, job.ID, ""); !errors.As(err, &NotFoundError{}) {
		t.Errorf("job still there after cleanup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "default", job.ID)); !os.IsNotExist(err) {
		t.Errorf("job directory still there: %v", err)
	}
	var left int
	if err := admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM export_files) + (SELECT count(*) FROM export_queue)`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("%d export rows left after cleanup", left)
	}
}

// An expired job's files are no longer served, and cleanup removes them.
func TestExportExpiry(t *testing.T) {
	st, _ := localExportStorage(t)
	s, admin := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	mustCreate(t, s, ctx, "Patient", "a", nil)
	job, _ := startExport(s, ctx, ExportOptions{RequestURL: "u"})
	drainExport(t, s)
	job, _ = s.GetExport(ctx, job.ID, "")
	if done, _ := s.cleanupExportJob(ctx); done {
		t.Fatal("cleanup removed an unexpired job")
	}
	if _, err := admin.Exec(ctx, `UPDATE export_jobs SET expires_at = NOW() - interval '1 second';
		UPDATE export_queue SET cleanup_after = NOW() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenExportFile(ctx, job.ID, job.Files[0].ID, ""); !errors.As(err, &NotFoundError{}) {
		t.Errorf("expired file served: %v", err)
	}
	if done, err := s.cleanupExportJob(ctx); !done || err != nil {
		t.Fatalf("cleanup: done=%v err=%v", done, err)
	}
}

// _since exports only resources last modified after it. A resource changed
// after the transaction time is judged by its version as of that time.
func TestExportSince(t *testing.T) {
	st, _ := localExportStorage(t)
	s, admin := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	for _, id := range []string{"old", "new", "changed-later"} {
		mustCreate(t, s, ctx, "Patient", id, nil)
	}
	// "old" and "changed-later" were last written well before the cutoff.
	if _, err := admin.Exec(ctx, `UPDATE resources SET last_updated = last_updated - interval '1 day'
		WHERE fhir_id IN ('old', 'changed-later');
		UPDATE resource_history SET recorded_at = recorded_at - interval '1 day'
		WHERE fhir_id IN ('old', 'changed-later')`); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Hour)
	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u", Since: &since})
	if err != nil {
		t.Fatal(err)
	}
	// Changed after the transaction time: its version as of then is older
	// than _since, so it stays out.
	if _, err := s.Update(ctx, "Patient", "changed-later", map[string]any{"resourceType": "Patient", "id": "changed-later", "gender": "other"}, -1); err != nil {
		t.Fatal(err)
	}
	drainExport(t, s)
	job, _ = s.GetExport(ctx, job.ID, "")
	if got := ids(exportedLines(t, s, ctx, job)["Patient"]); !equal(got, []string{"new"}) {
		t.Errorf("Patient ids = %v, want [new]", got)
	}
}

// A worker that dies during every attempt never reaches the failure path; the
// claim after the last attempt fails the job instead of running it again.
func TestExportFailsWhenEveryAttemptDies(t *testing.T) {
	st, _ := localExportStorage(t)
	s, admin := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	mustCreate(t, s, ctx, "Patient", "a", nil)
	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.runExportTask(ctx); err != nil { // plan
		t.Fatal(err)
	}
	for i := 0; i < exportMaxAttempts; i++ {
		if task, err := s.claimExportTask(ctx); err != nil || task == nil {
			t.Fatalf("claim %d: task=%v err=%v", i+1, task, err)
		}
		// The worker "dies": its lease simply runs out.
		if _, err := admin.Exec(ctx, `UPDATE export_tasks SET lease_until = clock_timestamp() - interval '1 second'`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.runExportTask(ctx); err != nil {
		t.Fatal(err)
	}
	job, _ = s.GetExport(ctx, job.ID, "")
	if job.Status != ExportFailed || !strings.Contains(job.Error, "did not finish") {
		t.Errorf("job = %+v, want failed after %d attempts", job, exportMaxAttempts)
	}
}

// If transactions older than the kick-off stay open past the wait, the job
// fails rather than publishing a snapshot that may miss their writes.
func TestExportSettleTimeoutFailsJob(t *testing.T) {
	st, _ := localExportStorage(t)
	s, admin := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	open, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer open.Rollback(ctx)
	if _, err := open.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatal(err)
	}
	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	// Pretend the wait has already lasted past the timeout.
	if _, err := admin.Exec(ctx, `UPDATE export_jobs SET transaction_time = transaction_time - interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.runExportTask(ctx); err != nil {
		t.Fatal(err)
	}
	job, _ = s.GetExport(ctx, job.ID, "")
	if job.Status != ExportFailed || !strings.Contains(job.Error, "still open") {
		t.Errorf("job = %+v, want failed for open transactions", job)
	}
}

// The stored transaction time has the manifest's millisecond precision, and a
// job that is not complete is read without its file list.
func TestExportTransactionTimePrecisionAndProgressRead(t *testing.T) {
	st, _ := localExportStorage(t)
	s, admin := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	mustCreate(t, s, ctx, "Patient", "a", nil)
	mustCreate(t, s, ctx, "Organization", "o", nil)
	job, err := startExport(s, ctx, ExportOptions{RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if ns := job.TransactionTime.Nanosecond(); ns%int(time.Millisecond) != 0 {
		t.Errorf("transaction time %v has sub-millisecond precision", job.TransactionTime)
	}
	for i := 0; i < 2; i++ { // plan, then one of the two types
		if _, err := s.runExportTask(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var recorded int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM export_files`).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	running, err := s.GetExport(ctx, job.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if running.Status != ExportRunning || recorded != 1 || len(running.Files) != 0 {
		t.Errorf("running job: status %s, %d files recorded, %d read; want running, 1, 0",
			running.Status, recorded, len(running.Files))
	}
	drainExport(t, s)
	if done, _ := s.GetExport(ctx, job.ID, ""); done.Status != ExportCompleted || len(done.Files) != 2 {
		t.Errorf("completed job: status %s with %d files, want completed with 2", done.Status, len(done.Files))
	}
}
