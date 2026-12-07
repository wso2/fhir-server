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
	"context"
	"errors"
	"testing"
)

// seedCompartmentData creates three patients with their own data, resources
// outside the Patient compartment, and a Group whose only current member is p1.
func seedCompartmentData(t *testing.T, s *Store, ctx context.Context) {
	t.Helper()
	for _, id := range []string{"p1", "p2", "p3"} {
		mustCreate(t, s, ctx, "Patient", id, nil)
		mustCreate(t, s, ctx, "Observation", "obs-"+id, map[string]any{
			"status": "final", "code": map[string]any{"text": "x"},
			"subject": map[string]any{"reference": "Patient/" + id},
		})
	}
	mustCreate(t, s, ctx, "Encounter", "enc-p1", map[string]any{
		"status": "finished", "class": map[string]any{"code": "AMB"},
		"subject": map[string]any{"reference": "Patient/p1"},
	})
	mustCreate(t, s, ctx, "Organization", "org1", map[string]any{"name": "Clinic"})
	mustCreate(t, s, ctx, "Practitioner", "prac1", nil)
	mustCreate(t, s, ctx, "Group", "g1", map[string]any{
		"type": "person", "actual": true,
		"member": []any{
			map[string]any{"entity": map[string]any{"reference": "Patient/p1"}},
			map[string]any{"entity": map[string]any{"reference": "Patient/p2"}, "inactive": true},
			map[string]any{"entity": map[string]any{"reference": "Patient/p3"},
				"period": map[string]any{"start": "1990-01-01", "end": "2000-01-01"}},
			map[string]any{"entity": map[string]any{"reference": "Device/d1"}},
		},
	})
}

// runExport starts an export, drains it, and returns the exported ids by type.
func runExport(t *testing.T, s *Store, ctx context.Context, opts ExportOptions) map[string][]string {
	t.Helper()
	opts.RequestURL = "u"
	job, err := startExport(s, ctx, opts)
	if err != nil {
		t.Fatalf("StartExport(%+v): %v", opts, err)
	}
	drainExport(t, s)
	job, err = s.GetExport(ctx, job.ID, "")
	if err != nil || job.Status != ExportCompleted {
		t.Fatalf("job = %+v, err = %v", job, err)
	}
	got := map[string][]string{}
	for rt, rows := range exportedLines(t, s, ctx, job) {
		got[rt] = ids(rows)
	}
	return got
}

func assertExported(t *testing.T, got map[string][]string, want map[string][]string) {
	t.Helper()
	for rt, ids := range want {
		if !equal(got[rt], ids) {
			t.Errorf("%s = %v, want %v", rt, got[rt], ids)
		}
	}
	for rt := range got {
		if _, ok := want[rt]; !ok {
			t.Errorf("unexpected type %s exported: %v", rt, got[rt])
		}
	}
}

// Patient/$export: every patient and the resources in their compartments,
// nothing outside the Patient compartment, and no Group.
func TestExportPatientLevelAllPatients(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	seedCompartmentData(t, s, ctx)

	assertExported(t, runExport(t, s, ctx, ExportOptions{Level: ExportLevelPatient}), map[string][]string{
		"Patient":     {"p1", "p2", "p3"},
		"Observation": {"obs-p1", "obs-p2", "obs-p3"},
		"Encounter":   {"enc-p1"},
	})
}

// Group/[id]/$export: only current Patient members — not the inactive member,
// not the one whose period ended, and not the Device.
func TestExportGroupLevelCurrentMembersOnly(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	seedCompartmentData(t, s, ctx)

	assertExported(t, runExport(t, s, ctx, ExportOptions{Level: ExportLevelGroup, GroupID: "g1"}), map[string][]string{
		"Patient":     {"p1"},
		"Observation": {"obs-p1"},
		"Encounter":   {"enc-p1"},
	})
}

// Patient/[id]/$export and the POST patient parameter export just those
// patients' compartments.
func TestExportPatientSubsets(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	seedCompartmentData(t, s, ctx)

	assertExported(t, runExport(t, s, ctx, ExportOptions{
		Level: ExportLevelPatient, PatientIDs: []string{"p2"}, PatientInstance: true,
	}), map[string][]string{
		"Patient":     {"p2"},
		"Observation": {"obs-p2"},
	})
	assertExported(t, runExport(t, s, ctx, ExportOptions{
		Level: ExportLevelPatient, PatientIDs: []string{"p1", "p3"},
	}), map[string][]string{
		"Patient":     {"p1", "p3"},
		"Observation": {"obs-p1", "obs-p3"},
		"Encounter":   {"enc-p1"},
	})
}

