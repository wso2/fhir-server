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
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/wso2/fhir-server/internal/compartment"
	"github.com/wso2/fhir-server/internal/exportstore"
	"github.com/wso2/fhir-server/internal/tenant"
)

const (
	exportLeaseDuration   = 2 * time.Minute
	exportHeartbeat       = 30 * time.Second
	exportPollInterval    = time.Second
	exportCleanupInterval = time.Minute
	exportSettleTimeout   = 5 * time.Minute
	exportMaxAttempts     = 5
	exportRetryBaseDelay  = 2 * time.Second
	exportRetryMaxDelay   = 30 * time.Second
	exportPageSize        = 1000
	exportWriteBuffer     = 1 << 20
)

// exportExcludedTypes are left out of a system export unless asked for: a
// Binary can be large and, tied to a patient, must be exported as a
// DocumentReference instead (Bulk Data IG).
var exportExcludedTypes = map[string]bool{"Binary": true}

// ExportTuning holds the export worker settings.
type ExportTuning struct {
	Workers          int           // concurrent task workers per replica
	MaxFileResources int           // resources per NDJSON file before starting a new one
	Retention        time.Duration // how long completed output stays downloadable
}

func defaultExportTuning() ExportTuning {
	return ExportTuning{Workers: 2, MaxFileResources: 100_000, Retention: 24 * time.Hour}
}

// WithExport enables export jobs, writing files to st.
func WithExport(st exportstore.Storage, tuning ExportTuning) func(*Store) {
	return func(s *Store) {
		s.exportStorage = st
		def := defaultExportTuning()
		if tuning.Workers <= 0 {
			tuning.Workers = def.Workers
		}
		if tuning.MaxFileResources <= 0 {
			tuning.MaxFileResources = def.MaxFileResources
		}
		if tuning.Retention <= 0 {
			tuning.Retention = def.Retention
		}
		s.exportTuning = tuning
	}
}

var (
	// errExportLeaseLost means the task was taken over, or the job cancelled.
	errExportLeaseLost = errors.New("export task lease lost")
	// errExportNotSettled means writes older than the transaction time may
	// still commit, so planning has to wait.
	errExportNotSettled = errors.New("export waiting for in-flight writes")
	// errExportSettleTimeout means writes older than the transaction time
	// stayed open too long; exporting anyway could publish an incomplete
	// snapshot, so the job fails and the client can start a new one.
	errExportSettleTimeout = errors.New("database transactions older than the export's transactionTime were still open " +
		"after waiting; start a new export when they have finished")
)

// execer is satisfied by *pgxpool.Pool and pgx.Tx.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

type exportTask struct {
	id           string
	jobID        string
	tenantID     string
	kind         string
	resourceType string
	attempts     int
	owner        string
}

// RunExportJobs runs the export task workers and the cleanup loop until ctx is
// done. Every replica may run it: tasks are leased, so each is worked on by one
// worker at a time, and a crashed worker's task is taken over when its lease
// expires.
func (s *Store) RunExportJobs(ctx context.Context) {
	var wg sync.WaitGroup
	for i := 0; i < s.exportTuning.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				worked, err := s.runExportTask(ctx)
				if err != nil && ctx.Err() == nil {
					slog.Warn("export task failed", "err", err)
				}
				if !worked {
					sleepCtx(ctx, exportPollInterval)
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			for {
				done, err := s.cleanupExportJob(ctx)
				if err != nil && ctx.Err() == nil {
					slog.Warn("export cleanup failed", "err", err)
				}
				if !done {
					break
				}
			}
			sleepCtx(ctx, exportCleanupInterval)
		}
	}()
	wg.Wait()
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// runExportTask claims and runs one task. It reports whether a task was found.
func (s *Store) runExportTask(ctx context.Context) (bool, error) {
	task, err := s.claimExportTask(ctx)
	if err != nil || task == nil {
		return false, err
	}
	ctx = tenant.WithTenant(ctx, task.tenantID)
	// Each claim counts an attempt, and a worker that dies mid-task never
	// reaches the failure handling below; when its lease expires the task is
	// claimed again. A claim past the limit therefore fails the job instead of
	// running the task once more.
	if task.attempts > exportMaxAttempts {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		cause := errors.New("the export task did not finish in any attempt; a worker stopped while running it")
		slog.Warn("export job failed", "job_id", task.jobID, "attempts", task.attempts, "err", cause)
		return true, s.failExportJob(rctx, task, cause)
	}
	switch task.kind {
	case "plan":
		err = s.planExport(ctx, task)
	case "type":
		err = s.exportResourceType(ctx, task)
	default:
		err = fmt.Errorf("unknown export task kind %q", task.kind)
	}
	if err == nil {
		return true, nil
	}
	if errors.Is(err, errExportLeaseLost) {
		slog.Debug("export task dropped", "task_id", task.id, "job_id", task.jobID, "resource_type", task.resourceType, "reason", err)
		return true, nil
	}
	// Record the outcome even when the worker is shutting down.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if errors.Is(err, errExportNotSettled) {
		return true, s.releaseExportTask(rctx, task, exportPollInterval, false)
	}
	if errors.Is(err, errExportSettleTimeout) {
		slog.Warn("export job failed", "job_id", task.jobID, "err", err)
		return true, s.failExportJob(rctx, task, err)
	}
	if ctx.Err() != nil {
		// Shutdown, not a failure of the task: hand it back without counting.
		return true, s.releaseExportTask(rctx, task, 0, false)
	}
	if task.attempts >= exportMaxAttempts {
		slog.Warn("export job failed", "job_id", task.jobID, "attempts", task.attempts, "err", err)
		return true, errors.Join(err, s.failExportJob(rctx, task, fmt.Errorf("export failed after %d attempts; see server logs", task.attempts)))
	}
	return true, errors.Join(err, s.releaseExportTask(rctx, task, exportBackoff(task.attempts), true))
}

