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

package handler

// FHIR Bulk Data Access IG $export (https://hl7.org/fhir/uv/bulkdata/export.html),
// system level. The kick-off records a job and returns 202 with a status URL;
// background workers (store.RunExportJobs) write the NDJSON files; the status
// URL answers 202 until the manifest is ready.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/wso2/fhir-server/internal/store"
)

const (
	bulkDataCapabilityURL      = "http://hl7.org/fhir/uv/bulkdata/CapabilityStatement/bulk-data"
	exportDefinitionURL        = "http://hl7.org/fhir/uv/bulkdata/OperationDefinition/export"
	patientExportDefinitionURL = "http://hl7.org/fhir/uv/bulkdata/OperationDefinition/patient-export"
	groupExportDefinitionURL   = "http://hl7.org/fhir/uv/bulkdata/OperationDefinition/group-export"
	ndjsonContentType          = "application/fhir+ndjson"
	// exportRetryAfter is the polling interval suggested to clients, in seconds.
	exportRetryAfter = "3"
	// exportBusyRetryAfter is suggested when a tenant already has an export.
	exportBusyRetryAfter = "60"
)

// exportOutputFormats are the _outputFormat values the IG requires a server
// to accept, all meaning NDJSON.
var exportOutputFormats = []string{"application/fhir+ndjson", "application/ndjson", "ndjson"}

func (h *fhirHandler) exportDisabled(w http.ResponseWriter, _ *http.Request) {
	operationOutcome(w, http.StatusNotFound, "error", "not-found", "export is disabled")
}

// exportClient returns the client ID that binds export jobs, from the header
// named by export.clientIdHeader. With binding off it returns "" for every
// request. With binding on the header is required (strict): a request without
// it gets 401, so a gateway that fails to set it is noticed instead of
// creating jobs any client of the tenant could read. A job started by another
// client is then simply not found (404), revealing nothing about it.
func (h *fhirHandler) exportClient(w http.ResponseWriter, r *http.Request) (string, bool) {
	if h.exportClientHdr == "" {
		return "", true
	}
	id := strings.TrimSpace(r.Header.Get(h.exportClientHdr))
	if id == "" {
		operationOutcome(w, http.StatusUnauthorized, "error", "login",
			"export requests must identify the client with the "+h.exportClientHdr+" header")
		return "", false
	}
	return id, true
}

// exportKickoff handles GET and POST [base]/$export.
func (h *fhirHandler) exportKickoff(w http.ResponseWriter, r *http.Request) {
	h.startExport(w, r, store.ExportOptions{Level: store.ExportLevelSystem}, "/$export")
}

// exportTypeKickoff handles [base]/{type}/$export, defined for Patient only:
// the Patient compartment of all patients.
func (h *fhirHandler) exportTypeKickoff(w http.ResponseWriter, r *http.Request) {
	rt := chi.URLParam(r, "resourceType")
	if rt != "Patient" {
		operationOutcome(w, http.StatusBadRequest, "error", "not-supported",
			"Operation $export is not supported on "+rt+"; use [base]/$export, Patient/$export, or Group/[id]/$export")
		return
	}
	h.startExport(w, r, store.ExportOptions{Level: store.ExportLevelPatient}, "/Patient/$export")
}

// exportInstanceKickoff handles [base]/Group/{id}/$export (the Patient
// compartment of the group's members) and [base]/Patient/{id}/$export (one
// patient's compartment).
func (h *fhirHandler) exportInstanceKickoff(w http.ResponseWriter, r *http.Request) {
	rt, id := chi.URLParam(r, "resourceType"), chi.URLParam(r, "id")
	switch rt {
	case "Group":
		h.startExport(w, r, store.ExportOptions{Level: store.ExportLevelGroup, GroupID: id}, "/Group/"+id+"/$export")
	case "Patient":
		h.startExport(w, r, store.ExportOptions{
			Level: store.ExportLevelPatient, PatientIDs: []string{id}, PatientInstance: true,
		}, "/Patient/"+id+"/$export")
	default:
		operationOutcome(w, http.StatusBadRequest, "error", "not-supported",
			"Operation $export is not supported on "+rt+"/"+id+"; use Group/[id]/$export or Patient/[id]/$export")
	}
}

