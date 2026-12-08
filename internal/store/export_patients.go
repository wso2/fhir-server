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
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/wso2/fhir-server/internal/compartment"
)

// exportPatients resolves the patients a patient- or group-level job covers.
// patientSet is false when the job covers every patient (Patient/$export with
// no patient parameter); otherwise patients is the fixed set, possibly empty.
func exportPatients(ctx context.Context, tx pgx.Tx, opts ExportOptions) (patients []string, patientSet bool, err error) {
	requested := dedupe(opts.PatientIDs)
	switch opts.Level {
	case ExportLevelSystem:
		if len(requested) > 0 {
			return nil, false, &InvalidParamError{Msg: "the patient parameter is not supported by a system-level export"}
		}
		return nil, false, nil

	case ExportLevelPatient:
		if len(requested) == 0 {
			return nil, false, nil
		}
		missing, err := missingPatients(ctx, tx, requested)
		if err != nil {
			return nil, false, err
		}
		if len(missing) > 0 {
			if opts.PatientInstance {
				return nil, false, NotFoundError{ResourceType: "Patient", ResourceID: missing[0]}
			}
			return nil, false, &InvalidParamError{Msg: fmt.Sprintf("patient Patient/%s not found", missing[0])}
		}
		return requested, true, nil

	case ExportLevelGroup:
		members, err := groupPatientMembers(ctx, tx, opts.GroupID, time.Now())
		if err != nil {
			return nil, false, err
		}
		if len(requested) == 0 {
			return members, true, nil
		}
		isMember := make(map[string]bool, len(members))
		for _, id := range members {
			isMember[id] = true
		}
		for _, id := range requested {
			if !isMember[id] {
				return nil, false, &InvalidParamError{Msg: fmt.Sprintf("Patient/%s is not a member of Group/%s", id, opts.GroupID)}
			}
		}
		// A Group can name a Patient that no longer exists; a requested one must.
		missing, err := missingPatients(ctx, tx, requested)
		if err != nil {
			return nil, false, err
		}
		if len(missing) > 0 {
			return nil, false, &InvalidParamError{Msg: fmt.Sprintf("patient Patient/%s not found", missing[0])}
		}
		return requested, true, nil
	}
	return nil, false, fmt.Errorf("unknown export level %q", opts.Level)
}

// missingPatients returns the ids that are not live Patient resources.
func missingPatients(ctx context.Context, tx pgx.Tx, ids []string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT fhir_id FROM resources
		WHERE tenant_id = current_setting('app.current_tenant', true) AND resource_type = 'Patient'
		  AND fhir_id = ANY($1) AND NOT is_deleted`, ids)
	if err != nil {
		return nil, fmt.Errorf("check export patients: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("check export patients: %w", err)
	}
	exists := make(map[string]bool, len(found))
	for _, id := range found {
		exists[id] = true
	}
	var missing []string
	for _, id := range ids {
		if !exists[id] {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// groupPatientMembers returns the Patient members of a Group as of now. The
// Bulk Data IG leaves membership rules to the server; this one counts a member
// unless it is marked inactive or its period has not started or has ended.
// Members that are not Patients (Device, Practitioner, a nested Group) are not
// followed: the export covers the Patient compartment.
func groupPatientMembers(ctx context.Context, tx pgx.Tx, groupID string, now time.Time) ([]string, error) {
	var raw []byte
	var deleted bool
	err := tx.QueryRow(ctx, `SELECT resource_json, is_deleted FROM resources
		WHERE tenant_id = current_setting('app.current_tenant', true) AND resource_type = 'Group' AND fhir_id = $1`,
		groupID).Scan(&raw, &deleted)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deleted) {
		return nil, NotFoundError{ResourceType: "Group", ResourceID: groupID}
	}
	if err != nil {
		return nil, fmt.Errorf("read export group: %w", err)
	}
	var group struct {
		Member []struct {
			Entity struct {
				Reference string `json:"reference"`
			} `json:"entity"`
			Inactive bool `json:"inactive"`
			Period   *struct {
				Start string `json:"start"`
				End   string `json:"end"`
			} `json:"period"`
		} `json:"member"`
	}
	if err := json.Unmarshal(raw, &group); err != nil {
		return nil, fmt.Errorf("read export group: %w", err)
	}
	var members []string
	for _, m := range group.Member {
		if m.Inactive || !periodCovers(m.Period, now) {
			continue
		}
		if rt, id := parseSearchReference(m.Entity.Reference); rt == "Patient" && id != "" {
			members = append(members, id)
		}
	}
	return dedupe(members), nil
}

// periodCovers reports whether now falls within a FHIR Period; a missing
// period, or a missing bound, is open.
func periodCovers(p *struct {
	Start string `json:"start"`
	End   string `json:"end"`
}, now time.Time) bool {
	if p == nil {
		return true
	}
	if p.Start != "" {
		if low, _, err := expandDateStringForSearch(p.Start); err == nil && low.After(now) {
			return false
		}
	}
	if end := strings.TrimSpace(p.End); end != "" {
		if _, high, err := expandDateStringForSearch(end); err == nil {
			// A date without a time (YYYY, YYYY-MM, YYYY-MM-DD) runs to the next
			// date boundary: its band ends at hh:59:59, which would cut off the
			// final second. A full timestamp ends at that instant.
			if len(end) <= len("2006-01-02") {
				if !now.Before(high.Add(time.Second)) {
					return false
				}
			} else if high.Before(now) {
				return false
			}
		}
	}
	return true
}

// exportCompartmentTypes are the resource types a patient- or group-level
// export covers: the R4 Patient compartment, except Group and List, which
// can name other patients (HAPI leaves them out for the same reason).
func exportCompartmentTypes(present []string) []string {
	var out []string
	for _, rt := range present {
		if rt == "Group" || rt == "List" {
			continue
		}
		if rt == "Patient" || compartment.PatientCompartment.ParamsFor(rt) != nil {
			out = append(out, rt)
		}
	}
	return out
}

// dedupe drops empty and repeated ids, keeping first-seen order.
func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	var out []string
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
