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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/wso2/fhir-server/internal/exportstore"
	"github.com/wso2/fhir-server/internal/tenant"
)

// Export job states.
const (
	ExportQueued    = "queued"
	ExportRunning   = "running"
	ExportCompleted = "completed"
	ExportFailed    = "failed"
	ExportCancelled = "cancelled"
)

// Export levels (Bulk Data IG kick-off endpoints).
const (
	ExportLevelSystem  = "system"  // [base]/$export
	ExportLevelPatient = "patient" // [base]/Patient/$export and [base]/Patient/[id]/$export
	ExportLevelGroup   = "group"   // [base]/Group/[id]/$export
)

// ExportOptions describes a Bulk Data export request, already validated by the
// HTTP layer.
type ExportOptions struct {
	// Level is ExportLevelSystem (the default), ExportLevelPatient, or
	// ExportLevelGroup.
	Level string
	// GroupID is the Group whose members a group-level job exports.
	GroupID string
	// PatientIDs restricts a patient- or group-level job to these patients:
	// the POST "patient" parameter, or the one patient of Patient/[id]/$export.
	// Each must exist, and for a group be a current member; otherwise the
	// kick-off fails. Empty means all patients (patient level) or all members
	// (group level).
	PatientIDs []string
	// PatientInstance marks Patient/[id]/$export: a missing patient is then
	// NotFoundError rather than InvalidParamError.
	PatientInstance bool
	// RequestURL is the kick-off URL, echoed as the manifest's "request".
	RequestURL string
	// Ignored lists parameters the client asked for that were skipped under
	// Prefer: handling=lenient; each becomes a warning in the error file.
	Ignored []string
	// ClientID binds the job to the client that started it ("" when client
	// binding is off). GetExport, CancelExport, and OpenExportFile only find
	// the job for the same client ID.
	ClientID string
	// Since (_since) limits the export to resources last modified after it.
	Since *time.Time
}

// exportParams is the persisted form of the request options.
type exportParams struct {
	Ignored []string   `json:"ignored,omitempty"`
	Since   *time.Time `json:"since,omitempty"`
}

// ExportJob is the saved state of one export.
type ExportJob struct {
	ID                string
	Status            string
	RequestURL        string
	TransactionTime   time.Time
	ResourcesExported int64
	Error             string
	CreatedAt         time.Time
	StartedAt         *time.Time
	EndedAt           *time.Time
	ExpiresAt         *time.Time
	Files             []ExportFile
}

// ExportFile is one NDJSON file of a job.
type ExportFile struct {
	ID           string
	Kind         string // "output" or "error"
	ResourceType string
	StorageKey   string
	Count        int64
	Bytes        int64
}

// ExportInProgressError is returned when the client (or, without client
// binding, the tenant) already has an active export; the Bulk Data IG maps it
// to 429 Too Many Requests.
type ExportInProgressError struct{}

func (ExportInProgressError) Error() string {
	return "an export is already queued or running"
}

// errExportStorage is returned when the store was built without export storage.
var errExportStorage = errors.New("export storage is not configured")