// startExport validates a kick-off request and records the job. path is the
// operation path under the base URL, for the manifest's "request".
func (h *fhirHandler) startExport(w http.ResponseWriter, r *http.Request, opts store.ExportOptions, path string) {
	client, ok := h.exportClient(w, r)
	if !ok {
		return
	}
	// Accept and Prefer: respond-async are SHOULDs for the client; when absent
	// the server may assume them. A different Accept cannot be honoured.
	if accept := r.Header.Get("Accept"); accept != "" && !acceptsFHIRJSON(accept) {
		operationOutcome(w, http.StatusBadRequest, "error", "not-supported",
			"$export responds with application/fhir+json; Accept must allow it")
		return
	}
	params, err := h.exportParams(r)
	if err != nil {
		var bodyErr exportBodyError
		if errors.As(err, &bodyErr) {
			// A body over the request limit is 413, like every other route.
			writeBodyError(w, "invalid $export body: ", bodyErr.err)
			return
		}
		operationOutcome(w, http.StatusBadRequest, "error", "invalid", err.Error())
		return
	}
	// The IG defines "patient" for POST at the patient and group levels only;
	// Patient/[id]/$export already names its patient.
	allowPatient := r.Method == http.MethodPost && opts.Level != store.ExportLevelSystem && !opts.PatientInstance
	checked, err := checkExportParams(params, preferLenient(r), allowPatient)
	if err != nil {
		operationOutcome(w, http.StatusBadRequest, "error", "not-supported", err.Error())
		return
	}
	if len(checked.patients) > 0 {
		opts.PatientIDs = checked.patients
	}
	opts.Since = checked.since
	ignored := checked.ignored

	base := h.tenantBaseURL(r.Context())
	request := base + path
	if r.Method == http.MethodGet && r.URL.RawQuery != "" {
		request += "?" + r.URL.RawQuery
	}
	opts.RequestURL, opts.Ignored, opts.ClientID = request, ignored, client
	job, err := h.store.StartExport(r.Context(), opts)
	if err != nil {
		if errors.As(err, &store.ExportInProgressError{}) {
			w.Header().Set("Retry-After", exportBusyRetryAfter)
			operationOutcome(w, http.StatusTooManyRequests, "error", "too-costly", err.Error())
			return
		}
		// An unknown or non-member patient in the patient parameter.
		var invalid *store.InvalidParamError
		if errors.As(err, &invalid) {
			operationOutcome(w, http.StatusBadRequest, "error", "invalid", invalid.Msg)
			return
		}
		handleError(w, r, err)
		return
	}
	w.Header().Set("Content-Location", base+"/_operations/export/"+job.ID)
	operationOutcome(w, http.StatusAccepted, "information", "informational", "export job "+job.ID+" accepted")
}

// exportParams collects the kick-off parameters by name: from the query string
// of a GET, or the Parameters body of a POST (query parameters are not used
// with POST). Comma-separated values and repeats are equivalent.
func (h *fhirHandler) exportParams(r *http.Request) (map[string][]string, error) {
	params := map[string][]string{}
	add := func(name, value string) {
		// Record the name even when its value is empty, so an unsupported
		// parameter such as "?unknown=" is still checked.
		if _, ok := params[name]; !ok {
			params[name] = nil
		}
		for _, v := range strings.Split(value, ",") {
			if v = strings.TrimSpace(v); v != "" {
				params[name] = append(params[name], v)
			}
		}
	}
	if r.Method != http.MethodPost {
		for name, values := range r.URL.Query() {
			for _, v := range values {
				add(name, v)
			}
		}
		return params, nil
	}
	if r.ContentLength == 0 {
		return params, nil
	}
	body, err := h.readFHIRBody(r)
	if errors.Is(err, io.EOF) {
		return params, nil
	}
	if err != nil {
		return nil, exportBodyError{err}
	}
	if body["resourceType"] != "Parameters" {
		return nil, errors.New("a POST $export body must be a Parameters resource")
	}
	var raw []any
	if p, present := body["parameter"]; present {
		switch v := p.(type) {
		case []any:
			raw = v
		case map[string]any:
			// XML and Turtle decode a single repeating element as an object,
			// since only a repeated element becomes an array; JSON must send
			// an array.
			if !isStructuredContentType(r) {
				return nil, errors.New("the parameter element of a Parameters body must be an array")
			}
			raw = []any{v}
		default:
			return nil, errors.New("the parameter element of a Parameters body must be an array")
		}
	}
	for _, p := range raw {
		pm, ok := p.(map[string]any)
		if !ok {
			return nil, errors.New("each parameter must be an object")
		}
		name, _ := pm["name"].(string)
		if name == "" {
			return nil, errors.New("each parameter must have a name")
		}
		value := ""
		for k, v := range pm {
			if strings.HasPrefix(k, "value") {
				value = fmt.Sprint(v)
				if ref, ok := v.(map[string]any); ok {
					value, _ = ref["reference"].(string)
				}
			}
		}
		if value == "" {
			// Recorded so an unsupported parameter is still reported.
			params[name] = append(params[name], "")
			continue
		}
		add(name, value)
	}
	return params, nil
}