func TestExportLevelKickoffErrors(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	seedCompartmentData(t, s, ctx)

	for name, tc := range map[string]struct {
		opts     ExportOptions
		notFound bool
	}{
		"unknown group":      {ExportOptions{Level: ExportLevelGroup, GroupID: "nope"}, true},
		"unknown instance":   {ExportOptions{Level: ExportLevelPatient, PatientIDs: []string{"nope"}, PatientInstance: true}, true},
		"unknown patient":    {ExportOptions{Level: ExportLevelPatient, PatientIDs: []string{"p1", "nope"}}, false},
		"not a group member": {ExportOptions{Level: ExportLevelGroup, GroupID: "g1", PatientIDs: []string{"p2"}}, false},
		"patient at system":  {ExportOptions{Level: ExportLevelSystem, PatientIDs: []string{"p1"}}, false},
	} {
		tc.opts.RequestURL = "u"
		_, err := startExport(s, ctx, tc.opts)
		if tc.notFound && !errors.As(err, &NotFoundError{}) {
			t.Errorf("%s: err = %v, want NotFoundError", name, err)
		}
		var invalid *InvalidParamError
		if !tc.notFound && !errors.As(err, &invalid) {
			t.Errorf("%s: err = %v, want InvalidParamError", name, err)
		}
	}
	// A failed kick-off leaves no job behind, so a valid one can start.
	if _, err := startExport(s, ctx, ExportOptions{Level: ExportLevelGroup, GroupID: "g1", RequestURL: "u"}); err != nil {
		t.Errorf("valid kick-off after failures: %v", err)
	}
}

// A requested patient must exist even when a Group names it.
func TestExportGroupRequestedPatientMustExist(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	seedCompartmentData(t, s, ctx)
	mustCreate(t, s, ctx, "Group", "g2", map[string]any{
		"type": "person", "actual": true,
		"member": []any{map[string]any{"entity": map[string]any{"reference": "Patient/ghost"}}},
	})
	_, err := startExport(s, ctx, ExportOptions{Level: ExportLevelGroup, GroupID: "g2", PatientIDs: []string{"ghost"}, RequestURL: "u"})
	var invalid *InvalidParamError
	if !errors.As(err, &invalid) {
		t.Errorf("err = %v, want InvalidParamError", err)
	}
}

func observationFor(patient string) map[string]any {
	obs := map[string]any{"status": "final", "code": map[string]any{"text": "x"}}
	if patient != "" {
		obs["subject"] = map[string]any{"reference": "Patient/" + patient}
	}
	return obs
}

func updateObservation(t *testing.T, s *Store, ctx context.Context, id, patient string) {
	t.Helper()
	body := observationFor(patient)
	body["resourceType"], body["id"] = "Observation", id
	if _, err := s.Update(ctx, "Observation", id, body, -1); err != nil {
		t.Fatalf("update %s: %v", id, err)
	}
}

// Compartment membership is decided as of the transaction time, not from the
// references a resource has when the worker reads it: a resource re-pointed
// away or deleted after kick-off is still exported, one re-pointed to the
// patient after kick-off is not.
func TestExportCompartmentMembershipAtTransactionTime(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	mustCreate(t, s, ctx, "Patient", "p1", nil)
	mustCreate(t, s, ctx, "Patient", "p2", nil)
	mustCreate(t, s, ctx, "Observation", "moved-away", observationFor("p1"))
	mustCreate(t, s, ctx, "Observation", "deleted", observationFor("p1"))
	mustCreate(t, s, ctx, "Observation", "moved-in", observationFor("p2"))
	mustCreate(t, s, ctx, "Observation", "stays-p2", observationFor("p2"))

	job, err := startExport(s, ctx, ExportOptions{Level: ExportLevelPatient, PatientIDs: []string{"p1"}, RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	updateObservation(t, s, ctx, "moved-away", "p2")
	if err := s.Delete(ctx, "Observation", "deleted"); err != nil {
		t.Fatal(err)
	}
	updateObservation(t, s, ctx, "moved-in", "p1")
	drainExport(t, s)

	job, _ = s.GetExport(ctx, job.ID, "")
	lines := exportedLines(t, s, ctx, job)
	if got := ids(lines["Observation"]); !equal(got, []string{"deleted", "moved-away"}) {
		t.Errorf("Observation ids = %v, want [deleted moved-away]", got)
	}
	for _, o := range lines["Observation"] {
		if ref := o["subject"].(map[string]any)["reference"]; ref != "Patient/p1" {
			t.Errorf("%v exported with subject %v, want its version referencing Patient/p1", o["id"], ref)
		}
	}
}

// The same holds for Patient/$export of all patients: a resource that lost its
// patient reference after kick-off is exported, one that gained one is not.
func TestExportAllPatientsMembershipAtTransactionTime(t *testing.T) {
	st, _ := localExportStorage(t)
	s, _ := exportTestStore(t, st, ExportTuning{})
	ctx := context.Background()
	mustCreate(t, s, ctx, "Patient", "p1", nil)
	mustCreate(t, s, ctx, "Observation", "unlinked-later", observationFor("p1"))
	mustCreate(t, s, ctx, "Observation", "linked-later", observationFor(""))

	job, err := startExport(s, ctx, ExportOptions{Level: ExportLevelPatient, RequestURL: "u"})
	if err != nil {
		t.Fatal(err)
	}
	updateObservation(t, s, ctx, "unlinked-later", "")
	updateObservation(t, s, ctx, "linked-later", "p1")
	drainExport(t, s)

	job, _ = s.GetExport(ctx, job.ID, "")
	if got := ids(exportedLines(t, s, ctx, job)["Observation"]); !equal(got, []string{"unlinked-later"}) {
		t.Errorf("Observation ids = %v, want [unlinked-later]", got)
	}
}