// StartExport records a new export and queues it. The job's transaction time is
// fixed here; the worker exports the data as of that time. For a patient- or
// group-level job the patients it covers are resolved and fixed here too.
func (s *Store) StartExport(ctx context.Context, opts ExportOptions) (ExportJob, error) {
	if s.exportStorage == nil {
		return ExportJob{}, errExportStorage
	}
	if opts.Level == "" {
		opts.Level = ExportLevelSystem
	}
	params, err := json.Marshal(exportParams{Ignored: opts.Ignored, Since: opts.Since})
	if err != nil {
		return ExportJob{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ExportJob{}, fmt.Errorf("begin export job: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := setTenantTx(ctx, tx); err != nil {
		return ExportJob{}, err
	}
	patients, patientSet, err := exportPatients(ctx, tx, opts)
	if err != nil {
		return ExportJob{}, err
	}
	jobID := uuid.NewString()
	// The transaction time comes from this server's clock, the clock that
	// stamps last_updated on every write; the database's clock may differ. It
	// is kept at millisecond precision, the precision the manifest reports, so
	// the worker's cutoff and the advertised transactionTime are one instant.
	job, err := scanExportJob(tx.QueryRow(ctx, `INSERT INTO export_jobs
		(tenant_id, job_id, level, group_id, patient_set, status, client_id, request_url, params,
		 transaction_time, db_kickoff_time)
		VALUES ($1, $2, $3, $4, $5, 'queued', $6, $7, $8, $9, clock_timestamp())
		RETURNING `+exportJobColumns,
		tenant.From(ctx), jobID, opts.Level, opts.GroupID, patientSet, opts.ClientID, opts.RequestURL, params,
		time.Now().UTC().Truncate(time.Millisecond)))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "idx_export_active_client" {
			return ExportJob{}, ExportInProgressError{}
		}
		return ExportJob{}, fmt.Errorf("create export job: %w", err)
	}
	if len(patients) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO export_job_patients (tenant_id, job_id, patient_id)
			SELECT $1, $2, p FROM unnest($3::text[]) AS p`, tenant.From(ctx), jobID, patients); err != nil {
			return ExportJob{}, fmt.Errorf("record export patients: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO export_queue (job_id, tenant_id) VALUES ($1, $2)`,
		jobID, tenant.From(ctx)); err != nil {
		return ExportJob{}, fmt.Errorf("enqueue export job: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO export_tasks (task_id, job_id, tenant_id, kind, status)
		VALUES ($1, $2, $3, 'plan', 'pending')`, uuid.NewString(), jobID, tenant.From(ctx)); err != nil {
		return ExportJob{}, fmt.Errorf("queue export plan: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ExportJob{}, fmt.Errorf("commit export job: %w", err)
	}
	return job, nil
}

// GetExport returns a job of the current tenant, started by clientID, with its
// files. Another client's job is not found.
func (s *Store) GetExport(ctx context.Context, id, clientID string) (ExportJob, error) {
	if _, err := uuid.Parse(id); err != nil {
		return ExportJob{}, NotFoundError{ResourceType: "export job", ResourceID: id}
	}
	c, err := s.tenantConn(ctx)
	if err != nil {
		return ExportJob{}, err
	}
	defer c.Release()
	job, err := scanExportJob(c.QueryRow(ctx, `SELECT `+exportJobColumns+` FROM export_jobs
		WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1 AND client_id = $2`, id, clientID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ExportJob{}, NotFoundError{ResourceType: "export job", ResourceID: id}
	}
	if err != nil {
		return ExportJob{}, fmt.Errorf("read export job: %w", err)
	}
	// Only a completed job's manifest lists files; progress polls skip the
	// query.
	if job.Status != ExportCompleted {
		return job, nil
	}
	rows, err := c.Query(ctx, `SELECT file_id, kind, resource_type, storage_key, resource_count, byte_size
		FROM export_files WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1
		ORDER BY kind DESC, resource_type, created_at, file_id`, id)
	if err != nil {
		return ExportJob{}, fmt.Errorf("read export files: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var f ExportFile
		if err := rows.Scan(&f.ID, &f.Kind, &f.ResourceType, &f.StorageKey, &f.Count, &f.Bytes); err != nil {
			return ExportJob{}, err
		}
		job.Files = append(job.Files, f)
	}
	return job, rows.Err()
}

// CancelExport stops a job started by clientID, or releases a finished one.
// Later status requests see it as gone; its files are removed by the cleanup
// loop once any worker still writing has noticed (one lease period).
func (s *Store) CancelExport(ctx context.Context, id, clientID string) error {
	if _, err := uuid.Parse(id); err != nil {
		return NotFoundError{ResourceType: "export job", ResourceID: id}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := setTenantTx(ctx, tx); err != nil {
		return err
	}
	// Lock order is tasks, then job, as in every worker path; the opposite
	// order would deadlock against a worker recording a file. export_tasks has
	// no row-level security, so check the job is this tenant's and client's
	// (a plain read, no lock) before touching its tasks.
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM export_jobs
		WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1 AND client_id = $2
		  AND status <> 'cancelled')`, id, clientID).Scan(&exists); err != nil {
		return fmt.Errorf("read export job: %w", err)
	}
	if !exists {
		return NotFoundError{ResourceType: "export job", ResourceID: id}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM export_tasks WHERE job_id = $1`, id); err != nil {
		return fmt.Errorf("drop export tasks: %w", err)
	}
	ct, err := tx.Exec(ctx, `UPDATE export_jobs SET status = 'cancelled', ended_at = COALESCE(ended_at, NOW())
		WHERE tenant_id = current_setting('app.current_tenant', true) AND job_id = $1 AND client_id = $2
		  AND status <> 'cancelled'`, id, clientID)
	if err != nil {
		return fmt.Errorf("cancel export job: %w", err)
	}
	if ct.RowsAffected() == 0 {
		// Cancelled concurrently; the rollback restores nothing it changed.
		return NotFoundError{ResourceType: "export job", ResourceID: id}
	}
	if _, err := tx.Exec(ctx, `UPDATE export_queue SET cleanup_after = clock_timestamp() + make_interval(secs => $2)
		WHERE job_id = $1`, id, exportLeaseDuration.Seconds()); err != nil {
		return fmt.Errorf("schedule export cleanup: %w", err)
	}
	return tx.Commit(ctx)
}

// OpenExportFile opens one file of a completed, unexpired job of the current
// tenant, started by clientID, for download.
func (s *Store) OpenExportFile(ctx context.Context, jobID, fileID, clientID string) (exportstore.File, error) {
	notFound := NotFoundError{ResourceType: "export file", ResourceID: fileID}
	if s.exportStorage == nil {
		return nil, errExportStorage
	}
	if _, err := uuid.Parse(jobID); err != nil {
		return nil, notFound
	}
	c, err := s.tenantConn(ctx)
	if err != nil {
		return nil, err
	}
	var key string
	err = c.QueryRow(ctx, `SELECT f.storage_key FROM export_files f
		JOIN export_jobs j ON j.tenant_id = f.tenant_id AND j.job_id = f.job_id
		WHERE f.tenant_id = current_setting('app.current_tenant', true) AND f.job_id = $1 AND f.file_id = $2
		  AND j.client_id = $3 AND j.status = 'completed' AND (j.expires_at IS NULL OR j.expires_at > NOW())`,
		jobID, fileID, clientID).Scan(&key)
	c.Release()
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound
	}
	if err != nil {
		return nil, fmt.Errorf("read export file: %w", err)
	}
	f, err := s.exportStorage.Open(ctx, key)
	if errors.Is(err, exportstore.ErrNotFound) {
		return nil, notFound
	}
	return f, err
}

const exportJobColumns = `job_id::text, status, request_url, transaction_time, resources_exported, error,
	created_at, started_at, ended_at, expires_at`

func scanExportJob(row pgx.Row) (ExportJob, error) {
	var j ExportJob
	err := row.Scan(&j.ID, &j.Status, &j.RequestURL, &j.TransactionTime, &j.ResourcesExported, &j.Error,
		&j.CreatedAt, &j.StartedAt, &j.EndedAt, &j.ExpiresAt)
	return j, err
}