// exportBodyError is a failure to read a POST $export body, as opposed to a
// body that was read but is not a valid Parameters resource.
type exportBodyError struct{ err error }

func (e exportBodyError) Error() string { return "invalid $export body: " + e.err.Error() }
func (e exportBodyError) Unwrap() error { return e.err }

// checkedExportParams is the outcome of checkExportParams.
type checkedExportParams struct {
	ignored  []string   // skipped under lenient handling, reported in the error file
	patients []string   // ids of the "patient" parameter
	since    *time.Time // _since, when given
}

// checkExportParams validates the kick-off parameters. An unsupported
// parameter or value is an error unless the client asked for lenient handling,
// in which case it is ignored and returned so the job can report it. The
// "patient" parameter is accepted only when allowPatient.
func checkExportParams(params map[string][]string, lenient, allowPatient bool) (checkedExportParams, error) {
	var (
		ignored, patients []string
		since             *time.Time
	)
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		switch name {
		case "_outputFormat":
			for _, v := range params[name] {
				// An unencoded "+" in a query string decodes to a space.
				v = strings.ReplaceAll(v, " ", "+")
				if !slices.Contains(exportOutputFormats, v) {
					if !lenient {
						return checkedExportParams{}, fmt.Errorf("_outputFormat %q is not supported; use application/fhir+ndjson", v)
					}
					ignored = append(ignored, "_outputFormat="+v)
				}
			}
		case "_format":
			// The kick-off response format; the 202 is always FHIR JSON.
		case "_since":
			// A FHIR instant: date, time, and timezone. A value that is not
			// one is rejected, or under lenient handling ignored (the export
			// then covers all changes) and reported, as for _outputFormat.
			var problem string
			var t time.Time
			if len(params[name]) != 1 {
				problem = "_since takes exactly one instant, such as 2026-12-01T00:00:00Z"
			} else {
				// An unencoded "+" in a timezone offset decodes to a space.
				v := strings.ReplaceAll(params[name][0], " ", "+")
				var err error
				if t, err = time.Parse(time.RFC3339Nano, v); err != nil {
					problem = fmt.Sprintf("_since %q is not an instant (YYYY-MM-DDThh:mm:ss[.sss]Z or ±hh:mm)", v)
				}
			}
			if problem != "" {
				if !lenient {
					return checkedExportParams{}, errors.New(problem)
				}
				ignored = append(ignored, "_since="+strings.Join(params[name], ","))
				continue
			}
			since = &t
		case "patient":
			if !allowPatient {
				if !lenient {
					return checkedExportParams{}, errors.New("the patient parameter is only supported in a POST to Patient/$export or Group/[id]/$export")
				}
				ignored = append(ignored, name)
				continue
			}
			for _, v := range params[name] {
				id, ok := strings.CutPrefix(v, "Patient/")
				if !ok || id == "" || strings.Contains(id, "/") {
					return checkedExportParams{}, fmt.Errorf("patient %q must be a reference to a Patient (Patient/[id])", v)
				}
				patients = append(patients, id)
			}
		default:
			if !lenient {
				return checkedExportParams{}, fmt.Errorf("$export parameter %s is not supported", name)
			}
			ignored = append(ignored, name)
		}
	}
	return checkedExportParams{ignored: ignored, patients: patients, since: since}, nil
}