func exportBackoff(attempts int) time.Duration {
	d := exportRetryBaseDelay
	for i := 1; i < attempts && d < exportRetryMaxDelay; i++ {
		d *= 2
	}
	return min(d, exportRetryMaxDelay)
}

// claimExportTask leases the next due task: one that is pending, or whose
// worker's lease ran out.
//
// The candidate is picked by an uncorrelated scalar subquery, which Postgres
// runs once, so the UPDATE leases at most one task. Joining the same subquery
// in a FROM clause instead lets the planner re-run it per joined row: each run
// skips the rows this statement already updated and returns the next one, so
// one claim can lease several tasks while the worker only learns of the first,
// and the rest sit unworked until their leases expire.
func (s *Store) claimExportTask(ctx context.Context) (*exportTask, error) {
	t := &exportTask{owner: uuid.NewString()}
	rows, err := s.pool.Query(ctx, `UPDATE export_tasks
		SET status = 'running', owner = $1, attempts = attempts + 1,
		    lease_until = clock_timestamp() + make_interval(secs => $2)
		WHERE task_id = (SELECT task_id FROM export_tasks
		                 WHERE scheduled_at <= clock_timestamp()
		                   AND (status = 'pending' OR lease_until < clock_timestamp())
		                 ORDER BY scheduled_at, task_id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING task_id::text, job_id::text, tenant_id, kind, resource_type, attempts`,
		t.owner, exportLeaseDuration.Seconds())
	if err != nil {
		return nil, fmt.Errorf("claim export task: %w", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		if n == 0 {
			if err := rows.Scan(&t.id, &t.jobID, &t.tenantID, &t.kind, &t.resourceType, &t.attempts); err != nil {
				return nil, fmt.Errorf("claim export task: %w", err)
			}
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("claim export task: %w", err)
	}
	if n > 1 {
		// Cannot happen with the scalar subquery; if it ever does, the extra
		// tasks are recovered when their leases expire.
		slog.Error("export claim leased more than one task", "tasks", n)
	}
	if n == 0 {
		return nil, nil
	}
	return t, nil
}

// heartbeat extends the task's lease, failing with errExportLeaseLost when the
// task was taken over or deleted (the job was cancelled or failed).
func (s *Store) heartbeat(ctx context.Context, q execer, task *exportTask) error {
	ct, err := q.Exec(ctx, `UPDATE export_tasks SET lease_until = clock_timestamp() + make_interval(secs => $3)
		WHERE task_id = $1 AND owner = $2`, task.id, task.owner, exportLeaseDuration.Seconds())
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return fmt.Errorf("%w: task no longer held", errExportLeaseLost)
	}
	return nil
}

// releaseExportTask hands a task back to the queue after delay. countAttempt
// false undoes the claim's attempt increment (a wait, not a failure).
func (s *Store) releaseExportTask(ctx context.Context, task *exportTask, delay time.Duration, countAttempt bool) error {
	undo := 1
	if countAttempt {
		undo = 0
	}
	_, err := s.pool.Exec(ctx, `UPDATE export_tasks SET status = 'pending', owner = NULL, lease_until = NULL,
		attempts = attempts - $3, scheduled_at = clock_timestamp() + make_interval(secs => $4)
		WHERE task_id = $1 AND owner = $2`, task.id, task.owner, undo, delay.Seconds())
	if err != nil {
		return fmt.Errorf("release export task: %w", err)
	}
	return nil
}

// failExportJob marks the job failed, drops its remaining tasks, and keeps the
// files written so far until the retention period ends.
func (s *Store) failExportJob(ctx context.Context, task *exportTask, cause error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := setTenantTx(ctx, tx); err != nil {
		return err
	}
	// Only the task's current owner may fail the job: a worker whose lease
	// expired has been replaced by one that may well be succeeding.
	ct, err := tx.Exec(ctx, `DELETE FROM export_tasks WHERE task_id = $1 AND owner = $2`, task.id, task.owner)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return nil
	}
	// Tasks before the job, the lock order every export path uses.
	if _, err := tx.Exec(ctx, `DELETE FROM export_tasks WHERE job_id = $1`, task.jobID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE export_jobs SET status = 'failed', error = $2, ended_at = NOW()
		WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1 AND status IN ('queued', 'running')`,
		task.jobID, cause.Error()); err != nil {
		return fmt.Errorf("record export failure: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE export_queue SET cleanup_after = clock_timestamp() + make_interval(secs => $2)
		WHERE job_id = $1`, task.jobID, s.exportTuning.Retention.Seconds()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type exportJobState struct {
	status          string
	level           string
	transactionTime time.Time // FHIR server clock
	dbKickoffTime   time.Time // database clock, same moment
	params          exportParams
}

func (s *Store) loadExportJobState(ctx context.Context, q pgx.Tx, jobID string, lock bool) (exportJobState, error) {
	var st exportJobState
	var raw []byte
	sql := `SELECT status, level, transaction_time, db_kickoff_time, params FROM export_jobs
		WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	if err := q.QueryRow(ctx, sql, jobID).Scan(&st.status, &st.level, &st.transactionTime, &st.dbKickoffTime, &raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return st, fmt.Errorf("%w: job not found", errExportLeaseLost)
		}
		return st, fmt.Errorf("read export job: %w", err)
	}
	if err := json.Unmarshal(raw, &st.params); err != nil {
		return st, fmt.Errorf("read export params: %w", err)
	}
	return st, nil
}

// planExport turns a queued job into one task per resource type.
//
// It first waits until no transaction that began before the job's transaction
// time is still open. A write stamps last_updated before it commits, so a
// write still in flight at that time could otherwise commit afterwards with an
// earlier last_updated: invisible to this export, and skipped by a follow-up
// export that uses this one's transactionTime as _since. pg_stat_activity is on
// the database's clock, so it is compared with the kick-off time taken on that
// clock. Transactions of other database roles are only visible here with
// pg_read_all_stats.
func (s *Store) planExport(ctx context.Context, task *exportTask) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := setTenantTx(ctx, tx); err != nil {
		return err
	}
	// Task before job: the lock order of every export path.
	if err := s.heartbeat(ctx, tx, task); err != nil {
		return err
	}
	job, err := s.loadExportJobState(ctx, tx, task.jobID, true)
	if err != nil {
		return err
	}
	if job.status != ExportQueued {
		return s.dropTask(ctx, tx, task)
	}

	// Only client sessions can write FHIR data. Autovacuum and autoanalyze
	// workers also show a transaction start, and a long autoanalyze after a
	// bulk load would otherwise delay the export or fail it at the timeout.
	var settled bool
	if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid() AND backend_type = 'client backend'
		  AND xact_start IS NOT NULL AND xact_start < $1)`, job.dbKickoffTime).Scan(&settled); err != nil {
		return fmt.Errorf("check in-flight writes: %w", err)
	}
	if !settled {
		if time.Since(job.transactionTime) < exportSettleTimeout {
			return errExportNotSettled
		}
		// Exporting now could miss a write those transactions still commit,
		// and the manifest would claim a complete snapshot.
		return errExportSettleTimeout
	}

	types, err := exportResourceTypes(ctx, tx)
	if err != nil {
		return err
	}
	if job.level != ExportLevelSystem {
		types = exportCompartmentTypes(types)
	}
	if _, err := tx.Exec(ctx, `UPDATE export_jobs SET status = 'running', started_at = NOW()
		WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1`, task.jobID); err != nil {
		return fmt.Errorf("start export job: %w", err)
	}
	if len(job.params.Ignored) > 0 {
		if err := s.writeIgnoredParamsFile(ctx, tx, task.jobID, job.params.Ignored); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO export_tasks (task_id, job_id, tenant_id, kind, resource_type, status)
		SELECT gen_random_uuid(), $1, $2, 'type', rt, 'pending' FROM unnest($3::text[]) AS rt`,
		task.jobID, task.tenantID, types); err != nil {
		return fmt.Errorf("queue export types: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM export_tasks WHERE task_id = $1`, task.id); err != nil {
		return err
	}
	if len(types) == 0 {
		if err := s.completeExportJob(ctx, tx, task.jobID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// dropTask removes a task whose job is no longer active.
func (s *Store) dropTask(ctx context.Context, tx pgx.Tx, task *exportTask) error {
	if _, err := tx.Exec(ctx, `DELETE FROM export_tasks WHERE task_id = $1 AND owner = $2`, task.id, task.owner); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// exportResourceTypes lists the resource types the tenant has rows for, with
// a loose index scan over the primary key (one probe per type, not a scan of
// every resource).
func exportResourceTypes(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, `WITH RECURSIVE t(rt) AS (
		  SELECT min(resource_type) FROM resources WHERE tenant_id = current_setting('app.current_tenant', true)
		  UNION ALL
		  SELECT (SELECT min(resource_type) FROM resources
		          WHERE tenant_id = current_setting('app.current_tenant', true) AND resource_type > t.rt)
		  FROM t WHERE t.rt IS NOT NULL)
		SELECT rt FROM t WHERE rt IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("list export resource types: %w", err)
	}
	types, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list export resource types: %w", err)
	}
	out := types[:0]
	for _, rt := range types {
		if !exportExcludedTypes[rt] {
			out = append(out, rt)
		}
	}
	return out, nil
}

// writeIgnoredParamsFile writes one OperationOutcome warning per parameter the
// job skipped under lenient handling, as the IG asks.
func (s *Store) writeIgnoredParamsFile(ctx context.Context, tx pgx.Tx, jobID string, ignored []string) error {
	fileID := newExportFileID()
	key := exportstore.Key(tenant.From(ctx), jobID, fileID)
	w, err := s.exportStorage.Create(ctx, key)
	if err != nil {
		return err
	}
	var size int64
	for _, p := range ignored {
		line, err := json.Marshal(map[string]any{
			"resourceType": "OperationOutcome",
			"issue": []any{map[string]any{
				"severity": "warning", "code": "not-supported",
				"diagnostics": fmt.Sprintf("parameter %s is not supported and was ignored", p),
			}},
		})
		if err != nil {
			_ = w.Abort()
			return err
		}
		n, err := w.Write(append(line, '\n'))
		if err != nil {
			_ = w.Abort()
			return err
		}
		size += int64(n)
	}
	if err := w.Commit(); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO export_files
		(tenant_id, job_id, file_id, kind, resource_type, storage_key, resource_count, byte_size)
		VALUES ($1, $2, $3, 'error', 'OperationOutcome', $4, $5, $6)`,
		tenant.From(ctx), jobID, fileID, key, len(ignored), size)
	return err
}

// completeExportJob marks a job whose tasks are all done as completed.
func (s *Store) completeExportJob(ctx context.Context, tx pgx.Tx, jobID string) error {
	var expires time.Time
	if err := tx.QueryRow(ctx, `UPDATE export_jobs SET status = 'completed', ended_at = NOW(),
		expires_at = NOW() + make_interval(secs => $2)
		WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1 RETURNING expires_at`,
		jobID, s.exportTuning.Retention.Seconds()).Scan(&expires); err != nil {
		return fmt.Errorf("complete export job: %w", err)
	}
	_, err := tx.Exec(ctx, `UPDATE export_queue SET cleanup_after = $2 WHERE job_id = $1`, jobID, expires)
	return err
}

// exportRow is one resources row read for export.
type exportRow struct {
	id          string
	lastUpdated time.Time
	deleted     bool
	json        []byte
}

// exportResourceType streams every resource of one type, as of the job's
// transaction time, into NDJSON files of at most MaxFileResources lines. Rows
// come in fhir_id order; a crash or retry resumes after the last id of the
// last file recorded for the type.
func (s *Store) exportResourceType(ctx context.Context, task *exportTask) error {
	var status string
	var cursor string
	var rawParams []byte
	scope := exportScope{jobID: task.jobID, resourceType: task.resourceType}
	err := s.withTenantConn(ctx, func(c *pgxpool.Conn) error {
		return c.QueryRow(ctx, `SELECT j.status, j.transaction_time, j.level, j.patient_set, j.params,
			  COALESCE((SELECT max(last_id) FROM export_files f WHERE f.tenant_id = j.tenant_id
			            AND f.job_id = j.job_id AND f.kind = 'output' AND f.resource_type = $2), '')
			FROM export_jobs j WHERE j.tenant_id = current_setting('app.current_tenant', true) AND j.job_id = $1`,
			task.jobID, task.resourceType).Scan(&status, &scope.txTime, &scope.level, &scope.patientSet, &rawParams, &cursor)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: job not found", errExportLeaseLost)
	}
	if err != nil {
		return fmt.Errorf("read export job: %w", err)
	}
	if status != ExportRunning {
		return fmt.Errorf("%w: job is %s", errExportLeaseLost, status)
	}
	var params exportParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return fmt.Errorf("read export params: %w", err)
	}
	scope.since = params.Since
	if scope.level != ExportLevelSystem && scope.resourceType != "Patient" {
		scope.isMember = s.compartmentMembership(scope)
	}

	out := &exportFileWriter{s: s, task: task}
	defer out.abort()
	lastBeat := time.Now()
	for {
		// Each page borrows a connection only while it reads: file records
		// and heartbeats take their own, and a task must never hold one
		// connection while waiting for another (a small pool would deadlock).
		var page []exportRow
		var lines [][]byte
		err := s.withTenantConn(ctx, func(c *pgxpool.Conn) error {
			var err error
			if page, err = readExportPage(ctx, c, scope, cursor); err != nil {
				return err
			}
			lines, err = resolveExportPage(ctx, c, scope, page)
			return err
		})
		if err != nil {
			return err
		}
		for i, row := range page {
			if lines[i] == nil {
				continue
			}
			if err := out.write(ctx, row.id, lines[i]); err != nil {
				return err
			}
		}
		if len(page) < exportPageSize {
			break
		}
		cursor = page[len(page)-1].id
		if time.Since(lastBeat) >= exportHeartbeat {
			if err := s.heartbeat(ctx, s.pool, task); err != nil {
				return err
			}
			lastBeat = time.Now()
		}
	}
	if err := out.flush(ctx); err != nil {
		return err
	}
	return s.finishExportTask(ctx, task)
}

// exportScope is what one task exports: a resource type of a job, narrowed to
// the Patient compartment for patient- and group-level jobs.
type exportScope struct {
	jobID        string
	resourceType string
	level        string
	patientSet   bool       // the job covers the patients in export_job_patients, not all patients
	txTime       time.Time  // the job's transaction time: export the state as of it
	since        *time.Time // _since: only resources last modified after it
	// isMember decides compartment membership of a version the reference
	// index does not describe; nil when every selected row belongs (system
	// level, or the Patient type).
	isMember func(ctx context.Context, q querier, raw []byte) (bool, error)
}

// withTenantConn runs fn on a pooled connection scoped to the context's tenant,
// releasing it as soon as fn returns.
func (s *Store) withTenantConn(ctx context.Context, fn func(*pgxpool.Conn) error) error {
	c, err := s.tenantConn(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	return fn(c)
}

// readExportPage reads the next page of the task's rows after cursor, in
// fhir_id order.
//
// For a patient- or group-level job, a Patient row is exported when it is one
// of the job's patients (or any patient). Any other row belongs to the export
// when its version as of the transaction time references one of them through
// the type's Patient-compartment parameters:
//   - A row unchanged since the transaction time is checked against
//     sp_reference, which indexes exactly that version. For a patient set the
//     candidates come from the index's target side, so a small group does not
//     scan the whole type.
//   - A row changed after it (deleted included) may have different references
//     now, or none indexed at all, so it is read regardless and
//     resolveExportPage decides from its version as of the transaction time.
//
// Both kinds are merged in fhir_id order, so the resume cursor still holds.
func readExportPage(ctx context.Context, q querier, scope exportScope, cursor string) ([]exportRow, error) {
	args := []any{scope.resourceType, cursor, exportPageSize}
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	const cols = `fhir_id, last_updated, is_deleted, resource_json`
	where := `tenant_id = current_setting('app.current_tenant', true) AND resource_type = $1 AND fhir_id > $2`
	if scope.since != nil {
		// _since. A row changed after the transaction time also passes; its
		// version as of that time is checked against _since in
		// resolveExportPage.
		where += ` AND last_updated > ` + arg(*scope.since)
	}

	var sql string
	switch {
	case scope.level == ExportLevelSystem, scope.resourceType == "Patient" && !scope.patientSet:
		sql = `SELECT ` + cols + ` FROM resources WHERE ` + where + ` ORDER BY fhir_id LIMIT $3`
	case scope.resourceType == "Patient":
		// A patient's id does not change, so the set decides membership at
		// any time.
		sql = `SELECT ` + cols + ` FROM resources WHERE ` + where + `
			AND fhir_id IN (SELECT patient_id FROM export_job_patients
				WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = ` + arg(scope.jobID) + `)
			ORDER BY fhir_id LIMIT $3`
	default:
		params := arg(compartment.PatientCompartment.ParamsFor(scope.resourceType))
		var member string
		if scope.patientSet {
			member = `fhir_id IN (SELECT s.resource_id FROM sp_reference s
				JOIN export_job_patients p ON p.tenant_id = s.tenant_id AND p.patient_id = s.target_id
				WHERE s.tenant_id = current_setting('app.current_tenant', true) AND p.job_id = ` + arg(scope.jobID) + `
				  AND s.target_type = 'Patient' AND s.resource_type = $1 AND s.param_name = ANY(` + params + `)
				  AND s.resource_id > $2)`
		} else {
			member = `EXISTS (SELECT 1 FROM sp_reference s
				WHERE s.tenant_id = resources.tenant_id AND s.resource_id = resources.fhir_id
				  AND s.resource_type = resources.resource_type AND s.param_name = ANY(` + params + `)
				  AND s.target_type = 'Patient')`
		}
		txTime := arg(scope.txTime)
		sql = `SELECT ` + cols + ` FROM (
			(SELECT ` + cols + ` FROM resources WHERE ` + where + ` AND last_updated <= ` + txTime + ` AND ` + member + `
			 ORDER BY fhir_id LIMIT $3)
			UNION ALL
			(SELECT ` + cols + ` FROM resources WHERE ` + where + ` AND last_updated > ` + txTime + `
			 ORDER BY fhir_id LIMIT $3)
		) page ORDER BY fhir_id LIMIT $3`
	}
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("read %s for export: %w", scope.resourceType, err)
	}
	defer rows.Close()
	page := make([]exportRow, 0, exportPageSize)
	for rows.Next() {
		var r exportRow
		if err := rows.Scan(&r.id, &r.lastUpdated, &r.deleted, &r.json); err != nil {
			return nil, err
		}
		page = append(page, r)
	}
	return page, rows.Err()
}

// resolveExportPage returns the NDJSON line for each row as of txTime, or nil
// where the resource did not exist then (or was deleted). A row changed after
// txTime is replaced by its last version at or before txTime from
// resource_history, so a resource edited during the export is still included
// in the state the manifest's transactionTime promises. The stored JSON
// already carries meta.versionId and meta.lastUpdated, so it is written as is.
func resolveExportPage(ctx context.Context, q querier, scope exportScope, page []exportRow) ([][]byte, error) {
	txTime := scope.txTime
	lines := make([][]byte, len(page))
	var late []string
	for i, r := range page {
		switch {
		case r.lastUpdated.After(txTime):
			late = append(late, r.id)
		case !r.deleted:
			lines[i] = r.json
		}
	}
	if len(late) == 0 {
		return lines, nil
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (fhir_id) fhir_id, operation, resource_json, recorded_at FROM resource_history
		WHERE tenant_id = current_setting('app.current_tenant', true) AND resource_type = $1
		  AND fhir_id = ANY($2) AND recorded_at <= $3
		ORDER BY fhir_id, version_id DESC`, scope.resourceType, late, txTime)
	if err != nil {
		return nil, fmt.Errorf("read %s history for export: %w", scope.resourceType, err)
	}
	defer rows.Close()
	asOf := make(map[string][]byte, len(late))
	for rows.Next() {
		var id, op string
		var raw []byte
		var recordedAt time.Time
		if err := rows.Scan(&id, &op, &raw, &recordedAt); err != nil {
			return nil, err
		}
		// With _since, the version as of the transaction time must itself be
		// newer than _since; an older one did not change in the window.
		if scope.since != nil && !recordedAt.After(*scope.since) {
			continue
		}
		if op != "DELETE" && len(raw) > 0 {
			asOf[id] = raw
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() // the membership check below may query on the same connection
	for i, r := range page {
		if !r.lastUpdated.After(txTime) {
			continue
		}
		body := asOf[r.id]
		// For a compartment export, a row changed after the transaction time
		// was read regardless of the index; keep it only if its version as of
		// that time is in the compartment.
		if body != nil && scope.isMember != nil {
			member, err := scope.isMember(ctx, q, body)
			if err != nil {
				return nil, err
			}
			if !member {
				body = nil
			}
		}
		lines[i] = body
	}
	return lines, nil
}

// compartmentMembership returns the membership test resolveExportPage applies
// to a resource version that the reference index does not describe (one
// changed after the transaction time): the version belongs to the export when
// one of the type's Patient-compartment parameters references a covered
// patient. The references are extracted with the indexer itself, so the test
// matches what sp_reference records for an indexed version. The job's patient
// set is loaded on first use.
func (s *Store) compartmentMembership(scope exportScope) func(context.Context, querier, []byte) (bool, error) {
	params := compartment.PatientCompartment.ParamsFor(scope.resourceType)
	var patients map[string]bool
	return func(ctx context.Context, q querier, raw []byte) (bool, error) {
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			return false, fmt.Errorf("read %s version for export: %w", scope.resourceType, err)
		}
		for _, ref := range s.extractor.References(scope.resourceType, body, params) {
			if ref.TargetType != "Patient" || ref.TargetID == "" {
				continue
			}
			if !scope.patientSet {
				return true, nil
			}
			if patients == nil {
				rows, err := q.Query(ctx, `SELECT patient_id FROM export_job_patients
					WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1`, scope.jobID)
				if err != nil {
					return false, fmt.Errorf("read export patients: %w", err)
				}
				ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
				if err != nil {
					return false, fmt.Errorf("read export patients: %w", err)
				}
				patients = make(map[string]bool, len(ids))
				for _, id := range ids {
					patients[id] = true
				}
			}
			if patients[ref.TargetID] {
				return true, nil
			}
		}
		return false, nil
	}
}

// finishExportTask removes a done task and completes the job when it was the
// last one. The job row lock serializes the last two tasks finishing at once.
func (s *Store) finishExportTask(ctx context.Context, task *exportTask) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := setTenantTx(ctx, tx); err != nil {
		return err
	}
	ct, err := tx.Exec(ctx, `DELETE FROM export_tasks WHERE task_id = $1 AND owner = $2`, task.id, task.owner)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return fmt.Errorf("%w: task no longer held at finish", errExportLeaseLost)
	}
	job, err := s.loadExportJobState(ctx, tx, task.jobID, true)
	if err != nil {
		return err
	}
	if job.status == ExportRunning {
		var remaining int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM export_tasks WHERE job_id = $1`, task.jobID).Scan(&remaining); err != nil {
			return err
		}
		if remaining == 0 {
			if err := s.completeExportJob(ctx, tx, task.jobID); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

// exportFileWriter writes one task's lines into a sequence of files.
type exportFileWriter struct {
	s      *Store
	task   *exportTask
	w      exportstore.Writer
	buf    *bufio.Writer
	fileID string
	key    string
	count  int64
	size   int64
	lastID string
}

func (o *exportFileWriter) write(ctx context.Context, id string, line []byte) error {
	if o.w == nil {
		// A cancelled job's task is gone: check before creating a file the
		// cleanup loop may already have run for.
		if err := o.s.heartbeat(ctx, o.s.pool, o.task); err != nil {
			return err
		}
		o.fileID = newExportFileID()
		o.key = exportstore.Key(o.task.tenantID, o.task.jobID, o.fileID)
		w, err := o.s.exportStorage.Create(ctx, o.key)
		if err != nil {
			return err
		}
		o.w, o.count, o.size = w, 0, 0
		if o.buf == nil {
			o.buf = bufio.NewWriterSize(w, exportWriteBuffer)
		} else {
			o.buf.Reset(w)
		}
	}
	if _, err := o.buf.Write(line); err != nil {
		return err
	}
	if err := o.buf.WriteByte('\n'); err != nil {
		return err
	}
	o.count++
	o.size += int64(len(line)) + 1
	o.lastID = id
	if o.count >= int64(o.s.exportTuning.MaxFileResources) {
		return o.flush(ctx)
	}
	return nil
}

// flush commits the open file, if any, and records it with the task's cursor.
func (o *exportFileWriter) flush(ctx context.Context) error {
	if o.w == nil {
		return nil
	}
	if err := o.buf.Flush(); err != nil {
		return err
	}
	if err := o.w.Commit(); err != nil {
		return err
	}
	o.w = nil
	// A committed file that is definitely not recorded (the worker lost its
	// lease, or the job was cancelled and cleaned up meanwhile) is never in a
	// manifest, and if the job's cleanup already ran nothing else would remove
	// it, so it is deleted. Only a definite rollback deletes it: see the
	// commit below for an outcome that is unknown.
	recorded := false
	defer func() {
		if !recorded {
			_ = o.s.exportStorage.Delete(context.WithoutCancel(ctx), o.key)
		}
	}()
	tx, err := o.s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := setTenantTx(ctx, tx); err != nil {
		return err
	}
	if err := o.s.heartbeat(ctx, tx, o.task); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO export_files
		(tenant_id, job_id, file_id, kind, resource_type, storage_key, resource_count, byte_size, last_id)
		VALUES ($1, $2, $3, 'output', $4, $5, $6, $7, $8)`,
		o.task.tenantID, o.task.jobID, o.fileID, o.task.resourceType, o.key, o.count, o.size, o.lastID); err != nil {
		return fmt.Errorf("record export file: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE export_jobs SET resources_exported = resources_exported + $2
		WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1`, o.task.jobID, o.count); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		// A failed COMMIT is ambiguous: the connection can drop after
		// PostgreSQL applied it, leaving the row (and its resume cursor) in
		// place. Delete the file only if the row is confirmed absent; if that
		// cannot be checked, keep the file and leave it to the job's cleanup,
		// which removes the whole job directory.
		exists, cerr := o.s.exportFileRecorded(context.WithoutCancel(ctx), o.task, o.fileID)
		recorded = cerr != nil || exists
		return err
	}
	recorded = true
	return nil
}

// exportFileRecorded reports whether a file row was committed for the task's
// job, on a fresh connection.
func (s *Store) exportFileRecorded(ctx context.Context, task *exportTask, fileID string) (bool, error) {
	var exists bool
	err := s.withTenantConn(tenant.WithTenant(ctx, task.tenantID), func(c *pgxpool.Conn) error {
		return c.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM export_files
			WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1 AND file_id = $2)`,
			task.jobID, fileID).Scan(&exists)
	})
	return exists, err
}

func (o *exportFileWriter) abort() {
	if o.w != nil {
		_ = o.w.Abort() // best effort: the job's cleanup removes leftovers
		o.w = nil
	}
}

func newExportFileID() string {
	return uuid.NewString()
}

// cleanupExportJob removes the files and rows of one job past its
// cleanup_after (expired, failed, or cancelled). It reports whether it found one.
func (s *Store) cleanupExportJob(ctx context.Context) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var jobID, tenantID string
	err = tx.QueryRow(ctx, `SELECT job_id::text, tenant_id FROM export_queue
		WHERE cleanup_after <= clock_timestamp()
		ORDER BY cleanup_after LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&jobID, &tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim export cleanup: %w", err)
	}
	ctx = tenant.WithTenant(ctx, tenantID)
	if err := setTenantTx(ctx, tx); err != nil {
		return true, err
	}
	if err := s.exportStorage.DeleteJob(ctx, tenantID, jobID); err != nil {
		if _, uerr := tx.Exec(ctx, `UPDATE export_queue SET cleanup_after = clock_timestamp() + interval '5 minutes'
			WHERE job_id = $1`, jobID); uerr != nil {
			return true, errors.Join(err, uerr)
		}
		return true, errors.Join(fmt.Errorf("delete export files of job %s: %w", jobID, err), tx.Commit(ctx))
	}
	// Cascades to export_queue, export_tasks and export_files.
	if _, err := tx.Exec(ctx, `DELETE FROM export_jobs
		WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1`, jobID); err != nil {
		return true, fmt.Errorf("delete export job: %w", err)
	}
	return true, tx.Commit(ctx)
}