// preferLenient reports whether the request carries Prefer: handling=lenient.
func preferLenient(r *http.Request) bool {
	for _, header := range r.Header.Values("Prefer") {
		for _, pref := range strings.Split(header, ",") {
			name, value, _ := strings.Cut(strings.TrimSpace(pref), "=")
			if strings.EqualFold(strings.TrimSpace(name), "handling") && strings.EqualFold(strings.TrimSpace(value), "lenient") {
				return true
			}
		}
	}
	return false
}

// acceptsFHIRJSON reports whether an Accept header allows application/fhir+json.
func acceptsFHIRJSON(accept string) bool {
	for _, part := range strings.Split(accept, ",") {
		mt := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		switch mt {
		case "application/fhir+json", "application/json", "application/*", "*/*":
			return true
		}
	}
	return false
}

// exportStatus answers a status request: 202 while the job runs, 200 with the
// manifest once it is complete, an error for a failed job, and 404 once the
// job was cancelled or has expired.
func (h *fhirHandler) exportStatus(w http.ResponseWriter, r *http.Request) {
	client, ok := h.exportClient(w, r)
	if !ok {
		return
	}
	job, err := h.store.GetExport(r.Context(), chi.URLParam(r, "jobId"), client)
	if err != nil {
		handleError(w, r, err)
		return
	}
	switch job.Status {
	case store.ExportQueued, store.ExportRunning:
		w.Header().Set("X-Progress", fmt.Sprintf("%s: %d resources exported", job.Status, job.ResourcesExported))
		w.Header().Set("Retry-After", exportRetryAfter)
		w.WriteHeader(http.StatusAccepted)
	case store.ExportCompleted:
		if job.ExpiresAt != nil && !job.ExpiresAt.After(time.Now()) {
			operationOutcome(w, http.StatusNotFound, "error", "not-found", "export job "+job.ID+" has expired")
			return
		}
		if job.ExpiresAt != nil {
			w.Header().Set("Expires", job.ExpiresAt.UTC().Format(http.TimeFormat))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(h.exportManifest(r, job)) //nolint:errcheck
	case store.ExportFailed:
		operationOutcome(w, http.StatusInternalServerError, "error", "exception", job.Error)
	default:
		operationOutcome(w, http.StatusNotFound, "error", "not-found", "export job "+job.ID+" not found")
	}
}

// exportManifest builds the complete-status manifest. Files are served by
// this server under the same access control as the API, so a token is needed.
func (h *fhirHandler) exportManifest(r *http.Request, job store.ExportJob) map[string]any {
	fileURL := h.tenantBaseURL(r.Context()) + "/_operations/export/" + job.ID + "/files/"
	output, errorFiles := []any{}, []any{}
	for _, f := range job.Files {
		item := map[string]any{"type": f.ResourceType, "url": fileURL + f.ID, "count": f.Count}
		if f.Kind == "error" {
			errorFiles = append(errorFiles, item)
		} else {
			output = append(output, item)
		}
	}
	return map[string]any{
		"transactionTime":     job.TransactionTime.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		"request":             job.RequestURL,
		"requiresAccessToken": true,
		"output":              output,
		"error":               errorFiles,
	}
}

// exportCancel handles DELETE on the status URL: it cancels a running job or
// releases a finished one's files.
func (h *fhirHandler) exportCancel(w http.ResponseWriter, r *http.Request) {
	client, ok := h.exportClient(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "jobId")
	if err := h.store.CancelExport(r.Context(), id, client); err != nil {
		handleError(w, r, err)
		return
	}
	operationOutcome(w, http.StatusAccepted, "information", "informational", "export job "+id+" deleted")
}

// exportFile serves one output file. Range requests are supported.
func (h *fhirHandler) exportFile(w http.ResponseWriter, r *http.Request) {
	client, ok := h.exportClient(w, r)
	if !ok {
		return
	}
	f, err := h.store.OpenExportFile(r.Context(), chi.URLParam(r, "jobId"), chi.URLParam(r, "fileId"), client)
	if err != nil {
		handleError(w, r, err)
		return
	}
	defer f.Close()
	// A large file can take longer to send than the server's write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", ndjsonContentType)
	http.ServeContent(w, r, "", f.ModTime(), f)
}
